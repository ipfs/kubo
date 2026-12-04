package cli

import (
	"testing"
	"time"

	"github.com/ipfs/kubo/config"
	"github.com/ipfs/kubo/test/cli/harness"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPinOnDemand(t *testing.T) {
	t.Parallel()

	enable := func(cfg *config.Config) {
		cfg.Experimental.OnDemandPinningEnabled = true
		cfg.Provide.Strategy = config.NewOptionalString("pinned")
	}

	t.Run("disabled by default", func(t *testing.T) {
		t.Parallel()
		node := harness.NewT(t).NewNode().Init().StartDaemon("--offline")
		defer node.StopDaemon()
		cid := node.IPFSAddStr("disabled", "--pin=false")

		res := node.RunIPFS("pin", "ondemand", "add", cid)
		assert.Equal(t, 1, res.ExitCode())
		assert.Contains(t, res.Stderr.String(), "Experimental.OnDemandPinningEnabled")
	})

	t.Run("registry and reserved pin names", func(t *testing.T) {
		t.Parallel()
		node := harness.NewT(t).NewNode().Init()
		node.UpdateConfig(enable)
		node.StartDaemon("--offline")
		defer node.StopDaemon()
		cid := node.IPFSAddStr("registered", "--pin=false")

		node.IPFS("pin", "ondemand", "add", cid)
		assert.Contains(t, node.IPFS("pin", "ondemand", "ls").Stdout.String(), cid)

		// rm keeps a pin the user made
		node.IPFS("pin", "add", "--name", "mine", cid)
		node.IPFS("pin", "ondemand", "rm", cid)
		assert.Contains(t, node.IPFS("pin", "ls", "--type=recursive").Stdout.String(), cid)
		assert.Empty(t, node.IPFS("pin", "ondemand", "ls").Stdout.Trimmed())

		// kubo: names cannot be created, but can be used as a filter
		res := node.RunIPFS("pin", "add", "--name", "kubo:on-demand", cid)
		assert.Equal(t, 1, res.ExitCode())
		assert.Contains(t, res.Stderr.String(), "reserved")
		node.IPFS("pin", "ls", "--name", "kubo:on-demand")

		// --live needs an online node
		res = node.RunIPFS("pin", "ondemand", "ls", "--live")
		assert.Equal(t, 1, res.ExitCode())
	})

	t.Run("daemon refuses the default provide strategy", func(t *testing.T) {
		t.Parallel()
		node := harness.NewT(t).NewNode().Init()
		node.UpdateConfig(func(cfg *config.Config) {
			cfg.Experimental.OnDemandPinningEnabled = true
		})

		res := node.RunIPFS("daemon")
		assert.Equal(t, 1, res.ExitCode())
		assert.Contains(t, res.Stderr.String(), `needs Provide.Strategy to include "pinned" or "roots"`)
	})

	t.Run("checker pins under-replicated content", func(t *testing.T) {
		t.Parallel()
		nodes := harness.NewT(t).NewNodes(2).Init()
		nodes[1].UpdateConfig(enable)
		nodes.StartDaemons().Connect()
		defer nodes.StopDaemons()

		// one provider is below the default min of 5
		cid := nodes[0].IPFSAddStr("under-replicated " + time.Now().String())
		nodes[1].IPFS("pin", "ondemand", "add", cid)
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			pins := nodes[1].IPFS("pin", "ls", "--type=recursive", "--name", "kubo:on-demand")
			assert.Contains(ct, pins.Stdout.String(), cid)
		}, time.Minute, 500*time.Millisecond)

		nodes[1].IPFS("pin", "ondemand", "rm", cid)
		assert.NotContains(t, nodes[1].IPFS("pin", "ls", "--type=recursive").Stdout.String(), cid)
	})
}
