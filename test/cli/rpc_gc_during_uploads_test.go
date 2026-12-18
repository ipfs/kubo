package cli

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/kubo/test/cli/harness"
	"github.com/stretchr/testify/require"
)

// TestRPCGCDuringUploads checks that a "repo gc" that arrives while "add"
// requests are uploading does not block the node.
//
// "add" holds the pin lock while it reads its request body. A GC waits for
// that lock, and every later "add" waits behind the GC without reading its
// body. When the requests share one HTTP/2 connection, those unread bodies
// must not keep the rest of the first body from being sent.
func TestRPCGCDuringUploads(t *testing.T) {
	t.Parallel()

	const (
		uploadsBehindGC = 20
		uploadSize      = 2 << 20
		answeredWithin  = 20 * time.Second
	)

	for _, tc := range []struct {
		name  string
		proto int
	}{
		{"HTTP/1.1", 1},
		{"HTTP/2", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			transport := &http.Transport{Protocols: new(http.Protocols)}
			transport.Protocols.SetHTTP1(tc.proto == 1)
			transport.Protocols.SetUnencryptedHTTP2(tc.proto == 2)
			client := &http.Client{Transport: transport}

			node := harness.NewT(t).NewNode().Init()
			node.StartDaemon("--offline")
			// runs before the harness stops the daemon: ending the
			// requests is what frees a blocked node
			t.Cleanup(transport.CloseIdleConnections)

			data := make([]byte, uploadSize)
			_, err := rand.Read(data)
			require.NoError(t, err)

			answers := make(chan error, uploadsBehindGC+2)
			post := func(command, contentType string, body io.Reader) {
				answers <- func() error {
					req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, node.APIURL()+"/api/v0/"+command, body)
					if err != nil {
						return err
					}
					req.Header.Set("Content-Type", contentType)
					res, err := client.Do(req)
					if err != nil {
						return fmt.Errorf("%s: %w", command, err)
					}
					defer res.Body.Close()
					msg, err := io.ReadAll(res.Body)
					if err != nil {
						return fmt.Errorf("%s: %w", command, err)
					}
					if res.StatusCode != http.StatusOK {
						return fmt.Errorf("%s: %s: %s", command, res.Status, msg)
					}
					if res.ProtoMajor != tc.proto {
						return fmt.Errorf("%s: answered over %s", command, res.Proto)
					}
					return nil
				}()
			}
			// waits until a goroutine of the daemon has all frames in its stack
			waitForGoroutine := func(frames ...string) {
				t.Helper()
				require.Eventually(t, func() bool {
					res, err := http.Get(node.APIURL() + "/debug/pprof/goroutine?debug=2")
					if err != nil {
						return false
					}
					defer res.Body.Close()
					dump, err := io.ReadAll(res.Body)
					if err != nil {
						return false
					}
					for stack := range strings.SplitSeq(string(dump), "\n\n") {
						missing := false
						for _, frame := range frames {
							missing = missing || !strings.Contains(stack, frame)
						}
						if !missing {
							return true
						}
					}
					return false
				}, 10*time.Second, 50*time.Millisecond, "no goroutine in %v", frames)
			}

			// an "add" that has the pin lock and has more to send
			slowBody, slowWriter := io.Pipe()
			defer slowWriter.CloseWithError(errors.New("test ended"))
			slowForm := multipart.NewWriter(slowWriter)
			go post("add", slowForm.FormDataContentType(), slowBody)
			slowFile, err := slowForm.CreateFormFile("file", "slow")
			require.NoError(t, err)
			_, err = slowFile.Write(data[:64<<10])
			require.NoError(t, err)
			waitForGoroutine("AddAllAndPin", "multipart")

			go post("repo/gc", "", nil)
			waitForGoroutine("GCLock")

			for range uploadsBehindGC {
				var body bytes.Buffer
				form := multipart.NewWriter(&body)
				file, err := form.CreateFormFile("file", "behind")
				require.NoError(t, err)
				_, err = file.Write(data)
				require.NoError(t, err)
				require.NoError(t, form.Close())
				go post("add", form.FormDataContentType(), &body)
			}
			waitForGoroutine("AddAllAndPin", "PinLock")
			// time for the bodies to fill what the server lets them
			time.Sleep(500 * time.Millisecond)

			// the rest of the first body, which everything waits for
			go func() {
				if _, err := slowFile.Write(data); err != nil {
					return
				}
				if err := slowForm.Close(); err != nil {
					return
				}
				slowWriter.Close()
			}()

			timeout := time.After(answeredWithin)
			for i := range uploadsBehindGC + 2 {
				select {
				case err := <-answers:
					require.NoError(t, err)
				case <-timeout:
					t.Fatalf("blocked: %d of %d requests answered within %s", i, uploadsBehindGC+2, answeredWithin)
				}
			}
		})
	}
}
