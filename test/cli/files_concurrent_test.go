package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/kubo/test/cli/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// filesRPC calls an `ipfs files` command over the HTTP RPC and returns the
// status code and the response body. The tests below use the RPC directly
// because starting the `ipfs` binary for every step is too slow for the
// clients to overlap.
func filesRPC(t *testing.T, client *http.Client, node *harness.Node, cmd string, args []string, opts ...string) (int, []byte) {
	t.Helper()
	q := url.Values{}
	for _, arg := range args {
		q.Add("arg", arg)
	}
	for i := 0; i+1 < len(opts); i += 2 {
		q.Set(opts[i], opts[i+1])
	}
	resp, err := client.Post(node.APIURL()+"/api/v0/files/"+cmd+"?"+q.Encode(), "", nil)
	if !assert.NoError(t, err) {
		return 0, nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	return resp.StatusCode, body
}

// filesStatHash returns the CID of an MFS path, or "" if the path does not
// exist.
func filesStatHash(t *testing.T, client *http.Client, node *harness.Node, path string) string {
	t.Helper()
	status, body := filesRPC(t, client, node, "stat", []string{path}, "hash", "true")
	if status != http.StatusOK {
		assert.Contains(t, string(body), "file does not exist", "stat of %s", path)
		return ""
	}
	var out struct{ Hash string }
	assert.NoError(t, json.Unmarshal(body, &out))
	return out.Hash
}

// TestFilesMvConcurrentClients has several clients replace a directory in
// place at the same time, each in a top-level MFS directory of its own: copy
// the new version next to the directory, remove the directory, move the new
// version over it. A `files mv` that returned success used to be lost now
// and then, because every move flushes the MFS root and that flush dropped
// the directory objects the other clients were working on.
//
// https://github.com/ipfs/kubo/issues/11509
func TestFilesMvConcurrentClients(t *testing.T) {
	t.Parallel()

	const (
		clients    = 16
		iterations = 100
	)

	node := harness.NewT(t).NewNode().Init().StartDaemon("--offline")
	defer node.StopDaemon()

	// two versions of a small directory per client
	versions := make([][2]string, clients)
	for c := range clients {
		for v := range 2 {
			dir := fmt.Sprintf("/prep/c%d/v%d", c, v)
			for _, name := range []string{"a", "b", "c"} {
				node.PipeStrToIPFS(fmt.Sprintf("client %d version %d file %s", c, v, name),
					"files", "write", "--create", "--parents", "--cid-version=1", dir+"/"+name)
			}
			versions[c][v] = node.IPFS("files", "stat", "--hash", dir).Stdout.Trimmed()
		}
	}

	var wg sync.WaitGroup
	for c := range clients {
		wg.Go(func() {
			client := &http.Client{}
			defer client.CloseIdleConnections()
			dir := fmt.Sprintf("/c%d/bucket", c)
			next := dir + ".next"

			status, body := filesRPC(t, client, node, "cp", []string{"/ipfs/" + versions[c][0], dir}, "parents", "true", "flush", "true")
			if !assert.Equal(t, http.StatusOK, status, "first cp to %s: %s", dir, body) {
				return
			}

			for i := range iterations {
				want := versions[c][(i+1)%2]

				status, body := filesRPC(t, client, node, "cp", []string{"/ipfs/" + want, next}, "parents", "true", "flush", "true")
				if !assert.Equal(t, http.StatusOK, status, "client %d iteration %d: cp to %s: %s", c, i, next, body) {
					return
				}
				status, body = filesRPC(t, client, node, "rm", []string{dir}, "recursive", "true")
				if !assert.Equal(t, http.StatusOK, status, "client %d iteration %d: rm of %s: %s", c, i, dir, body) {
					return
				}
				status, body = filesRPC(t, client, node, "mv", []string{next, dir}, "flush", "true")
				if !assert.Equal(t, http.StatusOK, status, "client %d iteration %d: mv to %s: %s", c, i, dir, body) {
					return
				}

				got := filesStatHash(t, client, node, dir)
				left := filesStatHash(t, client, node, next)
				if !assert.Equal(t, want, got, "client %d iteration %d: %s after a successful mv", c, i, dir) ||
					!assert.Empty(t, left, "client %d iteration %d: %s still exists after a successful mv", c, i, next) {
					return
				}
			}
		})
	}
	wg.Wait()
}

// TestFilesWriteDuringFlushOfParent keeps a `files write` open while another
// command flushes a directory above the file. The write used to return
// success and leave the file with its previous content.
//
// https://github.com/ipfs/kubo/issues/11494
func TestFilesWriteDuringFlushOfParent(t *testing.T) {
	t.Parallel()

	for _, flush := range []bool{false, true} {
		t.Run(fmt.Sprintf("flush=%t", flush), func(t *testing.T) {
			t.Parallel()

			node := harness.NewT(t).NewNode().Init().StartDaemon("--offline")
			defer node.StopDaemon()

			const file = "/dir/a/b/file"
			node.IPFS("files", "mkdir", "-p", "/dir/a/b")
			node.IPFS("files", "mkdir", "/other")
			node.PipeStrToIPFS("generation-1", "files", "write", "--create", "--truncate", file)
			node.IPFS("files", "flush", "/dir")

			// A write whose body stays open: the daemon holds the file
			// descriptor until the pipe is closed.
			body, bodyWriter := io.Pipe()
			written := make(chan *harness.RunResult, 1)
			go func() {
				written <- node.PipeToIPFS(body, "files", "write", "--create", "--truncate", fmt.Sprintf("--flush=%t", flush), file)
			}()
			_, err := bodyWriter.Write([]byte("generation-2"))
			require.NoError(t, err)
			// Give the daemon time to open the file. If it has not by then,
			// the test passes without testing anything; it cannot fail
			// because of the wait.
			time.Sleep(time.Second)

			// Meanwhile an unrelated top-level entry is removed, which
			// flushes the MFS root, and the directory is looked up again.
			node.IPFS("files", "rm", "-r", "/other")
			node.IPFS("files", "stat", "/dir")

			require.NoError(t, bodyWriter.Close())
			res := <-written
			require.NoError(t, res.Err)

			node.IPFS("files", "flush", "/dir")
			require.Equal(t, "generation-2", node.IPFS("files", "read", file).Stdout.String())
		})
	}
}
