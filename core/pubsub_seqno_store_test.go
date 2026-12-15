package core_test

import (
	"context"
	"io"
	"testing"

	"github.com/ipfs/go-datastore"
	syncds "github.com/ipfs/go-datastore/sync"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/ipfs/kubo/config"
	"github.com/ipfs/kubo/core"
	coremock "github.com/ipfs/kubo/core/mock"
	"github.com/ipfs/kubo/core/node/libp2p"
	"github.com/ipfs/kubo/repo"
)

// TestPubSubSeqnoStore checks that a node with pubsub exposes the store of
// its seqno validator, which `ipfs pubsub reset` needs, and that the seqnos
// the store still holds in memory are written when the node stops.
func TestPubSubSeqnoStore(t *testing.T) {
	ds := syncds.MutexWrap(datastore.NewMapDatastore())
	cfg, err := config.Init(io.Discard, 2048)
	require.NoError(t, err)
	cfg.Datastore = config.Datastore{}

	n, err := core.NewNode(t.Context(), &core.BuildCfg{
		Online:    true,
		Repo:      &repo.Mock{C: *cfg, D: ds},
		Host:      coremock.MockHostOption(mocknet.New()),
		ExtraOpts: map[string]bool{"pubsub": true},
	})
	require.NoError(t, err)
	require.NotNil(t, n.PubSub)
	require.NotNil(t, n.PubSubSeqnoStore)

	topic, err := n.PubSub.Join("seqno-store-test")
	require.NoError(t, err)
	require.NoError(t, topic.Publish(t.Context(), []byte("message")))

	// the validator accepted the node's own message, so the store has its seqno
	val, err := n.PubSubSeqnoStore.Get(t.Context(), n.Identity)
	require.NoError(t, err)
	require.Len(t, val, 8)

	require.NoError(t, n.Close())
	stored, err := ds.Get(context.Background(), datastore.NewKey(libp2p.SeqnoStorePrefix+n.Identity.String()))
	require.NoError(t, err)
	require.Equal(t, val, stored)
}

// TestNoPubSubSeqnoStoreWithoutPubSub checks that a node without pubsub has
// no store: `ipfs pubsub reset` then works on the datastore alone.
func TestNoPubSubSeqnoStoreWithoutPubSub(t *testing.T) {
	n, err := coremock.NewMockNode()
	require.NoError(t, err)
	defer n.Close()
	require.Nil(t, n.PubSub)
	require.Nil(t, n.PubSubSeqnoStore)
}
