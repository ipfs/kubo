package libp2p

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/ipfs/go-datastore"
	"github.com/ipfs/go-datastore/query"
	logging "github.com/ipfs/go-log/v2"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/discovery"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"go.uber.org/fx"

	"github.com/ipfs/kubo/core/node/helpers"
	"github.com/ipfs/kubo/repo"
)

type pubsubParams struct {
	fx.In

	SeqnoStore *SeqnoStore
	Host       host.Host
	Discovery  discovery.Discovery
}

func FloodSub(pubsubOptions ...pubsub.Option) any {
	return func(mctx helpers.MetricsCtx, lc fx.Lifecycle, params pubsubParams) (service *pubsub.PubSub, err error) {
		return pubsub.NewFloodSub(
			helpers.LifecycleCtx(mctx, lc),
			params.Host,
			append(pubsubOptions,
				pubsub.WithDiscovery(params.Discovery),
				pubsub.WithDefaultValidator(newSeqnoValidator(params.SeqnoStore)))...,
		)
	}
}

func GossipSub(pubsubOptions ...pubsub.Option) any {
	return func(mctx helpers.MetricsCtx, lc fx.Lifecycle, params pubsubParams) (service *pubsub.PubSub, err error) {
		return pubsub.NewGossipSub(
			helpers.LifecycleCtx(mctx, lc),
			params.Host,
			append(pubsubOptions,
				pubsub.WithDiscovery(params.Discovery),
				pubsub.WithFloodPublish(true), // flood own publications to all peers for reliable IPNS delivery
				pubsub.WithDefaultValidator(newSeqnoValidator(params.SeqnoStore)))...,
		)
	}
}

func newSeqnoValidator(store *SeqnoStore) pubsub.ValidatorEx {
	return pubsub.NewBasicSeqnoValidator(store, store.logger)
}

// PubsubSeqnoStore provides the store of the pubsub seqno validator. It writes
// to the repo datastore in the background from when the node starts until it
// stops. The writer starts in OnStart and not here, because fx calls OnStop
// only for a node that started: a writer started here would never be stopped
// when the construction of the node fails later.
func PubsubSeqnoStore(lc fx.Lifecycle, r repo.Repo) *SeqnoStore {
	s := NewSeqnoStore(r.Datastore())
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			s.start()
			return nil
		},
		OnStop: s.Close,
	})
	return s
}

// SeqnoStorePrefix is the datastore prefix for pubsub seqno validator state.
const SeqnoStorePrefix = "/pubsub/seqno/"

// SeqnoStore implements pubsub.PeerMetadataStore using the repo datastore.
// It stores the maximum seen sequence number per peer to prevent message
// cycles when network diameter exceeds the timecache span.
//
// Put does not wait for the datastore. The validator calls Get and Put for
// every message, with a lock held that all pubsub validation of the node
// waits for, and a datastore write can take long: leveldb syncs every write
// to disk. Waiting for it there stalls every publish and every received
// message, and the messages held back then reach the router in one burst
// that overflows its per-peer queues, which drops messages. See
// https://github.com/ipfs/kubo/issues/11516
//
// Put keeps the value in memory, where Get finds it, and a single goroutine
// writes the values to the datastore, all that are waiting in one batch. The
// values of a failed write stay in memory and are written again with the next
// batch. A crash loses the values not written yet. The peers concerned are then
// protected only from the seqno that was written, so messages that were seen
// just before the crash can be accepted once more.
type SeqnoStore struct {
	ds     datastore.Datastore
	logger *slog.Logger

	// mu guards pending and writing. It is never held during datastore I/O.
	mu sync.Mutex
	// pending holds the values that wait to be written.
	pending map[peer.ID][]byte
	// writing holds the values that are being written now.
	writing map[peer.ID][]byte
	// closed is set by Close. From then on Put writes to the datastore itself.
	closed bool

	// writeMu is held while values are written to or deleted from the datastore.
	writeMu sync.Mutex

	wake     chan struct{} // tells the writer that pending is not empty
	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{} // closed when the writer has returned; nil if it never started
}

var _ pubsub.PeerMetadataStore = (*SeqnoStore)(nil)

// NewSeqnoStore returns a store that keeps values in memory until they are
// flushed: by Reset, by Close, or by the background writer of a store that
// PubsubSeqnoStore started.
func NewSeqnoStore(ds datastore.Datastore) *SeqnoStore {
	return &SeqnoStore{
		ds:      ds,
		logger:  slog.New(logging.SlogHandler()).With("logger", "pubsub"),
		pending: make(map[peer.ID][]byte),
		wake:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
	}
}

func seqnoKey(p peer.ID) datastore.Key {
	return datastore.NewKey(SeqnoStorePrefix + p.String())
}

// Get returns the stored seqno for a peer, or (nil, nil) if the peer is unknown.
// Returning (nil, nil) for unknown peers allows the seqno validator to accept
// the first message from any peer.
func (s *SeqnoStore) Get(ctx context.Context, p peer.ID) ([]byte, error) {
	s.mu.Lock()
	val, ok := s.pending[p]
	if !ok {
		val, ok = s.writing[p]
	}
	s.mu.Unlock()
	if ok {
		return val, nil
	}

	val, err := s.ds.Get(ctx, seqnoKey(p))
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, nil
	}
	return val, err
}

// Put stores the seqno for a peer. It returns before the value is written to
// the datastore.
//
// After Close there is no writer and no later flush, so Put writes the value
// itself. A node that stops does not wait for the validations that are
// running, and one of them can get here after Close. Nothing waits for the
// validator's lock by then, because pubsub stops before the store.
func (s *SeqnoStore) Put(ctx context.Context, p peer.ID, val []byte) error {
	s.mu.Lock()
	s.pending[p] = val
	closed := s.closed
	s.mu.Unlock()
	if closed {
		// the context of a validation is canceled when pubsub stops
		return s.flush(context.WithoutCancel(ctx))
	}

	select {
	case s.wake <- struct{}{}:
	default: // the writer was told already
	}
	return nil
}

// start runs the background writer until Close is called.
func (s *SeqnoStore) start() {
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		for {
			select {
			case <-s.wake:
				if err := s.flush(context.Background()); err != nil {
					s.logger.Warn("error storing peer nonces", "err", err)
				}
			case <-s.stop:
				return
			}
		}
	}()
}

// Close stops the background writer and writes the values that are waiting.
// A Put after Close writes its value before it returns.
func (s *SeqnoStore) Close(ctx context.Context) error {
	s.stopOnce.Do(func() { close(s.stop) })
	if s.done != nil {
		select {
		case <-s.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Set closed before the last flush: a Put that did not see it has stored
	// its value before this point, and the flush writes it.
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.flush(ctx)
}

// flush writes the waiting values to the datastore.
func (s *SeqnoStore) flush(ctx context.Context) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.flushLocked(ctx)
}

// flushLocked is flush for a caller that holds writeMu.
func (s *SeqnoStore) flushLocked(ctx context.Context) error {
	s.mu.Lock()
	if len(s.pending) == 0 {
		s.mu.Unlock()
		return nil
	}
	vals := s.pending
	s.writing = vals
	s.pending = make(map[peer.ID][]byte)
	s.mu.Unlock()

	err := s.write(ctx, vals)

	s.mu.Lock()
	if err != nil {
		// Keep the values, so that Get still returns what the validator
		// accepted and the next flush writes them again. Dropping them would
		// make the validator accept replays of these peers' messages.
		for p, val := range vals {
			if _, newer := s.pending[p]; !newer {
				s.pending[p] = val
			}
		}
	}
	s.writing = nil
	s.mu.Unlock()
	return err
}

// batch returns a writer that applies all its writes when commit is called,
// which costs leveldb one sync to disk instead of one per write. For a
// datastore without batches, the writer is the datastore itself.
func (s *SeqnoStore) batch(ctx context.Context) (w datastore.Write, commit func() error, err error) {
	batching, ok := s.ds.(datastore.Batching)
	if !ok {
		return s.ds, func() error { return nil }, nil
	}
	b, err := batching.Batch(ctx)
	if errors.Is(err, datastore.ErrBatchUnsupported) {
		return s.ds, func() error { return nil }, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create batch: %w", err)
	}
	return b, func() error {
		if err := b.Commit(ctx); err != nil {
			return fmt.Errorf("failed to commit batch: %w", err)
		}
		return nil
	}, nil
}

func (s *SeqnoStore) write(ctx context.Context, vals map[peer.ID][]byte) error {
	w, commit, err := s.batch(ctx)
	if err != nil {
		return err
	}
	for p, val := range vals {
		if err := w.Put(ctx, seqnoKey(p), val); err != nil {
			return fmt.Errorf("failed to store seqno of %s: %w", p, err)
		}
	}
	return commit()
}

// Reset deletes the stored seqno of p, or of all peers if p is empty, and
// returns how many were deleted. The validator then accepts any seqno from
// these peers again. This is what `ipfs pubsub reset` does.
//
// Values that wait to be written are written first, so that they are deleted
// and counted as well. Values stored while the reset runs are dropped, so
// that none is left in memory or written after the reset.
func (s *SeqnoStore) Reset(ctx context.Context, p peer.ID) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	if err := s.flushLocked(ctx); err != nil {
		return 0, fmt.Errorf("failed to store pending seqno state: %w", err)
	}

	var deleted int64
	if p != "" {
		key := seqnoKey(p)
		exists, err := s.ds.Has(ctx, key)
		if err != nil {
			return 0, fmt.Errorf("failed to check seqno state: %w", err)
		}
		if exists {
			if err := s.ds.Delete(ctx, key); err != nil {
				return 0, fmt.Errorf("failed to delete seqno state: %w", err)
			}
			deleted = 1
		}
	} else {
		results, err := s.ds.Query(ctx, query.Query{Prefix: SeqnoStorePrefix, KeysOnly: true})
		if err != nil {
			return 0, fmt.Errorf("failed to query seqno state: %w", err)
		}
		defer results.Close()

		w, commit, err := s.batch(ctx)
		if err != nil {
			return 0, err
		}
		for result := range results.Next() {
			if result.Error != nil {
				return 0, fmt.Errorf("query error: %w", result.Error)
			}
			if err := w.Delete(ctx, datastore.NewKey(result.Key)); err != nil {
				return 0, fmt.Errorf("failed to delete key %s: %w", result.Key, err)
			}
			deleted++
		}
		if err := commit(); err != nil {
			return 0, err
		}
	}

	// Sync to ensure deletions are persisted
	if err := s.ds.Sync(ctx, datastore.NewKey(SeqnoStorePrefix)); err != nil {
		return 0, fmt.Errorf("failed to sync datastore: %w", err)
	}

	// Put does not wait for a reset, so a message validated since the flush
	// above has stored its seqno again. Forget it, or the peer is not reset.
	s.mu.Lock()
	if p != "" {
		delete(s.pending, p)
	} else {
		clear(s.pending)
	}
	s.mu.Unlock()
	return deleted, nil
}
