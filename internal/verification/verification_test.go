package verification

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

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/runtime/process"
	"github.com/shutx-net/bellona/internal/testutil/fakeclock"
)

// helperEnv names the variable that turns the test binary into a helper
// process: its value is the mode. The binary is the command that the tests run,
// so the variable is part of the Env of each Spec, and a test of the environment
// sees it among the variables.
const helperEnv = "BELLONA_VERIFICATION_HELPER"

// childLifetime is how long a blocking mode lives at most. It is a safety net
// that keeps a failing test from leaking a process, not a test timeout.
const childLifetime = 60 * time.Second

// safety only turns a hang into a failure; no test waits for it on the success
// path.
const safety = 30 * time.Second

// The durations of the specs below run on the fake clock. They differ, so that a
// test waits for exactly one kind of timer.
const (
	commandTimeout = time.Minute
	grace          = 10 * time.Second
)

var epoch = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		// syscall.Exit skips the exit hooks. Under -race, os.Exit would make the
		// race runtime sleep for a second before the helper ends.
		syscall.Exit(runHelper(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// The helper modes
// ---------------------------------------------------------------------------

func say(w io.Writer, format string, args ...any) {
	fmt.Fprintf(w, format+"\n", args...) //nolint:errcheck // a failed write surfaces as a failed assertion in the test that compares the helper's output
}

// announce tells the test that the helper has installed its signal handling.
func announce() { say(os.Stderr, "ready %d", os.Getpid()) }

// linger blocks until the lifetime ends and returns the exit code of a helper
// that nobody stopped.
func linger() int {
	time.Sleep(childLifetime)
	return 99
}

func runHelper(mode string, args []string) int {
	name, arg, _ := strings.Cut(mode, ":")
	switch name {
	case "exit":
		n, _ := strconv.Atoi(arg)
		return n
	case "print":
		say(os.Stdout, "out 1")
		say(os.Stderr, "err 1")
		say(os.Stdout, "out 2")
		return 0
	case "stdin":
		n, _ := io.Copy(io.Discard, os.Stdin)
		say(os.Stdout, "stdin %d", n)
		return 0
	case "pwd":
		wd, err := os.Getwd()
		if err != nil {
			return 2
		}
		say(os.Stdout, "%s", wd)
		return 0
	case "env":
		var names []string
		for _, kv := range os.Environ() {
			name, _, _ := strings.Cut(kv, "=")
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			say(os.Stdout, "%s", name)
		}
		return 0
	case "args":
		for _, a := range args {
			say(os.Stdout, "%s", strconv.Quote(a))
		}
		return 0
	case "touch":
		if err := os.WriteFile(arg, nil, 0o600); err != nil {
			return 2
		}
		return 0
	case "selfkill":
		n, _ := strconv.Atoi(arg)
		if err := syscall.Kill(os.Getpid(), syscall.Signal(n)); err != nil {
			return 2
		}
		return linger()
	case "handle":
		// Handles SIGINT, reports it and exits with the given code.
		n, _ := strconv.Atoi(arg)
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT)
		announce()
		select {
		case sig := <-ch:
			say(os.Stdout, "got %s", sig)
			return n
		case <-time.After(childLifetime):
			return 99
		}
	case "stubborn":
		// Reports SIGINT and SIGTERM and never ends on them: only SIGKILL stops it.
		ch := make(chan os.Signal, 8)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			for sig := range ch {
				say(os.Stdout, "got %s", sig)
			}
		}()
		announce()
		return linger()
	case "escape":
		// A descendant that leaves the process group and keeps the output open.
		exe, err := os.Executable()
		if err != nil {
			return 2
		}
		grandchild := exec.Command(exe)
		grandchild.Env = []string{helperEnv + "=linger"}
		grandchild.Stdout, grandchild.Stderr = os.Stdout, os.Stderr
		grandchild.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := grandchild.Start(); err != nil {
			return 2
		}
		say(os.Stderr, "ready %d", grandchild.Process.Pid)
		return 0
	case "linger":
		return linger()
	}
	return 2
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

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

// harness runs commands on a fake clock with line-watching sinks.
type harness struct {
	t     *testing.T
	clock *fakeclock.Clock
	out   *sink
	errs  *sink
	ctx   context.Context // ends with the test or after safety
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), safety)
	t.Cleanup(cancel)
	return &harness{t: t, clock: fakeclock.New(epoch), out: newSink(), errs: newSink(), ctx: ctx}
}

// spec returns a Spec that runs the helper in the given mode in a fresh
// directory, with the fake clock and the line-watching sinks.
func (h *harness) spec(mode string, args ...string) Spec {
	h.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		h.t.Fatal(err)
	}
	return Spec{
		Argv:    append([]string{exe}, args...),
		Dir:     h.t.TempDir(),
		Env:     []string{helperEnv + "=" + mode},
		Timeout: commandTimeout,
		Grace:   grace,
		Stdout:  h.out,
		Stderr:  h.errs,
		Clock:   h.clock,
	}
}

// start runs the Spec in a goroutine and returns the channel of its Result.
func (h *harness) start(ctx context.Context, s Spec) <-chan Result {
	ch := make(chan Result, 1)
	go func() { ch <- Run(ctx, s) }()
	return ch
}

// result waits for the Result of a started run.
func (h *harness) result(ch <-chan Result) Result {
	h.t.Helper()
	select {
	case r := <-ch:
		return r
	case <-h.ctx.Done():
		h.t.Fatal("Run did not return")
		return Result{}
	}
}

// run runs the Spec and waits for its Result.
func (h *harness) run(s Spec) Result {
	h.t.Helper()
	return h.result(h.start(h.ctx, s))
}

// line waits for a line of s that starts with prefix and returns it, discarding
// the lines before it.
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

// announced waits for the "ready <pid>" line that the helper writes to stderr
// once it handles signals, and returns the PID.
func (h *harness) announced() int {
	h.t.Helper()
	line := h.line(h.errs, "ready ")
	pid, err := strconv.Atoi(strings.TrimPrefix(line, "ready "))
	if err != nil {
		h.t.Fatalf("the helper announced %q: %v", line, err)
	}
	return pid
}

// armed waits until Run has started the command and armed its timeout, so that
// a test may advance the clock: the start time is taken before the timer.
func (h *harness) armed() {
	h.t.Helper()
	if err := h.clock.WaitForDuration(h.ctx, commandTimeout); err != nil {
		h.t.Fatalf("Run armed no timeout: %v", err)
	}
}

// graceTimer waits until the supervisor has registered a grace timer.
func (h *harness) graceTimer() {
	h.t.Helper()
	if err := h.clock.WaitForDuration(h.ctx, grace); err != nil {
		h.t.Fatalf("the supervisor registered no grace timer: %v", err)
	}
}

// reaped reports whether the process pid is gone: a process that has ended but
// has not been reaped is a zombie and still answers a signal.
func reaped(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

func wantTimes(t *testing.T, r Result, start, end time.Time) {
	t.Helper()
	if !r.StartedAt.Equal(start) || !r.EndedAt.Equal(end) {
		t.Errorf("StartedAt %v and EndedAt %v, want %v and %v", r.StartedAt, r.EndedAt, start, end)
	}
}

// ---------------------------------------------------------------------------
// Commands that end by themselves
// ---------------------------------------------------------------------------

func TestExitedReportsTheExitCode(t *testing.T) {
	for _, code := range []int{0, 1, 7, 255} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			h := newHarness(t)
			r := h.run(h.spec("exit:" + strconv.Itoa(code)))
			if r.Outcome != OutcomeExited || r.ExitCode != code || r.Signal != "" || r.Detail != "" || r.PipesHeldOpen {
				t.Errorf("result = %+v, want exited with code %d", r, code)
			}
			if r.Passed() != (code == 0) {
				t.Errorf("Passed() = %v for exit code %d", r.Passed(), code)
			}
			wantTimes(t, r, epoch, epoch)
		})
	}
}

func TestOutputReachesTheSinks(t *testing.T) {
	h := newHarness(t)
	r := h.run(h.spec("print"))
	if !r.Passed() {
		t.Fatalf("result = %+v", r)
	}
	if got := h.out.String(); got != "out 1\nout 2\n" {
		t.Errorf("stdout = %q", got)
	}
	if got := h.errs.String(); got != "err 1\n" {
		t.Errorf("stderr = %q", got)
	}

	// Nil sinks discard the output.
	s := h.spec("print")
	s.Stdout, s.Stderr = nil, nil
	if r := h.run(s); !r.Passed() {
		t.Errorf("without sinks: result = %+v", r)
	}
}

func TestTheCommandSeesNoInput(t *testing.T) {
	h := newHarness(t)
	if r := h.run(h.spec("stdin")); !r.Passed() {
		t.Fatalf("result = %+v", r)
	}
	if got := h.out.String(); got != "stdin 0\n" {
		t.Errorf("the command read %q from its input, want 0 bytes", got)
	}
}

func TestTheCommandRunsInDir(t *testing.T) {
	h := newHarness(t)
	s := h.spec("pwd")
	if r := h.run(s); !r.Passed() {
		t.Fatalf("result = %+v", r)
	}
	got, err := filepath.EvalSymlinks(strings.TrimSpace(h.out.String()))
	if err != nil {
		t.Fatalf("the command printed %q: %v", h.out.String(), err)
	}
	want, err := filepath.EvalSymlinks(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("working directory = %q, want %q", got, want)
	}
}

func TestARelativeExecutableIsEvaluatedRelativeToDir(t *testing.T) {
	h := newHarness(t)
	s := h.spec("touch:marker")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(s.Dir, "tool")); err != nil {
		t.Fatal(err)
	}
	s.Argv = []string{"./tool"}
	if r := h.run(s); !r.Passed() {
		t.Fatalf("result = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "marker")); err != nil {
		t.Errorf("the command that Dir holds did not run in Dir: %v", err)
	}
}

func TestArgvIsPassedWithoutAShell(t *testing.T) {
	h := newHarness(t)
	args := []string{"a b", "; touch pwned", "$HOME", "*", "", `"quoted"`, "line 1\nline 2", "$(touch pwned)"}
	s := h.spec("args", args...)
	if r := h.run(s); !r.Passed() {
		t.Fatalf("result = %+v", r)
	}
	var want strings.Builder
	for _, a := range args {
		want.WriteString(strconv.Quote(a) + "\n")
	}
	if got := h.out.String(); got != want.String() {
		t.Errorf("the command received\n%s\nwant\n%s", got, want.String())
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "pwned")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a shell ran an argument: stat of the marker file gave %v", err)
	}
}

func TestEnvironmentIsExactlyTheFilteredEnv(t *testing.T) {
	// What the test process has does not reach the command.
	t.Setenv("BELLONA_VERIFICATION_PARENT_ONLY", "must not reach the command")
	t.Setenv("GIT_DIR", "/parent/git-dir")

	h := newHarness(t)
	s := h.spec("env")
	s.Env = append(s.Env,
		"ZETA=1", "GIT_DIR=/a", "GIT_WORK_TREE=/b", "GIT_INDEX_FILE=/c", "GIT_OBJECT_DIRECTORY=/d",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=/e", "GIT_COMMON_DIR=/f", "GIT_NAMESPACE=g", "GIT_PREFIX=h/",
		"GIT_AUTHOR_NAME=kept", "ALPHA=2")
	if r := h.run(s); !r.Passed() {
		t.Fatalf("result = %+v", r)
	}
	if got, want := h.out.String(), "ALPHA\nBELLONA_VERIFICATION_HELPER\nGIT_AUTHOR_NAME\nZETA\n"; got != want {
		t.Errorf("the command saw the variables %q, want %q", got, want)
	}
}

func TestSignaledByAnotherParty(t *testing.T) {
	for _, tc := range []struct {
		signal syscall.Signal
		name   string
	}{
		{syscall.SIGKILL, "SIGKILL"},
		{syscall.SIGTERM, "SIGTERM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			r := h.run(h.spec("selfkill:" + strconv.Itoa(int(tc.signal))))
			if r.Outcome != OutcomeSignaled || r.Signal != tc.name || r.ExitCode != -1 || r.Passed() {
				t.Errorf("result = %+v, want signaled by %s without an exit code", r, tc.name)
			}
			wantTimes(t, r, epoch, epoch)
		})
	}
}

func TestTheRealClockIsTheDefault(t *testing.T) {
	h := newHarness(t)
	s := h.spec("exit:0")
	s.Clock = nil
	before := time.Now()
	r := h.run(s)
	after := time.Now()
	if !r.Passed() {
		t.Fatalf("result = %+v", r)
	}
	if r.StartedAt.Before(before) || r.EndedAt.Before(r.StartedAt) || r.EndedAt.After(after) {
		t.Errorf("StartedAt %v and EndedAt %v are not within [%v, %v]", r.StartedAt, r.EndedAt, before, after)
	}
}

// ---------------------------------------------------------------------------
// Commands that are stopped
// ---------------------------------------------------------------------------

func TestTimedOut(t *testing.T) {
	// A command that exits on the interrupt of the stop, with any code, was
	// stopped: it is timed out and never passes.
	for _, code := range []int{0, 3} {
		t.Run("exit "+strconv.Itoa(code), func(t *testing.T) {
			h := newHarness(t)
			done := h.start(h.ctx, h.spec("handle:"+strconv.Itoa(code)))
			pid := h.announced()
			h.armed()
			select {
			case <-done:
				t.Fatal("Run returned before the timeout")
			default:
			}
			h.clock.Advance(commandTimeout)
			r := h.result(done)
			if r.Outcome != OutcomeTimedOut || r.ExitCode != code || r.Signal != "" || r.Passed() {
				t.Errorf("result = %+v, want timed out with exit code %d", r, code)
			}
			wantTimes(t, r, epoch, epoch.Add(commandTimeout))
			if !strings.Contains(h.out.String(), "got interrupt\n") {
				t.Errorf("the command was not interrupted: stdout %q", h.out.String())
			}
			if !reaped(pid) {
				t.Errorf("process %d was not reaped when Run returned", pid)
			}
		})
	}
}

func TestAStopIsStaged(t *testing.T) {
	h := newHarness(t)
	done := h.start(h.ctx, h.spec("stubborn"))
	pid := h.announced()
	h.armed()

	h.clock.Advance(commandTimeout)
	h.line(h.out, "got interrupt")
	h.graceTimer()
	select {
	case <-done:
		t.Fatal("Run returned before the first grace period ended")
	default:
	}

	h.clock.Advance(grace)
	h.line(h.out, "got terminated")
	h.graceTimer()
	select {
	case <-done:
		t.Fatal("Run returned before the second grace period ended")
	default:
	}

	h.clock.Advance(grace)
	r := h.result(done)
	if r.Outcome != OutcomeTimedOut || r.Signal != "SIGKILL" || r.ExitCode != -1 || r.Passed() {
		t.Errorf("result = %+v, want timed out and ended by SIGKILL", r)
	}
	wantTimes(t, r, epoch, epoch.Add(commandTimeout+2*grace))
	if !reaped(pid) {
		t.Errorf("process %d was not reaped when Run returned", pid)
	}
}

func TestADeadlineCutsTheCommand(t *testing.T) {
	const limit = 30 * time.Second // shorter than the timeout, so that the deadline comes first
	h := newHarness(t)
	done := h.start(h.ctx, func() Spec {
		s := h.spec("handle:0")
		s.Deadline = h.clock.After(limit)
		return s
	}())
	h.announced()
	h.armed()
	h.clock.Advance(limit)
	r := h.result(done)
	if r.Outcome != OutcomeCut || r.ExitCode != 0 || r.Passed() {
		t.Errorf("result = %+v, want cut", r)
	}
	wantTimes(t, r, epoch, epoch.Add(limit))
}

func TestACancelledContextStopsTheCommand(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	done := h.start(ctx, h.spec("handle:3"))
	pid := h.announced()
	cancel()
	r := h.result(done)
	if r.Outcome != OutcomeCancelled || r.ExitCode != 3 || r.Passed() {
		t.Errorf("result = %+v, want cancelled", r)
	}
	wantTimes(t, r, epoch, epoch)
	if !reaped(pid) {
		t.Errorf("process %d was not reaped when Run returned", pid)
	}
}

func TestADeadlineThatIsClosedCutsTheCommand(t *testing.T) {
	h := newHarness(t)
	deadline := make(chan time.Time)
	s := h.spec("handle:0")
	s.Deadline = deadline
	done := h.start(h.ctx, s)
	h.announced()
	close(deadline)
	if r := h.result(done); r.Outcome != OutcomeCut {
		t.Errorf("result = %+v, want cut", r)
	}
}

func TestStopCauseOrdersTheCausesThatAreReadyTogether(t *testing.T) {
	fired := func() <-chan time.Time {
		c := make(chan time.Time)
		close(c)
		return c
	}
	idle := func() <-chan time.Time { return make(chan time.Time) }
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	live := t.Context()

	for _, tc := range []struct {
		name              string
		ctx               context.Context
		deadline, timeout <-chan time.Time
		noticed, want     Outcome
	}{
		{"all ready, the timeout noticed first", cancelled, fired(), fired(), OutcomeTimedOut, OutcomeCancelled},
		{"all ready, the deadline noticed first", cancelled, fired(), fired(), OutcomeCut, OutcomeCancelled},
		{"deadline and timeout ready", live, fired(), fired(), OutcomeTimedOut, OutcomeCut},
		{"timeout alone", live, idle(), fired(), OutcomeTimedOut, OutcomeTimedOut},
		{"no deadline", live, nil, fired(), OutcomeTimedOut, OutcomeTimedOut},
		{"context alone", cancelled, idle(), idle(), OutcomeCancelled, OutcomeCancelled},
		{"deadline alone", live, fired(), idle(), OutcomeCut, OutcomeCut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stopCause(tc.ctx, tc.deadline, tc.timeout, tc.noticed); got != tc.want {
				t.Errorf("stopCause = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOutcomeOfAStopCountsOnlyWhenASignalWasSent(t *testing.T) {
	stage := func(a process.Action) process.Stage { return process.Stage{Action: a} }
	for _, tc := range []struct {
		name  string
		cause Outcome
		exit  process.Exit
		want  Outcome
	}{
		{"no cause, exit 0", "", process.Exit{Code: 0}, OutcomeExited},
		{"no cause, exit 5", "", process.Exit{Code: 5}, OutcomeExited},
		{"no cause, killed", "", process.Exit{Code: -1, Signal: syscall.SIGKILL}, OutcomeSignaled},
		{"the exit status is unknown", "", process.Exit{Code: -1}, OutcomeSignaled},
		{"a cause after the command ended by itself", OutcomeTimedOut, process.Exit{Code: 0}, OutcomeExited},
		{"a cause after the command was killed by another", OutcomeCut, process.Exit{Code: -1, Signal: syscall.SIGSEGV}, OutcomeSignaled},
		{"the cleanup of the group is no stop", OutcomeCancelled, process.Exit{Code: 0, Stages: []process.Stage{stage(process.ActionCleanup)}}, OutcomeExited},
		{"interrupt, then exit 0", OutcomeCut, process.Exit{Code: 0, Stages: []process.Stage{stage(process.ActionInterrupt)}}, OutcomeCut},
		{
			"every stage", OutcomeCancelled,
			process.Exit{Code: -1, Signal: syscall.SIGKILL, Stages: []process.Stage{
				stage(process.ActionInterrupt), stage(process.ActionTerminate), stage(process.ActionKill), stage(process.ActionCleanup),
			}},
			OutcomeCancelled,
		},
		{"terminate only", OutcomeTimedOut, process.Exit{Code: -1, Signal: syscall.SIGTERM, Stages: []process.Stage{stage(process.ActionTerminate)}}, OutcomeTimedOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := outcomeOf(tc.cause, tc.exit); got != tc.want {
				t.Errorf("outcomeOf = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPipesHeldOpenAreReported(t *testing.T) {
	h := newHarness(t)
	done := h.start(h.ctx, h.spec("escape"))
	grandchild := h.announced()
	t.Cleanup(func() {
		syscall.Kill(grandchild, syscall.SIGKILL) //nolint:errcheck // cleanup of the descendant that the test started: it may be gone already (ESRCH)
	})
	// The leader has ended; the supervisor waits one grace period for the output.
	h.graceTimer()
	h.clock.Advance(grace)
	r := h.result(done)
	if r.Outcome != OutcomeExited || r.ExitCode != 0 || !r.PipesHeldOpen || r.Detail == "" {
		t.Errorf("result = %+v, want exited with the pipes held open and a detail", r)
	}
	wantTimes(t, r, epoch, epoch.Add(grace))
}

// ---------------------------------------------------------------------------
// Commands that are not started
// ---------------------------------------------------------------------------

func TestNotStarted(t *testing.T) {
	notExecutable := filepath.Join(t.TempDir(), "not-executable")
	if err := os.WriteFile(notExecutable, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*Spec)
	}{
		{"absolute path that does not exist", func(s *Spec) { s.Argv = []string{filepath.Join(t.TempDir(), "missing")} }},
		{"name that is not on the PATH", func(s *Spec) { s.Argv = []string{"bellona-no-such-command-anywhere"} }},
		{"relative path that does not exist in Dir", func(s *Spec) { s.Argv = []string{"./missing.sh"} }},
		{"file that is not executable", func(s *Spec) { s.Argv = []string{notExecutable} }},
		{"directory that does not exist", func(s *Spec) { s.Dir = filepath.Join(t.TempDir(), "missing") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			s := h.spec("exit:0")
			tc.change(&s)
			r := h.run(s)
			if r.Outcome != OutcomeNotStarted || r.ExitCode != -1 || r.Signal != "" || r.Passed() {
				t.Errorf("result = %+v, want not started", r)
			}
			if !strings.HasPrefix(r.Detail, "the command could not be started: ") {
				t.Errorf("Detail = %q, want the reason", r.Detail)
			}
			if !r.StartedAt.IsZero() || !r.EndedAt.IsZero() {
				t.Errorf("a command that was not started has times: %v, %v", r.StartedAt, r.EndedAt)
			}
		})
	}
}

func TestAnInvalidSpecStartsNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Spec)
		detail string
	}{
		{"no argument vector", func(s *Spec) { s.Argv = nil }, "argument vector is empty"},
		{"empty argument vector", func(s *Spec) { s.Argv = []string{} }, "argument vector is empty"},
		{"empty executable", func(s *Spec) { s.Argv = []string{""} }, "executable"},
		{"NUL in an argument", func(s *Spec) { s.Argv = append(s.Argv, "a\x00b") }, "NUL"},
		{"no directory", func(s *Spec) { s.Dir = "" }, "working directory is empty"},
		{"relative directory", func(s *Spec) { s.Dir = "worktree" }, "not an absolute path"},
		{"no timeout", func(s *Spec) { s.Timeout = 0 }, "timeout must be positive"},
		{"negative timeout", func(s *Spec) { s.Timeout = -time.Second }, "timeout must be positive"},
		{"no grace period", func(s *Spec) { s.Grace = 0 }, "grace period must be positive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			dir := t.TempDir()
			s := h.spec("touch:marker")
			s.Dir = dir
			tc.change(&s)
			r := h.run(s)
			if r.Outcome != OutcomeNotStarted || r.ExitCode != -1 || r.Passed() {
				t.Errorf("result = %+v, want not started", r)
			}
			if !strings.HasPrefix(r.Detail, "invalid spec: ") || !strings.Contains(r.Detail, tc.detail) {
				t.Errorf("Detail = %q, want an invalid spec that mentions %q", r.Detail, tc.detail)
			}
			if !r.StartedAt.IsZero() || !r.EndedAt.IsZero() {
				t.Errorf("a command that was not started has times: %v, %v", r.StartedAt, r.EndedAt)
			}
			if _, err := os.Stat(filepath.Join(dir, "marker")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the command ran although the Spec is invalid: stat of its marker file gave %v", err)
			}
		})
	}

	// Control: the same Spec without the defect runs and leaves its marker.
	h := newHarness(t)
	s := h.spec("touch:marker")
	if r := h.run(s); !r.Passed() {
		t.Fatalf("control: result = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "marker")); err != nil {
		t.Errorf("control: the command left no marker file: %v", err)
	}
}

func TestNothingStartsWhenAStopIsAlreadyDue(t *testing.T) {
	fired := func() <-chan time.Time {
		c := make(chan time.Time)
		close(c)
		return c
	}
	valued := func() <-chan time.Time {
		c := make(chan time.Time, 1)
		c <- epoch
		return c
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Hour))
	defer cancelExpired()
	withCause, cancelWithCause := context.WithCancelCause(t.Context())
	cancelWithCause(errors.New("run time limit reached"))

	for _, tc := range []struct {
		name     string
		ctx      context.Context
		deadline <-chan time.Time
		want     string // the Detail names this
		absent   string // and not this
	}{
		{"cancelled context", cancelled, nil, "context ended before the command started: context canceled", "deadline was reached"},
		{"context whose deadline passed", expired, nil, "context ended before the command started: context deadline exceeded", "deadline was reached"},
		{"context cancelled with a cause", withCause, nil, "context canceled (run time limit reached)", "deadline was reached"},
		{"closed deadline", t.Context(), fired(), "deadline was reached before the command started", "context"},
		{"deadline with a value", t.Context(), valued(), "deadline was reached before the command started", "context"},
		{"context and deadline: the context is named", cancelled, fired(), "context ended before the command started", "deadline was reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			s := h.spec("touch:marker")
			s.Deadline = tc.deadline
			r := Run(tc.ctx, s)
			if r.Outcome != OutcomeNotStarted || r.ExitCode != -1 || r.Signal != "" || r.Passed() || r.PipesHeldOpen {
				t.Errorf("result = %+v, want not started", r)
			}
			if !strings.Contains(r.Detail, tc.want) || strings.Contains(r.Detail, tc.absent) {
				t.Errorf("Detail = %q, want it to name %q and not %q", r.Detail, tc.want, tc.absent)
			}
			if !r.StartedAt.IsZero() || !r.EndedAt.IsZero() {
				t.Errorf("a command that was not started has times: %v, %v", r.StartedAt, r.EndedAt)
			}
			if _, err := os.Stat(filepath.Join(s.Dir, "marker")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the command ran although a stop was due: stat of its marker file gave %v", err)
			}
		})
	}

	// Control: a context that is not done and a deadline that has not been reached
	// start the command, and the check leaves the deadline alone.
	h := newHarness(t)
	s := h.spec("touch:marker")
	s.Deadline = make(chan time.Time)
	if r := h.run(s); !r.Passed() {
		t.Fatalf("control: result = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, "marker")); err != nil {
		t.Errorf("control: the command left no marker file: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Pure functions
// ---------------------------------------------------------------------------

func TestFilterEnv(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      []string
		expected []string
	}{
		{"nil", nil, []string{}},
		{"empty", []string{}, []string{}},
		{"nothing to remove", []string{"PATH=/bin", "HOME=/home/a"}, []string{"PATH=/bin", "HOME=/home/a"}},
		{
			"every location variable",
			[]string{
				"GIT_DIR=/a", "GIT_WORK_TREE=/b", "GIT_INDEX_FILE=/c", "GIT_OBJECT_DIRECTORY=/d",
				"GIT_ALTERNATE_OBJECT_DIRECTORIES=/e", "GIT_COMMON_DIR=/f", "GIT_NAMESPACE=g", "GIT_PREFIX=h",
			},
			[]string{},
		},
		{
			"order is kept and other GIT_ variables stay",
			[]string{
				"B=2", "GIT_DIR=/x", "GIT_CONFIG_GLOBAL=/dev/null", "A=1", "GIT_WORK_TREE=/y", "GIT_AUTHOR_NAME=n",
				"GIT_EXEC_PATH=/e", "GIT_TERMINAL_PROMPT=0", "C=3",
			},
			[]string{"B=2", "GIT_CONFIG_GLOBAL=/dev/null", "A=1", "GIT_AUTHOR_NAME=n", "GIT_EXEC_PATH=/e", "GIT_TERMINAL_PROMPT=0", "C=3"},
		},
		{
			"the name is matched exactly",
			[]string{"GIT_DIRX=1", "XGIT_DIR=2", "git_dir=3", "GIT_DIR_EXTRA=4", "GIT_COMMON_DIRS=5", "GIT_PREFIX2=6"},
			[]string{"GIT_DIRX=1", "XGIT_DIR=2", "git_dir=3", "GIT_DIR_EXTRA=4", "GIT_COMMON_DIRS=5", "GIT_PREFIX2=6"},
		},
		{
			"an empty value and a missing value",
			[]string{"GIT_DIR=", "GIT_INDEX_FILE", "A=GIT_DIR=x", "GIT_NAMESPACE=a=b"},
			[]string{"A=GIT_DIR=x"},
		},
		{
			"duplicates are kept as they are",
			[]string{"A=1", "A=2", "GIT_DIR=/x", "GIT_DIR=/y", "A=3"},
			[]string{"A=1", "A=2", "A=3"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := slices.Clone(tc.env)
			got := FilterEnv(tc.env)
			if got == nil || !slices.Equal(got, tc.expected) {
				t.Errorf("FilterEnv(%q) = %q, want %q", tc.env, got, tc.expected)
			}
			if !slices.Equal(tc.env, in) {
				t.Errorf("FilterEnv changed its input: %q, was %q", tc.env, in)
			}
			if len(got) > 0 && len(tc.env) > 0 {
				got[0] = "CHANGED=1"
				if !slices.Equal(tc.env, in) {
					t.Errorf("the result shares memory with the input: %q", tc.env)
				}
			}
		})
	}
}

func TestPassedIsTrueOnlyForExitedWithCodeZero(t *testing.T) {
	for _, tc := range []struct {
		r    Result
		want bool
	}{
		{Result{Outcome: OutcomeExited, ExitCode: 0}, true},
		{Result{Outcome: OutcomeExited, ExitCode: 1}, false},
		{Result{Outcome: OutcomeExited, ExitCode: -1}, false},
		{Result{Outcome: OutcomeSignaled, ExitCode: -1, Signal: "SIGKILL"}, false},
		{Result{Outcome: OutcomeTimedOut, ExitCode: 0}, false},
		{Result{Outcome: OutcomeCut, ExitCode: 0}, false},
		{Result{Outcome: OutcomeCancelled, ExitCode: 0}, false},
		{Result{Outcome: OutcomeNotStarted, ExitCode: 0}, false},
		{Result{}, false},
	} {
		if got := tc.r.Passed(); got != tc.want {
			t.Errorf("%+v.Passed() = %v, want %v", tc.r, got, tc.want)
		}
	}
}

func TestSignalName(t *testing.T) {
	for sig, want := range map[syscall.Signal]string{
		syscall.SIGINT:  "SIGINT",
		syscall.SIGTERM: "SIGTERM",
		syscall.SIGKILL: "SIGKILL",
		syscall.SIGHUP:  "SIGHUP",
		syscall.SIGQUIT: "SIGQUIT",
		syscall.SIGABRT: "SIGABRT",
		syscall.SIGSEGV: "SIGSEGV",
		syscall.SIGPIPE: "SIGPIPE",
		syscall.SIGUSR1: "signal 10",
		64:              "signal 64",
		0:               "signal 0",
	} {
		if got := signalName(sig); got != want {
			t.Errorf("signalName(%d) = %q, want %q", int(sig), got, want)
		}
	}
}

func TestOutcomeValuesAreTheStringsOfArtifactCheckOutcome(t *testing.T) {
	ours := []Outcome{OutcomeExited, OutcomeSignaled, OutcomeTimedOut, OutcomeCut, OutcomeCancelled, OutcomeNotStarted}
	var converted []artifact.CheckOutcome
	for _, o := range ours {
		c := artifact.CheckOutcome(o)
		if !c.Valid() {
			t.Errorf("outcome %q is not an artifact.CheckOutcome", o)
		}
		converted = append(converted, c)
	}
	// No artifact outcome is missing here, and none is listed twice.
	all := artifact.CheckOutcomes()
	if len(converted) != len(all) {
		t.Errorf("%d outcomes here, %d in artifact", len(converted), len(all))
	}
	for _, c := range all {
		if !slices.Contains(converted, c) {
			t.Errorf("artifact.CheckOutcome %q has no Outcome here", c)
		}
	}
}

func TestLimitText(t *testing.T) {
	for _, tc := range []struct {
		name  string
		in    string
		limit int
		want  string
	}{
		{"short", "abc", 10, "abc"},
		{"exact", "abc", 3, "abc"},
		{"cut", "abcdef", 3, "abc"},
		{"cut at a character boundary", "ab\u00e9cd", 3, "ab"}, // the e acute takes bytes 2 and 3
		{"invalid UTF-8 is replaced", "a\xffb", 10, "a\uFFFDb"},
		{"empty", "", 3, ""},
	} {
		if got := limitText(tc.in, tc.limit); got != tc.want {
			t.Errorf("%s: limitText(%q, %d) = %q, want %q", tc.name, tc.in, tc.limit, got, tc.want)
		}
	}
}
