package libp2p

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-datastore"
	syncds "github.com/ipfs/go-datastore/sync"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"
)

func seqnoMessage(from peer.ID, seqno uint64) *pubsub.Message {
	return &pubsub.Message{Message: &pb.Message{From: []byte(from), Seqno: binary.BigEndian.AppendUint64(nil, seqno)}}
}

// gatedDatastore is a datastore whose writes can be held back, like a disk
// that is slow to sync. Reads are never held.
type gatedDatastore struct {
	datastore.Datastore

	mu   sync.Mutex
	gate chan struct{} // closed when writes may proceed
}

func newGatedDatastore() *gatedDatastore {
	gate := make(chan struct{})
	close(gate)
	return &gatedDatastore{Datastore: syncds.MutexWrap(datastore.NewMapDatastore()), gate: gate}
}

// hold makes writes block until release is called.
func (d *gatedDatastore) hold() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gate = make(chan struct{})
}

func (d *gatedDatastore) release() {
	d.mu.Lock()
	defer d.mu.Unlock()
	select {
	case <-d.gate: // not held
	default:
		close(d.gate)
	}
}

func (d *gatedDatastore) Put(ctx context.Context, key datastore.Key, value []byte) error {
	d.mu.Lock()
	gate := d.gate
	d.mu.Unlock()
	select {
	case <-gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	return d.Datastore.Put(ctx, key, value)
}

// Batch returns a batch whose commit goes through Put, so it is held too.
func (d *gatedDatastore) Batch(context.Context) (datastore.Batch, error) {
	return datastore.NewBasicBatch(d), nil
}

// startSeqnoStore returns a store on ds that writes in the background, like
// the one of a running node.
func startSeqnoStore(t *testing.T, ds datastore.Datastore) *SeqnoStore {
	t.Helper()
	store := NewSeqnoStore(ds)
	store.start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, store.Close(ctx))
	})
	return store
}

func (d *gatedDatastore) storedSeqno(t *testing.T, p peer.ID) uint64 {
	t.Helper()
	val, err := d.Datastore.Get(t.Context(), datastore.NewKey(SeqnoStorePrefix+p.String()))
	if err != nil {
		return 0
	}
	require.Len(t, val, 8)
	return binary.BigEndian.Uint64(val)
}

// TestSeqnoValidatorDoesNotWaitForDatastore checks that validating a message
// does not wait for the write of the peer's seqno to the datastore.
//
// Validation runs inline in every local publish and for every received
// message, so a validator that waits for a slow write holds all of them, and
// the node's whole pubsub with it.
func TestSeqnoValidatorDoesNotWaitForDatastore(t *testing.T) {
	ds := newGatedDatastore()
	validate := newSeqnoValidator(startSeqnoStore(t, ds))

	peerA, err := peer.Decode("12D3KooWGC6TvWhfapngX6wvJHMYvKpDMXPb3ZnCZ6dMoaMtimQ5")
	require.NoError(t, err)
	peerB, err := peer.Decode("12D3KooWJRqDKTRjvXeGdUEgwkHNsoghYMBUagNYgLPdA4mqdTeo")
	require.NoError(t, err)

	ds.hold()
	t.Cleanup(ds.release)

	for _, m := range []struct {
		name  string
		from  peer.ID
		seqno uint64
	}{
		{"first message of a peer", peerA, 1},
		{"message of another peer", peerB, 1},
		{"next message of the first peer", peerA, 2},
	} {
		done := make(chan pubsub.ValidationResult, 1)
		go func() { done <- validate(t.Context(), "", seqnoMessage(m.from, m.seqno)) }()
		select {
		case result := <-done:
			require.Equal(t, pubsub.ValidationAccept, result, m.name)
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: validation waited for the datastore write", m.name)
		}
	}

	// a replay is still ignored while the writes are held
	require.Equal(t, pubsub.ValidationIgnore, validate(t.Context(), "", seqnoMessage(peerA, 2)))

	// once the datastore accepts writes again, the highest seqnos reach it
	ds.release()
	require.Eventually(t, func() bool {
		return ds.storedSeqno(t, peerA) == 2 && ds.storedSeqno(t, peerB) == 1
	}, 5*time.Second, 10*time.Millisecond)
}

// TestSeqnoValidatorSlowDatastoreLosesNoMessages checks that a datastore that
// stalls for a moment does not make a publishing node drop messages.
//
// A node publishes at a steady rate, each publish in its own goroutine like
// the requests of the RPC API, over a link that carries about 1000 messages a
// second. For half a second in the middle, the datastore accepts no writes.
// If the publishes wait for the datastore, they all reach the router when the
// stall ends, more than the 32 RPCs that go-libp2p-pubsub queues per peer,
// and the rest is dropped without an error.
func TestSeqnoValidatorSlowDatastoreLosesNoMessages(t *testing.T) {
	const (
		topicName = "stall-test"
		messages  = 300
		interval  = 5 * time.Millisecond // 200 publishes a second
		stallFrom = 50                   // the datastore stalls before this message...
		stallTo   = 150                  // ...and recovers before this one
	)
	ctx := t.Context()

	mn := mocknet.New()
	defer mn.Close()
	// every write of 256 bytes or more takes one latency to cross the link
	mn.SetLinkDefaults(mocknet.LinkOptions{Latency: time.Millisecond})
	publisherHost, err := mn.GenPeer()
	require.NoError(t, err)
	subscriberHost, err := mn.GenPeer()
	require.NoError(t, err)
	require.NoError(t, mn.LinkAll())

	ds := newGatedDatastore()
	store := startSeqnoStore(t, ds)
	t.Cleanup(ds.release)
	publisher, err := pubsub.NewGossipSub(ctx, publisherHost,
		pubsub.WithFloodPublish(true),
		pubsub.WithDefaultValidator(newSeqnoValidator(store)))
	require.NoError(t, err)
	subscriber, err := pubsub.NewGossipSub(ctx, subscriberHost)
	require.NoError(t, err)

	topic, err := publisher.Join(topicName)
	require.NoError(t, err)
	subscriberTopic, err := subscriber.Join(topicName)
	require.NoError(t, err)
	sub, err := subscriberTopic.Subscribe()
	require.NoError(t, err)

	var mu sync.Mutex
	received := make(map[string]struct{}, messages)
	go func() {
		for {
			msg, err := sub.Next(ctx)
			if err != nil {
				return
			}
			mu.Lock()
			received[string(msg.Data[:16])] = struct{}{}
			mu.Unlock()
		}
	}()
	receivedCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(received)
	}

	_, err = mn.ConnectPeers(publisherHost.ID(), subscriberHost.ID())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(topic.ListPeers()) == 1 },
		10*time.Second, 10*time.Millisecond, "the publisher never learned of the subscriber")

	var wg sync.WaitGroup
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for i := range messages {
		switch i {
		case stallFrom:
			ds.hold()
		case stallTo:
			ds.release()
		}
		data := make([]byte, 1024)
		copy(data, fmt.Appendf(nil, "message %08d", i))
		wg.Go(func() {
			require.NoError(t, topic.Publish(ctx, data))
		})
		<-ticker.C
	}
	wg.Wait()

	require.Eventually(t, func() bool { return receivedCount() == messages },
		5*time.Second, 10*time.Millisecond,
		"the subscriber received %d of %d messages", receivedCount(), messages)
}
