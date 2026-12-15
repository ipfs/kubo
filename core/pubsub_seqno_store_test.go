package core_test

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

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

// getGateDatastore holds reads of seqno keys once hold is called, so that a
// validation can be stopped between reading and storing a peer's seqno.
type getGateDatastore struct {
	datastore.Batching
	mu      sync.Mutex
	gate    chan struct{}
	entered chan struct{}
}

func (d *getGateDatastore) hold() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gate, d.entered = make(chan struct{}), make(chan struct{}, 16)
}

func (d *getGateDatastore) Get(ctx context.Context, key datastore.Key) ([]byte, error) {
	d.mu.Lock()
	gate, entered := d.gate, d.entered
	d.mu.Unlock()
	if gate != nil && strings.HasPrefix(key.String(), libp2p.SeqnoStorePrefix) {
		entered <- struct{}{}
		<-gate
	}
	return d.Batching.Get(ctx, key)
}

// TestPubSubSeqnoStoreWritesAfterNodeStopped checks that the seqno of a
// message whose validation is still running when the node stops is written.
// The node does not wait for the validation, so it stores the seqno after
// the store's last flush.
func TestPubSubSeqnoStoreWritesAfterNodeStopped(t *testing.T) {
	ds := &getGateDatastore{Batching: syncds.MutexWrap(datastore.NewMapDatastore())}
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
	topic, err := n.PubSub.Join("seqno-store-shutdown-test")
	require.NoError(t, err)

	// a publish is stopped inside validation, before it stores its seqno
	ds.hold()
	published := make(chan error, 1)
	go func() { published <- topic.Publish(context.Background(), []byte("message")) }()
	select {
	case <-ds.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the publish never reached the seqno store")
	}

	require.NoError(t, n.Close())

	// the validation goes on after the node stopped
	close(ds.gate)
	select {
	case <-published:
	case <-time.After(10 * time.Second):
		t.Fatal("the publish did not return")
	}

	stored, err := ds.Batching.Get(context.Background(), datastore.NewKey(libp2p.SeqnoStorePrefix+n.Identity.String()))
	require.NoError(t, err, "the seqno stored after the node stopped was not written")
	require.Len(t, stored, 8)
}
