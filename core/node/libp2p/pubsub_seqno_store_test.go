package libp2p

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-datastore"
	syncds "github.com/ipfs/go-datastore/sync"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/ipfs/kubo/repo"
)

func seqnoTestPeer(t *testing.T) peer.ID {
	t.Helper()
	p, err := peer.Decode("12D3KooWGC6TvWhfapngX6wvJHMYvKpDMXPb3ZnCZ6dMoaMtimQ5")
	require.NoError(t, err)
	return p
}

// deleteGateDatastore holds Delete until release is closed, and closes
// entered when Delete is first called. It has no batches, so the store
// writes to it directly.
type deleteGateDatastore struct {
	datastore.Datastore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newDeleteGateDatastore() *deleteGateDatastore {
	return &deleteGateDatastore{
		Datastore: syncds.MutexWrap(datastore.NewMapDatastore()),
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
}

func (d *deleteGateDatastore) Delete(ctx context.Context, key datastore.Key) error {
	d.once.Do(func() { close(d.entered) })
	<-d.release
	return d.Datastore.Delete(ctx, key)
}

// resetWhile starts store.Reset(p), runs during once the reset is deleting
// from the datastore, and then lets the reset finish.
func resetWhile(t *testing.T, store *SeqnoStore, ds *deleteGateDatastore, p peer.ID, during func()) {
	t.Helper()
	resetErr := make(chan error, 1)
	go func() {
		_, err := store.Reset(context.Background(), p)
		resetErr <- err
	}()
	select {
	case <-ds.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Reset never reached Delete")
	}
	during()
	close(ds.release)
	require.NoError(t, <-resetErr)
}

// TestSeqnoStoreResetWhileValidating checks that a seqno stored while a reset
// runs does not survive it. Put does not wait for a reset, and a value it
// leaves in memory would be returned by Get and written back afterwards.
func TestSeqnoStoreResetWhileValidating(t *testing.T) {
	ctx := t.Context()

	t.Run("no value is left in the store", func(t *testing.T) {
		ds := newDeleteGateDatastore()
		store := NewSeqnoStore(ds)
		p := seqnoTestPeer(t)
		seqno := binary.BigEndian.AppendUint64(nil, 100)

		require.NoError(t, store.Put(ctx, p, seqno))
		require.NoError(t, store.flush(ctx))
		resetWhile(t, store, ds, p, func() {
			require.NoError(t, store.Put(ctx, p, seqno))
		})

		val, err := store.Get(ctx, p)
		require.NoError(t, err)
		require.Nil(t, val)
		require.NoError(t, store.Close(ctx))
		_, err = ds.Get(ctx, seqnoKey(p))
		require.ErrorIs(t, err, datastore.ErrNotFound, "the value was written after the reset")
	})

	// The use case of `ipfs pubsub reset`: a peer sent a far too high seqno,
	// and it keeps publishing while it is reset.
	t.Run("the validator accepts the peer's seqnos again", func(t *testing.T) {
		ds := newDeleteGateDatastore()
		store := NewSeqnoStore(ds)
		validate := newSeqnoValidator(store)
		p := seqnoTestPeer(t)
		const high = uint64(1) << 62

		require.Equal(t, pubsub.ValidationAccept, validate(ctx, p, seqnoMessage(p, high)))
		require.NoError(t, store.flush(ctx))
		require.Equal(t, pubsub.ValidationIgnore, validate(ctx, p, seqnoMessage(p, 1000)))

		resetWhile(t, store, ds, p, func() {
			require.Equal(t, pubsub.ValidationAccept, validate(ctx, p, seqnoMessage(p, high+1)))
		})

		require.Equal(t, pubsub.ValidationAccept, validate(ctx, p, seqnoMessage(p, 1000)))
	})

	t.Run("a reset of one peer keeps the values of the others", func(t *testing.T) {
		ds := newDeleteGateDatastore()
		store := NewSeqnoStore(ds)
		p := seqnoTestPeer(t)
		other, err := peer.Decode("12D3KooWJRqDKTRjvXeGdUEgwkHNsoghYMBUagNYgLPdA4mqdTeo")
		require.NoError(t, err)
		seqno := binary.BigEndian.AppendUint64(nil, 100)

		require.NoError(t, store.Put(ctx, p, seqno))
		require.NoError(t, store.flush(ctx))
		resetWhile(t, store, ds, p, func() {
			require.NoError(t, store.Put(ctx, other, seqno))
		})

		val, err := store.Get(ctx, other)
		require.NoError(t, err)
		require.Equal(t, seqno, val)
	})
}

// failingDatastore refuses writes while failing is set, like a full disk.
type failingDatastore struct {
	datastore.Datastore
	failing atomic.Bool
}

func (d *failingDatastore) Put(ctx context.Context, key datastore.Key, val []byte) error {
	if d.failing.Load() {
		return errors.New("disk full")
	}
	return d.Datastore.Put(ctx, key, val)
}

// TestSeqnoStoreFailedWrite checks that a seqno whose write failed is not
// forgotten. If Get returned the older value from the datastore, the
// validator would start the peer's window again and accept replays.
func TestSeqnoStoreFailedWrite(t *testing.T) {
	ctx := t.Context()
	ds := &failingDatastore{Datastore: syncds.MutexWrap(datastore.NewMapDatastore())}
	ds.failing.Store(true)
	store := NewSeqnoStore(ds)
	validate := newSeqnoValidator(store)
	p := seqnoTestPeer(t)

	require.Equal(t, pubsub.ValidationAccept, validate(ctx, p, seqnoMessage(p, 100)))
	require.Error(t, store.flush(ctx))
	require.Equal(t, pubsub.ValidationIgnore, validate(ctx, p, seqnoMessage(p, 100)), "a replay was accepted after a failed write")

	// a newer value is not replaced by the one whose write failed
	require.Equal(t, pubsub.ValidationAccept, validate(ctx, p, seqnoMessage(p, 101)))
	require.Error(t, store.flush(ctx))
	val, err := store.Get(ctx, p)
	require.NoError(t, err)
	require.Equal(t, uint64(101), binary.BigEndian.Uint64(val))

	// once the datastore accepts writes again, the value is written
	ds.failing.Store(false)
	require.NoError(t, store.Close(ctx))
	val, err = ds.Datastore.Get(ctx, seqnoKey(p))
	require.NoError(t, err)
	require.Equal(t, uint64(101), binary.BigEndian.Uint64(val))
}

// TestPubsubSeqnoStoreStartsWithTheNode checks that the background writer
// does not run before the node starts. fx calls OnStop only for a node that
// started, so a writer started at construction would never be stopped when a
// later step of the construction fails.
func TestPubsubSeqnoStoreStartsWithTheNode(t *testing.T) {
	writerRunning := func(s *SeqnoStore) bool {
		if s.done == nil {
			return false
		}
		select {
		case <-s.done:
			return false
		default:
			return true
		}
	}
	provideRepo := fx.Provide(func() repo.Repo {
		return &repo.Mock{D: syncds.MutexWrap(datastore.NewMapDatastore())}
	})

	t.Run("no writer after a failed construction", func(t *testing.T) {
		var store *SeqnoStore
		app := fx.New(fx.NopLogger, provideRepo, fx.Provide(PubsubSeqnoStore),
			fx.Invoke(func(s *SeqnoStore) error {
				store = s
				return errors.New("a later step fails")
			}))
		require.Error(t, app.Err())
		require.NotNil(t, store)
		require.False(t, writerRunning(store), "the writer was started and nothing stops it")
	})

	t.Run("the writer runs from start to stop", func(t *testing.T) {
		var store *SeqnoStore
		app := fx.New(fx.NopLogger, provideRepo, fx.Provide(PubsubSeqnoStore), fx.Populate(&store))
		require.NoError(t, app.Err())
		require.False(t, writerRunning(store))

		require.NoError(t, app.Start(t.Context()))
		require.True(t, writerRunning(store))

		require.NoError(t, app.Stop(context.Background()))
		require.False(t, writerRunning(store))
	})
}

// TestSeqnoStorePutAfterClose checks that a seqno stored after Close is
// written. A node that stops does not wait for running validations, so one
// can store its seqno after the last flush, and nothing would write it.
func TestSeqnoStorePutAfterClose(t *testing.T) {
	ctx := t.Context()
	ds := syncds.MutexWrap(datastore.NewMapDatastore())
	store := NewSeqnoStore(ds)
	store.start()
	p := seqnoTestPeer(t)
	require.NoError(t, store.Close(ctx))

	// the context of a validation is canceled by then
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	seqno := binary.BigEndian.AppendUint64(nil, 100)
	require.NoError(t, store.Put(canceled, p, seqno))

	val, err := ds.Get(ctx, seqnoKey(p))
	require.NoError(t, err)
	require.Equal(t, seqno, val)
}
