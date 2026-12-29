// Package gclock provides the lock that keeps garbage collection and writes
// that end with a pin apart.
package gclock

import (
	"context"
	"fmt"
	"slices"
	"sync"

	bstore "github.com/ipfs/boxo/blockstore"
)

// Locker is a [bstore.GCLocker] where a GC that waits for the lock does not
// hold up new pin locks.
//
// A pin lock is held while a request body is read, so one client that stops
// sending can hold it for as long as it stays connected. With a
// [sync.RWMutex], a GC that waits for that client makes every later pin lock
// wait as well, which stops all writes on the node. Here a waiting GC only
// waits: it gets the lock at the first moment no pin lock is held. On a node
// where pin locks always overlap that moment may never come, which is why a
// GC should be able to give up, see [Lock].
type Locker struct {
	mu sync.Mutex
	// pins is the number of pin locks held
	pins int
	// gc is set while the GC lock is held
	gc bool
	// gcWaiters has one channel per GC that waits, in order of arrival. A
	// channel is closed when its GC is given the lock.
	gcWaiters []chan struct{}
	// pinWaiters is the number of pin locks that wait for a GC to end
	pinWaiters int
	// gcDone is closed when the GC that holds the lock releases it. It is
	// nil unless a pin lock waits for it.
	gcDone chan struct{}
}

var _ bstore.GCLocker = (*Locker)(nil)

// New returns a Locker that nothing holds.
func New() *Locker {
	return &Locker{}
}

// mayGiveUp marks a context whose GCLock call may end without the lock.
type mayGiveUp struct{}

// attempt is the value stored under mayGiveUp.
type attempt struct {
	gaveUp bool
}

// Lock takes the GC lock of l, and gives up when ctx ends first.
//
// It reaches a [Locker] through any blockstore that wraps it. With another
// [bstore.GCLocker] it waits for as long as that one's GCLock does, also
// after ctx ended.
func Lock(ctx context.Context, l bstore.GCLocker) (bstore.Unlocker, error) {
	if ctx.Err() != nil {
		return nil, gaveUpError(ctx)
	}
	a := &attempt{}
	unlocker := l.GCLock(context.WithValue(ctx, mayGiveUp{}, a))
	if a.gaveUp {
		return nil, gaveUpError(ctx)
	}
	return unlocker, nil
}

func gaveUpError(ctx context.Context) error {
	return fmt.Errorf("gave up waiting for writes in progress: %w", context.Cause(ctx))
}

// GCLock takes the GC lock. As [bstore.GCLocker] promises, it returns once
// the lock is held, however long that takes. Use [Lock] to stop waiting when
// the context ends.
func (l *Locker) GCLock(ctx context.Context) bstore.Unlocker {
	var done <-chan struct{}
	a, _ := ctx.Value(mayGiveUp{}).(*attempt)
	if a != nil {
		done = ctx.Done()
	}

	l.mu.Lock()
	if !l.gc && l.pins == 0 && l.pinWaiters == 0 {
		l.gc = true
		l.mu.Unlock()
		return &unlocker{unlock: l.gcUnlock}
	}
	granted := make(chan struct{})
	l.gcWaiters = append(l.gcWaiters, granted)
	l.mu.Unlock()

	select {
	case <-granted:
		return &unlocker{unlock: l.gcUnlock}
	case <-done:
	}

	l.mu.Lock()
	i := slices.Index(l.gcWaiters, granted)
	if i >= 0 {
		l.gcWaiters = slices.Delete(l.gcWaiters, i, i+1)
	}
	l.mu.Unlock()
	if i < 0 {
		// the lock was given at the same moment
		l.gcUnlock()
	}
	a.gaveUp = true
	return &unlocker{unlock: func() {}}
}

// PinLock takes a pin lock. It waits only while a GC holds the lock, not
// while one waits for it.
func (l *Locker) PinLock(context.Context) bstore.Unlocker {
	l.mu.Lock()
	for l.gc {
		if l.gcDone == nil {
			l.gcDone = make(chan struct{})
		}
		gcDone := l.gcDone
		l.pinWaiters++
		l.mu.Unlock()
		<-gcDone
		l.mu.Lock()
		l.pinWaiters--
	}
	l.pins++
	l.mu.Unlock()
	return &unlocker{unlock: l.pinUnlock}
}

// GCRequested reports whether a GC waits for the lock. A holder of a pin lock
// that can release it for a moment should then do so.
func (l *Locker) GCRequested(context.Context) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.gcWaiters) > 0
}

func (l *Locker) pinUnlock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pins--
	// pin locks that waited for the last GC, and do not hold the lock yet,
	// go before the next GC. The last of them to unlock gives it the lock.
	if l.pins == 0 && l.pinWaiters == 0 {
		l.grantGC()
	}
}

func (l *Locker) gcUnlock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gc = false
	if l.gcDone != nil {
		close(l.gcDone)
		l.gcDone = nil
	}
	// pin locks that waited for this GC go before the next GC
	if l.pinWaiters == 0 {
		l.grantGC()
	}
}

// grantGC gives the lock to the GC that waited longest, if there is one. The
// caller holds l.mu, and neither a GC nor a pin lock holds the lock.
func (l *Locker) grantGC() {
	if len(l.gcWaiters) == 0 {
		return
	}
	l.gc = true
	close(l.gcWaiters[0])
	l.gcWaiters = l.gcWaiters[1:]
}

type unlocker struct {
	once   sync.Once
	unlock func()
}

func (u *unlocker) Unlock(context.Context) {
	u.once.Do(u.unlock)
}
