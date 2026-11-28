package fakeclock_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/testutil/fakeclock"
)

var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// safety only turns a hang into a failure; no test waits for it on the
// success path.
const safety = 10 * time.Second

func received(t *testing.T, ch <-chan time.Time) (time.Time, bool) {
	t.Helper()
	select {
	case v := <-ch:
		return v, true
	default:
		return time.Time{}, false
	}
}

func TestNowStartsAtTheGivenTimeAndMovesOnlyWhenAdvanced(t *testing.T) {
	c := fakeclock.New(epoch)
	if got := c.Now(); !got.Equal(epoch) {
		t.Fatalf("Now = %v, want %v", got, epoch)
	}
	c.Advance(90 * time.Second)
	if got, want := c.Now(), epoch.Add(90*time.Second); !got.Equal(want) {
		t.Fatalf("Now after Advance = %v, want %v", got, want)
	}
	c.Advance(0)
	if got, want := c.Now(), epoch.Add(90*time.Second); !got.Equal(want) {
		t.Fatalf("Now after Advance(0) = %v, want %v", got, want)
	}
}

func TestTimersFireInDeadlineOrderAndOnlyOnceDue(t *testing.T) {
	c := fakeclock.New(epoch)
	// Registered out of deadline order, with a tie between the first and the
	// third.
	a := c.After(30 * time.Second)
	b := c.After(10 * time.Second)
	d := c.After(30 * time.Second)
	e := c.After(20 * time.Second)
	if got := c.Pending(); got != 4 {
		t.Fatalf("Pending = %d, want 4", got)
	}

	c.Advance(9 * time.Second)
	for name, ch := range map[string]<-chan time.Time{"a": a, "b": b, "d": d, "e": e} {
		if _, ok := received(t, ch); ok {
			t.Errorf("timer %s fired before it was due", name)
		}
	}

	c.Advance(time.Second)
	if v, ok := received(t, b); !ok || !v.Equal(epoch.Add(10*time.Second)) {
		t.Errorf("timer b = %v, %v, want its deadline %v", v, ok, epoch.Add(10*time.Second))
	}
	if got := c.Pending(); got != 3 {
		t.Errorf("Pending = %d, want 3", got)
	}

	// One Advance fires the rest. Each timer receives its own deadline, and a
	// timer fires once.
	c.Advance(time.Hour)
	for name, tc := range map[string]struct {
		ch   <-chan time.Time
		want time.Duration
	}{"a": {a, 30 * time.Second}, "d": {d, 30 * time.Second}, "e": {e, 20 * time.Second}} {
		if v, ok := received(t, tc.ch); !ok || !v.Equal(epoch.Add(tc.want)) {
			t.Errorf("timer %s = %v, %v, want its deadline %v", name, v, ok, epoch.Add(tc.want))
		}
	}
	c.Advance(time.Hour)
	for name, ch := range map[string]<-chan time.Time{"a": a, "b": b, "d": d, "e": e} {
		if _, ok := received(t, ch); ok {
			t.Errorf("timer %s fired twice", name)
		}
	}
	if got := c.Pending(); got != 0 {
		t.Errorf("Pending = %d, want 0", got)
	}
}

func TestAfterWithANonPositiveDurationFiresAtOnce(t *testing.T) {
	c := fakeclock.New(epoch)
	c.Advance(time.Second)
	for _, d := range []time.Duration{0, -time.Second} {
		v, ok := received(t, c.After(d))
		if !ok || !v.Equal(epoch.Add(time.Second)) {
			t.Errorf("After(%v) = %v, %v, want an immediate value %v", d, v, ok, epoch.Add(time.Second))
		}
	}
	if got := c.Pending(); got != 0 {
		t.Errorf("Pending = %d, want 0: an immediate timer is never pending", got)
	}
}

func TestAfterRegistersBeforeItReturns(t *testing.T) {
	c := fakeclock.New(epoch)
	_ = c.After(time.Second)
	if got := c.Pending(); got != 1 {
		t.Fatalf("Pending = %d, want 1", got)
	}
}

func TestAdvanceNeverBlocksOnAnUnreadTimer(t *testing.T) {
	c := fakeclock.New(epoch)
	ch := c.After(time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Advance(time.Second) // nobody receives from ch yet
		c.Advance(time.Second)
	}()
	select {
	case <-done:
	case <-time.After(safety):
		t.Fatal("Advance blocked on a timer that nobody had read")
	}
	if _, ok := received(t, ch); !ok {
		t.Error("the timer did not fire")
	}
}

func TestNegativeAdvancePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Advance(-1) did not panic")
		}
	}()
	fakeclock.New(epoch).Advance(-1)
}

func TestWaitForTimersReturnsWhenAnotherGoroutineRegisters(t *testing.T) {
	c := fakeclock.New(epoch)
	ctx, cancel := context.WithTimeout(t.Context(), safety)
	defer cancel()

	// Already satisfied: returns without a timer registration.
	if err := c.WaitForTimers(ctx, 0); err != nil {
		t.Fatalf("WaitForTimers(0) = %v", err)
	}

	result := make(chan error, 1)
	go func() { result <- c.WaitForTimers(ctx, 2) }()
	c.After(time.Second)
	select {
	case err := <-result:
		t.Fatalf("WaitForTimers(2) returned %v with one timer pending", err)
	default:
	}
	c.After(time.Minute)
	if err := <-result; err != nil {
		t.Fatalf("WaitForTimers(2) = %v", err)
	}

	// A timer that has fired is no longer pending.
	c.Advance(time.Second)
	short, cancelShort := context.WithCancel(t.Context())
	cancelShort()
	if err := c.WaitForTimers(short, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForTimers(2) with one timer left = %v, want context.Canceled", err)
	}
}

func TestWaitForDurationMatchesTheRequestedDuration(t *testing.T) {
	c := fakeclock.New(epoch)
	ctx, cancel := context.WithTimeout(t.Context(), safety)
	defer cancel()

	// Other timers do not satisfy the wait.
	c.After(time.Hour)
	result := make(chan error, 1)
	go func() { result <- c.WaitForDuration(ctx, 10*time.Second) }()
	c.After(5 * time.Second)
	c.After(time.Minute)
	select {
	case err := <-result:
		t.Fatalf("WaitForDuration returned %v without a matching timer", err)
	default:
	}
	c.After(10 * time.Second)
	if err := <-result; err != nil {
		t.Fatalf("WaitForDuration = %v", err)
	}

	// The match is on the requested duration, not on the deadline: after the
	// clock moved, a new timer with the same duration still matches.
	c.Advance(10 * time.Second)
	c.After(10 * time.Second)
	if err := c.WaitForDuration(ctx, 10*time.Second); err != nil {
		t.Fatalf("WaitForDuration after Advance = %v", err)
	}
}

func TestWaitsReturnTheContextError(t *testing.T) {
	c := fakeclock.New(epoch)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := c.WaitForTimers(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("WaitForTimers = %v, want context.DeadlineExceeded", err)
	}
	ctx2, cancel2 := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel2()
	c.After(time.Second)
	if err := c.WaitForDuration(ctx2, time.Hour); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("WaitForDuration = %v, want context.DeadlineExceeded", err)
	}
}

func TestConcurrentUseIsRaceFree(t *testing.T) {
	c := fakeclock.New(epoch)
	ctx, cancel := context.WithTimeout(t.Context(), safety)
	defer cancel()

	const workers, perWorker = 8, 50
	var wg sync.WaitGroup
	fired := make(chan time.Time, workers*perWorker)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWorker {
				ch := c.After(time.Duration(1+(w+i)%7) * time.Second)
				go func() { fired <- <-ch }()
				_ = c.Pending()
				_ = c.Now()
			}
		}()
	}
	// The waiters only exercise concurrent access. Either may start after
	// every timer has fired, and then nothing would satisfy it, so they get
	// their own context, cancelled once the clock is done, and a cancelled
	// wait is as good as a satisfied one.
	waitCtx, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	waiters := make(chan error, 2)
	go func() { waiters <- c.WaitForTimers(waitCtx, 1) }()
	go func() { waiters <- c.WaitForDuration(waitCtx, time.Second) }()
	advancing := make(chan struct{})
	go func() {
		defer close(advancing)
		for range 20 {
			c.Advance(time.Second)
		}
	}()
	wg.Wait()
	<-advancing
	c.Advance(time.Minute) // fire what registered after the last step
	stopWaiting()
	for range 2 {
		if err := <-waiters; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("a wait returned %v", err)
		}
	}
	var got []time.Time
	for range workers * perWorker {
		select {
		case v := <-fired:
			got = append(got, v)
		case <-ctx.Done():
			t.Fatalf("only %d of %d timers fired", len(got), workers*perWorker)
		}
	}
	if len(got) != workers*perWorker || slices.ContainsFunc(got, time.Time.IsZero) {
		t.Errorf("fired %d timers, some with a zero time", len(got))
	}
}
