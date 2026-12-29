package gclock

import (
	"context"
	"testing"
	"testing/synctest"

	bstore "github.com/ipfs/boxo/blockstore"
	"github.com/stretchr/testify/require"
)

// wrapped hides the type of a locker, as the blockstores that wrap one do.
type wrapped struct{ bstore.GCLocker }

func TestLocker(t *testing.T) {
	t.Run("a waiting GC does not hold up pin locks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := New()
			ctx := t.Context()
			stalled := l.PinLock(ctx)

			var gc bstore.Unlocker
			go func() { gc = l.GCLock(ctx) }()
			synctest.Wait()
			require.Nil(t, gc, "GC lock held beside a pin lock")
			require.True(t, l.GCRequested(ctx))

			// would never return behind a waiting writer of a sync.RWMutex
			l.PinLock(ctx).Unlock(ctx)
			require.Nil(t, gc, "GC lock held beside a pin lock")

			stalled.Unlock(ctx)
			synctest.Wait()
			require.NotNil(t, gc, "GC lock not given once no pin lock was held")
			require.False(t, l.GCRequested(ctx))
			gc.Unlock(ctx)
		})
	})

	t.Run("pin locks wait for a GC that holds the lock", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := New()
			ctx := t.Context()
			gc := l.GCLock(ctx)

			var pin, nextGC bstore.Unlocker
			go func() { pin = l.PinLock(ctx) }()
			synctest.Wait()
			go func() { nextGC = l.GCLock(ctx) }()
			synctest.Wait()
			require.Nil(t, pin, "pin lock held during a GC")
			require.Nil(t, nextGC, "two GC locks held")

			gc.Unlock(ctx)
			synctest.Wait()
			require.NotNil(t, pin, "pin lock not given after the GC")
			require.Nil(t, nextGC, "GC lock given before the pin lock that waited")

			pin.Unlock(ctx)
			synctest.Wait()
			require.NotNil(t, nextGC)
			nextGC.Unlock(ctx)
		})
	})

	t.Run("a pin lock released for a waiting GC goes to that GC", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := New()
			ctx := t.Context()
			pin := l.PinLock(ctx)

			var gc bstore.Unlocker
			go func() { gc = l.GCLock(ctx) }()
			synctest.Wait()

			// what "add" does between two files
			pin.Unlock(ctx)
			var again bstore.Unlocker
			go func() { again = l.PinLock(ctx) }()
			synctest.Wait()
			require.NotNil(t, gc)
			require.Nil(t, again, "pin lock held during a GC")

			gc.Unlock(ctx)
			synctest.Wait()
			require.NotNil(t, again)
			again.Unlock(ctx)
		})
	})

	t.Run("unlocking twice releases once", func(t *testing.T) {
		l := New()
		ctx := t.Context()
		first, second := l.PinLock(ctx), l.PinLock(ctx)
		first.Unlock(ctx)
		first.Unlock(ctx)
		require.Equal(t, 1, l.pins)

		second.Unlock(ctx)
		require.Zero(t, l.pins)
	})
}

func TestLock(t *testing.T) {
	t.Run("gives up when the context ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := New()
			pin := l.PinLock(t.Context())

			ctx, cancel := context.WithCancel(t.Context())
			var err error
			done := false
			go func() {
				// through a wrapper, as GC and "block rm" reach it
				_, err = Lock(ctx, wrapped{l})
				done = true
			}()
			synctest.Wait()
			require.False(t, done)

			cancel()
			synctest.Wait()
			require.True(t, done)
			require.ErrorIs(t, err, context.Canceled)
			require.False(t, l.GCRequested(t.Context()))

			// the GC that gave up does not hold the lock
			pin.Unlock(t.Context())
			gc, err := Lock(t.Context(), l)
			require.NoError(t, err)
			gc.Unlock(t.Context())
		})
	})

	t.Run("does not take a free lock when the context ended", func(t *testing.T) {
		l := New()
		_, err := Lock(canceled(t), l)
		require.ErrorIs(t, err, context.Canceled)

		// nothing holds the lock
		l.PinLock(t.Context()).Unlock(t.Context())
	})

	t.Run("GCLock itself waits for the lock after the context ended", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := New()
			pin := l.PinLock(t.Context())

			var gc bstore.Unlocker
			go func() { gc = l.GCLock(canceled(t)) }()
			synctest.Wait()
			require.Nil(t, gc, "GC lock held beside a pin lock")

			pin.Unlock(t.Context())
			synctest.Wait()
			require.NotNil(t, gc)
			gc.Unlock(t.Context())
		})
	})

	t.Run("takes the lock of another locker", func(t *testing.T) {
		gc, err := Lock(t.Context(), bstore.NewGCLocker())
		require.NoError(t, err)
		gc.Unlock(t.Context())
	})
}

func canceled(t *testing.T) context.Context {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}
