package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/engine"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/testutil/claudestub"
)

// ---------------------------------------------------------------------------
// Helpers: a stream that a test can wait on, the signal source, a scripted Run
// ---------------------------------------------------------------------------

// syncBuffer collects what a command writes to a stream, and lets a test wait
// until a text has been written without polling: every write wakes the waiters.
type syncBuffer struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	changed chan struct{} // closed, and replaced, by every write
}

func newSyncBuffer() *syncBuffer { return &syncBuffer{changed: make(chan struct{})} }

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	close(b.changed)
	b.changed = make(chan struct{})
	return n, err
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitFor blocks until the text has been written. A minute without it is a
// failure, not a delay that the test relies on.
func (b *syncBuffer) waitFor(t *testing.T, text string) {
	t.Helper()
	timeout := time.After(time.Minute)
	for {
		b.mu.Lock()
		found := strings.Contains(b.buf.String(), text)
		changed := b.changed
		b.mu.Unlock()
		if found {
			return
		}
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("the output never held %q:\n%s", text, b.String())
		}
	}
}

// eventLog records what happened, in order, from several goroutines.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *eventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

func (l *eventLog) count(event string) int {
	n := 0
	for _, e := range l.all() {
		if e == event {
			n++
		}
	}
	return n
}

// signalSource is deps.notify of a test: it records the signals that were asked
// for and when the delivery was stopped, and delivers what the test sends.
type signalSource struct {
	ch  chan os.Signal
	log *eventLog

	mu      sync.Mutex
	watched []os.Signal
}

func newSignalSource(log *eventLog) *signalSource {
	return &signalSource{ch: make(chan os.Signal, 4), log: log}
}

func (s *signalSource) notify(sigs ...os.Signal) (<-chan os.Signal, func()) {
	s.mu.Lock()
	s.watched = append(s.watched, sigs...)
	s.mu.Unlock()
	return s.ch, func() { s.log.add("stop") }
}

func (s *signalSource) watchedSignals() []os.Signal {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.watched)
}

// scriptedRun is a runner whose calls a test scripts. A nil function returns
// success at once.
type scriptedRun struct {
	log     *eventLog
	execute func(ctx context.Context) (projection.State, error)
	cancel  func(ctx context.Context) error
	close   func(ctx context.Context) error
}

func (r *scriptedRun) Resume(context.Context) error {
	r.log.add("resume")
	return nil
}

func (r *scriptedRun) Execute(ctx context.Context) (projection.State, error) {
	r.log.add("execute")
	if r.execute == nil {
		return projection.State{}, nil
	}
	return r.execute(ctx)
}

func (r *scriptedRun) Cancel(ctx context.Context) error {
	r.log.add("cancel")
	if r.cancel == nil {
		return nil
	}
	return r.cancel(ctx)
}

func (r *scriptedRun) Close(ctx context.Context) error {
	r.log.add("close")
	defer r.log.add("closed")
	if r.close == nil {
		return nil
	}
	return r.close(ctx)
}

// driveResult is what drive returned.
type driveResult struct{ runErr, closeErr error }

// startDrive runs drive in a goroutine.
func startDrive(d deps, run runner, resume bool) <-chan driveResult {
	out := make(chan driveResult, 1)
	go func() {
		runErr, closeErr := drive(d, run, resume)
		out <- driveResult{runErr, closeErr}
	}()
	return out
}

// awaitDrive waits for drive to return.
func awaitDrive(t *testing.T, out <-chan driveResult) driveResult {
	t.Helper()
	select {
	case r := <-out:
		return r
	case <-time.After(time.Minute):
		t.Fatal("drive did not return")
		return driveResult{}
	}
}

// unitDeps are the dependencies of a test that calls drive on a scripted Run.
func unitDeps(src *signalSource, hupIgnored bool, stderr io.Writer) deps {
	return deps{stderr: &lockedWriter{w: stderr}, notify: src.notify, hupIgnored: hupIgnored}
}

// await fails the test unless the channel is closed (or receives) within a
// minute.
func await(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Minute):
		t.Fatalf("%s never happened", what)
	}
}

// ---------------------------------------------------------------------------
// The signals that cancel a Run
// ---------------------------------------------------------------------------

// cancelSignals lists the interrupt, the termination request, SIGQUIT and SIGHUP,
// and leaves SIGHUP out when the process started with it ignored (nohup).
func TestCancelSignals(t *testing.T) {
	for _, tc := range []struct {
		hupIgnored bool
		want       []os.Signal
	}{
		{false, []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGHUP}},
		{true, []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT}},
	} {
		if got := cancelSignals(tc.hupIgnored); !slices.Equal(got, tc.want) {
			t.Errorf("cancelSignals(%v) = %v, want %v", tc.hupIgnored, got, tc.want)
		}
	}
}

// drive asks for exactly the signals of cancelSignals: with SIGHUP ignored at the
// start of the process it does not ask for SIGHUP, which would make it
// deliverable.
func TestDriveWatchesTheCancelSignals(t *testing.T) {
	for _, hupIgnored := range []bool{false, true} {
		t.Run(fmt.Sprintf("hupIgnored=%v", hupIgnored), func(t *testing.T) {
			log := &eventLog{}
			src := newSignalSource(log)
			run := &scriptedRun{log: log}
			res := awaitDrive(t, startDrive(unitDeps(src, hupIgnored, newSyncBuffer()), run, true))
			if res.runErr != nil || res.closeErr != nil {
				t.Fatalf("drive returned %v, %v", res.runErr, res.closeErr)
			}
			if got, want := src.watchedSignals(), cancelSignals(hupIgnored); !slices.Equal(got, want) {
				t.Errorf("drive watched %v, want %v", got, want)
			}
			// resume commits RunResumed first, then executes; the delivery stops after Close.
			if got, want := log.all(), []string{"resume", "execute", "close", "closed", "stop"}; !slices.Equal(got, want) {
				t.Errorf("the calls were %v, want %v", got, want)
			}
		})
	}
}

// Each signal that cancels a Run reaches Run.Cancel once and ends the Run, and the
// delivery of signals is stopped only after Close has returned.
func TestEachCancelSignalCancelsTheRun(t *testing.T) {
	for _, sig := range cancelSignals(false) {
		t.Run(sig.String(), func(t *testing.T) {
			log := &eventLog{}
			src := newSignalSource(log)
			cancelled := make(chan struct{})
			run := &scriptedRun{
				log: log,
				execute: func(context.Context) (projection.State, error) {
					<-cancelled
					return projection.State{}, nil
				},
				cancel: func(context.Context) error {
					close(cancelled)
					return nil
				},
			}
			stderr := newSyncBuffer()
			out := startDrive(unitDeps(src, false, stderr), run, false)
			src.ch <- sig
			res := awaitDrive(t, out)
			if res.runErr != nil || res.closeErr != nil {
				t.Errorf("drive returned %v, %v", res.runErr, res.closeErr)
			}
			if want := "received " + sig.String() + ": cancelling the Run"; !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr does not hold %q:\n%s", want, stderr)
			}
			if n := log.count("cancel"); n != 1 {
				t.Errorf("Run.Cancel was called %d times, want 1", n)
			}
			if got, want := log.all(), []string{"execute", "cancel", "close", "closed", "stop"}; !slices.Equal(got, want) {
				t.Errorf("the calls were %v, want %v", got, want)
			}
		})
	}
}

// A second signal, of any kind, only says that the cancellation is under way.
func TestASecondSignalOnlyReportsTheCancellation(t *testing.T) {
	log := &eventLog{}
	src := newSignalSource(log)
	release := make(chan struct{})
	run := &scriptedRun{
		log: log,
		execute: func(context.Context) (projection.State, error) {
			<-release
			return projection.State{}, nil
		},
		cancel: func(context.Context) error {
			<-release
			return nil
		},
	}
	stderr := newSyncBuffer()
	out := startDrive(unitDeps(src, false, stderr), run, false)
	src.ch <- syscall.SIGHUP
	stderr.waitFor(t, "received hangup: cancelling the Run")
	src.ch <- syscall.SIGQUIT
	stderr.waitFor(t, "received quit again; the Run is already being cancelled")
	close(release)
	res := awaitDrive(t, out)
	if res.runErr != nil || res.closeErr != nil {
		t.Errorf("drive returned %v, %v", res.runErr, res.closeErr)
	}
	if n := log.count("cancel"); n != 1 {
		t.Errorf("Run.Cancel was called %d times, want 1", n)
	}
}

// A signal that arrives while Close waits for running Attempts reaches the watcher,
// which is alive until Close has returned: here the Run accepts the cancellation
// (an engine that cancels a Run that is closing), and Close ends by itself.
func TestASignalDuringCloseCallsCancel(t *testing.T) {
	log := &eventLog{}
	src := newSignalSource(log)
	errDriver := errors.New("the driver stopped")
	closeEntered := make(chan struct{})
	cancelled := make(chan struct{})
	run := &scriptedRun{
		log:     log,
		execute: func(context.Context) (projection.State, error) { return projection.State{}, errDriver },
		cancel: func(context.Context) error {
			close(cancelled)
			return nil
		},
		close: func(context.Context) error {
			close(closeEntered)
			<-cancelled
			return nil
		},
	}
	stderr := newSyncBuffer()
	out := startDrive(unitDeps(src, false, stderr), run, false)
	await(t, closeEntered, "Close")
	src.ch <- syscall.SIGINT
	res := awaitDrive(t, out)
	if !errors.Is(res.runErr, errDriver) || res.closeErr != nil {
		t.Errorf("drive returned %v, %v, want the driver's error and nil", res.runErr, res.closeErr)
	}
	if got, want := log.all(), []string{"execute", "close", "cancel", "closed", "stop"}; !slices.Equal(got, want) {
		t.Errorf("the calls were %v, want %v", got, want)
	}
	if out := stderr.String(); !strings.Contains(out, "received interrupt: cancelling the Run") || strings.Contains(out, "not waiting") {
		t.Errorf("stderr:\n%s", out)
	}
}

// The engine cancels no Run that is closing (Run.Cancel returns engine.ErrClosed).
// A signal that arrives while Close waits says so and keeps waiting: the Attempts
// that are waited for commit their outcomes, and the Run stays one that resume can
// continue. The next signal gives the wait up: Close returns at once, with an error
// that says why, and the delivery is stopped after it.
func TestSignalsDuringCloseGiveUpTheWaitInTwoSteps(t *testing.T) {
	log := &eventLog{}
	src := newSignalSource(log)
	errDriver := errors.New("the driver stopped")
	closeEntered := make(chan struct{})
	run := &scriptedRun{
		log:     log,
		execute: func(context.Context) (projection.State, error) { return projection.State{}, errDriver },
		cancel:  func(context.Context) error { return engine.ErrClosed },
		close: func(ctx context.Context) error {
			close(closeEntered)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	stderr := newSyncBuffer()
	out := startDrive(unitDeps(src, false, stderr), run, false)
	await(t, closeEntered, "Close")

	src.ch <- syscall.SIGINT
	stderr.waitFor(t, "a Run that is closing cannot be cancelled")
	select {
	case <-out:
		t.Fatal("drive returned after the first signal, which only says that the Attempts are waited for")
	default:
	}
	if n := log.count("cancel"); n != 1 {
		t.Errorf("Run.Cancel was called %d times, want 1", n)
	}

	src.ch <- syscall.SIGTERM
	stderr.waitFor(t, "received terminated again: not waiting any longer for the running Attempts")
	res := awaitDrive(t, out)
	if !errors.Is(res.runErr, errDriver) {
		t.Errorf("runErr = %v, want the driver's error", res.runErr)
	}
	if !errors.Is(res.closeErr, errWaitAbandoned) || !errors.Is(res.closeErr, context.Canceled) {
		t.Errorf("closeErr = %v, want errWaitAbandoned wrapping context.Canceled", res.closeErr)
	}
	if got, want := log.all(), []string{"execute", "close", "cancel", "closed", "stop"}; !slices.Equal(got, want) {
		t.Errorf("the calls were %v, want %v", got, want)
	}
}

// A Cancel that the engine refuses because the Run handle has closed already, when
// the signal came while Close was returning, says nothing: there is no wait to give
// up and nothing left to cancel. The scripted Cancel returns only after the delivery
// of signals was stopped, which happens after Close returned.
func TestACancelRefusedAfterCloseReturnedSaysNothing(t *testing.T) {
	log := &eventLog{}
	src := newSignalSource(log)
	cancelStarted := make(chan struct{})
	stopped := make(chan struct{})
	notify := func(sigs ...os.Signal) (<-chan os.Signal, func()) {
		ch, stop := src.notify(sigs...)
		return ch, func() {
			stop()
			close(stopped)
		}
	}
	run := &scriptedRun{
		log: log,
		execute: func(context.Context) (projection.State, error) {
			<-cancelStarted
			return projection.State{}, nil
		},
		cancel: func(context.Context) error {
			close(cancelStarted)
			<-stopped
			return engine.ErrClosed
		},
	}
	stderr := newSyncBuffer()
	d := unitDeps(src, false, stderr)
	d.notify = notify
	out := startDrive(d, run, false)
	src.ch <- syscall.SIGINT
	res := awaitDrive(t, out)
	if res.runErr != nil || res.closeErr != nil {
		t.Errorf("drive returned %v, %v", res.runErr, res.closeErr)
	}
	if out := stderr.String(); strings.Contains(out, "closing") || strings.Contains(out, "not waiting") {
		t.Errorf("stderr says something about the closing Run:\n%s", out)
	}
}

// A Cancel that fails for another reason is reported as before.
func TestACancelThatFailsIsReported(t *testing.T) {
	log := &eventLog{}
	src := newSignalSource(log)
	refused := make(chan struct{})
	run := &scriptedRun{
		log: log,
		execute: func(context.Context) (projection.State, error) {
			<-refused
			return projection.State{}, nil
		},
		cancel: func(context.Context) error {
			defer close(refused)
			return engine.ErrNeedsReconciliation
		},
	}
	stderr := newSyncBuffer()
	out := startDrive(unitDeps(src, false, stderr), run, false)
	src.ch <- syscall.SIGINT
	awaitDrive(t, out)
	if want := "the Run was not cancelled: " + engine.ErrNeedsReconciliation.Error(); !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr does not hold %q:\n%s", want, stderr)
	}
}

// SIGQUIT and SIGHUP cancel a Run that executes, through the whole pipeline, as
// SIGINT and SIGTERM do.
func TestSIGQUITCancelsTheRunToo(t *testing.T) {
	w := newWorld(t)
	out, _, _ := held(t, w)
	w.signals <- syscall.SIGQUIT
	r := awaitExit(t, out)
	requireState(t, r, 4, "Cancelled")
	if !strings.Contains(r.stderr, "received quit: cancelling the Run") {
		t.Errorf("stderr does not report the signal:\n%s", r.stderr)
	}
}

func TestSIGHUPCancelsTheRunToo(t *testing.T) {
	w := newWorld(t)
	out, _, _ := held(t, w)
	w.signals <- syscall.SIGHUP
	r := awaitExit(t, out)
	requireState(t, r, 4, "Cancelled")
	if !strings.Contains(r.stderr, "received hangup: cancelling the Run") {
		t.Errorf("stderr does not report the signal:\n%s", r.stderr)
	}
}

// ---------------------------------------------------------------------------
// A signal while Close waits for an Attempt, against the real engine
// ---------------------------------------------------------------------------

// driverFailure is a real Run whose Execute ends with an error of the driver while
// the Implementer still runs, which is how Close comes to wait for an Attempt:
// Execute starts the real Execute, waits until the stub is at its barrier, and
// returns the injected error, and the driver goes on in the engine. Its Close is
// the real one, started in a goroutine; it returns once the control loop is
// closing, which the test sees through Resume (a Run that is closing refuses it
// with engine.ErrClosed; before that Resume does nothing), and then waits for the
// real Close.
type driverFailure struct {
	*engine.Run
	barrier  *claudestub.Barrier
	err      error
	closing  chan struct{} // closed when the control loop is closing
	executed chan struct{} // closed when the real Execute has returned
	// refuseCancel makes Cancel answer engine.ErrClosed without asking the engine: what a
	// closing handle used to answer. The engine now cancels a closing handle that still waits
	// for an Attempt, so this is how a test reaches the second step of drive, the one that
	// gives the wait up, against the real engine and the stub.
	refuseCancel bool
}

func (r *driverFailure) Cancel(ctx context.Context) error {
	if r.refuseCancel {
		return engine.ErrClosed
	}
	return r.Run.Cancel(ctx)
}

func (r *driverFailure) Execute(ctx context.Context) (projection.State, error) {
	go func() {
		defer close(r.executed)
		_, _ = r.Run.Execute(ctx)
	}()
	arrived, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if _, err := r.barrier.Arrived(arrived); err != nil {
		return projection.State{}, err
	}
	return projection.State{}, r.err
}

func (r *driverFailure) Close(ctx context.Context) error {
	done := make(chan error, 1)
	go func() { done <- r.Run.Close(ctx) }()
	deadline := time.Now().Add(time.Minute)
	for {
		err := r.Resume(context.Background())
		if errors.Is(err, engine.ErrClosed) {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the control loop never started to close: Resume returned %w", err)
		}
		runtime.Gosched()
	}
	close(r.closing)
	return <-done
}

// waitExited blocks until the process pid has ended, without reaping it: the
// engine's worker does that. It uses waitid(2) with WEXITED and WNOWAIT, and treats
// ECHILD (the worker reaped it first) as an end.
func waitExited(pid int) error {
	const (
		pPID    = 1 // P_PID
		wExited = 4 // WEXITED
		wNoWait = 0x01000000
	)
	var info [128]byte // a siginfo_t
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&info[0])), wExited|wNoWait, 0, 0)
		switch errno {
		case 0, syscall.ECHILD:
			return nil
		case syscall.EINTR:
		default:
			return errno
		}
	}
}

// closeWait is a real Run with an Implementer that the stub holds at its barrier and whose
// Execute ended with an error of the driver, so that drive is in Close, waiting for the Attempt:
// the state of the second step of drive, and of the cancellation of a closing handle.
type closeWait struct {
	w         *world
	d         deps
	stdout    *bytes.Buffer
	stderr    *syncBuffer
	eng       *engine.Engine
	run       *engine.Run
	failing   *driverFailure
	errDriver error
	launch    string // the file in which the stub records its process ID
	out       <-chan driveResult
}

// startCloseWait creates the Run, starts drive on it and returns once the control loop is closing.
// The barrier is never released, so only a cancellation, or the end of the wait, can end the stub.
// With refuseCancel the handle answers Run.Cancel with engine.ErrClosed (see driverFailure).
func startCloseWait(t *testing.T, refuseCancel bool) *closeWait {
	t.Helper()
	w := newWorld(t)
	c := &closeWait{w: w, stderr: newSyncBuffer(), stdout: new(bytes.Buffer)}
	c.d = w.deps(c.stdout, &lockedWriter{w: c.stderr})

	repo := repoWith(t, projectConfig("unit-tests"))
	barrier := claudestub.NewBarrier(t, 1)
	c.launch = filepath.Join(t.TempDir(), "launch")
	scenario := alpha
	scenario.Barrier = barrier.Name()
	scenario.RecordLaunch = c.launch

	ctx := context.Background()
	plan, err := readFile(planFile(t, scenario), maxFileBytes)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := resolveConfig(c.d, repo, cliLayer(runOptions{}, map[string]bool{}), true)
	if err != nil {
		t.Fatal(err)
	}
	claude, git, err := executables(c.d, w.cwd, "", "")
	if err != nil {
		t.Fatal(err)
	}
	c.eng, err = newEngine(c.d, c.d.environ(), claude, git)
	if err != nil {
		t.Fatal(err)
	}
	c.run, err = c.eng.Create(ctx, engine.CreateParams{Request: "Add the alpha file", Config: cfg, Repository: repo, Plan: plan})
	if err != nil {
		t.Fatal(err)
	}

	c.errDriver = errors.New("the workflow driver stopped (an error that the test injects)")
	c.failing = &driverFailure{
		Run: c.run, barrier: barrier, err: c.errDriver, refuseCancel: refuseCancel,
		closing: make(chan struct{}), executed: make(chan struct{}),
	}
	c.out = startDrive(c.d, c.failing, false)
	await(t, c.failing.closing, "the control loop closing")
	return c
}

// requireStubEnded fails the test unless the stub that the launch record names ends: the
// control loop stopped its worker, and the host got the staged stop.
func (c *closeWait) requireStubEnded(t *testing.T) {
	t.Helper()
	data, err := os.ReadFile(c.launch)
	if err != nil {
		t.Fatal(err)
	}
	pidText, _, _ := strings.Cut(string(data), " ")
	pid, err := strconv.Atoi(pidText)
	if err != nil {
		t.Fatalf("launch record %q: %v", data, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- waitExited(pid) }()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("waiting for the stub %d: %v", pid, err)
		}
	case <-time.After(time.Minute):
		t.Fatalf("the stub %d still runs", pid)
	}
}

// A driver error that leaves an Implementer running makes Close wait for it. The engine cancels
// a handle that is closing, so the first signal is enough: Run.Cancel stops the Attempt in
// stages, the engine commits its end and RunCancelled, Close returns and the lock is released.
// Nothing is abandoned, and nothing needs the reconciliation of M3. The barrier is never
// released, so only the signal can end the stub.
func TestASignalWhileCloseWaitsForAnAttemptCancelsTheRunAgainstTheRealEngine(t *testing.T) {
	c := startCloseWait(t, false)

	c.w.signals <- syscall.SIGINT
	res := awaitDrive(t, c.out)
	await(t, c.failing.executed, "the return of the real Execute")

	if !errors.Is(res.runErr, c.errDriver) {
		t.Errorf("runErr = %v, want the injected error", res.runErr)
	}
	if res.closeErr != nil {
		t.Errorf("closeErr = %v: the Run was cancelled, so Close returns without giving anything up", res.closeErr)
	}
	c.requireStubEnded(t)
	if got := c.stderr.String(); strings.Contains(got, "cannot be cancelled") || !strings.Contains(got, "received interrupt: cancelling the Run") {
		t.Errorf("stderr is not the report of a cancellation:\n%s", got)
	}

	// The command reports the injected error, and the Run is Cancelled, with its Attempt
	// cancelled and the lock released.
	if code := report(c.d, c.eng, c.run.ID(), res.runErr, res.closeErr); code != exitError {
		t.Errorf("exit status = %d, want %d: the driver failed", code, exitError)
	}
	if got := fact(t, c.stdout.String(), "state"); got != "Cancelled" {
		t.Errorf("state = %q, want Cancelled", got)
	}
	reopened, rep, err := c.eng.Open(context.Background(), c.run.ID(), engine.OpenParams{})
	if err != nil {
		t.Fatalf("the Run does not open again: %v", err)
	}
	if len(rep.UncertainAttempts) != 0 {
		t.Errorf("the Run has %d uncertain Attempts, want none: the Attempt was cancelled and recorded", len(rep.UncertainAttempts))
	}
	if err := reopened.Close(context.Background()); err != nil {
		t.Error(err)
	}
}

// When the Run cannot be cancelled while it closes (here the handle answers ErrClosed, as the
// engine used to), Ctrl-C says so, and a second one gives the wait up: the control loop stops
// its workers, the stub ends, the lock is released, and the command reports that the Attempt's
// outcome is unknown. The barrier is never released, so only the signals can end the stub.
func TestSignalsWhileCloseWaitsForAnAttemptGiveUpTheWait(t *testing.T) {
	c := startCloseWait(t, true)
	stderr, stdout := c.stderr, c.stdout

	c.w.signals <- syscall.SIGINT
	stderr.waitFor(t, "a Run that is closing cannot be cancelled")
	select {
	case <-c.out:
		t.Fatal("drive returned after the first signal, which only says that the Attempt is waited for")
	default:
	}
	c.w.signals <- syscall.SIGINT
	stderr.waitFor(t, "not waiting any longer for the running Attempts")
	res := awaitDrive(t, c.out)
	await(t, c.failing.executed, "the return of the real Execute")
	if !errors.Is(res.runErr, c.errDriver) {
		t.Errorf("runErr = %v, want the injected error", res.runErr)
	}
	if !errors.Is(res.closeErr, errWaitAbandoned) {
		t.Errorf("closeErr = %v, want errWaitAbandoned", res.closeErr)
	}

	// The stub was at its barrier, which nothing released: the control loop stopped
	// its worker, and the host got the staged stop.
	c.requireStubEnded(t)

	// The command reports the outcome, which is an error, and the lock is released:
	// the Run opens again, and the Attempt is uncertain.
	if code := report(c.d, c.eng, c.run.ID(), res.runErr, res.closeErr); code != exitError {
		t.Errorf("exit status = %d, want %d", code, exitError)
	}
	if want := "was closed without waiting for its running Attempts to end; their outcome is unknown"; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr does not hold %q:\n%s", want, stderr)
	}
	if strings.Contains(stderr.String(), "releasing run") {
		t.Errorf("stderr reports a failed release, not the given-up wait:\n%s", stderr)
	}
	if got := fact(t, stdout.String(), "state"); got != "Executing" {
		t.Errorf("state = %q, want Executing", got)
	}
	reopened, rep, err := c.eng.Open(context.Background(), c.run.ID(), engine.OpenParams{})
	if err != nil {
		t.Fatalf("the Run does not open again: %v", err)
	}
	if len(rep.UncertainAttempts) != 1 {
		t.Errorf("the Run has %d uncertain Attempts, want the Implementer", len(rep.UncertainAttempts))
	}
	if err := reopened.Close(context.Background()); err != nil {
		t.Error(err)
	}
}

// ---------------------------------------------------------------------------
// SIGPIPE
// ---------------------------------------------------------------------------

// closedPipeHelper is the variable that makes TestClosedPipeHelperProcess do its
// work: "survive" asks for surviveClosedPipe first, "default" does not.
const closedPipeHelper = "BELLONA_TEST_CLOSED_PIPE_HELPER"

// TestClosedPipeHelperProcess is the child of TestSurviveClosedPipe; without the
// variable it is skipped, so an ordinary test run does nothing here. Its standard
// output has no reader. It writes the report to standard error.
func TestClosedPipeHelperProcess(t *testing.T) {
	mode := os.Getenv(closedPipeHelper)
	if mode == "" {
		t.Skip("the child process of TestSurviveClosedPipe")
	}
	if mode == "survive" {
		surviveClosedPipe()
	}
	out, err := exec.Command("grep", "^SigIgn", "/proc/self/status").Output()
	fmt.Fprintf(os.Stderr, "child: %s(%v)\n", out, err)
	_, err = os.Stdout.WriteString("the reader of this pipe is gone\n")
	fmt.Fprintf(os.Stderr, "write: %v\n", err)
}

// startClosedPipeHelper runs TestClosedPipeHelperProcess in a child process whose
// standard output is a pipe without a reader, and returns its standard error and
// how it ended.
func startClosedPipeHelper(t *testing.T, mode string) (stderr string, state *os.ProcessState) {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := pr.Close(); err != nil {
		t.Fatal(err)
	}
	defer pw.Close() //nolint:errcheck // the write end only holds the pipe open for the child; a close error loses nothing
	var errBuf bytes.Buffer
	cmd := exec.Command(os.Args[0], "-test.run=^TestClosedPipeHelperProcess$")
	cmd.Env = append(os.Environ(), closedPipeHelper+"="+mode)
	cmd.Stdout = pw
	cmd.Stderr = &errBuf
	_ = cmd.Run() // a child that a signal killed is the outcome that the caller looks at
	return errBuf.String(), cmd.ProcessState
}

// A write to a closed standard output fails with EPIPE after surviveClosedPipe, and
// without it kills the process with SIGPIPE (the control run proves that the test
// would notice). The child processes of the process get SIGPIPE back at its default:
// an ignored signal would stay ignored in Git, the checks and the agent host.
func TestSurviveClosedPipe(t *testing.T) {
	stderr, state := startClosedPipeHelper(t, "default")
	if ws, ok := state.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGPIPE {
		t.Fatalf("without surviveClosedPipe the child ended with %v, want SIGPIPE\nstderr:\n%s", state, stderr)
	}

	stderr, state = startClosedPipeHelper(t, "survive")
	if !state.Success() {
		t.Fatalf("with surviveClosedPipe the child ended with %v\nstderr:\n%s", state, stderr)
	}
	if !strings.Contains(stderr, "write: write /dev/stdout: broken pipe") {
		t.Errorf("the write did not fail with EPIPE:\n%s", stderr)
	}
	_, mask, ok := strings.Cut(stderr, "SigIgn:\t")
	if !ok {
		t.Fatalf("no SigIgn line from the grandchild:\n%s", stderr)
	}
	ignored, err := strconv.ParseUint(strings.TrimSpace(strings.SplitN(mask, "\n", 2)[0]), 16, 64)
	if err != nil {
		t.Fatalf("SigIgn %q: %v", mask, err)
	}
	if ignored&(1<<(syscall.SIGPIPE-1)) != 0 {
		t.Errorf("a process that the child started ignores SIGPIPE (SigIgn %#x)", ignored)
	}
}

// ---------------------------------------------------------------------------
// The hint of a refusal, and the message of resume
// ---------------------------------------------------------------------------

func TestNotAvailableHint(t *testing.T) {
	yes, no := true, false
	refusal := fmt.Errorf("%w: the settings", engine.ErrNotAvailable)
	adaptive := func(role domain.Role) *config.Agent {
		return &config.Agent{Effort: &config.Effort{Mode: "adaptive", DecidedBy: string(role)}}
	}
	// A configuration that M1b accepts, to change one setting at a time.
	base := func() config.Config {
		var c config.Config
		c.Execution.RequirePlanApproval = &no
		c.Execution.Strategy = "phased"
		c.Verification.IndependentReview = "none"
		return c
	}
	for _, tc := range []struct {
		name   string
		err    error
		change func(*config.Config)
		want   []string // every one is in the hint
		not    []string // none is in the hint
	}{
		{"another error", errors.New("boom"), func(c *config.Config) { c.Execution.RequirePlanApproval = &yes }, nil, []string{"--plan-approval"}},
		{"plan approval required", refusal, func(c *config.Config) { c.Execution.RequirePlanApproval = &yes },
			[]string{"--plan-approval=false", "execution.requirePlanApproval to false"}, []string{"--review", "--strategy", "effort"}},
		{"plan approval unset", refusal, func(c *config.Config) { c.Execution.RequirePlanApproval = nil },
			[]string{"--plan-approval=false"}, []string{"--review", "--strategy", "effort"}},
		{"review final", refusal, func(c *config.Config) { c.Verification.IndependentReview = "final" },
			[]string{"--review none", `verification.independentReview to "none"`}, []string{"--plan-approval", "--strategy", "effort"}},
		{"review per phase", refusal, func(c *config.Config) { c.Verification.IndependentReview = "phase" },
			[]string{"--review none"}, []string{"--plan-approval", "--strategy", "effort"}},
		{"standard strategy", refusal, func(c *config.Config) { c.Execution.Strategy = "standard" },
			[]string{"--strategy phased", `execution.strategy to "phased"`}, []string{"--plan-approval", "--review", "effort"}},
		{"strict strategy", refusal, func(c *config.Config) { c.Execution.Strategy = "strict" },
			[]string{"--strategy phased"}, []string{"--plan-approval", "--review", "effort"}},
		{"implementer effort decided by the planner", refusal, func(c *config.Config) { c.Agents.Implementer = adaptive(domain.RolePlanner) },
			[]string{"agents.implementer.effort", "configuration file", "no flag"}, []string{"--plan-approval", "--review", "--strategy"}},
		{"planner effort decided by the coordinator is served by the plan", refusal, func(c *config.Config) { c.Agents.Planner = adaptive(domain.RoleCoordinator) },
			nil, []string{"planner"}},
		{"two flags", refusal, func(c *config.Config) {
			c.Execution.RequirePlanApproval = &yes
			c.Verification.IndependentReview = "final"
		}, []string{"--plan-approval=false and --review none", `execution.requirePlanApproval to false and verification.independentReview to "none"`}, []string{"--strategy"}},
		{"three flags and the effort", refusal, func(c *config.Config) {
			c.Execution.RequirePlanApproval = &yes
			c.Verification.IndependentReview = "final"
			c.Execution.Strategy = "strict"
			c.Agents.Implementer = adaptive(domain.RolePlanner)
		}, []string{"--plan-approval=false, --review none and --strategy phased", "agents.implementer.effort"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			tc.change(&cfg)
			hint := notAvailableHint(tc.err, cfg)
			for _, want := range tc.want {
				if !strings.Contains(hint, want) {
					t.Errorf("the hint %q does not hold %q", hint, want)
				}
			}
			for _, not := range tc.not {
				if strings.Contains(hint, not) {
					t.Errorf("the hint %q holds %q", hint, not)
				}
			}
			if tc.want == nil && hint != "" {
				t.Errorf("the hint is %q, want none", hint)
			}
		})
	}
	// A refusal that nothing in the configuration explains gets no hint.
	if hint := notAvailableHint(refusal, base()); hint != "" {
		t.Errorf("a configuration that M1b accepts got the hint %q", hint)
	}
}

// Each setting that the engine refuses is the only one that the hint names, and the
// hint's flag is enough for the Run to start: the command computes the hint from the
// effective configuration, whichever layer the setting came from.
func TestRunHintNamesOnlyTheSettingsThatWereRefused(t *testing.T) {
	const commands = `"commands": {"unit-tests": {"argv": ["sh", "-c", "exit 0"]}}`
	project := func(execution, review, extra string) string {
		return `{"schemaVersion": 2, ` + commands + `, "execution": {` + execution + `}, "verification": {` + review + `"requiredChecks": ["unit-tests"]}` + extra + `}`
	}
	const (
		approvalOff = `"requirePlanApproval": false`
		reviewNone  = `"independentReview": "none", `
	)
	for _, tc := range []struct {
		name   string
		config string
		flags  []string // the opt-out flags that the hint names
		not    []string // flags that it must not name
		fix    []string // the flags that make the Run start
	}{
		{"plan approval", project(``, reviewNone, ``), []string{"--plan-approval=false"}, []string{"--review", "--strategy", "effort"}, []string{"--plan-approval=false"}},
		{"independent review", project(approvalOff, ``, ``), []string{"--review none"}, []string{"--plan-approval", "--strategy", "effort"}, []string{"--review", "none"}},
		{"strategy", project(approvalOff+`, "strategy": "standard"`, reviewNone, ``), []string{"--strategy phased"}, []string{"--plan-approval", "--review", "effort"}, []string{"--strategy", "phased"}},
		{"implementer effort", project(approvalOff, reviewNone, `, "agents": {"implementer": {"effort": {"mode": "adaptive", "decidedBy": "planner"}}}`),
			[]string{"agents.implementer.effort"}, []string{"--plan-approval", "--review", "--strategy"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			repo := repoWith(t, tc.config)
			plan := planFile(t, alpha)
			r := w.cli("run", "--plan", plan, "--repo", repo, "--trust-project", "Add the alpha file")
			if r.code != exitError || r.stdout != "" {
				t.Fatalf("status = %d, stdout %q, want 1 and nothing\nstderr:\n%s", r.code, r.stdout, r.stderr)
			}
			var hint string
			for _, line := range strings.Split(r.stderr, "\n") {
				if h, ok := strings.CutPrefix(line, "bellona: hint: "); ok {
					hint = h
				}
			}
			if hint == "" {
				t.Fatalf("stderr has no hint:\n%s", r.stderr)
			}
			for _, want := range tc.flags {
				if !strings.Contains(hint, want) {
					t.Errorf("the hint %q does not name %q", hint, want)
				}
			}
			for _, not := range tc.not {
				if strings.Contains(hint, not) {
					t.Errorf("the hint %q names %q, which was not refused", hint, not)
				}
			}
			if _, err := os.Stat(w.stateRoot()); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a Run was created: %v", err)
			}
			if tc.fix != nil {
				args := append([]string{"run", "--plan", plan, "--repo", repo, "--trust-project"}, tc.fix...)
				requireState(t, w.cli(append(args, "Add the alpha file")...), 0, "Completed")
			}
		})
	}
}

// resume says where the cut-off tail of the journal is kept, and that bellona logs
// does not list it: logs/ in the Run directory holds the recovery bytes of the
// journal, and the logs command lists the Turn and command logs only.
func TestResumeSaysWhereTheCutOffJournalTailIsKept(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("marker"))
	w.setenv("BELLONA_TEST_MARKER", filepath.Join(t.TempDir(), "absent"))
	r := w.cli("run", "--plan", planFile(t, alpha), "--repo", repo, "--trust-project", "request")
	id := requireState(t, r, 3, "Blocked")

	// A crash in the middle of an append leaves a record without its newline.
	runDir := filepath.Join(w.stateRoot(), "runs", string(id))
	journal, err := os.OpenFile(filepath.Join(runDir, domain.EventsPath), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	const torn = `{"schemaVersion":3,"seq":`
	if _, err := journal.WriteString(torn); err != nil {
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}

	res := w.cli("resume", string(id))
	if res.code != exitSuspended {
		t.Fatalf("resume = %d, want %d (the cause persists, so the Run is blocked again)\nstderr:\n%s", res.code, exitSuspended, res.stderr)
	}
	var line string
	for _, l := range strings.Split(res.stderr, "\n") {
		if strings.Contains(l, "incomplete record") {
			line = l
		}
	}
	for _, want := range []string{
		"ended with an incomplete record (" + strconv.Itoa(len(torn)) + " bytes at offset ",
		"kept under logs/ in the Run directory",
		"bellona logs does not list them",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the message %q does not hold %q", line, want)
		}
	}
	preserved, _, ok := strings.Cut(line[strings.Index(line, "as logs/")+len("as "):], ",")
	if !ok || !strings.HasPrefix(preserved, "logs/events.jsonl.torn-") {
		t.Fatalf("the message %q does not name the file under logs/", line)
	}
	if data, err := os.ReadFile(filepath.Join(runDir, preserved)); err != nil || string(data) != torn {
		t.Errorf("%s holds %q (%v), want the cut-off bytes", preserved, data, err)
	}
	// What the message says is true: the logs command does not list the file.
	l := w.cli("logs", string(id))
	if l.code != 0 || strings.Contains(l.stdout, "events.jsonl.torn") {
		t.Errorf("logs = %d and lists the recovery bytes:\n%s", l.code, l.stdout)
	}
}
