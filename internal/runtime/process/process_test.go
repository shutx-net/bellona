package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/testutil/fakeclock"
)

// childName is the base name of the executable that the tests launch. It is the
// test binary itself, reached through a symbolic link with this name, so that
// TestMain can tell a child from a test run and dispatch to a child mode.
const childName = "process-test-child"

// childLifetime is how long a blocking child mode lives at most. It is a safety
// net that keeps a failing test from leaking a process, not a test timeout.
const childLifetime = 60 * time.Second

// safety only turns a hang into a failure; no test waits for it on the success
// path.
const safety = 30 * time.Second

// grace is the grace period of the specs below. It runs on the fake clock.
const grace = 10 * time.Second

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == childName {
		// syscall.Exit skips the exit hooks. Under -race, os.Exit(0) would make
		// the race runtime sleep for a second before the child ends, which a
		// helper process has no use for.
		syscall.Exit(runChild(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// The child modes
// ---------------------------------------------------------------------------

func say(format string, args ...any) { fmt.Fprintf(os.Stdout, format+"\n", args...) } //nolint:errcheck // a failed write surfaces as a failed assertion in the test that compares the child's output

// linger blocks until the lifetime ends and returns the exit code of a child
// that nobody stopped.
func linger() int {
	time.Sleep(childLifetime)
	return 3
}

func runChild(args []string) int {
	if len(args) == 0 {
		return 2
	}
	mode, rest := args[0], args[1:]
	switch mode {
	case "exit":
		n, _ := strconv.Atoi(rest[0])
		fmt.Fprint(os.Stdout, "out") //nolint:errcheck // a failed write surfaces as a failed assertion in the test that compares the child's output
		fmt.Fprint(os.Stderr, "err")
		return n
	case "echo-stdin":
		io.Copy(os.Stdout, os.Stdin) //nolint:errcheck // a failed copy surfaces as a failed assertion in the test that compares the echoed bytes
		return 0
	case "env":
		names := []string{}
		for _, kv := range os.Environ() {
			name, _, _ := strings.Cut(kv, "=")
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			say("%s", name)
		}
		return 0
	case "pwd":
		wd, err := os.Getwd()
		if err != nil {
			return 2
		}
		say("%s", wd)
		return 0
	case "ignore":
		// Reports the signals it gets, and never ends on one.
		ch := make(chan os.Signal, 8)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		say("ready")
		go func() {
			for sig := range ch {
				say("got %s", sig)
			}
		}()
		return linger()
	case "interrupt":
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT)
		say("ready")
		select {
		case <-ch:
			say("interrupted")
			return 0
		case <-time.After(childLifetime):
			return 3
		}
	case "spawn", "spawn-exit":
		signal.Ignore(syscall.SIGINT, syscall.SIGTERM)
		grandchild := exec.Command(os.Args[0], "hold-lock", rest[0])
		out, err := grandchild.StdoutPipe()
		if err != nil || grandchild.Start() != nil {
			return 2
		}
		line := make([]byte, len("locked\n"))
		if _, err := io.ReadFull(out, line); err != nil || string(line) != "locked\n" {
			return 2
		}
		say("ready")
		if mode == "spawn-exit" {
			return 0
		}
		return linger()
	case "escape":
		// The grandchild leaves the process group and keeps this process's
		// output open.
		grandchild := exec.Command(os.Args[0], "hold-lock", rest[0])
		grandchild.Stdout, grandchild.Stderr = os.Stdout, os.Stderr
		grandchild.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := grandchild.Start(); err != nil {
			return 2
		}
		say("ready %d", grandchild.Process.Pid)
		return 0
	case "hold-lock":
		f, err := os.OpenFile(rest[0], os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil || syscall.Flock(int(f.Fd()), syscall.LOCK_EX) != nil {
			return 2
		}
		signal.Ignore(syscall.SIGINT, syscall.SIGTERM)
		say("locked")
		return linger()
	case "flood":
		n, _ := strconv.Atoi(rest[0])
		var wg sync.WaitGroup
		for _, w := range []*os.File{os.Stdout, os.Stderr} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				chunk := make([]byte, 64<<10)
				for off := 0; off < n; {
					size := min(len(chunk), n-off)
					for i := range size {
						chunk[i] = patternAt(off + i)
					}
					if _, err := w.Write(chunk[:size]); err != nil {
						return
					}
					off += size
				}
			}()
		}
		wg.Wait()
		return 0
	}
	return 2
}

// patternAt is the byte at an offset of the stream that flood writes.
func patternAt(offset int) byte { return byte(offset % 251) }

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// childPath returns a symbolic link named childName to the test binary.
func childPath(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), childName)
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	return link
}

// sink is a writer that keeps what it gets and reports each complete line.
type sink struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	partial []byte
	lines   chan string
}

func newSink() *sink { return &sink{lines: make(chan string, 4096)} }

func (s *sink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Write(p)
	s.partial = append(s.partial, p...)
	for {
		i := bytes.IndexByte(s.partial, '\n')
		if i < 0 {
			return len(p), nil
		}
		select {
		case s.lines <- string(s.partial[:i]):
		default:
		}
		s.partial = s.partial[i+1:]
	}
}

func (s *sink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// harness is a started process on a fake clock with line-watching sinks.
type harness struct {
	t      *testing.T
	clock  *fakeclock.Clock
	out    *sink
	errs   *sink
	proc   *Process
	spec   Spec
	cancel context.CancelFunc
	ctx    context.Context
}

var epoch = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// start runs the child with the given arguments. configure may change the Spec
// before the start; the default Spec has an empty environment, SIGINT as the
// graceful signal and the fake clock.
func start(t *testing.T, configure func(*Spec), args ...string) *harness {
	t.Helper()
	h := &harness{t: t, clock: fakeclock.New(epoch), out: newSink(), errs: newSink()}
	h.ctx, h.cancel = context.WithTimeout(t.Context(), safety)
	t.Cleanup(h.cancel)
	h.spec = Spec{
		Path:      childPath(t),
		Args:      args,
		Env:       []string{},
		Stdout:    h.out,
		Stderr:    h.errs,
		Interrupt: syscall.SIGINT,
		Grace:     grace,
		Clock:     h.clock,
	}
	if configure != nil {
		configure(&h.spec)
	}
	proc, err := Start(h.spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	h.proc = proc
	t.Cleanup(h.reap)
	return h
}

// reap makes sure that no process outlives the test: it kills the group of a
// leader that is still running, which the leader's zombie keeps safe to
// address, and waits for the supervisor to finish.
func (h *harness) reap() {
	select {
	case <-h.proc.Exited():
	default:
		syscall.Kill(-h.proc.PID(), syscall.SIGKILL) //nolint:errcheck // cleanup: the group may be gone already (ESRCH)
	}
	select {
	case <-h.proc.Done():
	case <-time.After(safety):
		h.t.Errorf("the supervisor did not finish %s after the process group was killed", safety)
	}
}

// line waits for a line of out that starts with prefix and returns it. It
// discards the lines before it.
func (h *harness) line(s *sink, prefix string) string {
	h.t.Helper()
	for {
		select {
		case l := <-s.lines:
			if strings.HasPrefix(l, prefix) {
				return l
			}
		case <-h.ctx.Done():
			h.t.Fatalf("no line starting %q; got %q", prefix, s.String())
		}
	}
}

// waitGrace waits until the supervisor has registered a grace timer.
func (h *harness) waitGrace() {
	h.t.Helper()
	if err := h.clock.WaitForDuration(h.ctx, grace); err != nil {
		h.t.Fatalf("the supervisor registered no grace timer: %v", err)
	}
}

// wait returns the Exit, failing the test when the process does not finish.
func (h *harness) wait() Exit {
	h.t.Helper()
	select {
	case <-h.proc.Done():
		return h.proc.Wait()
	case <-h.ctx.Done():
		h.t.Fatal("the process did not finish")
		return Exit{}
	}
}

func actions(stages []Stage) []Action {
	var out []Action
	for _, s := range stages {
		out = append(out, s.Action)
	}
	return out
}

func wantActions(t *testing.T, got []Stage, want ...Action) {
	t.Helper()
	if !slices.Equal(actions(got), want) {
		t.Errorf("stages = %v, want %v", actions(got), want)
	}
}

// lockHeld reports whether another open file description holds the lock on
// path.
func lockHeld(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // the file is only probed for its lock; a close error loses nothing
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	switch {
	case err == nil:
		return false
	case errors.Is(err, syscall.EWOULDBLOCK):
		return true
	}
	t.Fatalf("flock: %v", err)
	return false
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestStartPassesExactlyTheGivenEnvironment(t *testing.T) {
	t.Setenv("PROCESS_TEST_PARENT_ONLY", "must not reach the child")
	t.Setenv("PATH", "/nonexistent-path-of-the-test")

	h := start(t, func(s *Spec) { s.Env = []string{"BETA=2", "ALPHA=1"} }, "env")
	if exit := h.wait(); exit.Code != 0 {
		t.Fatalf("exit = %+v", exit)
	}
	if got := h.out.String(); got != "ALPHA\nBETA\n" {
		t.Errorf("the child saw the variables %q, want exactly ALPHA and BETA", got)
	}

	for name, env := range map[string][]string{"nil": nil, "empty": {}} {
		h := start(t, func(s *Spec) { s.Env = env }, "env")
		h.wait()
		if got := h.out.String(); got != "" {
			t.Errorf("%s Env: the child saw the variables %q, want none", name, got)
		}
	}
}

func TestStartRunsInDirAndDeliversStdin(t *testing.T) {
	dir := t.TempDir()
	h := start(t, func(s *Spec) { s.Dir = dir }, "pwd")
	h.wait()
	got, err := filepath.EvalSymlinks(strings.TrimSpace(h.out.String()))
	if err != nil {
		t.Fatalf("the child printed %q: %v", h.out.String(), err)
	}
	want, _ := filepath.EvalSymlinks(dir)
	if got != want {
		t.Errorf("working directory = %q, want %q", got, want)
	}

	// More than a pipe holds, so the delivery needs its own goroutine and the
	// child's reading to make progress.
	input := bytes.Repeat([]byte("0123456789abcdef"), 256<<10/16*4) // 1 MiB
	h = start(t, func(s *Spec) { s.Stdin = input }, "echo-stdin")
	h.wait()
	if got := h.out.String(); got != string(input) {
		t.Errorf("echoed %d bytes, want the %d bytes of the input", len(got), len(input))
	}

	// No input: the child sees end of file at once.
	h = start(t, nil, "echo-stdin")
	h.wait()
	if got := h.out.String(); got != "" {
		t.Errorf("echoed %q without input", got)
	}
}

func TestExitCodeAndOutputOfAChildThatEndsOnItsOwn(t *testing.T) {
	h := start(t, nil, "exit", "7")
	exit := h.wait()
	if exit.Code != 7 || exit.Signal != 0 || exit.PipesHeldOpen {
		t.Errorf("exit = %+v, want code 7 and no signal", exit)
	}
	if h.out.String() != "out" || h.errs.String() != "err" {
		t.Errorf("stdout %q and stderr %q, want out and err", h.out.String(), h.errs.String())
	}
	wantActions(t, exit.Stages) // a normal end has no stage
}

func TestTheLeaderStartsAProcessGroupOfItsOwn(t *testing.T) {
	h := start(t, nil, "ignore")
	h.line(h.out, "ready")
	pgid, err := syscall.Getpgid(h.proc.PID())
	if err != nil {
		t.Fatal(err)
	}
	if pgid != h.proc.PID() {
		t.Errorf("process group of the child = %d, want its PID %d", pgid, h.proc.PID())
	}
	if own := syscall.Getpgrp(); pgid == own {
		t.Errorf("the child shares the test's process group %d", own)
	}
	syscall.Kill(-h.proc.PID(), syscall.SIGKILL) //nolint:errcheck // the test asserts the SIGKILL exit through h.wait()
	if exit := h.wait(); exit.Signal != syscall.SIGKILL || exit.Code != -1 {
		t.Errorf("exit = %+v, want SIGKILL and code -1", exit)
	}
}

func TestStopEscalatesThroughTheStagesOnTheFakeClock(t *testing.T) {
	h := start(t, nil, "ignore")
	h.line(h.out, "ready")
	t0 := h.clock.Now()

	h.proc.Stop()
	h.proc.Stop() // only the first call acts
	h.line(h.out, "got interrupt")
	h.waitGrace()
	select {
	case <-h.proc.Exited():
		t.Fatal("the child ended before its grace period")
	default:
	}

	h.clock.Advance(grace)
	h.line(h.out, "got terminated")
	h.waitGrace()
	select {
	case <-h.proc.Exited():
		t.Fatal("the child ended before its second grace period")
	default:
	}

	h.clock.Advance(grace)
	exit := h.wait()
	if exit.Signal != syscall.SIGKILL || exit.Code != -1 {
		t.Errorf("exit = %+v, want SIGKILL and code -1", exit)
	}
	wantActions(t, exit.Stages, ActionInterrupt, ActionTerminate, ActionKill)
	wantSignals := []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGKILL}
	wantTimes := []time.Time{t0, t0.Add(grace), t0.Add(2 * grace)}
	for i, s := range exit.Stages {
		if i >= len(wantSignals) {
			break
		}
		if s.Signal != wantSignals[i] || !s.At.Equal(wantTimes[i]) {
			t.Errorf("stage %d = %s %v at %v, want %v at %v", i, s.Action, s.Signal, s.At, wantSignals[i], wantTimes[i])
		}
	}
	if got := h.out.String(); !strings.Contains(got, "got interrupt") || !strings.Contains(got, "got terminated") {
		t.Errorf("the child reported %q, want both signals", got)
	}
}

func TestAChildThatExitsOnTheGracefulSignalEndsTheStop(t *testing.T) {
	h := start(t, nil, "interrupt")
	h.line(h.out, "ready")
	h.proc.Stop()
	exit := h.wait()
	if exit.Code != 0 || exit.Signal != 0 {
		t.Errorf("exit = %+v, want a normal exit with code 0", exit)
	}
	wantActions(t, exit.Stages, ActionInterrupt)
	if !strings.Contains(h.out.String(), "interrupted\n") {
		t.Errorf("the output written during the interrupt, %q, was not delivered", h.out.String())
	}
}

func TestWithoutAnInterruptSignalTheStopStartsWithTerminate(t *testing.T) {
	h := start(t, func(s *Spec) { s.Interrupt = 0 }, "interrupt") // SIGINT would be handled; SIGTERM is not
	h.line(h.out, "ready")
	h.proc.Stop()
	exit := h.wait()
	wantActions(t, exit.Stages, ActionTerminate)
	if exit.Signal != syscall.SIGTERM || exit.Code != -1 {
		t.Errorf("exit = %+v, want SIGTERM and code -1", exit)
	}
	if strings.Contains(h.out.String(), "interrupted") {
		t.Error("the child was interrupted although Interrupt is 0")
	}
}

func TestStopFromABlockedStateDoesNotBlock(t *testing.T) {
	h := start(t, nil, "ignore")
	h.line(h.out, "ready")
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		h.proc.Stop()
	}()
	select {
	case <-returned:
	case <-h.ctx.Done():
		t.Fatal("Stop blocked")
	}
}

// A grandchild in the leader's group holds a lock. It is gone, and the lock
// free, when Wait returns, whether the leader was stopped or ended on its own.
func TestTheProcessGroupIsGoneAfterWait(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		lock := filepath.Join(t.TempDir(), "lock")
		h := start(t, nil, "spawn", lock)
		h.line(h.out, "ready")
		if !lockHeld(t, lock) {
			t.Fatal("the grandchild does not hold the lock before the stop")
		}

		h.proc.Stop()
		h.waitGrace()
		h.clock.Advance(grace)
		h.waitGrace()
		h.clock.Advance(grace)
		exit := h.wait()
		if exit.Signal != syscall.SIGKILL {
			t.Errorf("exit = %+v, want SIGKILL", exit)
		}
		got := actions(exit.Stages)
		if len(got) < 3 || !slices.Equal(got[:3], []Action{ActionInterrupt, ActionTerminate, ActionKill}) ||
			(len(got) == 4 && got[3] != ActionCleanup) || len(got) > 4 {
			t.Errorf("stages = %v, want interrupt, terminate, kill and at most one cleanup", got)
		}
		if lockHeld(t, lock) {
			t.Error("the grandchild still holds the lock after Wait returned")
		}
	})

	t.Run("exited on its own", func(t *testing.T) {
		lock := filepath.Join(t.TempDir(), "lock")
		h := start(t, nil, "spawn-exit", lock)
		exit := h.wait()
		if exit.Code != 0 || exit.Signal != 0 {
			t.Errorf("exit = %+v, want a normal exit", exit)
		}
		wantActions(t, exit.Stages, ActionCleanup)
		if exit.Stages[0].Signal != syscall.SIGKILL {
			t.Errorf("cleanup signal = %v, want SIGKILL", exit.Stages[0].Signal)
		}
		if lockHeld(t, lock) {
			t.Error("the grandchild still holds the lock after Wait returned")
		}
	})
}

// killEscaped kills a grandchild that left the process group. It is not ours to
// wait for, because it belongs to init now, so the PID is checked to still name
// a child of this test before it is signalled.
func killEscaped(pid int) {
	if cmdline, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline"); err == nil && bytes.Contains(cmdline, []byte(childName)) {
		syscall.Kill(pid, syscall.SIGKILL) //nolint:errcheck // cleanup: the process may be gone already (ESRCH)
	}
}

func TestADescendantOutsideTheGroupDoesNotHangWait(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "lock")
	h := start(t, nil, "escape", lock)
	// The leader reports the grandchild's PID, and the grandchild reports on the
	// same pipe that it holds the lock. The two lines come in either order.
	var pid int
	for seen := 0; seen < 2; seen++ {
		l := h.line(h.out, "")
		switch fields := strings.Fields(l); {
		case l == "locked":
		case len(fields) == 2 && fields[0] == "ready":
			var err error
			if pid, err = strconv.Atoi(fields[1]); err != nil {
				t.Fatalf("ready line %q: %v", l, err)
			}
			t.Cleanup(func() { killEscaped(pid) })
		default:
			t.Fatalf("unexpected line %q", l)
		}
	}
	if pid == 0 {
		t.Fatalf("no ready line with the PID of the grandchild; got %q", h.out.String())
	}
	// The leader has exited by itself; the supervisor now waits one grace
	// period for end of file, which the grandchild prevents.
	h.waitGrace()
	select {
	case <-h.proc.Done():
		t.Fatal("Wait returned before the grace period for the pipes had passed")
	default:
	}
	h.clock.Advance(grace)
	exit := h.wait()
	if !exit.PipesHeldOpen {
		t.Errorf("exit = %+v, want PipesHeldOpen", exit)
	}
	if exit.Code != 0 {
		t.Errorf("exit code = %d, want 0", exit.Code)
	}
	if !lockHeld(t, lock) {
		t.Error("the escaped grandchild lost its lock: it should be outside the group and still alive")
	}
	wantActions(t, exit.Stages) // the grandchild is no member of the group, so nothing was cleaned up
}

func TestFloodOnBothStreamsIsDrainedWithoutDeadlock(t *testing.T) {
	const size = 16 << 20
	var outBytes, errBytes int
	check := func(counter *int, name string) io.Writer {
		return writerFunc(func(p []byte) (int, error) {
			for i, b := range p {
				if b != patternAt(*counter+i) {
					return 0, fmt.Errorf("%s: byte %d is %d, want %d", name, *counter+i, b, patternAt(*counter+i))
				}
			}
			*counter += len(p)
			return len(p), nil
		})
	}
	h := start(t, func(s *Spec) {
		s.Stdout, s.Stderr = check(&outBytes, "stdout"), check(&errBytes, "stderr")
	}, "flood", strconv.Itoa(size))
	if exit := h.wait(); exit.Code != 0 || exit.PipesHeldOpen {
		t.Fatalf("exit = %+v", exit)
	}
	if outBytes != size || errBytes != size {
		t.Errorf("delivered %d bytes of stdout and %d of stderr, want %d of each, in order and intact", outBytes, errBytes, size)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestASinkThatFailsDoesNotStopTheDraining(t *testing.T) {
	const size = 4 << 20
	var calls int
	failing := writerFunc(func(p []byte) (int, error) {
		calls++
		return 0, errors.New("the sink is broken")
	})
	h := start(t, func(s *Spec) { s.Stdout = failing }, "flood", strconv.Itoa(size))
	exit := h.wait() // the child would block on a full pipe if the draining stopped
	if exit.Code != 0 {
		t.Errorf("exit = %+v, want code 0", exit)
	}
	if calls != 1 {
		t.Errorf("the failing sink was called %d times, want 1: the supervisor stops writing to a sink that failed", calls)
	}
	if got := h.errs.String(); len(got) != size {
		t.Errorf("the other stream delivered %d bytes, want %d", len(got), size)
	}
}

func TestStartRefusesWhatCannotRun(t *testing.T) {
	good := Spec{Path: childPath(t), Args: []string{"exit", "0"}, Grace: time.Second}

	missing := good
	missing.Path = filepath.Join(t.TempDir(), "no-such-executable")
	if p, err := Start(missing); err == nil || p != nil {
		t.Errorf("a missing executable started: %v", err)
	}
	lookup := good
	lookup.Path = "process-test-no-such-command"
	if p, err := Start(lookup); err == nil || p != nil {
		t.Errorf("a command that is not on the PATH started: %v", err)
	}
	badDir := good
	badDir.Dir = filepath.Join(t.TempDir(), "no-such-directory")
	if p, err := Start(badDir); err == nil || p != nil {
		t.Errorf("a missing working directory started: %v", err)
	}

	for name, mutate := range map[string]func(*Spec){
		"no path":       func(s *Spec) { s.Path = "" },
		"zero grace":    func(s *Spec) { s.Grace = 0 },
		"negative":      func(s *Spec) { s.Grace = -time.Second },
		"bad interrupt": func(s *Spec) { s.Interrupt = -1 },
	} {
		s := good
		mutate(&s)
		if _, err := Start(s); !errors.Is(err, ErrInvalidSpec) {
			t.Errorf("%s: err = %v, want ErrInvalidSpec", name, err)
		}
	}
}

func TestStopTwiceStopAfterTheEndAndWaitTwice(t *testing.T) {
	// Stop after the end has no effect.
	h := start(t, nil, "exit", "0")
	first := h.wait()
	h.proc.Stop()
	h.proc.Stop()
	second := h.proc.Wait()
	if first.Code != 0 || !slices.Equal(actions(first.Stages), actions(second.Stages)) || first.Code != second.Code {
		t.Errorf("Wait returned %+v and then %+v", first, second)
	}
	wantActions(t, second.Stages)
	for name, ch := range map[string]<-chan struct{}{"Exited": h.proc.Exited(), "Done": h.proc.Done()} {
		select {
		case <-ch:
		default:
			t.Errorf("%s is not closed after Wait returned", name)
		}
	}

	// Wait may be called from several goroutines at once and returns the same
	// Exit; a copy, so a caller cannot change what the next one sees.
	h = start(t, nil, "interrupt")
	h.line(h.out, "ready")
	h.proc.Stop()
	h.proc.Stop() // the second call neither sends a second signal nor adds a stage
	results := make(chan Exit, 3)
	for range 3 {
		go func() { results <- h.proc.Wait() }()
	}
	var exits []Exit
	for range 3 {
		select {
		case e := <-results:
			exits = append(exits, e)
		case <-h.ctx.Done():
			t.Fatal("Wait did not return")
		}
	}
	for _, e := range exits {
		wantActions(t, e.Stages, ActionInterrupt)
		if e.Code != 0 {
			t.Errorf("exit = %+v", e)
		}
	}
	exits[0].Stages[0].Action = "changed"
	if h.proc.Wait().Stages[0].Action != ActionInterrupt {
		t.Error("a caller changed the stages that Wait returns to the next caller")
	}
}

func TestStopAfterTheEndRegistersNoTimer(t *testing.T) {
	h := start(t, nil, "interrupt")
	h.line(h.out, "ready")
	h.proc.Stop()
	h.wait()
	pending := h.clock.Pending()
	h.proc.Stop()
	if got := h.clock.Pending(); got != pending {
		t.Errorf("Stop after the end registered a timer: %d pending, was %d", got, pending)
	}
}

// The tie rule: a process that ended on its own before the stop began has no stop
// cause, so the stop sends nothing and records no stage, also when the goroutine
// that observes the end has not noticed it yet. The Process is built by hand, so
// that no supervisor goroutine runs: the leader is a zombie that nobody reaped and
// p.exited is still open, which is the state of the race. waitid with WNOWAIT in
// the test waits for the exit without reaping, so the test depends on no timing.
func TestStopOnALeaderThatEndedButWasNotObservedSendsNoSignal(t *testing.T) {
	cmd := exec.Command(childPath(t), "exit", "0")
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := false
	reap := func() {
		if !reaped {
			reaped = true
			_ = cmd.Wait()
		}
	}
	t.Cleanup(func() {
		if !reaped {
			// The unreaped leader keeps the group ID from being reused, so the
			// group can be addressed safely; it matters only if the test failed
			// before the child ended.
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) //nolint:errcheck // cleanup: the group may be gone already (ESRCH)
			reap()
		}
	})
	waitExit(cmd.Process.Pid) // the leader is now a zombie

	clock := fakeclock.New(epoch)
	p := &Process{
		spec:   Spec{Path: cmd.Path, Interrupt: syscall.SIGINT, Grace: grace, Clock: clock},
		clock:  clock,
		cmd:    cmd,
		pid:    cmd.Process.Pid,
		exited: make(chan struct{}),
		done:   make(chan struct{}),
	}
	select {
	case <-p.exited:
		t.Fatal("the test is wrong: the leader was observed")
	default:
	}
	if !leaderEnded(p.pid) {
		t.Fatal("leaderEnded reports a zombie leader as running")
	}
	// Asking does not reap: the zombie is still there to ask again.
	if !leaderEnded(p.pid) {
		t.Fatal("leaderEnded reaped the leader")
	}

	// A signal to a zombie would succeed, so only the check can stop it.
	for _, st := range []struct {
		action Action
		sig    syscall.Signal
		group  bool
	}{
		{ActionInterrupt, syscall.SIGINT, false},
		{ActionTerminate, syscall.SIGTERM, true},
		{ActionKill, syscall.SIGKILL, true},
	} {
		if !p.send(st.action, st.sig, st.group) {
			t.Errorf("send(%s) went on: the ended leader was treated as running", st.action)
		}
	}
	// runStop is what Stop runs. It must end at once, with no stage and no grace
	// timer. A runStop that went on would register a grace timer and wait for it,
	// so the test waits for either end and neither depends on time.
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		p.runStop()
	}()
	timerCtx, cancelTimer := context.WithCancel(t.Context())
	defer cancelTimer()
	timerSeen := make(chan struct{})
	go func() {
		if clock.WaitForTimers(timerCtx, 1) == nil {
			close(timerSeen)
		}
	}()
	select {
	case <-stopped:
	case <-timerSeen:
		close(p.exited) // lets the stop that went on end, so that nothing is left behind
		<-stopped
		t.Error("the stop waited for a grace period after a leader that had ended")
	}
	if len(p.stages) != 0 {
		t.Errorf("stages = %v, want none for a leader that ended on its own", actions(p.stages))
	}

	// After the reaping the answer is the same, through ECHILD.
	reap()
	if !leaderEnded(p.pid) {
		t.Error("leaderEnded reports a reaped leader as running")
	}
	if !p.send(ActionKill, syscall.SIGKILL, true) || len(p.stages) != 0 {
		t.Errorf("send after the reaping went on or recorded a stage: %v", actions(p.stages))
	}
}

// A leader that still runs is reported as running, and the signal reaches it.
func TestStopStillSignalsARunningLeader(t *testing.T) {
	h := start(t, nil, "interrupt")
	h.line(h.out, "ready")
	if leaderEnded(h.proc.PID()) {
		t.Error("leaderEnded reports a running leader as ended")
	}
	h.proc.Stop()
	got := h.wait()
	if got.Code != 0 {
		t.Errorf("exit = %+v", got)
	}
	wantActions(t, got.Stages, ActionInterrupt)
}

func TestParseStat(t *testing.T) {
	for _, tt := range []struct {
		name, stat string
		state      string
		pgrp       int
		ok         bool
	}{
		{"plain", "4242 (child) S 1 4242 4242 0 -1 4194560 ", "S", 4242, true},
		{"zombie", "4242 (child) Z 1 77 4242 0 -1 ", "Z", 77, true},
		{"spaces in the name", "4242 (my child) R 1 88 4242 0 ", "R", 88, true},
		{"parentheses in the name", "4242 (a) Z 1 5 (b) S 1 99 4242 0 ", "S", 99, true},
		{"fake fields in the name", "4242 () Z 1 5 () D 1 66 0 ", "D", 66, true},
		{"empty", "", "", 0, false},
		{"no parenthesis", "4242 child S 1 4242", "", 0, false},
		{"truncated", "4242 (child) S 1", "", 0, false},
		{"group is not a number", "4242 (child) S 1 x 4242", "", 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state, pgrp, ok := parseStat(tt.stat)
			if state != tt.state || pgrp != tt.pgrp || ok != tt.ok {
				t.Errorf("parseStat(%q) = %q, %d, %v, want %q, %d, %v", tt.stat, state, pgrp, ok, tt.state, tt.pgrp, tt.ok)
			}
		})
	}
}

func TestGroupMembersOfAGroupWithoutMembers(t *testing.T) {
	// No process holds a group ID above the kernel's PID limit.
	if live, known := groupMembers(1 << 22); known && live != 0 {
		t.Errorf("groupMembers(unused ID) = %d, want 0", live)
	}
}
