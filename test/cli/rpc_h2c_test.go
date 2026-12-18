package cli

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/kubo/config"
	"github.com/ipfs/kubo/test/cli/harness"
	"github.com/stretchr/testify/require"
)

// TestRPCOverH2C checks that the RPC API accepts cleartext HTTP/2 (h2c, by
// prior knowledge) next to HTTP/1.1, and that long-lived responses share one
// connection over it. Over HTTP/1.1 each "pubsub sub" holds a TCP connection
// of its own, so a client with tens of thousands of subscriptions runs out of
// local ports.
func TestRPCOverH2C(t *testing.T) {
	t.Parallel()

	node := harness.NewT(t).NewNode().Init()
	node.UpdateConfig(func(cfg *config.Config) {
		cfg.Pubsub.Enabled = config.True
	})
	node.StartDaemon()
	apiURL := node.APIURL()

	// an HTTP/2-only client that counts the connections it opens
	var dials atomic.Int32
	dialer := &net.Dialer{}
	transport := &http.Transport{
		Protocols: new(http.Protocols),
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			return dialer.DialContext(ctx, network, addr)
		},
	}
	transport.Protocols.SetUnencryptedHTTP2(true)
	t.Cleanup(transport.CloseIdleConnections)
	h2c := &http.Client{Transport: transport}

	post := func(ctx context.Context, client *http.Client, path string, body io.Reader) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/api/v0/"+path, body)
		require.NoError(t, err)
		res, err := client.Do(req)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, res.StatusCode)
		return res
	}

	t.Run("HTTP/1.1 is still served", func(t *testing.T) {
		res := post(t.Context(), http.DefaultClient, "version", nil)
		defer res.Body.Close()
		require.Equal(t, 1, res.ProtoMajor)
	})

	t.Run("subscriptions and other requests share one connection", func(t *testing.T) {
		const subscriptions = 20
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		for i := range subscriptions {
			topic := "u" + base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "h2c-topic-%d", i))
			res := post(ctx, h2c, "pubsub/sub?arg="+topic, nil)
			defer res.Body.Close()
			require.Equal(t, 2, res.ProtoMajor)
		}
		require.Eventually(t, func() bool {
			res := node.RunIPFS("pubsub", "ls")
			return res.Err == nil && len(res.Stdout.Lines()) == subscriptions
		}, 5*time.Second, 100*time.Millisecond, "expected %d subscribed topics", subscriptions)

		// A request whose body the command does not read: the response starts
		// before the body ends. It must not make the server ask for the
		// connection to be closed, which would end it for the subscriptions.
		for range 3 {
			res := post(ctx, h2c, "version", strings.NewReader("not read by the command"))
			require.Equal(t, 2, res.ProtoMajor)
			_, err := io.Copy(io.Discard, res.Body)
			require.NoError(t, err)
			res.Body.Close()
		}

		require.Equal(t, int32(1), dials.Load(), "every request should use the same connection")
	})
}
