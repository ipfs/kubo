package cli

import (
	"io"
	"net/http"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ipfs/kubo/config"
	"github.com/ipfs/kubo/test/cli/harness"
	"github.com/stretchr/testify/require"
)

// TestRPCShutdownEndsOpenRequests checks that a long-lived RPC request does
// not hold up a graceful stop of the daemon. The server used to wait for
// such a request until its 30s shutdown timeout ran out, and the daemon then
// exited with "context deadline exceeded".
func TestRPCShutdownEndsOpenRequests(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the daemon cannot be stopped with a signal on Windows")
	}

	// far below the server's 30s shutdown timeout
	const stopTimeout = 10 * time.Second

	tests := []struct {
		name    string
		command string
		path    string
	}{
		// "udGVzdA" is the topic "test" in base64url multibase
		{"pubsub sub", "pubsub/sub", "pubsub/sub?arg=udGVzdA"},
		{"log tail", "log/tail", "log/tail"},
		{"stats bw poll", "stats/bw", "stats/bw?poll=true"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			node := harness.NewT(t).NewNode().Init()
			node.UpdateConfig(func(cfg *config.Config) {
				cfg.Pubsub.Enabled = config.True
			})
			node.StartDaemon()

			// Send the request and read the response until the server ends
			// it. "log tail" sends its response headers only with its first
			// log line, so the request may still be waiting for them when
			// the daemon stops.
			type result struct {
				status int
				err    error
			}
			requestEnded := make(chan result, 1)
			go func() {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, node.APIURL()+"/api/v0/"+tc.path, nil)
				if err != nil {
					requestEnded <- result{err: err}
					return
				}
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					requestEnded <- result{err: err}
					return
				}
				defer res.Body.Close()
				_, err = io.Copy(io.Discard, res.Body)
				requestEnded <- result{status: res.StatusCode, err: err}
			}()

			// wait until the daemon is running the command
			require.Eventually(t, func() bool {
				for _, line := range node.IPFS("diag", "cmds").Stdout.Lines() {
					fields := strings.Fields(line)
					if len(fields) > 1 && fields[0] == tc.command && fields[1] == "true" {
						return true
					}
				}
				return false
			}, 5*time.Second, 50*time.Millisecond, "%s never became active", tc.command)

			daemonExited := make(chan error, 1)
			go func() { daemonExited <- node.Daemon.Cmd.Wait() }()
			require.NoError(t, node.Daemon.Cmd.Process.Signal(syscall.SIGTERM))

			select {
			case err := <-daemonExited:
				require.NoError(t, err, "the daemon should exit cleanly")
			case <-time.After(stopTimeout):
				t.Fatalf("the daemon did not exit within %s of SIGTERM", stopTimeout)
			}

			select {
			case res := <-requestEnded:
				require.NoError(t, res.err, "the response should end without an error")
				require.Equal(t, http.StatusOK, res.status)
			case <-time.After(stopTimeout):
				t.Fatal("the response did not end after the daemon exited")
			}
		})
	}
}
