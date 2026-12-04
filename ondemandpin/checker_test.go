package ondemandpin

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/ipfs/kubo/config"
	peer "github.com/libp2p/go-libp2p/core/peer"
	mh "github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeClock struct{ t atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.t.Store(time.Now().UnixNano())
	return c
}

func (c *fakeClock) Now() time.Time          { return time.Unix(0, c.t.Load()).UTC() }
func (c *fakeClock) Advance(d time.Duration) { c.t.Add(int64(d)) }

type mockRouting struct {
	mu        sync.Mutex
	providers map[cid.Cid][]peer.AddrInfo
}

func newMockRouting() *mockRouting {
	return &mockRouting{providers: make(map[cid.Cid][]peer.AddrInfo)}
}

func (m *mockRouting) setProviders(c cid.Cid, peerIDs ...peer.ID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	infos := make([]peer.AddrInfo, len(peerIDs))
	for i, pid := range peerIDs {
		infos[i] = peer.AddrInfo{ID: pid}
	}
	m.providers[c] = infos
}

func (m *mockRouting) FindProvidersAsync(ctx context.Context, c cid.Cid, limit int) <-chan peer.AddrInfo {
	ch := make(chan peer.AddrInfo)
	go func() {
		defer close(ch)
		m.mu.Lock()
		provs := m.providers[c]
		m.mu.Unlock()
		for i, pi := range provs {
			if i >= limit {
				break
			}
			select {
			case ch <- pi:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

func (m *mockRouting) Provide(context.Context, cid.Cid, bool) error { return nil }

type mockProvider struct {
	keys    []mh.Multihash
	stopped []mh.Multihash
}

func (m *mockProvider) StartProviding(_ bool, keys ...mh.Multihash) error {
	m.keys = append(m.keys, keys...)
	return nil
}

func (m *mockProvider) StopProviding(keys ...mh.Multihash) error {
	m.stopped = append(m.stopped, keys...)
	return nil
}

type mockPins struct {
	mu     sync.Mutex
	pinned map[cid.Cid]string
}

func newMockPins() *mockPins { return &mockPins{pinned: make(map[cid.Cid]string)} }

func (m *mockPins) Pin(_ context.Context, c cid.Cid, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pinned[c] = name
	return nil
}

func (m *mockPins) Unpin(_ context.Context, c cid.Cid) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pinned, c)
	return nil
}

func (m *mockPins) PinOwnership(_ context.Context, c cid.Cid, onDemandName string) (PinOwnership, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.pinned[c]
	if !ok {
		return PinOwnership{}, nil
	}
	return PinOwnership{Pinned: true, HasOnDemandPin: n == onDemandName}, nil
}

func (m *mockPins) isPinned(c cid.Cid) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.pinned[c]
	return ok
}

func newTestChecker(t *testing.T) (*Checker, *Store, *mockRouting, *mockPins, *fakeClock, *mockProvider) {
	t.Helper()
	store := NewStore(dssync.MutexWrap(datastore.NewMapDatastore()))
	r := newMockRouting()
	p := newMockPins()
	prov := &mockProvider{}
	clock := newFakeClock()

	checker := NewChecker(store, p, nil, r, prov, peer.ID("self"), config.OnDemandPinning{})
	checker.checkInterval = time.Minute
	checker.unpinGracePeriod = 200 * time.Millisecond
	checker.now = clock.Now
	checker.graceJitter = func() time.Duration { return 0 }

	return checker, store, r, p, clock, prov
}

func providers(n int) []peer.ID {
	out := make([]peer.ID, n)
	for i := range out {
		out[i] = peer.ID(string(rune('a' + i)))
	}
	return out
}

// holdAtRank makes checker one of n holders of c, at the given rank by
// distance (0 is closest to c), with the other holders as providers.
func holdAtRank(checker *Checker, r *mockRouting, c cid.Cid, n, rank int) {
	ids := providers(n)
	var others []peer.ID
	for _, id := range ids {
		if unpinRank(id, ids, c) == rank {
			checker.selfID = id
		} else {
			others = append(others, id)
		}
	}
	r.setProviders(c, others...)
}

// Under-replicated content gets pinned.
func TestCheckerPinsBelowTarget(t *testing.T) {
	ctx := context.Background()
	checker, store, r, p, clock, prov := newTestChecker(t)
	c := testCID(t, "under-replicated")

	require.NoError(t, store.Add(ctx, c))
	r.setProviders(c, peer.ID("p1"), peer.ID("p2"))

	checker.checkAll(ctx)

	assert.True(t, p.isPinned(c))
	rec := mustGet(t, store, c)
	assert.Equal(t, "pinned", rec.LastResult)
	assert.Equal(t, 2, rec.LastProviderCount)
	assert.False(t, rec.LastCheckedAt.IsZero())
	assert.Equal(t, clock.Now().Add(time.Minute), rec.NextCheckAt)
	require.Equal(t, []mh.Multihash{c.Hash()}, prov.keys)
}

func TestCheckerDoesNotPinInDeadband(t *testing.T) {
	ctx := context.Background()
	checker, store, r, p, clock, _ := newTestChecker(t)
	c := testCID(t, "deadband")

	require.NoError(t, store.Add(ctx, c))
	r.setProviders(c, providers(6)...) // min=5, max=7

	checker.checkAll(ctx)

	assert.False(t, p.isPinned(c))
	rec := mustGet(t, store, c)
	assert.Equal(t, "deadband", rec.LastResult)
	assert.Equal(t, clock.Now().Add(2*time.Minute), rec.NextCheckAt)
}

func TestCheckerUnpinsAfterGracePeriod(t *testing.T) {
	ctx := context.Background()
	checker, store, r, p, clock, prov := newTestChecker(t)
	c := testCID(t, "recovering")

	require.NoError(t, store.Add(ctx, c))
	r.setProviders(c, peer.ID("p1"))
	checker.checkAll(ctx)
	require.True(t, p.isPinned(c))

	// Providers recover above max (default 7).
	clock.Advance(time.Minute)
	holdAtRank(checker, r, c, 9, 8)
	checker.checkAll(ctx)
	assert.True(t, p.isPinned(c), "not yet past grace period")

	clock.Advance(250 * time.Millisecond)
	checker.checkAll(ctx)
	assert.False(t, p.isPinned(c), "past grace period")
	assert.Equal(t, []mh.Multihash{c.Hash()}, prov.stopped)
}

func TestCheckerGraceIncludesJitter(t *testing.T) {
	ctx := context.Background()
	checker, store, r, p, clock, _ := newTestChecker(t)
	checker.graceJitter = func() time.Duration { return 100 * time.Millisecond }
	c := testCID(t, "jitter")

	require.NoError(t, store.Add(ctx, c))
	require.NoError(t, p.Pin(ctx, c, OnDemandPinName))
	holdAtRank(checker, r, c, 9, 8)

	checker.checkAll(ctx)
	assert.True(t, p.isPinned(c))

	clock.Advance(250 * time.Millisecond) // grace only; jitter not yet elapsed
	checker.checkAll(ctx)
	assert.True(t, p.isPinned(c), "still within grace+jitter")

	clock.Advance(100 * time.Millisecond)
	checker.checkAll(ctx)
	assert.False(t, p.isPinned(c), "past grace+jitter")
}

type pinDuringLookupRouting struct {
	*mockRouting
	pins    *mockPins
	pinName string
}

func (r *pinDuringLookupRouting) FindProvidersAsync(ctx context.Context, c cid.Cid, limit int) <-chan peer.AddrInfo {
	r.pins.pinned[c] = r.pinName
	return r.mockRouting.FindProvidersAsync(ctx, c, limit)
}

// Pin that appeared during the DHT lookup is left alone.
func TestCheckerSkipsPinCreatedDuringLookup(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dssync.MutexWrap(datastore.NewMapDatastore()))
	r := newMockRouting()
	p := newMockPins()
	racing := &pinDuringLookupRouting{mockRouting: r, pins: p, pinName: "user-pin"}
	checker := NewChecker(store, p, nil, racing, &mockProvider{}, peer.ID("self"), config.OnDemandPinning{})
	checker.now = newFakeClock().Now

	c := testCID(t, "raced")
	require.NoError(t, store.Add(ctx, c))
	r.setProviders(c, peer.ID("p1"))

	checker.checkAll(ctx)

	assert.Equal(t, "user-pin", p.pinned[c])
}

func TestCheckerOwnsPinByNameNotStoreField(t *testing.T) {
	ctx := context.Background()
	checker, store, r, p, clock, _ := newTestChecker(t)
	c := testCID(t, "name-owned")

	require.NoError(t, store.Add(ctx, c))
	require.NoError(t, p.Pin(ctx, c, OnDemandPinName))
	holdAtRank(checker, r, c, 9, 8)

	checker.checkAll(ctx)
	assert.True(t, p.isPinned(c), "grace period just started")

	clock.Advance(250 * time.Millisecond)
	checker.checkAll(ctx)
	assert.False(t, p.isPinned(c), "name-owned pin must unpin after grace")
}

type blockingRouting struct{}

func (blockingRouting) FindProvidersAsync(ctx context.Context, _ cid.Cid, _ int) <-chan peer.AddrInfo {
	ch := make(chan peer.AddrInfo)
	go func() {
		defer close(ch)
		<-ctx.Done()
	}()
	return ch
}

func (blockingRouting) Provide(context.Context, cid.Cid, bool) error { return nil }

func TestCountProvidersUnknownOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	count, ok := CountProviders(ctx, blockingRouting{}, peer.ID("self"), testCID(t, "unknown"), 5, 7, false)
	assert.False(t, ok)
	assert.Equal(t, 0, count)
}

type emitThenBlockRouting struct {
	providers []peer.ID
	emitted   atomic.Int32
}

func (r *emitThenBlockRouting) FindProvidersAsync(ctx context.Context, _ cid.Cid, limit int) <-chan peer.AddrInfo {
	ch := make(chan peer.AddrInfo)
	go func() {
		defer close(ch)
		for i, id := range r.providers {
			if i >= limit {
				break
			}
			select {
			case ch <- peer.AddrInfo{ID: id}:
				r.emitted.Add(1)
			case <-ctx.Done():
				return
			}
		}
		<-ctx.Done()
	}()
	return ch
}

func (r *emitThenBlockRouting) Provide(context.Context, cid.Cid, bool) error { return nil }

func TestCountProvidersOkWhenEnoughFoundDespiteCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &emitThenBlockRouting{providers: []peer.ID{"p1", "p2", "p3", "p4", "p5"}}

	done := make(chan struct{})
	var count int
	var ok bool
	go func() {
		defer close(done)
		count, ok = CountProviders(ctx, r, peer.ID("self"), testCID(t, "enough"), 5, 7, false)
	}()

	time.Sleep(20 * time.Millisecond) // let providers flush
	cancel()
	<-done

	require.True(t, ok)
	assert.Equal(t, 5, count)
}

func TestCountProvidersEarlyExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	rMin := &emitThenBlockRouting{providers: providers(20)}
	count, ok := CountProviders(ctx, rMin, peer.ID("self"), testCID(t, "early-min"), 5, 7, false)
	require.True(t, ok)
	assert.Equal(t, 5, count)
	assert.Less(t, int(rMin.emitted.Load()), 20)

	rMax := &emitThenBlockRouting{providers: providers(20)}
	count, ok = CountProviders(ctx, rMax, peer.ID("self"), testCID(t, "early-max"), 5, 7, true)
	require.True(t, ok)
	assert.Equal(t, 8, count)
	assert.Less(t, int(rMax.emitted.Load()), 20)
}

func TestCheckerSkipsWhenProviderCountUnknown(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dssync.MutexWrap(datastore.NewMapDatastore()))
	p := newMockPins()
	checker := NewChecker(store, p, nil, blockingRouting{}, &mockProvider{}, peer.ID("self"), config.OnDemandPinning{})
	checker.now = newFakeClock().Now

	c := testCID(t, "hung-lookup")
	require.NoError(t, store.Add(ctx, c))

	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	checker.checkRecord(checkCtx, mustGet(t, store, c), false)

	assert.False(t, p.isPinned(c))
	rec := mustGet(t, store, c)
	assert.Equal(t, 1, rec.FailureCount)
	assert.False(t, rec.NextCheckAt.IsZero())
	assert.Equal(t, "lookup-unknown", rec.LastResult)
}

type failPinOnce struct {
	*mockPins
	fail bool
}

func (p *failPinOnce) Pin(ctx context.Context, c cid.Cid, name string) error {
	if p.fail {
		return errors.New("pin failed")
	}
	return p.mockPins.Pin(ctx, c, name)
}

type capturePinCtx struct {
	*mockPins
	pinCtx context.Context
}

func (p *capturePinCtx) Pin(ctx context.Context, c cid.Cid, name string) error {
	p.pinCtx = ctx
	return p.mockPins.Pin(ctx, c, name)
}

func TestPinContextHasNoCheckTimeout(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dssync.MutexWrap(datastore.NewMapDatastore()))
	r := newMockRouting()
	pins := &capturePinCtx{mockPins: newMockPins()}
	checker := NewChecker(store, pins, nil, r, &mockProvider{}, peer.ID("self"), config.OnDemandPinning{})
	checker.now = newFakeClock().Now
	checker.graceJitter = func() time.Duration { return 0 }

	c := testCID(t, "pin-ctx")
	require.NoError(t, store.Add(ctx, c))
	r.setProviders(c, peer.ID("p1"))

	checker.checkAll(ctx)
	require.NotNil(t, pins.pinCtx)
	_, hasDeadline := pins.pinCtx.Deadline()
	assert.False(t, hasDeadline)
}

func TestCheckerBackoffSkipsUntilDue(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dssync.MutexWrap(datastore.NewMapDatastore()))
	r := newMockRouting()
	pins := &failPinOnce{mockPins: newMockPins(), fail: true}
	clock := newFakeClock()
	checker := NewChecker(store, pins, nil, r, &mockProvider{}, peer.ID("self"), config.OnDemandPinning{})
	checker.checkInterval = time.Minute
	checker.now = clock.Now
	checker.graceJitter = func() time.Duration { return 0 }

	c := testCID(t, "backoff")
	require.NoError(t, store.Add(ctx, c))
	r.setProviders(c, peer.ID("p1"))

	checker.checkAll(ctx)
	assert.False(t, pins.isPinned(c))
	rec := mustGet(t, store, c)
	require.Equal(t, 1, rec.FailureCount)
	require.Equal(t, clock.Now().Add(time.Minute), rec.NextCheckAt)

	pins.fail = false
	checker.checkAll(ctx)
	assert.False(t, pins.isPinned(c))

	clock.Advance(time.Minute)
	checker.checkAll(ctx)
	assert.True(t, pins.isPinned(c))
	rec = mustGet(t, store, c)
	assert.Equal(t, 0, rec.FailureCount)
	assert.Equal(t, clock.Now().Add(time.Minute), rec.NextCheckAt)
	assert.Equal(t, "pinned", rec.LastResult)
}

func TestCheckerDryRunDoesNotPinOrUnpin(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dssync.MutexWrap(datastore.NewMapDatastore()))
	r := newMockRouting()
	p := newMockPins()
	clock := newFakeClock()
	checker := NewChecker(store, p, nil, r, &mockProvider{}, peer.ID("self"), config.OnDemandPinning{
		DryRun: config.True,
	})
	checker.checkInterval = time.Minute
	checker.unpinGracePeriod = 200 * time.Millisecond
	checker.now = clock.Now
	checker.graceJitter = func() time.Duration { return 0 }

	c := testCID(t, "dry-run")
	require.NoError(t, store.Add(ctx, c))
	r.setProviders(c, peer.ID("p1"), peer.ID("p2"))

	checker.checkAll(ctx)
	assert.False(t, p.isPinned(c))
	rec := mustGet(t, store, c)
	assert.Equal(t, "would-pin", rec.LastResult)
	assert.Equal(t, 2, rec.LastProviderCount)

	clock.Advance(time.Minute)
	require.NoError(t, p.Pin(ctx, c, OnDemandPinName))
	holdAtRank(checker, r, c, 9, 8)
	checker.checkAll(ctx)
	assert.True(t, p.isPinned(c))
	rec = mustGet(t, store, c)
	assert.Equal(t, "grace", rec.LastResult)
	require.False(t, rec.UnpinAt.IsZero())
	assert.Equal(t, rec.UnpinAt, rec.NextCheckAt)

	clock.Advance(250 * time.Millisecond)
	checker.checkAll(ctx)
	assert.True(t, p.isPinned(c), "dry-run must not unpin")
	rec = mustGet(t, store, c)
	assert.Equal(t, "would-unpin", rec.LastResult)
}

// The closest holder unpins last.
func TestCheckerClosestUnpinsLast(t *testing.T) {
	ctx := context.Background()
	checker, store, r, p, clock, _ := newTestChecker(t)
	c := testCID(t, "closest")
	require.NoError(t, store.Add(ctx, c))
	require.NoError(t, p.Pin(ctx, c, OnDemandPinName))
	holdAtRank(checker, r, c, 10, 0)

	checker.checkAll(ctx)
	clock.Advance(9 * 48 * time.Hour)
	checker.checkAll(ctx)
	assert.True(t, p.isPinned(c), "nine farther holders go first")

	clock.Advance(time.Hour)
	checker.checkAll(ctx)
	assert.False(t, p.isPinned(c))
}

// Surplus holders unpin farthest first, one provider record lifetime apart.
func TestCheckerUnpinsFarthestFirst(t *testing.T) {
	ctx := context.Background()
	c := testCID(t, "ranked")

	// 10 holders, max is 7: ranks 7, 8 and 9 are surplus
	farthest, storeF, rF, pF, clockF, _ := newTestChecker(t)
	second, storeS, rS, pS, clockS, _ := newTestChecker(t)
	require.NoError(t, storeF.Add(ctx, c))
	require.NoError(t, storeS.Add(ctx, c))
	require.NoError(t, pF.Pin(ctx, c, OnDemandPinName))
	require.NoError(t, pS.Pin(ctx, c, OnDemandPinName))
	holdAtRank(farthest, rF, c, 10, 9)
	holdAtRank(second, rS, c, 10, 8)

	farthest.checkAll(ctx)
	second.checkAll(ctx)
	clockF.Advance(250 * time.Millisecond) // past the grace period
	clockS.Advance(250 * time.Millisecond)
	farthest.checkAll(ctx)
	second.checkAll(ctx)
	assert.False(t, pF.isPinned(c), "farthest holder unpins after the grace period")
	assert.True(t, pS.isPinned(c), "second farthest waits for its turn")

	clockS.Advance(49 * time.Hour)
	second.checkAll(ctx)
	assert.False(t, pS.isPinned(c))
}

type stillPinned struct{ *mockPins }

func (p *stillPinned) Unpin(_ context.Context, c cid.Cid) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pinned[c] = "user-pin"
	return nil
}

// A CID that stays pinned some other way keeps being announced.
func TestCheckerKeepsProvidingWhileStillPinned(t *testing.T) {
	ctx := context.Background()
	checker, store, r, p, clock, prov := newTestChecker(t)
	checker.pins = &stillPinned{p}
	c := testCID(t, "still-pinned")
	require.NoError(t, store.Add(ctx, c))
	require.NoError(t, p.Pin(ctx, c, OnDemandPinName))
	holdAtRank(checker, r, c, 9, 8)

	checker.checkAll(ctx)
	clock.Advance(250 * time.Millisecond)
	checker.checkAll(ctx)

	assert.Equal(t, "unpinned", mustGet(t, store, c).LastResult)
	assert.Empty(t, prov.stopped)
}

// UnpinEnabled=false still pins under-replicated CIDs but never unpins,
// and does not run the grace timer.
func TestCheckerUnpinDisabledNeverUnpins(t *testing.T) {
	ctx := context.Background()
	store := NewStore(dssync.MutexWrap(datastore.NewMapDatastore()))
	r := newMockRouting()
	p := newMockPins()
	clock := newFakeClock()
	checker := NewChecker(store, p, nil, r, &mockProvider{}, peer.ID("self"), config.OnDemandPinning{
		UnpinEnabled: config.False,
	})
	checker.checkInterval = time.Minute
	checker.unpinGracePeriod = 200 * time.Millisecond
	checker.now = clock.Now
	checker.graceJitter = func() time.Duration { return 0 }

	c := testCID(t, "unpin-disabled")
	require.NoError(t, store.Add(ctx, c))
	r.setProviders(c, peer.ID("p1"))

	checker.checkAll(ctx)
	require.True(t, p.isPinned(c), "under-replicated CID must still be pinned")

	clock.Advance(time.Minute)
	r.setProviders(c, providers(8)...)
	checker.checkAll(ctx)
	rec := mustGet(t, store, c)
	assert.Equal(t, "unpin-disabled", rec.LastResult)
	assert.True(t, rec.UnpinAt.IsZero(), "grace timer must not run when unpin is disabled")
	assert.True(t, rec.LastAboveTarget.IsZero())

	clock.Advance(time.Hour)
	checker.checkAll(ctx)
	assert.True(t, p.isPinned(c), "UnpinEnabled=false must never unpin")
}

func TestEnqueueIsReliable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	checker, store, r, p, clock, _ := newTestChecker(t)
	checker.checkInterval = time.Hour
	checker.now = clock.Now

	c := testCID(t, "enqueue-me")
	require.NoError(t, store.Add(ctx, c))
	r.setProviders(c, peer.ID("p1"))

	rec := mustGet(t, store, c)
	rec.NextCheckAt = clock.Now().Add(24 * time.Hour)
	require.NoError(t, store.Update(ctx, rec))

	done := make(chan struct{})
	go func() {
		defer close(done)
		checker.Run(ctx)
	}()

	checker.Enqueue(c)

	require.Eventually(t, func() bool {
		return p.isPinned(c)
	}, 2*time.Second, 10*time.Millisecond)

	cancel()
	<-done
}

func mustGet(t *testing.T, store *Store, c cid.Cid) *Record {
	t.Helper()
	rec, err := store.Get(context.Background(), c)
	require.NoError(t, err)
	return rec
}
