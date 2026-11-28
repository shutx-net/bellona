// Package fakeclock provides a deterministic clock for tests: time moves only
// when a test calls Advance, so a test that waits for a timeout never sleeps.
// A test that needs to know that the code under test has started to wait calls
// WaitForTimers or WaitForDuration, which block on a condition and never poll.
// Only _test.go files may import this package.
package fakeclock

import (
	"context"
	"slices"
	"sync"
	"time"
)

// Clock is a fake clock. It is safe for concurrent use.
type Clock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*timer
	seq     int
	changed chan struct{} // closed and replaced when a timer is registered
}

type timer struct {
	requested time.Duration
	deadline  time.Time
	seq       int // registration order, which breaks ties between equal deadlines
	ch        chan time.Time
}

// New returns a clock that reads start until it is advanced.
func New(start time.Time) *Clock {
	return &Clock{now: start, changed: make(chan struct{})}
}

// Now returns the current fake time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After returns a channel that receives the deadline of a timer that fires d
// after the current fake time. The channel has room for one value, so firing
// never blocks. The timer is registered before After returns, so Pending counts
// it at once. A timer with a non-positive d fires at once and is never pending.
func (c *Clock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.seq++
	c.timers = append(c.timers, &timer{requested: d, deadline: c.now.Add(d), seq: c.seq, ch: ch})
	close(c.changed)
	c.changed = make(chan struct{})
	return ch
}

// Advance moves the time forward by d and fires every timer that is due, in
// deadline order (registration order for equal deadlines), sending each its
// deadline. It never blocks. A negative d panics, because time does not run
// backwards.
func (c *Clock) Advance(d time.Duration) {
	if d < 0 {
		panic("fakeclock: negative Advance")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	var due []*timer
	c.timers = slices.DeleteFunc(c.timers, func(t *timer) bool {
		if t.deadline.After(c.now) {
			return false
		}
		due = append(due, t)
		return true
	})
	slices.SortFunc(due, func(a, b *timer) int {
		if n := a.deadline.Compare(b.deadline); n != 0 {
			return n
		}
		return a.seq - b.seq
	})
	for _, t := range due {
		t.ch <- t.deadline
	}
}

// Pending returns the number of timers that have not fired.
func (c *Clock) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

// WaitForTimers blocks until at least n timers are pending or ctx is done, in
// which case it returns ctx.Err().
func (c *Clock) WaitForTimers(ctx context.Context, n int) error {
	return c.waitFor(ctx, func() bool { return len(c.timers) >= n })
}

// WaitForDuration blocks until a pending timer was requested with exactly the
// duration d, or until ctx is done, in which case it returns ctx.Err(). It does
// not depend on how many other timers are pending, so a test prefers it.
func (c *Clock) WaitForDuration(ctx context.Context, d time.Duration) error {
	return c.waitFor(ctx, func() bool {
		return slices.ContainsFunc(c.timers, func(t *timer) bool { return t.requested == d })
	})
}

// waitFor blocks until ready, which runs with the lock held, reports true. The
// lock is released while waiting, and a registration wakes every waiter.
func (c *Clock) waitFor(ctx context.Context, ready func() bool) error {
	for {
		c.mu.Lock()
		if ready() {
			c.mu.Unlock()
			return nil
		}
		changed := c.changed
		c.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
