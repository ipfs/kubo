package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	cmdhttp "github.com/ipfs/go-ipfs-cmds/http"
	"github.com/ipfs/kubo/test/cli/harness"
	"github.com/stretchr/testify/require"
)

// TestRPCStalledUploadDuringGC checks that an "add" whose client stops sending
// partway through its body does not block other writes while a "repo gc" or a
// "block rm" waits for it, and that the one that waits stops when its request
// ends.
func TestRPCStalledUploadDuringGC(t *testing.T) {
	t.Parallel()

	const (
		answeredWithin = 20 * time.Second
		gaveUp         = "gave up waiting for writes in progress"
	)

	for _, tc := range []struct {
		name string
		// command returns the command that needs the GC lock
		command func(node *harness.Node) string
		// frame is in the stack of the goroutine that waits for the lock
		frame string
	}{
		{
			name:    "repo gc",
			command: func(*harness.Node) string { return "repo/gc" },
			frame:   "kubo/gc.GC",
		},
		{
			name: "block rm",
			command: func(node *harness.Node) string {
				return "block/rm?arg=" + node.IPFSAddStr("to remove", "--pin=false", "--cid-version=1")
			},
			frame: "blockstoreutil.RmBlocks",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			node := harness.NewT(t).NewNode().Init()
			node.StartDaemon("--offline")
			command := tc.command(node)

			type answer struct {
				body string
				err  error
			}
			// posts on a new connection and returns where the answer arrives
			post := func(ctx context.Context, command, contentType string, body io.Reader) <-chan answer {
				// a connection of its own, so that nothing but the pin
				// lock ties the requests together
				transport := &http.Transport{}
				// runs before the harness stops the daemon: ending the
				// requests is what frees a blocked node
				t.Cleanup(transport.CloseIdleConnections)
				client := &http.Client{Transport: transport}
				answers := make(chan answer, 1)
				go func() {
					body, err := postRPC(ctx, client, node, command, contentType, body)
					answers <- answer{body, err}
				}()
				return answers
			}
			smallAdd := func(name string) <-chan answer {
				var body bytes.Buffer
				form := multipart.NewWriter(&body)
				file, err := form.CreateFormFile("file", name)
				require.NoError(t, err)
				_, err = file.Write([]byte(name))
				require.NoError(t, err)
				require.NoError(t, form.Close())
				return post(t.Context(), "add", form.FormDataContentType(), &body)
			}
			// returns the answer, which may be an error
			await := func(what string, answers <-chan answer) answer {
				t.Helper()
				select {
				case a := <-answers:
					return a
				case <-time.After(answeredWithin):
					t.Fatalf("blocked: %s not answered within %s", what, answeredWithin)
					return answer{}
				}
			}
			requireSuccess := func(what string, answers <-chan answer) {
				t.Helper()
				a := await(what, answers)
				require.NoError(t, a.err, what)
				// "block rm" reports an error per block in its output
				require.NotContains(t, a.body, `"Error"`, what)
			}

			// an "add" that has the pin lock and sends nothing more
			stalledBody, stalledWriter := io.Pipe()
			defer stalledWriter.CloseWithError(errors.New("test ended"))
			stalledForm := multipart.NewWriter(stalledWriter)
			stalled := post(t.Context(), "add", stalledForm.FormDataContentType(), stalledBody)
			stalledFile, err := stalledForm.CreateFormFile("file", "stalled")
			require.NoError(t, err)
			_, err = stalledFile.Write(make([]byte, 64<<10))
			require.NoError(t, err)
			waitForDaemonGoroutine(t, node, "AddAllAndPin", "multipart")

			// a stalled upload alone blocks nothing
			requireSuccess("add beside the stalled add", smallAdd("before"))

			waiting := post(t.Context(), command, "", nil)
			waitForDaemonGoroutine(t, node, tc.frame)

			requireSuccess("add while "+tc.name+" waits for the stalled add", smallAdd("during"))

			// one with a timeout gives up when it expires
			sep := "?"
			if strings.Contains(command, "?") {
				sep = "&"
			}
			a := await(tc.name+" with a timeout", post(t.Context(), command+sep+"timeout=1s", "", nil))
			require.Contains(t, fmt.Sprint(a.body, a.err), gaveUp)

			// one whose client goes away stops waiting
			ctx, cancel := context.WithCancel(t.Context())
			canceled := post(ctx, command, "", nil)
			waitForDaemonGoroutines(t, node, 2, tc.frame)
			cancel()
			require.Error(t, await("cancelled "+tc.name, canceled).err)
			waitForDaemonGoroutines(t, node, 1, tc.frame)

			requireSuccess("add after "+tc.name+" gave up twice", smallAdd("after"))

			// neither the stalled upload nor the one that waited for it
			// was harmed
			_, err = stalledFile.Write([]byte("the rest"))
			require.NoError(t, err)
			require.NoError(t, stalledForm.Close())
			require.NoError(t, stalledWriter.Close())
			requireSuccess("stalled add, once it sent the rest", stalled)
			requireSuccess(tc.name+" that waited for the stalled add", waiting)
		})
	}
}

// postRPC sends one RPC command and returns its output, or an error unless it
// was answered with success.
func postRPC(ctx context.Context, client *http.Client, node *harness.Node, command, contentType string, body io.Reader) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, node.APIURL()+"/api/v0/"+command, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", contentType)
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s: %w", command, err)
	}
	defer res.Body.Close()
	msg, err := io.ReadAll(res.Body)
	if err != nil {
		return "", fmt.Errorf("%s: %w", command, err)
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s: %s", command, res.Status, msg)
	}
	// an error after the response started leaves the status at 200, and is
	// reported in a trailer
	if late := res.Trailer.Get(cmdhttp.StreamErrHeader); late != "" {
		return "", fmt.Errorf("%s: %s", command, late)
	}
	return string(msg), nil
}

// waitForDaemonGoroutine waits until a goroutine of the daemon has all frames
// in its stack.
func waitForDaemonGoroutine(t *testing.T, node *harness.Node, frames ...string) {
	t.Helper()
	require.Eventually(t, func() bool {
		return countDaemonGoroutines(node, frames...) > 0
	}, 10*time.Second, 50*time.Millisecond, "no goroutine in %v", frames)
}

// waitForDaemonGoroutines waits until exactly n goroutines of the daemon have
// all frames in their stacks.
func waitForDaemonGoroutines(t *testing.T, node *harness.Node, n int, frames ...string) {
	t.Helper()
	require.Eventually(t, func() bool {
		return countDaemonGoroutines(node, frames...) == n
	}, 10*time.Second, 50*time.Millisecond, "not %d goroutines in %v", n, frames)
}

// countDaemonGoroutines returns how many goroutines of the daemon have all
// frames in their stacks, or -1 if the daemon did not say.
func countDaemonGoroutines(node *harness.Node, frames ...string) int {
	res, err := http.Get(node.APIURL() + "/debug/pprof/goroutine?debug=2")
	if err != nil {
		return -1
	}
	defer res.Body.Close()
	dump, err := io.ReadAll(res.Body)
	if err != nil {
		return -1
	}
	n := 0
	for stack := range strings.SplitSeq(string(dump), "\n\n") {
		missing := false
		for _, frame := range frames {
			missing = missing || !strings.Contains(stack, frame)
		}
		if !missing {
			n++
		}
	}
	return n
}
