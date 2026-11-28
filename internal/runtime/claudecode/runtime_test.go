package claudecode

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	json "encoding/json/v2"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/runtime/process"
	"github.com/shutx-net/bellona/internal/testutil/claudestub"
	"github.com/shutx-net/bellona/internal/testutil/fakeclock"
)

// TestMain is the whole integration of the stub: a call that is meant for it
// runs through claudestub.Run, and everything else is a test run. A test can make
// the stub fail its version check by leaving a marker file next to its link (see
// versionProbe), which is how the failure paths of Describe are tried without any
// other executable. syscall.Exit skips the exit hooks: under -race, os.Exit(0)
// makes the race runtime sleep for a second before the process ends.
func TestMain(m *testing.M) {
	if code, ok := versionProbe(os.Args[0], os.Args[1:]); ok {
		syscall.Exit(code)
	}
	if code, ok := claudestub.Run(os.Args[0], os.Args[1:], os.Stdin, os.Stdout, os.Stderr); ok {
		syscall.Exit(code)
	}
	os.Exit(m.Run())
}

// probeMarker is the name of the file that makes the stub misbehave when it is
// asked for its version. It sits in the directory of the stub's link, which is
// the temporary directory of claudestub.Install, and holds one of the modes
// below. Only a --version call is affected: an agent run never is.
const probeMarker = "version-probe"

// The modes of the version probe.
const (
	probeFail    = "fail"    // writes to standard error and exits with status 3
	probeGarbage = "garbage" // prints something that is not a version
	probeEmpty   = "empty"   // prints nothing
	probeHang    = "hang"    // does not end until it is killed
)

// probeLifetime keeps a hanging probe that nobody stopped from outliving the
// test run.
const probeLifetime = 60 * time.Second

// versionProbe handles a --version call of the stub when a marker file asks for
// it. It reports false for everything else.
func versionProbe(argv0 string, args []string) (int, bool) {
	if filepath.Base(argv0) != claudestub.ProgramName || len(args) != 1 || args[0] != "--version" {
		return 0, false
	}
	mode, err := os.ReadFile(filepath.Join(filepath.Dir(argv0), probeMarker))
	if err != nil {
		return 0, false
	}
	switch string(mode) {
	case probeFail:
		fmt.Fprintln(os.Stderr, "boom")
		return 3, true
	case probeGarbage:
		fmt.Fprintln(os.Stdout, "hello there, this is not a version") //nolint:errcheck // a failed write surfaces as a failed assertion in the test that reads the probe's output
		return 0, true
	case probeEmpty:
		return 0, true
	case probeHang:
		time.Sleep(probeLifetime)
		return 4, true
	}
	return 0, false
}

// probe makes the version check of the harness's stub behave as the mode says.
func (h *harness) probe(mode string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(h.exe), probeMarker), []byte(mode), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// safety only turns a hang into a failure. No test waits for it on the success
// path, and no test sleeps: each one waits on an event, a record, a line, a timer
// of the fake clock or an exit.
const safety = 30 * time.Second

// The limits of the requests. They differ from each other, so that a test can
// tell the timers apart on the fake clock.
const (
	turnTimeout    = 10 * time.Minute
	startupTimeout = 90 * time.Second
	graceTimeout   = 7 * time.Second
	versionTimeout = 33 * time.Second
)

var epoch = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

// ---------------------------------------------------------------------------
// The harness
// ---------------------------------------------------------------------------

// sink is an output sink that a test can wait on.
type sink struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	wake chan struct{}
}

func newSink() *sink { return &sink{wake: make(chan struct{}, 1)} }

func (s *sink) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.buf.Write(p)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (s *sink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// waitFor blocks until the sink holds substr.
func (s *sink) waitFor(t testing.TB, substr string) {
	t.Helper()
	guard := time.NewTimer(safety)
	defer guard.Stop()
	for !strings.Contains(s.String(), substr) {
		select {
		case <-s.wake:
		case <-guard.C:
			t.Fatalf("timed out waiting for %q in:\n%.2000s", substr, s.String())
		}
	}
}

// lines returns the complete lines so far.
func (s *sink) lines() []string {
	text := s.String()
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		return strings.Split(text[:i], "\n")
	}
	return nil
}

// failingWriter is a sink that always fails.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("the sink is broken") }

// countingWriter counts the bytes that it is given.
type countingWriter struct {
	mu sync.Mutex
	n  int
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.n += len(p)
	c.mu.Unlock()
	return len(p), nil
}

func (c *countingWriter) bytes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

type harness struct {
	t         *testing.T
	clock     *fakeclock.Clock
	rt        *Runtime
	exe       string
	workspace string
	stdout    *sink
	stderr    *sink
	sessionID domain.SessionID
}

// newHarness returns a runtime that runs the stub, a workspace in a temporary
// directory, and a fake clock. HOME and XDG_STATE_HOME point into temporary
// directories, so that nothing can reach the user's real state.
func newHarness(t *testing.T, mod ...func(*Options)) *harness {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	clock := fakeclock.New(epoch)
	opts := Options{Executable: claudestub.Install(t), Clock: clock, VersionTimeout: versionTimeout}
	for _, m := range mod {
		m(&opts)
	}
	rt, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	id, err := domain.NewSessionID(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &harness{
		t: t, clock: clock, rt: rt, exe: opts.Executable, workspace: t.TempDir(),
		stdout: newSink(), stderr: newSink(), sessionID: id,
	}
}

// request returns the request of a Turn that runs the scenario.
func (h *harness) request(sc claudestub.Scenario) agent.Request {
	return agent.Request{
		Role:         domain.RoleImplementer,
		Instructions: "Implement the task.\n" + claudestub.Directive(sc) + "Then stop.\n",
		Workspace:    h.workspace,
		SessionID:    h.sessionID,
		Timeouts:     agent.Timeouts{Turn: turnTimeout, Startup: startupTimeout, Grace: graceTimeout},
		Stdout:       h.stdout,
		Stderr:       h.stderr,
	}
}

// run is one execution that a test follows.
type run struct {
	t      *testing.T
	h      *harness
	ex     agent.Execution
	seen   []agent.Event
	waited bool
}

// start starts the Turn and registers the cleanup that ends it, so that a test
// that fails leaves no process behind.
func (h *harness) start(req agent.Request) *run {
	h.t.Helper()
	return h.startIn(context.Background(), req)
}

func (h *harness) startIn(ctx context.Context, req agent.Request) *run {
	h.t.Helper()
	ex, err := h.rt.Start(ctx, req)
	if err != nil {
		h.t.Fatalf("Start: %v", err)
	}
	r := &run{t: h.t, h: h, ex: ex}
	h.t.Cleanup(r.cleanup)
	return r
}

// proc returns the supervised process of the execution.
func (r *run) proc() *process.Process { return r.ex.(*execution).proc }

// cleanup stops the process if it still runs and drives the staged stop to its
// end on the fake clock, so that a failed test leaves nothing running.
func (r *run) cleanup() {
	done := r.proc().Done()
	select {
	case <-done:
		return
	default:
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	r.ex.Cancel(gone) //nolint:errcheck // the cancelled context bounds only the wait, so Cancel returns ctx.Err(); the stop goes on, and the test observes the outcome
	ctx, stop := context.WithTimeout(context.Background(), safety)
	defer stop()
	for {
		ready := make(chan struct{})
		go func() {
			if r.h.clock.WaitForDuration(ctx, graceTimeout) == nil {
				close(ready)
			}
		}()
		select {
		case <-done:
			return
		case <-ready:
			r.h.clock.Advance(graceTimeout)
		case <-ctx.Done():
			r.t.Errorf("the cleanup could not end the process")
			return
		}
	}
}

// wait calls Wait, checks the Result against the domain contracts and returns
// it. The channel of events is closed when it returns.
func (r *run) wait() agent.Result {
	r.t.Helper()
	type outcome struct {
		res agent.Result
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		res, err := r.ex.Wait()
		ch <- outcome{res, err}
	}()
	select {
	case o := <-ch:
		if o.err != nil {
			r.t.Fatalf("Wait: %v", o.err)
		}
		r.waited = true
		for ev := range r.ex.Events() {
			r.seen = append(r.seen, ev)
		}
		checkResult(r.t, o.res)
		return o.res
	case <-time.After(safety):
		r.t.Fatalf("Wait did not return within %s", safety)
		return agent.Result{}
	}
}

// waitEvent reads events until one has the kind, and returns it.
func (r *run) waitEvent(kind agent.EventKind) agent.Event {
	r.t.Helper()
	guard := time.NewTimer(safety)
	defer guard.Stop()
	for {
		select {
		case ev, ok := <-r.ex.Events():
			if !ok {
				r.t.Fatalf("the events ended before a %s event", kind)
			}
			r.seen = append(r.seen, ev)
			if ev.Kind == kind {
				return ev
			}
		case <-guard.C:
			r.t.Fatalf("timed out waiting for a %s event", kind)
		}
	}
}

// kinds returns the kinds of every event that the run reported, in order.
func (r *run) kinds() []agent.EventKind {
	var out []agent.EventKind
	for _, ev := range r.seen {
		out = append(out, ev.Kind)
	}
	return out
}

// eventsOf returns the events of one kind.
func (r *run) eventsOf(kind agent.EventKind) []agent.Event {
	var out []agent.Event
	for _, ev := range r.seen {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

// dataOf decodes the Data of an event.
func dataOf[T any](t testing.TB, ev agent.Event) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(ev.Data, &v); err != nil {
		t.Fatalf("the data of the %s event, %q, is not the expected JSON object: %v", ev.Kind, ev.Data, err)
	}
	return v
}

var signalPattern = regexp.MustCompile(`^SIG[A-Z0-9]+$`)

// checkResult holds a Result to what the engine validates in the Turn record.
func checkResult(t testing.TB, res agent.Result) {
	t.Helper()
	if !res.Outcome.Valid() {
		t.Errorf("outcome %q is not valid", res.Outcome)
	}
	if res.Stop != "" && !res.Stop.Valid() {
		t.Errorf("stop %q is not valid", res.Stop)
	}
	if res.Receipt != nil {
		if err := res.Receipt.Validate(); err != nil {
			t.Errorf("receipt: %v", err)
		}
	}
	if err := res.Usage.Validate(); err != nil {
		t.Errorf("usage: %v", err)
	}
	for i, s := range res.Stages {
		if err := s.Validate(); err != nil {
			t.Errorf("stage %d: %v", i, err)
		}
	}
	if len(res.Stages) > 8 {
		t.Errorf("%d stages", len(res.Stages))
	}
	for i, d := range res.PermissionDenials {
		if err := d.Validate(); err != nil {
			t.Errorf("denial %d: %v", i, err)
		}
	}
	if res.Signal != "" && !signalPattern.MatchString(res.Signal) {
		t.Errorf("signal %q", res.Signal)
	}
	if len(res.Detail) > 4096 || !utf8.ValidString(res.Detail) {
		t.Errorf("detail of %d bytes, valid %v", len(res.Detail), utf8.ValidString(res.Detail))
	}
	if completed := res.Outcome == domain.OutcomeCompleted; completed != (res.Detail == "") {
		t.Errorf("outcome %s with the detail %q: only an outcome other than completed has one", res.Outcome, res.Detail)
	}
	if res.Stop != "" && res.Outcome != domain.OutcomeInterrupted {
		t.Errorf("stop %s with the outcome %s, want interrupted", res.Stop, res.Outcome)
	}
	if !sort.StringsAreSorted(res.Launch.Environment) || len(slices.Compact(slices.Clone(res.Launch.Environment))) != len(res.Launch.Environment) {
		t.Errorf("the environment names are not sorted and unique: %q", res.Launch.Environment)
	}
	if res.SessionID != "" {
		if err := res.SessionID.Validate(); err != nil {
			t.Errorf("session ID: %v", err)
		}
	}
	for _, m := range res.Models {
		if m == "" || len(m) > 256 {
			t.Errorf("model %q", m)
		}
	}
}

// stubRecord returns the record of a type that the stub wrote to standard
// output.
func stubRecord(t testing.TB, out *sink, typ string) record {
	t.Helper()
	for _, line := range out.lines() {
		if r, ok := decodeRecord([]byte(line)); ok {
			if got, _ := r.str("type"); got == typ {
				return r
			}
		}
	}
	t.Fatalf("no %s record in:\n%.2000s", typ, out.String())
	return nil
}

// lockFree blocks until the lock file can be taken, which is when the stub's
// child, which holds it, is gone.
func lockFree(t testing.TB, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // the file is only probed for its lock; a close error loses nothing
	got := make(chan error, 1)
	go func() { got <- syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("flock: %v", err)
		}
	case <-time.After(safety):
		t.Fatalf("the lock %s is still held: the child of the stub survives", path)
	}
}

// pidOf returns the process ID that the stub recorded in the launch file.
func pidOf(t testing.TB, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	if _, err := fmt.Sscanf(string(b), "%d", &pid); err != nil || pid <= 0 {
		t.Fatalf("launch record %q: %v", b, err)
	}
	return pid
}

// processGone reports whether no process has the ID.
func processGone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

func stageActions(stages []domain.StopStage) []domain.StopAction {
	var out []domain.StopAction
	for _, s := range stages {
		out = append(out, s.Action)
	}
	return out
}

// ---------------------------------------------------------------------------
// New and Describe
// ---------------------------------------------------------------------------

func TestNewRefusesAnExecutableThatIsNotAnAbsolutePath(t *testing.T) {
	// A test that forgets the stub, or passes the bare name, must not be able to
	// reach the real CLI through the search path. New fails for each of these, so
	// nothing is ever launched.
	exe := claudestub.Install(t)
	bare := filepath.Base(exe)
	for name, o := range map[string]Options{
		"no executable":   {},
		"the bare name":   {Executable: bare},
		"a relative path": {Executable: "./" + bare},
		"a parent path":   {Executable: "../bin/" + bare},
	} {
		if r, err := New(o); err == nil || r != nil {
			t.Errorf("%s: New = %v, %v; want an error", name, r, err)
		}
	}
	if _, err := New(Options{Executable: exe, MaxRecordBytes: -1}); err == nil {
		t.Error("a negative record limit was accepted")
	}
	if _, err := New(Options{Executable: exe, VersionTimeout: -time.Second}); err == nil {
		t.Error("a negative version timeout was accepted")
	}
	if _, err := New(Options{Executable: exe}); err != nil {
		t.Errorf("an absolute path was refused: %v", err)
	}
}

func TestDescribeReportsTheVersionTheCapabilitiesAndTheOwnedLists(t *testing.T) {
	h := newHarness(t)
	d, err := h.rt.Describe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != Name || Name != "claude-code" {
		t.Errorf("name = %q", d.Name)
	}
	if d.HostVersion != claudestub.Version {
		t.Errorf("host version = %q, want %q", d.HostVersion, claudestub.Version)
	}
	want := agent.Capabilities{
		SessionIDBeforeLaunch: true, StructuredOutput: true, GracefulInterrupt: true, StartupDetection: true,
		LaunchReceipt: true, RefusedCalls: true, UsageReport: true, StepCap: true, CostCap: true,
		Isolation: isolationSupported, DelegationRemoval: true,
		Resume: false, ReadOnlySubagents: false, ScopeRules: false,
	}
	if d.Capabilities != want {
		t.Errorf("capabilities = %+v, want %+v", d.Capabilities, want)
	}
	if !d.Capabilities.Isolation {
		t.Error("the decision of 2026-11-28 adopts --safe-mode for isolated")
	}
	if !slices.Equal(d.OwnedArgs, ownedArgs) || !slices.Equal(d.OwnedEnv, []string{"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"}) ||
		!slices.Equal(d.BaselineEnv, baselineEnv) {
		t.Errorf("owned lists: %q %q %q", d.OwnedArgs, d.OwnedEnv, d.BaselineEnv)
	}
	if d.MaxRoleDefinitionBytes != 131071 {
		t.Errorf("max role definition = %d, want MAX_ARG_STRLEN minus its NUL", d.MaxRoleDefinitionBytes)
	}
	if d.UsageForm != domain.UsageFormSessionCumulative {
		t.Errorf("usage form = %q", d.UsageForm)
	}
	// The description is the adapter's own: changing it must not change the next.
	d.OwnedArgs[0] = "changed"
	d.BaselineEnv[0] = "CHANGED"
	again, _ := h.rt.Describe(context.Background())
	if again.OwnedArgs[0] != "-p" || again.BaselineEnv[0] != "HOME" {
		t.Errorf("Describe returned the adapter's own slices")
	}
}

func TestDescribeRunsTheVersionCheckOnceAndCachesASuccess(t *testing.T) {
	h := newHarness(t)
	if _, err := h.rt.Describe(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Without the executable a second check would fail, so a success proves that
	// the cached description was used.
	if err := os.Remove(h.exe); err != nil {
		t.Fatal(err)
	}
	d, err := h.rt.Describe(context.Background())
	if err != nil || d.HostVersion != claudestub.Version {
		t.Errorf("Describe after the executable is gone = %+v, %v; want the cached description", d, err)
	}
}

func TestDescribeFailsWhenTheVersionCheckFails(t *testing.T) {
	for _, c := range []struct {
		name string
		mode string
		want string
	}{
		{"a non-zero exit", probeFail, "status 3"},
		{"output that is not a version", probeGarbage, "not a version"},
		{"no output", probeEmpty, "not a version"},
	} {
		h := newHarness(t)
		h.probe(c.mode)
		for range 2 { // a failure is not cached
			if _, err := h.rt.Describe(context.Background()); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: error %v, want it to hold %q", c.name, err, c.want)
			}
		}
	}

	h := newHarness(t)
	if err := os.Remove(h.exe); err != nil {
		t.Fatal(err)
	}
	if _, err := h.rt.Describe(context.Background()); err == nil {
		t.Error("a missing executable was described")
	}
}

func TestDescribeBoundsTheWaitForTheVersion(t *testing.T) {
	h := newHarness(t)
	h.probe(probeHang)
	errc := make(chan error, 1)
	go func() {
		_, err := h.rt.Describe(context.Background())
		errc <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), safety)
	defer cancel()
	if err := h.clock.WaitForDuration(ctx, versionTimeout); err != nil {
		t.Fatalf("the version check armed no timeout: %v", err)
	}
	h.clock.Advance(versionTimeout)
	select {
	case err := <-errc:
		if err == nil || !strings.Contains(err.Error(), "did not end within") {
			t.Errorf("error = %v", err)
		}
	case <-time.After(safety):
		t.Fatal("Describe did not return after the timeout")
	}
}

func TestDescribeStopsWhenItsContextEnds(t *testing.T) {
	h := newHarness(t)
	h.probe(probeHang)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := h.rt.Describe(ctx)
		errc <- err
	}()
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	case <-time.After(safety):
		t.Fatal("Describe did not return after its context was cancelled")
	}
}

func TestParseVersion(t *testing.T) {
	for _, c := range []struct {
		out  string
		want string
		ok   bool
	}{
		{"2.1.332 (Claude Code)\n", "2.1.332", true},
		{"\n\n  3.0.0-beta.1+build  \n", "3.0.0-beta.1+build", true},
		{"2.1.332", "2.1.332", true},
		{"", "", false},
		{"  \n", "", false},
		{"Claude Code 2.1.332", "Claude", false},
		{"v2.1.332", "v2.1.332", false},
	} {
		got, ok := parseVersion(c.out)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("parseVersion(%q) = %q, %v; want %q, %v", c.out, got, ok, c.want, c.ok)
		}
	}
}

func TestResumeIsNotSupported(t *testing.T) {
	h := newHarness(t)
	ex, err := h.rt.Resume(context.Background(), h.sessionID, h.request(claudestub.Scenario{}))
	if ex != nil || !errors.Is(err, agent.ErrNotSupported) {
		t.Errorf("Resume = %v, %v; want agent.ErrNotSupported", ex, err)
	}
}

// ---------------------------------------------------------------------------
// A Turn that ends on its own
// ---------------------------------------------------------------------------

func TestASuccessfulTurnReportsEverythingTheEngineNeeds(t *testing.T) {
	h := newHarness(t)
	req := h.request(claudestub.Scenario{})
	req.Model = "claude-stub-small"
	req.Effort = "high"
	req.OutputSchema = `{"type":"object"}`
	req.Limits = agent.TurnLimits{MaxAgentSteps: 8, MaxTurnCostUSD: 0.5}
	req.RoleDefinition = []byte("# The role\n")
	r := h.start(req)
	res := r.wait()

	real, err := filepath.EvalSymlinks(h.workspace)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != domain.OutcomeCompleted || res.Detail != "" || res.Stop != "" || res.Stages != nil {
		t.Errorf("outcome %s, detail %q, stop %q, stages %v", res.Outcome, res.Detail, res.Stop, res.Stages)
	}
	if string(res.Output) != claudestub.DefaultOutput {
		t.Errorf("output = %s, want the stub's structured output", res.Output)
	}
	if res.ExitCode != 0 || res.Signal != "" || res.PipesHeldOpen {
		t.Errorf("exit %d, signal %q, pipes held open %v", res.ExitCode, res.Signal, res.PipesHeldOpen)
	}
	if res.SessionID != h.sessionID {
		t.Errorf("session = %q, want %q", res.SessionID, h.sessionID)
	}

	rc := res.Receipt
	if rc == nil {
		t.Fatal("no receipt")
	}
	if rc.WorkingDirectory != real || rc.SessionID != string(h.sessionID) || rc.HostVersion != "2.1.332" ||
		rc.CredentialSource != "none" || rc.Model != "claude-stub-small" || rc.PermissionMode != "default" {
		t.Errorf("receipt = %+v", rc)
	}
	for _, removed := range []string{"Task", "Workflow", "RemoteTrigger", "SendMessage"} {
		if slices.Contains(rc.Tools, removed) {
			t.Errorf("the receipt lists %s, which the adapter removed", removed)
		}
	}
	for _, kept := range []string{"Bash", "Read", "ListAgents", "CronCreate", "ScheduleWakeup"} {
		if !slices.Contains(rc.Tools, kept) {
			t.Errorf("the receipt lacks %s", kept)
		}
	}
	if !slices.Equal(rc.Extensions, []string{"stub-plugin"}) || rc.ToolServers == nil || len(rc.ToolServers) != 0 ||
		rc.SandboxEnabled == nil || *rc.SandboxEnabled {
		t.Errorf("extensions %q, tool servers %v, sandbox %v", rc.Extensions, rc.ToolServers, rc.SandboxEnabled)
	}
	if got := agent.CheckReceipt(res.Launch, *rc); len(got) != 0 {
		t.Errorf("the receipt contradicts the launch: %+v", got)
	}

	u := res.Usage
	if u.InputTokens == nil || *u.InputTokens != 1200 || u.OutputTokens == nil || *u.OutputTokens != 300 ||
		u.CacheCreationInputTokens == nil || *u.CacheCreationInputTokens != 5300 {
		t.Errorf("usage = %+v", u)
	}
	if u.CacheReadInputTokens == nil || *u.CacheReadInputTokens != 0 {
		t.Errorf("the cache read of 0 tokens is a reported value and must be present: %v", u.CacheReadInputTokens)
	}
	if u.CostUSD == nil || *u.CostUSD != claudestub.DefaultCostUSD || u.Form != domain.UsageFormSessionCumulative {
		t.Errorf("cost %v, form %q", u.CostUSD, u.Form)
	}
	if !slices.Equal(res.Models, []string{"claude-stub-small"}) {
		t.Errorf("models = %q", res.Models)
	}
	if res.PermissionDenials == nil || len(res.PermissionDenials) != 0 {
		t.Errorf("the host reported no refusals, which is an empty list, not nil: %#v", res.PermissionDenials)
	}
	if res.SubagentsSpawned != nil {
		t.Errorf("subagents spawned = %d, want not reported", *res.SubagentsSpawned)
	}

	l := res.Launch
	if l.Workspace != real || l.SessionID != h.sessionID || l.Customization != domain.CustomizationInherit ||
		!l.StepCapApplied || !l.CostCapApplied {
		t.Errorf("launch = %+v", l)
	}
	if !slices.Equal(l.RemovedTools, delegationTools) {
		t.Errorf("removed tools = %q", l.RemovedTools)
	}
	if !slices.Contains(l.Environment, "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS") || !slices.Contains(l.Environment, "HOME") {
		t.Errorf("environment names = %q", l.Environment)
	}

	if out := h.stdout.String(); !strings.Contains(out, `"subtype":"init"`) || !strings.Contains(out, `"type":"result"`) {
		t.Errorf("the stdout sink lacks the init or the result line:\n%.1500s", out)
	}
	if !strings.Contains(h.stderr.String(), claudestub.ReadyLine) {
		t.Errorf("the stderr sink holds %q", h.stderr.String())
	}

	want := []agent.EventKind{
		agent.EventLaunched, agent.EventSessionStarted, agent.EventToolUse, agent.EventResult, agent.EventExited,
	}
	if got := r.kinds(); !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	if d := dataOf[launchedData](t, r.seen[0]); d.PID <= 0 {
		t.Errorf("launched: %+v", d)
	}
	if d := dataOf[sessionStartedData](t, r.seen[1]); d.SessionID != string(h.sessionID) || d.WorkingDirectory != real ||
		d.HostVersion != "2.1.332" || d.Model != "claude-stub-small" {
		t.Errorf("session_started: %+v", d)
	}
	if d := dataOf[toolUseData](t, r.seen[2]); d.Tool != "Read" {
		t.Errorf("tool_use: %+v", d)
	}
	if d := dataOf[resultData](t, r.seen[3]); d.Subtype != "success" || d.IsError || d.TerminalReason != "completed" || d.NumTurns == nil || *d.NumTurns != 2 {
		t.Errorf("result: %+v", d)
	}
	if d := dataOf[exitedData](t, r.seen[4]); d.ExitCode != 0 || d.Signal != "" {
		t.Errorf("exited: %+v", d)
	}
	for _, ev := range r.seen {
		if !ev.Time.Equal(epoch) || ev.Time.Location() != time.UTC {
			t.Errorf("%s event time %v, want the clock's time in UTC", ev.Kind, ev.Time)
		}
	}
}

func TestWithoutASchemaTheOutputIsTheTextOfTheFinalMessage(t *testing.T) {
	h := newHarness(t)
	res := h.start(h.request(claudestub.Scenario{})).wait()
	if res.Outcome != domain.OutcomeCompleted || string(res.Output) != "done by the stub" {
		t.Errorf("outcome %s, output %q", res.Outcome, res.Output)
	}
	// Explicit structured output is the output with or without a schema.
	h = newHarness(t)
	res = h.start(h.request(claudestub.Scenario{Output: []byte(`{"answer":42}`)})).wait()
	if string(res.Output) != `{"answer":42}` {
		t.Errorf("output = %q", res.Output)
	}
}

func TestAnAPIErrorIsFailedEvenThoughTheSubtypeSaysSuccess(t *testing.T) {
	h := newHarness(t)
	res := h.start(h.request(claudestub.Scenario{Result: claudestub.ResultAPIError})).wait()
	if res.Outcome != domain.OutcomeFailed || res.ExitCode != 1 || res.Stop != "" {
		t.Errorf("outcome %s, exit %d, stop %q", res.Outcome, res.ExitCode, res.Stop)
	}
	if !strings.Contains(res.Detail, "api_error") {
		t.Errorf("the detail must name the terminal reason: %q", res.Detail)
	}
	if len(res.Output) != 0 {
		t.Errorf("the text of an error is not the agent's output: %q", res.Output)
	}
}

func TestEveryOutcomeComesFromTheResultRecord(t *testing.T) {
	for _, c := range []struct {
		name   string
		result string
		want   domain.ExecutionOutcome
		exit   int
		detail string
	}{
		{"max turns", claudestub.ResultMaxTurns, domain.OutcomeLimitReached, 1, "max_turns"},
		{"max budget", claudestub.ResultMaxBudget, domain.OutcomeLimitReached, 1, "budget_exhausted"},
		{"structured output retries", claudestub.ResultStructuredRetries, domain.OutcomeOutputInvalid, 1, "structured output"},
		{"during execution", claudestub.ResultDuringExecution, domain.OutcomeFailed, 0, "error_during_execution"},
		{"no result at all and exit code 0", claudestub.ResultNone, domain.OutcomeFailed, 0, "without a result record"},
	} {
		h := newHarness(t)
		res := h.start(h.request(claudestub.Scenario{Result: c.result})).wait()
		if res.Outcome != c.want || res.ExitCode != c.exit || res.Stop != "" {
			t.Errorf("%s: outcome %s, exit %d, stop %q; want %s and %d", c.name, res.Outcome, res.ExitCode, res.Stop, c.want, c.exit)
		}
		if !strings.Contains(res.Detail, c.detail) {
			t.Errorf("%s: detail %q, want it to hold %q", c.name, res.Detail, c.detail)
		}
	}
}

func TestRefusedCallsAreRecordedAndDoNotFailTheTurn(t *testing.T) {
	h := newHarness(t)
	sc := claudestub.Scenario{Denials: []claudestub.Denial{
		{Tool: "Bash", ToolUseID: "toolu_1", Input: []byte(`{"command":"cat /etc/shadow","secret":"s3cr3t-input"}`)},
		{Tool: "Edit", ToolUseID: "toolu_2"},
	}}
	res := h.start(h.request(sc)).wait()
	if res.Outcome != domain.OutcomeCompleted || res.ExitCode != 0 {
		t.Errorf("outcome %s, exit %d: a refusal is evidence, not an error", res.Outcome, res.ExitCode)
	}
	want := []domain.PermissionDenial{{Tool: "Bash", ToolUseID: "toolu_1"}, {Tool: "Edit", ToolUseID: "toolu_2"}}
	if !slices.Equal(res.PermissionDenials, want) {
		t.Errorf("denials = %+v, want %+v", res.PermissionDenials, want)
	}
	if strings.Contains(fmt.Sprintf("%+v", res), "s3cr3t-input") {
		t.Error("the input of a refused call is in the Result")
	}
	if !strings.Contains(h.stdout.String(), "s3cr3t-input") {
		t.Error("the raw log must keep the input of a refused call")
	}
}

func TestSubagentsAndUsageThatTheHostDoesNotReportAreAbsent(t *testing.T) {
	h := newHarness(t)
	res := h.start(h.request(claudestub.Scenario{Usage: claudestub.UsageNone})).wait()
	if !res.Usage.IsZero() || res.Models != nil || res.SubagentsSpawned != nil {
		t.Errorf("usage %+v, models %q, subagents %v: nothing was reported", res.Usage, res.Models, res.SubagentsSpawned)
	}

	h = newHarness(t)
	two := 2
	res = h.start(h.request(claudestub.Scenario{Usage: claudestub.UsagePartial, SubagentsSpawned: &two})).wait()
	u := res.Usage
	if u.InputTokens == nil || u.OutputTokens == nil || u.CacheReadInputTokens != nil || u.CacheCreationInputTokens != nil || u.CostUSD != nil {
		t.Errorf("partial usage = %+v", u)
	}
	if res.SubagentsSpawned == nil || *res.SubagentsSpawned != 2 {
		t.Errorf("subagents spawned = %v", res.SubagentsSpawned)
	}

	h = newHarness(t)
	zero := 0.0
	res = h.start(h.request(claudestub.Scenario{CostUSD: &zero})).wait()
	if res.Usage.CostUSD == nil || *res.Usage.CostUSD != 0 {
		t.Errorf("a reported cost of 0 must stay present: %v", res.Usage.CostUSD)
	}
}

func TestApiRetriesAndRateLimitsAreReportedAsEvents(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{APIRetries: 2, RateLimit: true}))
	res := r.wait()
	if res.Outcome != domain.OutcomeCompleted {
		t.Errorf("outcome %s", res.Outcome)
	}
	retries := r.eventsOf(agent.EventAPIRetry)
	if len(retries) != 2 {
		t.Fatalf("%d api_retry events, want 2: %v", len(retries), r.kinds())
	}
	if d := dataOf[apiRetryData](t, retries[1]); d.Attempt == nil || *d.Attempt != 2 || d.ErrorStatus == nil || *d.ErrorStatus != 503 ||
		d.MaxRetries == nil || d.RetryDelayMS == nil {
		t.Errorf("api_retry: %+v", d)
	}
	limits := r.eventsOf(agent.EventRateLimit)
	if len(limits) != 1 {
		t.Fatalf("%d rate_limit events", len(limits))
	}
	if d := dataOf[rateLimitData](t, limits[0]); d.Status != "allowed" || d.ResetsAt == nil || *d.ResetsAt != 1798761600 {
		t.Errorf("rate_limit: %+v", d)
	}
}

func TestRecordsWithoutAKindOfTheirOwnAreHostRecords(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{ReportArgs: true, FloodBytes: 3 << 10}))
	res := r.wait()
	if res.Outcome != domain.OutcomeCompleted {
		t.Errorf("outcome %s", res.Outcome)
	}
	var types []string
	for _, ev := range r.eventsOf(agent.EventHostRecord) {
		types = append(types, dataOf[hostRecordData](t, ev).Type)
	}
	if !slices.Contains(types, "stub_args") || !slices.Contains(types, "stub_noise") {
		t.Errorf("host record types = %q", types)
	}
}

func TestABrokenSinkDoesNotStopTheParsing(t *testing.T) {
	h := newHarness(t)
	req := h.request(claudestub.Scenario{})
	req.Stdout, req.Stderr = failingWriter{}, failingWriter{}
	res := h.start(req).wait()
	if res.Outcome != domain.OutcomeCompleted || res.Receipt == nil || res.Usage.IsZero() {
		t.Errorf("outcome %s, receipt %v, usage %+v: the parser must go on when a sink fails", res.Outcome, res.Receipt, res.Usage)
	}
}

func TestANilSinkDiscardsTheOutput(t *testing.T) {
	h := newHarness(t)
	req := h.request(claudestub.Scenario{})
	req.Stdout, req.Stderr = nil, nil
	if res := h.start(req).wait(); res.Outcome != domain.OutcomeCompleted {
		t.Errorf("outcome %s", res.Outcome)
	}
}

func TestWaitCanBeCalledOnlyOnce(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{}))
	r.wait()
	if _, err := r.ex.Wait(); err == nil {
		t.Error("a second Wait succeeded")
	}
	if _, open := <-r.ex.Events(); open {
		t.Error("the events channel is still open after Wait")
	}
}

func TestAFloodOfOutputCompletesWithoutBlocking(t *testing.T) {
	h := newHarness(t)
	var out, errs countingWriter
	req := h.request(claudestub.Scenario{FloodBytes: 16 << 20})
	req.Stdout, req.Stderr = &out, &errs
	// Nobody reads the events: a full channel must drop, never block.
	res := h.start(req).wait()
	if res.Outcome != domain.OutcomeCompleted || res.ExitCode != 0 {
		t.Errorf("outcome %s, exit %d, detail %q", res.Outcome, res.ExitCode, res.Detail)
	}
	if out.bytes() < 16<<20 || errs.bytes() < 16<<20 {
		t.Errorf("sinks got %d and %d bytes, want at least 16 MiB each", out.bytes(), errs.bytes())
	}
	if res.Receipt == nil || res.Usage.IsZero() {
		t.Error("the receipt or the usage is lost in the flood")
	}
}

func TestAnOversizedRecordIsDiscardedAndReportedAndTheTurnStillCompletes(t *testing.T) {
	const limit = 64 << 10
	h := newHarness(t, func(o *Options) { o.MaxRecordBytes = limit })
	r := h.start(h.request(claudestub.Scenario{OversizedRecord: limit + 1}))
	res := r.wait()
	if res.Outcome != domain.OutcomeCompleted || res.Receipt == nil {
		t.Errorf("outcome %s, detail %q", res.Outcome, res.Detail)
	}
	discards := r.eventsOf(agent.EventRecordDiscarded)
	if len(discards) != 1 {
		t.Fatalf("%d record_discarded events: %v", len(discards), r.kinds())
	}
	if d := dataOf[recordDiscardedData](t, discards[0]); d.Bytes != limit+1 || d.Limit != limit {
		t.Errorf("record_discarded: %+v, want %d bytes and the limit %d", d, limit+1, limit)
	}
	for _, ev := range r.eventsOf(agent.EventHostRecord) {
		if dataOf[hostRecordData](t, ev).Type == "stub_oversized" {
			t.Error("the oversized record was parsed")
		}
	}
	if !strings.Contains(h.stdout.String(), "stub_oversized") {
		t.Error("the raw log must hold what the parser discarded")
	}

	// A record exactly at the limit is read.
	h = newHarness(t, func(o *Options) { o.MaxRecordBytes = limit })
	r = h.start(h.request(claudestub.Scenario{OversizedRecord: limit}))
	r.wait()
	if got := len(r.eventsOf(agent.EventRecordDiscarded)); got != 0 {
		t.Errorf("a record of exactly the limit was discarded (%d events)", got)
	}
}

func TestWithoutAResultAnOversizedRecordMakesTheFailureExplicit(t *testing.T) {
	const limit = 64 << 10
	h := newHarness(t, func(o *Options) { o.MaxRecordBytes = limit })
	res := h.start(h.request(claudestub.Scenario{OversizedRecord: 100 << 10, Result: claudestub.ResultNone})).wait()
	if res.Outcome != domain.OutcomeFailed {
		t.Errorf("outcome %s", res.Outcome)
	}
	if !strings.Contains(res.Detail, "65536") || !strings.Contains(res.Detail, "discarded") {
		t.Errorf("the detail must name the limit: %q", res.Detail)
	}
}

// ---------------------------------------------------------------------------
// The environment and the arguments of the process
// ---------------------------------------------------------------------------

func TestOnlyTheBaselineAndTheNamedVariablesReachTheHost(t *testing.T) {
	lookup := lookupOf(map[string]string{
		"HOME": "/home/x", "PATH": "/usr/bin", "LANG": "C", "NAMED_CANARY": "named-canary-value-1",
		"OTHER_CANARY": "other-canary-value-2", "ANTHROPIC_API_KEY": "key-canary-value-3",
	})
	h := newHarness(t, func(o *Options) { o.LookupEnv = lookup })
	req := h.request(claudestub.Scenario{ReportEnv: true})
	req.Env = []string{"NAMED_CANARY", "UNSET_NAME"}
	res := h.start(req).wait()
	want := []string{"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS", "HOME", "LANG", "NAMED_CANARY", "PATH"}
	if !slices.Equal(res.Launch.Environment, want) {
		t.Errorf("Launch.Environment = %q, want %q", res.Launch.Environment, want)
	}
	rec := stubRecord(t, h.stdout, "stub_env")
	names, _ := rec.list("names")
	var got []string
	for _, n := range names {
		var s string
		if err := json.Unmarshal(n, &s); err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if !slices.Equal(got, want) {
		t.Errorf("the host's environment = %q, want %q", got, want)
	}
	for _, canary := range []string{"named-canary-value-1", "other-canary-value-2", "key-canary-value-3"} {
		if strings.Contains(h.stdout.String(), canary) || strings.Contains(h.stderr.String(), canary) ||
			strings.Contains(fmt.Sprintf("%+v", res), canary) {
			t.Errorf("the value %q is in a sink or in the Result", canary)
		}
	}
}

func TestACanaryThatIsSetButNotNamedDoesNotReachTheHost(t *testing.T) {
	t.Setenv("BELLONA_TEST_CANARY_NAMED", "canary-named-7f3a")
	t.Setenv("BELLONA_TEST_CANARY_OTHER", "canary-other-91bc")
	t.Setenv("ANTHROPIC_BELLONA_CANARY", "canary-anthropic-5d2e")
	h := newHarness(t) // reads the real environment of the test process
	req := h.request(claudestub.Scenario{ReportEnv: true})
	req.Env = []string{"BELLONA_TEST_CANARY_NAMED"}
	res := h.start(req).wait()

	rec := stubRecord(t, h.stdout, "stub_env")
	raw, _ := rec.list("names")
	var names []string
	for _, n := range raw {
		var s string
		if err := json.Unmarshal(n, &s); err != nil {
			t.Fatal(err)
		}
		names = append(names, s)
	}
	if !slices.Contains(names, "BELLONA_TEST_CANARY_NAMED") {
		t.Errorf("the named variable did not reach the host: %q", names)
	}
	for _, absent := range []string{"BELLONA_TEST_CANARY_OTHER", "ANTHROPIC_BELLONA_CANARY"} {
		if slices.Contains(names, absent) {
			t.Errorf("%s reached the host", absent)
		}
	}
	if !slices.Equal(names, res.Launch.Environment) {
		t.Errorf("the host's names %q differ from Launch.Environment %q", names, res.Launch.Environment)
	}
	for _, value := range []string{"canary-named-7f3a", "canary-other-91bc", "canary-anthropic-5d2e"} {
		if strings.Contains(h.stdout.String(), value) || strings.Contains(h.stderr.String(), value) {
			t.Errorf("the value %q appears in a sink", value)
		}
	}
}

func TestTheHostGetsTheArgumentsBuildArgsReturnsAndSafeModeWhenIsolated(t *testing.T) {
	argsOf := func(h *harness, req agent.Request) []string {
		t.Helper()
		h.start(req).wait()
		raw, _ := stubRecord(t, h.stdout, "stub_args").list("args")
		var got []string
		for _, a := range raw {
			var s string
			if err := json.Unmarshal(a, &s); err != nil {
				t.Fatal(err)
			}
			got = append(got, s)
		}
		return got
	}

	h := newHarness(t)
	req := h.request(claudestub.Scenario{ReportArgs: true})
	req.Customization = domain.CustomizationIsolated
	req.Model = "claude-stub-small"
	req.Limits.MaxAgentSteps = 5
	req.RoleDefinition = []byte("# role")
	req.ExtraArgs = []string{"--tools", "Read,Grep"}
	got := argsOf(h, req)
	if want := buildArgs(req); !slices.Equal(got, want) {
		t.Errorf("the host got\n%q\nwant\n%q", got, want)
	}
	if !slices.Contains(got, "--safe-mode") {
		t.Error("--safe-mode is missing for the isolated customization")
	}
	for _, a := range got {
		if strings.Contains(a, "Implement the task") || strings.Contains(a, claudestub.DirectivePrefix) {
			t.Errorf("the prompt is in the argument %q", a)
		}
	}

	h = newHarness(t)
	req = h.request(claudestub.Scenario{ReportArgs: true})
	req.Customization = domain.CustomizationInherit
	if got := argsOf(h, req); slices.Contains(got, "--safe-mode") {
		t.Errorf("--safe-mode with inherit: %q", got)
	}
}

func TestADelegationToolOfTheRoleThatMayDelegateIsLeftInTheReceipt(t *testing.T) {
	h := newHarness(t)
	req := h.request(claudestub.Scenario{})
	req.MayDelegate = true
	res := h.start(req).wait()
	if res.Launch.RemovedTools != nil {
		t.Errorf("removed tools = %q", res.Launch.RemovedTools)
	}
	if res.Receipt == nil || !slices.Contains(res.Receipt.Tools, "Task") || !slices.Contains(res.Receipt.Tools, "SendMessage") {
		t.Errorf("tools = %+v", res.Receipt)
	}
}

// ---------------------------------------------------------------------------
// The workspace and the refusals
// ---------------------------------------------------------------------------

func TestAWorkspaceThatIsASymbolicLinkIsResolved(t *testing.T) {
	h := newHarness(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(h.workspace, link); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(h.workspace)
	if err != nil {
		t.Fatal(err)
	}
	req := h.request(claudestub.Scenario{})
	req.Workspace = link
	res := h.start(req).wait()
	if res.Launch.Workspace != real {
		t.Errorf("Launch.Workspace = %q, want the resolved %q", res.Launch.Workspace, real)
	}
	if res.Receipt == nil || res.Receipt.WorkingDirectory != real {
		t.Errorf("the host ran in %+v, want %q", res.Receipt, real)
	}
	if res.Outcome != domain.OutcomeCompleted || res.Stop != "" {
		t.Errorf("outcome %s, stop %q: the receipt must agree with the resolved path", res.Outcome, res.Stop)
	}
}

func TestStartRefusesWhatItMustNotLaunch(t *testing.T) {
	h := newHarness(t)
	launches := filepath.Join(t.TempDir(), "launches")
	file := filepath.Join(h.workspace, "a-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sc := claudestub.Scenario{RecordLaunch: launches}
	over := bytes.Repeat([]byte("x"), 131072)
	cases := []struct {
		name string
		mod  func(*agent.Request)
		is   error
	}{
		{"a relative workspace", func(r *agent.Request) { r.Workspace = "relative/dir" }, nil},
		{"an empty workspace", func(r *agent.Request) { r.Workspace = "" }, nil},
		{"a missing workspace", func(r *agent.Request) { r.Workspace = filepath.Join(h.workspace, "missing") }, os.ErrNotExist},
		{"a workspace that is a file", func(r *agent.Request) { r.Workspace = file }, nil},
		{"a role definition over the limit", func(r *agent.Request) { r.RoleDefinition = over }, agent.ErrRoleDefinitionTooLarge},
		{"an owned long option", func(r *agent.Request) { r.ExtraArgs = []string{"--model", "x"} }, agent.ErrOwnedArgument},
		{"an owned option with a value", func(r *agent.Request) { r.ExtraArgs = []string{"--session-id=abc"} }, agent.ErrOwnedArgument},
		{"an owned short option", func(r *agent.Request) { r.ExtraArgs = []string{"--tools", "Read", "-p"} }, agent.ErrOwnedArgument},
		{"the bare option", func(r *agent.Request) { r.ExtraArgs = []string{"--bare"} }, agent.ErrOwnedArgument},
		{"an owned variable", func(r *agent.Request) { r.Env = []string{"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"} }, agent.ErrOwnedEnvironment},
		{"an invalid variable name", func(r *agent.Request) { r.Env = []string{"NOT A NAME"} }, nil},
		{"a zero grace period", func(r *agent.Request) { r.Timeouts.Grace = 0 }, nil},
		{"a negative grace period", func(r *agent.Request) { r.Timeouts.Grace = -time.Second }, nil},
		{"a negative Turn timeout", func(r *agent.Request) { r.Timeouts.Turn = -time.Second }, nil},
		{"a negative startup timeout", func(r *agent.Request) { r.Timeouts.Startup = -time.Second }, nil},
		{"a negative step cap", func(r *agent.Request) { r.Limits.MaxAgentSteps = -1 }, nil},
		{"a negative cost cap", func(r *agent.Request) { r.Limits.MaxTurnCostUSD = -1 }, nil},
		{"an invalid customization", func(r *agent.Request) { r.Customization = "bogus" }, nil},
	}
	for _, c := range cases {
		req := h.request(sc)
		c.mod(&req)
		ex, err := h.rt.Start(context.Background(), req)
		if err == nil {
			t.Errorf("%s: Start succeeded", c.name)
			if ex != nil {
				gone, cancel := context.WithCancel(context.Background())
				cancel()
				ex.Cancel(gone) //nolint:errcheck // cleanup of an execution that Start should not have returned; the cancelled context bounds only the wait, so Cancel returns ctx.Err()
			}
			continue
		}
		if ex != nil {
			t.Errorf("%s: Start returned an execution and an error", c.name)
		}
		if c.is != nil && !errors.Is(err, c.is) {
			t.Errorf("%s: error %v does not match %v", c.name, err, c.is)
		}
	}
	// A role definition of exactly the limit is accepted by the check.
	if _, err := check(func() agent.Request {
		r := h.request(sc)
		r.RoleDefinition = over[:131071]
		return r
	}()); err != nil {
		t.Errorf("a role definition of 131071 bytes was refused: %v", err)
	}
	if _, err := os.Stat(launches); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused request launched the stub: %v", err)
	}
}

func TestStartRefusesAContextThatIsAlreadyDone(t *testing.T) {
	h := newHarness(t)
	launches := filepath.Join(t.TempDir(), "launches")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ex, err := h.rt.Start(ctx, h.request(claudestub.Scenario{RecordLaunch: launches}))
	if ex != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("Start = %v, %v; want context.Canceled and nothing started", ex, err)
	}
	if _, err := os.Stat(launches); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the stub was launched: %v", err)
	}
}

// ---------------------------------------------------------------------------
// The launch receipt
// ---------------------------------------------------------------------------

func TestAReceiptThatContradictsTheLaunchStopsTheProcessInStages(t *testing.T) {
	cases := []struct {
		name    string
		receipt claudestub.ReceiptOverride
		field   domain.ReceiptField
	}{
		{"the working directory", claudestub.ReceiptOverride{Cwd: "/somewhere/else"}, domain.ReceiptFieldWorkingDirectory},
		{"the session ID", claudestub.ReceiptOverride{SessionID: "00000000-0000-4000-8000-000000000000"}, domain.ReceiptFieldSessionID},
		{"a removed tool", claudestub.ReceiptOverride{AddTools: []string{"Task"}}, domain.ReceiptFieldTools},
	}
	for _, c := range cases {
		h := newHarness(t)
		launches := filepath.Join(t.TempDir(), "launches")
		r := h.start(h.request(claudestub.Scenario{Receipt: c.receipt, LingerAfterResult: true, RecordLaunch: launches}))
		res := r.wait()
		if res.Stop != domain.StopCauseReceiptMismatch || res.Outcome != domain.OutcomeInterrupted {
			t.Errorf("%s: stop %q, outcome %s", c.name, res.Stop, res.Outcome)
		}
		if res.Receipt == nil {
			t.Fatalf("%s: no receipt", c.name)
		}
		mismatches := agent.CheckReceipt(res.Launch, *res.Receipt)
		if len(mismatches) == 0 || mismatches[0].Field != c.field {
			t.Errorf("%s: CheckReceipt = %+v, want a mismatch of %s", c.name, mismatches, c.field)
		}
		if got := stageActions(res.Stages); len(got) == 0 || got[0] != domain.StopActionInterrupt {
			t.Errorf("%s: stages = %v, want the stop to begin with the graceful interrupt", c.name, got)
		}
		if !strings.Contains(res.Detail, string(c.field)) {
			t.Errorf("%s: detail %q does not name the field", c.name, res.Detail)
		}
		if pid := pidOf(t, launches); !processGone(pid) {
			t.Errorf("%s: process %d still exists after Wait returned", c.name, pid)
		}
		for _, ev := range r.eventsOf(agent.EventStopStage) {
			if d := dataOf[stopStageData](t, ev); d.Cause != domain.StopCauseReceiptMismatch {
				t.Errorf("%s: stop_stage cause %q", c.name, d.Cause)
			}
		}
		if len(r.eventsOf(agent.EventStopStage)) != len(res.Stages) {
			t.Errorf("%s: %d stop_stage events for %d stages", c.name, len(r.eventsOf(agent.EventStopStage)), len(res.Stages))
		}
	}
}

func TestAReceiptThatDiffersOnlyInWhatTheAdapterDidNotSetIsRecordedAndNotCompared(t *testing.T) {
	h := newHarness(t)
	// The model and the tools come from the user's host settings and from args,
	// which the adapter does not interpret, so they are never compared (SPEC §11).
	res := h.start(h.request(claudestub.Scenario{
		Receipt: claudestub.ReceiptOverride{Model: "claude-someone-else", AddTools: []string{"Edit", "Mystery"}},
	})).wait()
	if res.Stop != "" || res.Outcome != domain.OutcomeCompleted {
		t.Errorf("stop %q, outcome %s", res.Stop, res.Outcome)
	}
	if res.Receipt == nil || res.Receipt.Model != "claude-someone-else" || !slices.Contains(res.Receipt.Tools, "Mystery") {
		t.Errorf("the receipt must be recorded as the host reported it: %+v", res.Receipt)
	}
}

// ---------------------------------------------------------------------------
// Timeouts and cancellation
// ---------------------------------------------------------------------------

// nextGrace blocks until a grace period of a stop is pending on the fake clock,
// which is when the stage before it has been sent. The grace period is armed
// after its stage, so a test that sees the timer knows the stage happened. It
// advances nothing.
func (h *harness) nextGrace() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), safety)
	defer cancel()
	if err := h.clock.WaitForDuration(ctx, graceTimeout); err != nil {
		h.t.Fatalf("no grace period is pending: %v", err)
	}
}

func TestTheTurnTimeoutStopsAHostThatIgnoresSignalsInThreeStages(t *testing.T) {
	h := newHarness(t)
	lock := filepath.Join(t.TempDir(), "child.lock")
	r := h.start(h.request(claudestub.Scenario{
		IgnoreSignals: true, SpawnChild: true, ChildLock: lock, HangBeforeResult: true,
	}))
	r.waitEvent(agent.EventSessionStarted)
	h.stderr.waitFor(t, claudestub.HangingBeforeResultLine)

	h.clock.Advance(turnTimeout)
	h.nextGrace() // the interrupt has been sent, and its grace period runs
	h.stderr.waitFor(t, claudestub.IgnoredInterruptLine)
	h.clock.Advance(graceTimeout)
	h.nextGrace() // the process group has been terminated
	h.stderr.waitFor(t, claudestub.IgnoredTerminateLine)
	h.clock.Advance(graceTimeout)
	res := r.wait()

	if res.Stop != domain.StopCauseTurnTimeout || res.Outcome != domain.OutcomeInterrupted {
		t.Errorf("stop %q, outcome %s", res.Stop, res.Outcome)
	}
	got := stageActions(res.Stages)
	if len(got) < 3 || !slices.Equal(got[:3], []domain.StopAction{domain.StopActionInterrupt, domain.StopActionTerminate, domain.StopActionKill}) {
		t.Fatalf("stages = %v, want interrupt, terminate and kill", got)
	}
	for _, extra := range got[3:] {
		if extra != domain.StopActionCleanup {
			t.Errorf("stages = %v: only a cleanup may follow the kill", got)
		}
	}
	if res.Signal != "SIGKILL" || res.ExitCode != -1 {
		t.Errorf("signal %q, exit %d, want SIGKILL and -1", res.Signal, res.ExitCode)
	}
	if !strings.Contains(res.Detail, turnTimeout.String()) {
		t.Errorf("detail %q does not name the timeout", res.Detail)
	}
	if res.Output != nil {
		t.Errorf("output %q: the host produced no result", res.Output)
	}
	lockFree(t, lock) // the child of the stub is gone, too
	if d := dataOf[stopStageData](t, r.eventsOf(agent.EventStopStage)[0]); d.Action != domain.StopActionInterrupt || d.Cause != domain.StopCauseTurnTimeout {
		t.Errorf("first stop_stage: %+v", d)
	}
	if kinds := r.kinds(); kinds[len(kinds)-1] != agent.EventExited {
		t.Errorf("the last event is %v, want exited", kinds[len(kinds)-1])
	}
}

func TestTheStagesAreAtMostOneGracePeriodApart(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{IgnoreSignals: true, HangBeforeResult: true}))
	r.waitEvent(agent.EventSessionStarted)
	h.stderr.waitFor(t, claudestub.HangingBeforeResultLine)
	h.clock.Advance(turnTimeout)
	h.nextGrace()
	h.stderr.waitFor(t, claudestub.IgnoredInterruptLine)
	h.clock.Advance(graceTimeout)
	h.nextGrace()
	h.stderr.waitFor(t, claudestub.IgnoredTerminateLine)
	h.clock.Advance(graceTimeout)
	res := r.wait()
	if len(res.Stages) != 3 {
		t.Fatalf("stages = %v", stageActions(res.Stages))
	}
	if !res.Stages[0].At.Equal(epoch.Add(turnTimeout)) ||
		!res.Stages[1].At.Equal(epoch.Add(turnTimeout+graceTimeout)) ||
		!res.Stages[2].At.Equal(epoch.Add(turnTimeout+2*graceTimeout)) {
		t.Errorf("stage times = %v %v %v, want the Turn timeout and one grace period each after the other",
			res.Stages[0].At, res.Stages[1].At, res.Stages[2].At)
	}
	for _, s := range res.Stages {
		if s.At.Location() != time.UTC {
			t.Errorf("stage time %v is not in UTC", s.At)
		}
	}
}

func TestCancelStopsTheHostAndKeepsTheOutputItGaveDuringTheInterrupt(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{
		HangBeforeResult: true, InterruptResult: true, Output: []byte(`{"answer":42}`),
	}))
	r.waitEvent(agent.EventSessionStarted)
	h.stderr.waitFor(t, claudestub.HangingBeforeResultLine)

	if err := r.ex.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel = %v, want nil once the process is reaped", err)
	}
	res := r.wait()
	if res.Stop != domain.StopCauseCancelled || res.Outcome != domain.OutcomeInterrupted {
		t.Errorf("stop %q, outcome %s", res.Stop, res.Outcome)
	}
	if string(res.Output) != `{"answer":42}` {
		t.Errorf("output = %q: it is kept for inspection and the engine does not accept it", res.Output)
	}
	if !strings.Contains(h.stdout.String(), `"answer":42`) {
		t.Errorf("the stdout sink lacks the result line of the interrupt:\n%.1500s", h.stdout.String())
	}
	if got := stageActions(res.Stages); !slices.Equal(got, []domain.StopAction{domain.StopActionInterrupt}) {
		t.Errorf("stages = %v, want the interrupt only", got)
	}
	if res.Receipt == nil || res.Usage.IsZero() {
		t.Error("the receipt and the usage of an interrupted Turn are kept")
	}
}

func TestCancelWithAContextThatIsDoneReturnsItsErrorAndTheStopGoesOn(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{IgnoreSignals: true, HangBeforeResult: true}))
	r.waitEvent(agent.EventSessionStarted)
	h.stderr.waitFor(t, claudestub.HangingBeforeResultLine)

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.ex.Cancel(gone); !errors.Is(err, context.Canceled) {
		t.Fatalf("Cancel = %v, want context.Canceled", err)
	}
	// The stop began although the caller did not wait for it.
	h.stderr.waitFor(t, claudestub.IgnoredInterruptLine)
	h.nextGrace()
	h.clock.Advance(graceTimeout)
	h.nextGrace()
	h.stderr.waitFor(t, claudestub.IgnoredTerminateLine)
	h.clock.Advance(graceTimeout)
	res := r.wait()
	if res.Stop != domain.StopCauseCancelled || res.Outcome != domain.OutcomeInterrupted {
		t.Errorf("stop %q, outcome %s", res.Stop, res.Outcome)
	}
	if got := stageActions(res.Stages); len(got) < 3 || got[0] != domain.StopActionInterrupt || got[1] != domain.StopActionTerminate || got[2] != domain.StopActionKill {
		t.Errorf("stages = %v", got)
	}
	// Cancel is idempotent, and has no effect after the process has ended.
	if err := r.ex.Cancel(context.Background()); err != nil {
		t.Errorf("Cancel after the end = %v", err)
	}
}

func TestCancellingTheContextOfStartStopsTheExecution(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := h.startIn(ctx, h.request(claudestub.Scenario{HangBeforeResult: true}))
	r.waitEvent(agent.EventSessionStarted)
	h.stderr.waitFor(t, claudestub.HangingBeforeResultLine)
	cancel()
	res := r.wait()
	if res.Stop != domain.StopCauseCancelled || res.Outcome != domain.OutcomeInterrupted {
		t.Errorf("stop %q, outcome %s", res.Stop, res.Outcome)
	}
	if got := stageActions(res.Stages); !slices.Equal(got, []domain.StopAction{domain.StopActionInterrupt}) {
		t.Errorf("stages = %v", got)
	}
}

func TestTheFirstStopCauseWins(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{IgnoreSignals: true, HangBeforeResult: true}))
	r.waitEvent(agent.EventSessionStarted)
	h.stderr.waitFor(t, claudestub.HangingBeforeResultLine)

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	r.ex.Cancel(gone) //nolint:errcheck // the cancelled context bounds only the wait, so Cancel returns ctx.Err(); the stop goes on, and the test observes the outcome
	h.nextGrace()     // the interrupt has been sent
	h.stderr.waitFor(t, claudestub.IgnoredInterruptLine)
	// The Turn timeout expires while the cancellation is being carried out. The
	// same advance ends the first grace period, so the process group is terminated.
	h.clock.Advance(turnTimeout)
	h.nextGrace()
	h.stderr.waitFor(t, claudestub.IgnoredTerminateLine)
	h.clock.Advance(graceTimeout)
	res := r.wait()
	if res.Stop != domain.StopCauseCancelled {
		t.Errorf("stop = %q, want the first cause, cancelled", res.Stop)
	}
}

func TestTheStartupTimeoutStopsAHostThatGivesNoInitialResponse(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{HangBeforeInit: true}))
	h.stderr.waitFor(t, claudestub.HangingBeforeInitLine)
	h.clock.Advance(startupTimeout)
	res := r.wait()
	if res.Stop != domain.StopCauseStartupTimeout || res.Outcome != domain.OutcomeInterrupted {
		t.Errorf("stop %q, outcome %s", res.Stop, res.Outcome)
	}
	if res.Receipt != nil {
		t.Errorf("receipt = %+v: the host never gave one", res.Receipt)
	}
	if !strings.Contains(res.Detail, startupTimeout.String()) {
		t.Errorf("detail %q does not name the timeout", res.Detail)
	}
	if got := stageActions(res.Stages); len(got) == 0 || got[0] != domain.StopActionInterrupt {
		t.Errorf("stages = %v", got)
	}
}

func TestASilentExecutionIsNotStoppedBeforeTheTurnTimeout(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{HangBeforeResult: true}))
	r.waitEvent(agent.EventSessionStarted)
	h.stderr.waitFor(t, claudestub.HangingBeforeResultLine)

	// Both timers are armed on the clock, and nothing else is.
	if n := h.clock.Pending(); n != 2 {
		t.Fatalf("%d timers are pending right after the start, want the Turn and the startup timeout", n)
	}
	// The startup timeout passes with the host silent: it has started, so this is
	// the model at work and no stop begins (T-15).
	h.clock.Advance(turnTimeout - time.Nanosecond)
	if n := h.clock.Pending(); n != 1 {
		t.Fatalf("%d timers are pending one nanosecond before the Turn timeout, want only the Turn timeout", n)
	}
	select {
	case <-r.proc().Exited():
		t.Fatal("the process ended before the Turn timeout")
	default:
	}
	h.clock.Advance(time.Nanosecond)
	h.nextGrace() // the interrupt has been sent
	res := r.wait()
	if res.Stop != domain.StopCauseTurnTimeout {
		t.Errorf("stop = %q", res.Stop)
	}
	if got := stageActions(res.Stages); !slices.Equal(got, []domain.StopAction{domain.StopActionInterrupt}) {
		t.Errorf("stages = %v, want the interrupt only: the stub ends on it", got)
	}
	if !res.Stages[0].At.Equal(epoch.Add(turnTimeout)) {
		t.Errorf("the interrupt was sent at %v, want exactly the Turn timeout", res.Stages[0].At)
	}
}

func TestATurnTimeoutDuringTheWaitAfterTheFinalAnswerStillEndsTheTurn(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{LingerAfterResult: true}))
	r.waitEvent(agent.EventResult)
	h.stderr.waitFor(t, claudestub.LingeringAfterResultLine)
	h.clock.Advance(turnTimeout)
	res := r.wait()
	if res.Stop != domain.StopCauseTurnTimeout || res.Outcome != domain.OutcomeInterrupted {
		t.Errorf("stop %q, outcome %s: the host had answered, but the Turn did not end in time", res.Stop, res.Outcome)
	}
	if string(res.Output) != "done by the stub" {
		t.Errorf("output = %q: the answer is kept for inspection", res.Output)
	}
	if res.ExitCode != 0 {
		t.Errorf("exit code = %d", res.ExitCode)
	}
}

func TestATurnThatEndedOnItsOwnHasNoStopWhenAnExpiredTimerComesLater(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{}))
	<-r.proc().Exited()
	h.clock.Advance(turnTimeout)
	res := r.wait()
	if res.Stop != "" || res.Stages != nil || res.Outcome != domain.OutcomeCompleted {
		t.Errorf("stop %q, stages %v, outcome %s", res.Stop, res.Stages, res.Outcome)
	}
}

func TestACancelThatSendsNoSignalBecauseTheProcessEndedIsNotAStop(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{}))
	<-r.proc().Exited()
	if err := r.ex.Cancel(context.Background()); err != nil {
		t.Errorf("Cancel = %v", err)
	}
	res := r.wait()
	if res.Stop != "" || res.Outcome != domain.OutcomeCompleted || res.Stages != nil {
		t.Errorf("stop %q, outcome %s, stages %v: no signal was sent, so the Turn ended on its own", res.Stop, res.Outcome, res.Stages)
	}
}

func TestNoTimeoutIsArmedWhenNoneIsSet(t *testing.T) {
	h := newHarness(t)
	req := h.request(claudestub.Scenario{HangBeforeResult: true})
	req.Timeouts = agent.Timeouts{Grace: graceTimeout}
	r := h.start(req)
	r.waitEvent(agent.EventSessionStarted)
	h.stderr.waitFor(t, claudestub.HangingBeforeResultLine)
	if n := h.clock.Pending(); n != 0 {
		t.Errorf("%d timers are pending although no timeout is set", n)
	}
	h.clock.Advance(100 * 24 * time.Hour)
	select {
	case <-r.proc().Exited():
		t.Fatal("the process was stopped without a timeout")
	default:
	}
	r.ex.Cancel(context.Background()) //nolint:errcheck // the test observes the outcome through r.wait()
	res := r.wait()
	if res.Stop != domain.StopCauseCancelled {
		t.Errorf("stop = %q", res.Stop)
	}
}

func TestTheStopStagesAreReportedAsEventsInOrder(t *testing.T) {
	h := newHarness(t)
	r := h.start(h.request(claudestub.Scenario{LingerAfterResult: true}))
	r.waitEvent(agent.EventResult)
	h.stderr.waitFor(t, claudestub.LingeringAfterResultLine)
	r.ex.Cancel(context.Background()) //nolint:errcheck // the test observes the outcome through r.wait()
	res := r.wait()
	stages := r.eventsOf(agent.EventStopStage)
	if len(stages) != len(res.Stages) || len(stages) == 0 {
		t.Fatalf("%d stop_stage events for %d stages", len(stages), len(res.Stages))
	}
	for i, ev := range stages {
		d := dataOf[stopStageData](t, ev)
		at, err := time.Parse(time.RFC3339Nano, d.At)
		if err != nil || !at.Equal(res.Stages[i].At) || d.Action != res.Stages[i].Action || d.Cause != domain.StopCauseCancelled {
			t.Errorf("event %d = %+v, stage %+v (%v)", i, d, res.Stages[i], err)
		}
	}
	kinds := r.kinds()
	if kinds[len(kinds)-1] != agent.EventExited || kinds[len(kinds)-2] != agent.EventStopStage {
		t.Errorf("events = %v: the stages come right before exited", kinds)
	}
}

func TestStagesOfDoesNotCountTheCleanupOfALeftoverAsAStop(t *testing.T) {
	_, stopped := stagesOf([]process.Stage{{Action: process.ActionCleanup, Signal: syscall.SIGKILL, At: epoch}})
	if stopped {
		t.Error("a cleanup after the leader ended is not a stop")
	}
	got, stopped := stagesOf([]process.Stage{
		{Action: process.ActionInterrupt, Signal: syscall.SIGINT, At: epoch.In(time.FixedZone("x", 3600))},
		{Action: process.ActionCleanup, Signal: syscall.SIGKILL, At: epoch},
	})
	if !stopped || len(got) != 2 || got[0].Action != domain.StopActionInterrupt || got[1].Action != domain.StopActionCleanup {
		t.Errorf("stages = %+v, stopped %v", got, stopped)
	}
	for _, s := range got {
		if err := s.Validate(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}
}

func TestAHostThatLeavesNoStrayProcessBehindAfterAStop(t *testing.T) {
	h := newHarness(t)
	lock := filepath.Join(t.TempDir(), "child.lock")
	launches := filepath.Join(t.TempDir(), "launches")
	r := h.start(h.request(claudestub.Scenario{
		SpawnChild: true, ChildLock: lock, LingerAfterResult: true, RecordLaunch: launches,
	}))
	r.waitEvent(agent.EventResult)
	h.stderr.waitFor(t, claudestub.LingeringAfterResultLine)
	if err := r.ex.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel = %v", err)
	}
	res := r.wait()
	if res.Stop != domain.StopCauseCancelled {
		t.Errorf("stop = %q", res.Stop)
	}
	// The stub ends on the interrupt and leaves its child, which ignores SIGINT
	// and SIGTERM, in the process group. The supervisor kills it after the leader.
	lockFree(t, lock)
	if pid := pidOf(t, launches); !processGone(pid) {
		t.Errorf("process %d still exists", pid)
	}
}
