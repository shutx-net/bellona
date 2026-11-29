package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/fsm"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/claudecode"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/testutil/claudestub"
	"github.com/shutx-net/bellona/internal/testutil/fakeclock"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// The end-to-end tests of milestone M1a (SPEC §18): the engine, the Claude Code
// adapter and the stub host (internal/testutil/claudestub) run together against
// a temporary Git repository. One agent is launched through the adapter, its
// result is captured and validated, the launch intent is recorded before the
// launch, and the Turn timeout and the staged cancellation are enforced. The real
// CLI is never started here: the adapter's executable is the link that
// claudestub.Install makes to this test binary (see main_test.go), and the one
// test that runs the real CLI is in realclaude_test.go.
//
// Requirements: R-RUN-02 to R-RUN-07, R-RUN-09, R-RUN-10, R-RUN-15, R-RUN-17,
// R-RUN-20, R-PROC-01, R-PROC-02, R-PROC-04, R-PROC-05, R-PER-08, R-PER-09,
// R-REC-01, R-REC-05, R-WS-05, R-WS-08, R-ERR-05, R-BUD-02, R-BUD-03, R-MAN-04,
// R-CLI-05; T-08, T-12, T-15.
//
// No test sleeps. The time of the engine and of the adapter is one
// fakeclock.Clock. A test that waits for a timeout waits for the timer with
// WaitForDuration and for the host with the line it writes to the log of the
// Turn, and then advances the clock. Every stub that can block has a lifetime
// in real time (e2eLifetime), and every Attempt that a test starts is drained at
// the end of the test, so that a test that fails leaves no process behind.

// The limits of the end-to-end Runs. Turn, startup and grace differ from each
// other and from the 30 s and 2 s timers that Describe leaves on the clock and
// from the remaining Run time of the deadline timer, so that WaitForDuration can
// tell the timers apart.
const (
	e2eTurn     = 10 * time.Minute
	e2eStartup  = 90 * time.Second
	e2eGrace    = 7 * time.Second
	e2eLifetime = 60 // seconds, the real-time life of a stub that blocks

	e2eExecution = `"turnTimeout": "10m", "startupTimeout": "90s", "cancelGracePeriod": "7s"`
)

var e2eStart = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

// countedRuntime counts the launches that reach the adapter, so that a test knows
// exactly how many agents were started, whatever the stub's own record says.
type countedRuntime struct {
	agent.Runtime
	launches atomic.Int32
}

func (c *countedRuntime) Start(ctx context.Context, req agent.Request) (agent.Execution, error) {
	c.launches.Add(1)
	return c.Runtime.Start(ctx, req)
}

func (c *countedRuntime) Resume(ctx context.Context, id domain.SessionID, req agent.Request) (agent.Execution, error) {
	c.launches.Add(1)
	return c.Runtime.Resume(ctx, id, req)
}

// e2eEnv is an env whose engine runs the Claude Code adapter on the stub, on a
// fake clock that serves the engine and the adapter alike.
type e2eEnv struct {
	*env
	fc      *fakeclock.Clock
	adapter *countedRuntime
	// record is the RecordLaunch file of the stub, outside every Run directory.
	record string
	logs   *syncBuffer // the engine's slog output at debug level
}

// newE2E makes an engine that runs the adapter on the stub. execution is further
// members of the execution object of the configuration, after the Turn, startup
// and grace timeouts; agents holds the settings of roles, by role. A mod changes
// the options of the engine.
func newE2E(t *testing.T, execution string, agents map[domain.Role]string, mods ...func(*Options)) *e2eEnv {
	t.Helper()
	fc := fakeclock.New(e2eStart)
	exe, err := claudecode.New(claudecode.Options{Executable: claudestub.Install(t), Clock: fc})
	if err != nil {
		t.Fatal(err)
	}
	adapter := &countedRuntime{Runtime: exe}
	logs := new(syncBuffer)
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	all := append([]func(*Options){func(o *Options) {
		o.Runtime, o.Clock, o.After, o.Logger = adapter, fc.Now, fc.After, logger
	}}, mods...)
	v := newEnv(t, nil, all...)
	members := `"execution": {` + e2eExecution
	if execution != "" {
		members += ", " + execution
	}
	members += "}"
	if len(agents) > 0 {
		members += ", " + agentsJSON(agents)
	}
	v.cfg = configWith(t, members)
	return &e2eEnv{env: v, fc: fc, adapter: adapter, record: filepath.Join(t.TempDir(), "launches"), logs: logs}
}

// engineOn returns a second engine on the same state root, with the same adapter
// and clock and no fault injector, for the tests that open a Run again.
func (v *e2eEnv) engineOn(t *testing.T) *Engine {
	t.Helper()
	eng, err := New(Options{
		StateRoot: v.root, Runtime: v.adapter, Clock: v.fc.Now, After: v.fc.After, Rand: detRand(2),
		Logger: slog.New(slog.NewTextHandler(v.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

// instructions renders the instructions of a Turn that runs the scenario. The
// scenario records its launch in the file of the test and, unless it names one,
// has the life time of a blocking stub.
func (v *e2eEnv) instructions(sc claudestub.Scenario) string {
	if sc.RecordLaunch == "" {
		sc.RecordLaunch = v.record
	}
	if sc.LifetimeSeconds == 0 {
		sc.LifetimeSeconds = e2eLifetime
	}
	return "Implement the requested change.\n" + claudestub.Directive(sc)
}

// ready creates a Run in Executing whose Phases are Ready.
func (v *e2eEnv) ready(t *testing.T, phases ...domain.PhaseID) *Run {
	t.Helper()
	return readyRun(t, v.env, phases...)
}

// start launches an Implementer Attempt for the Phase in the workspace with the
// scenario, and drains it at the end of the test.
func (v *e2eEnv) start(t *testing.T, run *Run, phase domain.PhaseID, workspace string, sc claudestub.Scenario) domain.AttemptID {
	t.Helper()
	id, err := run.StartAttempt(testCtx(t), AttemptSpec{
		Role: domain.RoleImplementer, PhaseID: phase, Workspace: workspace, BaseCommit: testBase, Instructions: v.instructions(sc),
	})
	if err != nil {
		t.Fatalf("StartAttempt: %v", err)
	}
	v.drainAtEnd(t, run, id)
	return id
}

// drainAtEnd registers the cleanup that ends an Attempt that is still running
// when the test ends, which happens only when the test failed: it asks for the
// cancellation and drives the staged stop on the fake clock until the Attempt has
// ended. It runs before the cleanup that closes the Run.
func (v *e2eEnv) drainAtEnd(t *testing.T, run *Run, id domain.AttemptID) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = run.cancelAttempt(ctx, id) // an error says that the Attempt has ended
		for ctx.Err() == nil {
			s, err := run.State(ctx)
			if err != nil {
				return // the handle is closed or stopped
			}
			if a, ok := s.Attempt(id); !ok || (a.State != domain.AttemptStateScheduled && a.State != domain.AttemptStateRunning) {
				return
			}
			v.fc.Advance(e2eGrace)
			runtime.Gosched()
		}
		t.Errorf("the drain of %s timed out: its process may still run", id)
	})
}

// awaitStarted waits until the host has started: the adapter parsed its init
// record, which is what ends the startup timeout, and reported it, which the
// worker logged, and the Attempt is Running, so that the clock is not advanced
// before the launch is confirmed. The init record in stdout.log is not a safe
// signal, because the log is written before the adapter parses the record.
func (v *e2eEnv) awaitStarted(t *testing.T, run *Run, id domain.AttemptID) {
	t.Helper()
	runDir := v.runDir(run.ID())
	waitFor(t, "the session_started event of "+string(id), func() bool {
		return strings.Contains(logText(runDir, id, domain.LogEvents), `"kind":"`+string(agent.EventSessionStarted)+`"`)
	})
	waitForAttempt(t, run, id, domain.AttemptStateRunning)
}

// awaitLogLine waits until a log of the first Turn contains the text.
func (v *e2eEnv) awaitLogLine(t *testing.T, run *Run, id domain.AttemptID, name domain.LogName, text string) {
	t.Helper()
	runDir := v.runDir(run.ID())
	waitFor(t, fmt.Sprintf("%q in the %s of %s", text, name, id), func() bool {
		return strings.Contains(logText(runDir, id, name), text)
	})
}

// awaitEnd waits for the Attempt to end and returns it.
func awaitEnd(t *testing.T, run *Run, id domain.AttemptID) projection.Attempt {
	t.Helper()
	a, err := run.AwaitAttempt(testCtx(t), id)
	if err != nil {
		t.Fatalf("AwaitAttempt: %v", err)
	}
	return a
}

// logText returns a log of the first Turn as text; a log that cannot be read is
// empty. It never fails the test, so a poll can use it.
func logText(runDir string, id domain.AttemptID, name domain.LogName) string {
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.TurnLogPath(id, 1, name))))
	if err != nil {
		return ""
	}
	return string(data)
}

// stdoutRecords decodes the lines of stdout.log that are JSON objects.
func stdoutRecords(t testing.TB, runDir string, id domain.AttemptID) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.Lines(string(readTurnLog(t, runDir, id, domain.LogStdout))) {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// stdoutRecordsOfType returns the records of the type in stdout.log.
func stdoutRecordsOfType(t testing.TB, runDir string, id domain.AttemptID, typ string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, m := range stdoutRecords(t, runDir, id) {
		if m["type"] == typ {
			out = append(out, m)
		}
	}
	return out
}

// stdoutRecord returns the first record of the type in stdout.log.
func stdoutRecord(t testing.TB, runDir string, id domain.AttemptID, typ string) map[string]any {
	t.Helper()
	for _, m := range stdoutRecords(t, runDir, id) {
		if m["type"] == typ {
			return m
		}
	}
	t.Fatalf("stdout.log of %s has no %s record", id, typ)
	return nil
}

// launchLine is one line of the RecordLaunch file: the process and the session
// of one launch of the stub.
type launchLine struct {
	pid     int
	session string
}

// launchesOf returns the launches that the stub recorded. A file that does not
// exist holds none. It never fails the test, so that the fault injector, which
// runs in the control loop, can use it.
func launchesOf(path string) []launchLine {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []launchLine
	for line := range strings.Lines(string(data)) {
		pid, session, ok := strings.Cut(strings.TrimSpace(line), " ")
		n, err := strconv.Atoi(pid)
		if !ok || err != nil {
			continue
		}
		out = append(out, launchLine{pid: n, session: session})
	}
	return out
}

// processGone reports whether no process has the ID. A process that has ended
// but is not reaped still has it.
func processGone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// lockHeld reports whether another process holds the flock on the file.
func lockHeld(t testing.TB, f *os.File) bool {
	t.Helper()
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	switch {
	case err == nil:
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return false
	case errors.Is(err, syscall.EWOULDBLOCK):
		return true
	}
	t.Fatalf("flock: %v", err)
	return false
}

// payloadOf returns the payload of type P that is committed for the Attempt, and
// its position in the journal.
func payloadOf[P domain.Payload](t testing.TB, runDir string, id domain.AttemptID, of func(P) domain.AttemptID) (p P, at int) {
	t.Helper()
	at = -1
	for i, ev := range readEvents(t, runDir) {
		if q, ok := ev.Payload.(P); ok && of(q) == id {
			p, at = q, i
		}
	}
	return p, at
}

func outputExists(t testing.TB, runDir string, id domain.AttemptID) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.AttemptOutputPath(id, 1))))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func stageActions(stages []domain.StopStage) []domain.StopAction {
	var out []domain.StopAction
	for _, s := range stages {
		out = append(out, s.Action)
	}
	return out
}

func exitCodeOf(t testing.TB, rec artifact.TurnRecord) int {
	t.Helper()
	if rec.ExitCode == nil {
		t.Fatalf("the Turn record has no exit code (signal %q)", rec.Signal)
	}
	return *rec.ExitCode
}

// requireNoUsage fails the test unless every member of the usage is absent.
func requireNoUsage(t testing.TB, what string, u domain.Usage) {
	t.Helper()
	if !u.IsZero() {
		t.Errorf("%s reports the usage %+v, want none", what, u)
	}
}

// requireNoTotals fails the test unless every member of the aggregate is absent.
func requireNoTotals(t testing.TB, what string, u projection.UsageTotals) {
	t.Helper()
	if u.InputTokens != nil || u.OutputTokens != nil || u.CacheCreationInputTokens != nil ||
		u.CacheReadInputTokens != nil || u.CostUSD != nil {
		t.Errorf("%s reports the totals %+v, want none", what, u)
	}
}

// delegationTools are the tools that the adapter removes for a role that may not
// delegate (SPEC §11.1).
var delegationTools = []string{"Task", "Workflow", "RemoteTrigger", "SendMessage"}

// ---------------------------------------------------------------------------
// The acceptance condition of M1a
// ---------------------------------------------------------------------------

// TestE2EAcceptance is the M1a acceptance condition: one agent is launched
// through the adapter in a temporary Git repository, its result is captured and
// validated, and the launch intent is recorded before the launch (R-REC-01).
func TestE2EAcceptance(t *testing.T) {
	v := newE2E(t, "", nil)
	run := v.ready(t, phase1)
	runDir := v.runDir(run.ID())
	workspace := gitrepo.New(t)
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	headBefore := gitrepo.Git(t, workspace, "rev-parse", "HEAD")

	id := v.start(t, run, phase1, workspace, claudestub.Scenario{ReportEnv: true})
	a := awaitEnd(t, run, id)
	if a.State != domain.AttemptStateFinished || a.Output.IsZero() || a.Turn.IsZero() {
		t.Fatalf("the Attempt is %s (outcome %q, detail %q), want Finished with output and a Turn record", a.State, a.Outcome, a.Detail)
	}

	// The launch intent comes first (R-REC-01): the journal holds AttemptScheduled,
	// with the binding and the session, before AttemptStarted, and that before the
	// completion with its output, Turn record and usage.
	scheduled, iScheduled := payloadOf(t, runDir, id, func(p domain.AttemptScheduled) domain.AttemptID { return p.AttemptID })
	_, iStarted := payloadOf(t, runDir, id, func(p domain.AttemptStarted) domain.AttemptID { return p.AttemptID })
	finished, iFinished := payloadOf(t, runDir, id, func(p domain.AttemptFinished) domain.AttemptID { return p.AttemptID })
	if iScheduled < 0 || iStarted < 0 || iFinished < 0 || !(iScheduled < iStarted && iStarted < iFinished) {
		t.Fatalf("the journal positions of AttemptScheduled, AttemptStarted and AttemptFinished are %d, %d and %d, want them in order",
			iScheduled, iStarted, iFinished)
	}
	if scheduled.Binding.Path != domain.AttemptBindingPath(id) || scheduled.SessionID == "" || scheduled.SessionID != a.SessionID {
		t.Errorf("AttemptScheduled carries the binding %q and the session %q (the Attempt has %q)",
			scheduled.Binding.Path, scheduled.SessionID, a.SessionID)
	}
	if finished.Output.Path != domain.AttemptOutputPath(id, 1) || finished.Turn.Path != domain.TurnRecordPath(id, 1) {
		t.Errorf("AttemptFinished refers to the output %q and the Turn record %q", finished.Output.Path, finished.Turn.Path)
	}
	binding := readBinding(t, runDir, id)
	if binding.SessionID != scheduled.SessionID || binding.Runtime != claudecode.Name || binding.Workspace != workspace {
		t.Errorf("the binding %+v does not match the launch intent", binding)
	}

	// The stub saw exactly one launch, in the session of the intent (R-RUN-17).
	lines := launchesOf(v.record)
	if len(lines) != 1 || lines[0].session != string(scheduled.SessionID) || v.adapter.launches.Load() != 1 {
		t.Fatalf("the stub recorded the launches %+v and the adapter started %d, want one launch of session %s",
			lines, v.adapter.launches.Load(), scheduled.SessionID)
	}

	// The output is the validated Implementation result (R-RUN-02).
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.AttemptOutputPath(id, 1))))
	if err != nil {
		t.Fatal(err)
	}
	result, err := artifact.DecodeImplementationResult(data)
	if err != nil || result.Status != artifact.StatusImplemented || result.Summary != "done by the stub" {
		t.Errorf("output.json decodes to %+v (%v)", result, err)
	}

	// The Turn record keeps the receipt, the usage, the environment and the logs.
	rec := readTurnRecord(t, runDir, id)
	r := rec.Receipt
	if r.WorkingDirectory != resolved || r.SessionID != string(scheduled.SessionID) || r.HostVersion != claudestub.Version {
		t.Errorf("the receipt has cwd %q (want %q), session %q (want %q) and host version %q (want %q)",
			r.WorkingDirectory, resolved, r.SessionID, scheduled.SessionID, r.HostVersion, claudestub.Version)
	}
	for _, tool := range delegationTools {
		if slices.Contains(r.Tools, tool) {
			t.Errorf("the receipt lists the delegation tool %s", tool)
		}
	}
	for _, tool := range []string{"Bash", "Read", "Edit", "ListAgents"} {
		if !slices.Contains(r.Tools, tool) {
			t.Errorf("the receipt lacks the tool %s: %v", tool, r.Tools)
		}
	}
	removed := slices.Sorted(slices.Values(rec.Request.DelegationToolsRemoved))
	if !slices.Equal(removed, slices.Sorted(slices.Values(delegationTools))) {
		t.Errorf("the Turn record lists the removed tools %v, want %v", removed, delegationTools)
	}
	if rec.Runtime != claudecode.Name || rec.SessionID != scheduled.SessionID || rec.Outcome != domain.OutcomeCompleted ||
		rec.Stop != "" || len(rec.ReceiptMismatches) != 0 || rec.OutputDiscarded {
		t.Errorf("the Turn record %+v", rec)
	}
	u := rec.Usage
	if u.InputTokens == nil || *u.InputTokens != 1200 || u.OutputTokens == nil || *u.OutputTokens != 300 ||
		u.CacheCreationInputTokens == nil || *u.CacheCreationInputTokens != 5300 ||
		u.CacheReadInputTokens == nil || *u.CacheReadInputTokens != 0 ||
		u.CostUSD == nil || *u.CostUSD != claudestub.DefaultCostUSD || u.Form != domain.UsageFormSessionCumulative {
		t.Errorf("the Turn record has the usage %+v, want 1200 in, 300 out, 5300 cache creation, a reported 0 cache read and the cost", u)
	}
	if finished.Usage.CacheReadInputTokens == nil || a.Usage.CacheReadInputTokens == nil {
		t.Errorf("the completion event %+v and the Attempt %+v do not keep the reported 0 cache read", finished.Usage, a.Usage)
	}
	for _, su := range stateOf(t, run).SessionUsage() {
		if su.SessionID == scheduled.SessionID && (su.Totals.CacheReadInputTokens == nil || *su.Totals.CacheReadInputTokens != 0) {
			t.Errorf("the usage of the session has the totals %+v, want a reported 0 cache read", su.Totals)
		}
	}
	names := stdoutRecord(t, runDir, id, "stub_env")["names"].([]any)
	var seen []string
	for _, n := range names {
		seen = append(seen, n.(string))
	}
	if !slices.Equal(seen, rec.Request.Environment) {
		t.Errorf("the stub's environment %v differs from the names in the Turn record %v", seen, rec.Request.Environment)
	}
	for _, name := range []string{"HOME", "PATH", "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"} {
		if !slices.Contains(rec.Request.Environment, name) {
			t.Errorf("the Turn record lacks the variable %s: %v", name, rec.Request.Environment)
		}
	}
	for _, l := range []struct {
		name domain.LogName
		log  artifact.LogRecord
	}{{domain.LogStdout, rec.Logs.Stdout}, {domain.LogStderr, rec.Logs.Stderr}, {domain.LogEvents, rec.Logs.Events}} {
		if want := domain.TurnLogPath(id, 1, l.name); l.log.Path != want || l.log.Bytes == 0 || l.log.Dropped != 0 {
			t.Errorf("the Turn record describes the log %s as %+v, want %s with bytes and none dropped", l.name, l.log, want)
		}
	}

	// The logs hold what the host wrote: the init record and the result record.
	initRecord := stdoutRecord(t, runDir, id, "system")
	if initRecord["subtype"] != "init" || initRecord["cwd"] != resolved {
		t.Errorf("the first system record of stdout.log is %v, want the init record of %s", initRecord, resolved)
	}
	if res := stdoutRecord(t, runDir, id, "result"); res["subtype"] != "success" || res["structured_output"] == nil {
		t.Errorf("the result record is %v", res)
	}
	if !strings.Contains(logText(runDir, id, domain.LogStderr), claudestub.ReadyLine) {
		t.Error("stderr.log does not hold the stub's standard error")
	}

	// Bellona changed nothing in the workspace, and the Run lives elsewhere (R-WS-08).
	if status := gitrepo.Git(t, workspace, "status", "--porcelain"); status != "" {
		t.Errorf("the workspace has changes:\n%s", status)
	}
	if head := gitrepo.Git(t, workspace, "rev-parse", "HEAD"); head != headBefore {
		t.Errorf("HEAD moved from %s to %s", headBefore, head)
	}
	entries, err := os.ReadDir(workspace)
	if err != nil || len(entries) != 2 { // .git and README.md
		t.Errorf("the workspace holds %d entries (%v), want .git and README.md", len(entries), err)
	}
	if strings.HasPrefix(runDir+"/", resolved+"/") || strings.HasPrefix(resolved+"/", runDir+"/") {
		t.Errorf("the Run directory %s and the workspace %s overlap", runDir, resolved)
	}

	// The manifest records the runtime and its version, and an entry per role (R-MAN-04).
	m := readManifest(t, runDir)
	if len(m.Runtimes) != 1 || m.Runtimes[0].Name != claudecode.Name || m.Runtimes[0].Version != claudestub.Version {
		t.Errorf("the manifest records the runtimes %+v, want claude-code %s", m.Runtimes, claudestub.Version)
	}
	for _, role := range domain.Roles() {
		if rec := agentRecord(t, m, role); rec.Runtime != claudecode.Name || !rec.DelegationEnforced {
			t.Errorf("the manifest records %+v for %s", rec, role)
		}
	}

	// Replay equals the live state, and opening the Run launches nothing.
	live := stateOf(t, run)
	equalStates(t, "Replay(events.jsonl) against the live state", replayed(t, runDir), live)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	reopened, rep := v.open(v.engineOn(t), run.ID(), OpenParams{
		CurrentRuntimeVersions: map[string]string{claudecode.Name: claudestub.Version},
	})
	if len(rep.UncertainAttempts) != 0 || len(rep.RuntimeChanges) != 0 || rep.RecoveredTail != nil || rep.SnapshotRebuilt {
		t.Errorf("Open reports %+v for a Run that ended cleanly", rep)
	}
	equalStates(t, "the reopened Run against the live state", live, stateOf(t, reopened))
	if got := len(launchesOf(v.record)); got != 1 || v.adapter.launches.Load() != 1 {
		t.Errorf("after Open the stub recorded %d launches and the adapter started %d, want 1 and 1", got, v.adapter.launches.Load())
	}
}

// R-PROC-01, R-PROC-02, R-PROC-04 (T-15): a host that ignores the interrupt and
// the termination and has a child is stopped in stages when the Turn timeout
// expires, and the whole process group is reaped.
func TestE2ETurnTimeoutStopsTheProcessGroupInStages(t *testing.T) {
	v := newE2E(t, "", nil)
	run := v.ready(t, phase1)
	runDir := v.runDir(run.ID())
	lock := filepath.Join(t.TempDir(), "child.lock")

	id := v.start(t, run, phase1, gitrepo.New(t), claudestub.Scenario{
		IgnoreSignals: true, SpawnChild: true, ChildLock: lock, HangBeforeResult: true,
	})
	v.awaitStarted(t, run, id)
	// The stub waits for its child to hold the lock before it writes the init
	// record, so the lock is held now, and so the child exists.
	f, err := os.OpenFile(lock, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // the file is only probed for its lock; a close error loses nothing
	if !lockHeld(t, f) {
		t.Fatal("the child of the stub does not hold its lock")
	}
	pid := launchesOf(v.record)[0].pid
	turnAt := v.fc.Now()

	// The Turn timeout starts the stop: the interrupt first. Each following stage
	// comes one grace period later, and waits for the timer of the stage before it,
	// which is registered after the stage was sent.
	v.fc.Advance(e2eTurn)
	v.awaitLogLine(t, run, id, domain.LogStderr, claudestub.IgnoredInterruptLine)
	if err := v.fc.WaitForDuration(testCtx(t), e2eGrace); err != nil {
		t.Fatal(err)
	}
	v.fc.Advance(e2eGrace)
	v.awaitLogLine(t, run, id, domain.LogStderr, claudestub.IgnoredTerminateLine)
	if err := v.fc.WaitForDuration(testCtx(t), e2eGrace); err != nil {
		t.Fatal(err)
	}
	v.fc.Advance(e2eGrace)

	a := awaitEnd(t, run, id)
	if a.State != domain.AttemptStateTimedOut || !a.Output.IsZero() || outputExists(t, runDir, id) {
		t.Fatalf("the Attempt is %s with output %+v, want TimedOut and no output", a.State, a.Output)
	}
	if _, at := payloadOf(t, runDir, id, func(p domain.AttemptTimedOut) domain.AttemptID { return p.AttemptID }); at < 0 {
		t.Error("the journal has no AttemptTimedOut event for the Attempt")
	}
	rec := readTurnRecord(t, runDir, id)
	if rec.Stop != domain.StopCauseTurnTimeout || rec.Signal != "SIGKILL" || rec.ExitCode != nil || rec.Outcome != domain.OutcomeInterrupted {
		t.Errorf("the Turn record has stop %q, signal %q, exit code %v and outcome %q", rec.Stop, rec.Signal, rec.ExitCode, rec.Outcome)
	}
	// The three stages come in order. When the kill had not yet ended every member of
	// the group by the time the leader was reaped, which depends on how busy the
	// machine is, the supervisor sends one more kill to what remained, and the Turn
	// record lists it as a cleanup after the stages.
	stages := rec.Stages
	if n := len(stages); n == 4 && stages[3].Action == domain.StopActionCleanup {
		stages = stages[:3]
	}
	if got, want := stageActions(stages), []domain.StopAction{domain.StopActionInterrupt, domain.StopActionTerminate, domain.StopActionKill}; !slices.Equal(got, want) {
		t.Fatalf("the stages are %v, want %v (and at most a cleanup after them)", stageActions(rec.Stages), want)
	}
	for i, st := range stages {
		if want := turnAt.Add(e2eTurn + time.Duration(i)*e2eGrace); !st.At.Equal(want) {
			t.Errorf("stage %s was sent at %s, want %s", st.Action, st.At, want)
		}
	}
	if !strings.Contains(rec.Detail, "Turn timeout of 10m0s") {
		t.Errorf("the Turn record's detail %q does not name the Turn timeout", rec.Detail)
	}
	if rec.PipesHeldOpen {
		t.Error("the Turn record says that pipes were held open")
	}

	// The process group is gone: the leader was reaped, and the child, which
	// ignored both signals, released its lock when the kill reached it.
	waitFor(t, "the lock of the child to be released", func() bool { return !lockHeld(t, f) })
	waitFor(t, "the leader to be reaped", func() bool { return processGone(pid) })
}

// R-PROC-05, R-PROC-04: output that a host produces while its Turn is being
// stopped is kept in the logs and never accepted.
func TestE2EOutputDuringTheInterruptIsKeptButNotAccepted(t *testing.T) {
	v := newE2E(t, "", nil)
	run := v.ready(t, phase1)
	runDir := v.runDir(run.ID())

	id := v.start(t, run, phase1, gitrepo.New(t), claudestub.Scenario{HangBeforeResult: true, InterruptResult: true})
	// The marker is written after the signal handling is installed and after the
	// init record; the host is waiting for its result.
	v.awaitLogLine(t, run, id, domain.LogStderr, claudestub.HangingBeforeResultLine)
	v.awaitStarted(t, run, id)
	if err := run.cancelAttempt(testCtx(t), id); err != nil {
		t.Fatal(err)
	}

	a := awaitEnd(t, run, id)
	if a.State != domain.AttemptStateCancelled || !a.Output.IsZero() || outputExists(t, runDir, id) {
		t.Fatalf("the Attempt is %s with output %+v, want Cancelled and no output.json", a.State, a.Output)
	}
	rec := readTurnRecord(t, runDir, id)
	if rec.Stop != domain.StopCauseCancelled || rec.CancelCause != artifact.CancelCauseRequested || !rec.OutputDiscarded {
		t.Errorf("the Turn record has stop %q, cancel cause %q and outputDiscarded %v", rec.Stop, rec.CancelCause, rec.OutputDiscarded)
	}
	if got := stageActions(rec.Stages); !slices.Equal(got, []domain.StopAction{domain.StopActionInterrupt}) {
		t.Errorf("the stages are %v, want only the interrupt: the host ended during it", got)
	}
	// The interrupt result, with its structured output, is in the log.
	res := stdoutRecord(t, runDir, id, "result")
	output, ok := res["structured_output"].(map[string]any)
	if res["subtype"] != "success" || !ok || output["summary"] != "done by the stub" {
		t.Errorf("stdout.log holds the result record %v, want the interrupt result with its structured output", res)
	}
}

// R-RUN-07, R-WS-05: a variable that is not named in agents.<role>.env never
// reaches the host, and no value of a named variable is written anywhere.
func TestE2ECanarySecretNeverLeaks(t *testing.T) {
	secrets := make([]string, 2)
	for i := range secrets {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			t.Fatal(err)
		}
		secrets[i] = hex.EncodeToString(b)
	}
	const named, unnamed = "BELLONA_E2E_CANARY_NAMED", "BELLONA_E2E_CANARY_UNNAMED"
	t.Setenv(named, secrets[0])
	t.Setenv(unnamed, secrets[1])

	v := newE2E(t, "", map[domain.Role]string{domain.RoleImplementer: fmt.Sprintf(`"env": [%q]`, named)})
	run := v.ready(t, phase1)
	runDir := v.runDir(run.ID())
	id := v.start(t, run, phase1, gitrepo.New(t), claudestub.Scenario{ReportEnv: true})
	if a := awaitEnd(t, run, id); a.State != domain.AttemptStateFinished {
		t.Fatalf("the Attempt is %s: %s", a.State, a.Detail)
	}

	// The stub saw the name that the role lists and not the other one.
	var seen []string
	for _, n := range stdoutRecord(t, runDir, id, "stub_env")["names"].([]any) {
		seen = append(seen, n.(string))
	}
	if !slices.Contains(seen, named) || slices.Contains(seen, unnamed) {
		t.Errorf("the stub's environment is %v: want %s and not %s", seen, named, unnamed)
	}
	// The names, and only the names, are recorded.
	if rec := readTurnRecord(t, runDir, id); !slices.Contains(rec.Request.Environment, named) || slices.Contains(rec.Request.Environment, unnamed) {
		t.Errorf("the Turn record lists the variables %v", rec.Request.Environment)
	}
	policy, err := os.ReadFile(filepath.Join(runDir, domain.PolicyPath))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(policy, []byte(named)) || bytes.Contains(policy, []byte(unnamed)) {
		t.Errorf("policy.json does not name exactly the first variable:\n%s", policy)
	}

	// No file of the state root, the logs included, and no log record holds a value.
	files := fileSet(t, v.root)
	var regular int
	for name, data := range files {
		if strings.HasSuffix(name, "/") {
			continue
		}
		regular++
		for i, secret := range secrets {
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("%s holds the value of canary %d", name, i)
			}
		}
	}
	if regular < 10 {
		t.Errorf("the state root holds only %d files: the search covered too little", regular)
	}
	for i, secret := range secrets {
		if strings.Contains(v.logs.String(), secret) {
			t.Errorf("the engine's log holds the value of canary %d", i)
		}
	}
}

// R-RUN-05, R-RUN-15: a launch receipt that contradicts what Bellona set makes the
// Attempt fail with MissingEnvironment, and its output is never accepted.
func TestE2EReceiptThatContradictsTheLaunchFailsTheAttempt(t *testing.T) {
	const otherSession = "00000000-0000-4000-8000-000000000001"
	for _, tc := range []struct {
		name    string
		receipt claudestub.ReceiptOverride
		field   domain.ReceiptField
	}{
		{"the working directory", claudestub.ReceiptOverride{Cwd: "/elsewhere/not-the-workspace"}, domain.ReceiptFieldWorkingDirectory},
		{"the session", claudestub.ReceiptOverride{SessionID: otherSession}, domain.ReceiptFieldSessionID},
		{"a removed tool", claudestub.ReceiptOverride{AddTools: []string{"Task"}}, domain.ReceiptFieldTools},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newE2E(t, "", nil)
			run := v.ready(t, phase1)
			runDir := v.runDir(run.ID())
			// The host lingers after its result, so it is still alive when the
			// adapter reads the init record and stops it.
			id := v.start(t, run, phase1, gitrepo.New(t), claudestub.Scenario{Receipt: tc.receipt, LingerAfterResult: true})

			a := awaitEnd(t, run, id)
			if a.State != domain.AttemptStateFailed || a.ErrorClass != domain.ErrorClassMissingEnvironment || !a.Output.IsZero() {
				t.Fatalf("the Attempt is %s with the error class %q and output %+v, want Failed with MissingEnvironment", a.State, a.ErrorClass, a.Output)
			}
			if outputExists(t, runDir, id) {
				t.Error("output.json was written for a Turn whose receipt contradicts the launch")
			}
			rec := readTurnRecord(t, runDir, id)
			if rec.Stop != domain.StopCauseReceiptMismatch || len(rec.ReceiptMismatches) != 1 || rec.ReceiptMismatches[0].Field != tc.field {
				t.Errorf("the Turn record has stop %q and the mismatches %+v, want one for %s", rec.Stop, rec.ReceiptMismatches, tc.field)
			}
			if !strings.Contains(a.Detail, string(tc.field)) {
				t.Errorf("the detail %q does not name the field %s", a.Detail, tc.field)
			}
		})
	}
}

// foreignSession wraps a runtime so that the host runs under another session than
// the one that Bellona set: Start passes the adapter a request with the session
// replaced, so that the stub is launched with --session-id other and reports it in
// its result record, which the adapter parses as it does any result. Wait then puts
// the session that Bellona really set back into Result.Launch, because that is what
// the engine compares the result with. The stub has no member for a result session
// of its own (its init record has one, ReceiptOverride.SessionID, and the result
// keeps the real session), so this wrapper stands for a host that ignores
// --session-id. The process, the adapter's parse of the result record and the
// engine are the real ones.
type foreignSession struct {
	agent.Runtime
	session domain.SessionID
}

func (r *foreignSession) Start(ctx context.Context, req agent.Request) (agent.Execution, error) {
	set := req.SessionID
	req.SessionID = r.session
	e, err := r.Runtime.Start(ctx, req)
	if err != nil {
		return nil, err
	}
	return &foreignSessionExecution{Execution: e, set: set}, nil
}

type foreignSessionExecution struct {
	agent.Execution
	set domain.SessionID // the session that Bellona set
}

func (e *foreignSessionExecution) Wait() (agent.Result, error) {
	res, err := e.Execution.Wait()
	res.Launch.SessionID = e.set
	return res, err
}

// R-RUN-05: a result whose session ID differs from the one that Bellona set at
// launch is a contradiction like a launch receipt that differs, also when the host
// sent no init record: the Attempt fails with MissingEnvironment, the Turn record
// lists the mismatch, and the output, which is valid, is never accepted. Without the
// difference, the lack of an init record alone fails nothing.
func TestE2EResultSessionThatDiffersFailsTheAttemptWithoutAnInitRecord(t *testing.T) {
	const otherSession = "00000000-0000-4000-8000-000000000002"
	noInit := claudestub.Scenario{Receipt: claudestub.ReceiptOverride{OmitInit: true}}

	t.Run("the session of the result differs", func(t *testing.T) {
		v := newE2E(t, "", nil, func(o *Options) { o.Runtime = &foreignSession{Runtime: o.Runtime, session: otherSession} })
		run := v.ready(t, phase1)
		runDir := v.runDir(run.ID())
		id := v.start(t, run, phase1, gitrepo.New(t), noInit)

		a := awaitEnd(t, run, id)
		if a.State != domain.AttemptStateFailed || a.ErrorClass != domain.ErrorClassMissingEnvironment || !a.Output.IsZero() {
			t.Fatalf("the Attempt is %s with the error class %q and output %+v, want Failed with MissingEnvironment", a.State, a.ErrorClass, a.Output)
		}
		if outputExists(t, runDir, id) {
			t.Error("output.json was written for a Turn whose session contradicts the launch")
		}
		if got := len(stdoutRecordsOfType(t, runDir, id, "system")); got != 0 {
			t.Fatalf("stdout.log holds %d system records: the host sent an init record, which the test excludes", got)
		}
		set := a.SessionID
		if set == "" || set == otherSession {
			t.Fatalf("the Attempt has the session %q", set)
		}
		// The host reported the other session in its own result record: the
		// mismatch comes from what the adapter parsed, not from a rewritten Result.
		results := stdoutRecordsOfType(t, runDir, id, "result")
		if len(results) != 1 || results[0]["session_id"] != otherSession {
			t.Fatalf("stdout.log holds the result records %v, want one that reports the session %s", results, otherSession)
		}
		rec := readTurnRecord(t, runDir, id)
		if rec.SessionID != otherSession {
			t.Errorf("the Turn record has the session %q, want the one that the host reported, %s", rec.SessionID, otherSession)
		}
		want := domain.ReceiptMismatch{Field: domain.ReceiptFieldSessionID, Expected: string(set), Reported: otherSession}
		if len(rec.ReceiptMismatches) != 1 || rec.ReceiptMismatches[0] != want {
			t.Errorf("the Turn record lists %+v, want [%+v]", rec.ReceiptMismatches, want)
		}
		if !rec.Receipt.IsZero() || rec.Stop != "" || !rec.OutputDiscarded || rec.Outcome != domain.OutcomeCompleted {
			t.Errorf("the Turn record has receipt %+v, stop %q, outputDiscarded %v and outcome %q: want no receipt, no stop, the output discarded and the outcome the host reported",
				rec.Receipt, rec.Stop, rec.OutputDiscarded, rec.Outcome)
		}
		if !strings.Contains(a.Detail, string(set)) || !strings.Contains(a.Detail, otherSession) {
			t.Errorf("the detail %q does not show the two sessions", a.Detail)
		}
	})

	t.Run("the session of the result agrees: no init record is no contradiction", func(t *testing.T) {
		v := newE2E(t, "", nil)
		run := v.ready(t, phase1)
		id := v.start(t, run, phase1, gitrepo.New(t), noInit)
		a := awaitEnd(t, run, id)
		if a.State != domain.AttemptStateFinished {
			t.Fatalf("the Attempt is %s (%q), want Finished", a.State, a.Detail)
		}
		if rec := readTurnRecord(t, v.runDir(run.ID()), id); len(rec.ReceiptMismatches) != 0 || !rec.Receipt.IsZero() {
			t.Errorf("the Turn record has the mismatches %+v and the receipt %+v", rec.ReceiptMismatches, rec.Receipt)
		}
	})
}

// R-RUN-03: a result with the subtype success and is_error true is a failure, never
// a finished Attempt, and the exit status of the host is recorded.
func TestE2EAnAPIErrorResultFailsTheAttempt(t *testing.T) {
	v := newE2E(t, "", nil)
	run := v.ready(t, phase1)
	runDir := v.runDir(run.ID())
	id := v.start(t, run, phase1, gitrepo.New(t), claudestub.Scenario{Result: claudestub.ResultAPIError})

	a := awaitEnd(t, run, id)
	if a.State != domain.AttemptStateFailed || a.Outcome != domain.OutcomeFailed || a.ErrorClass != "" || !a.Output.IsZero() {
		t.Fatalf("the Attempt is %s with outcome %q, error class %q and output %+v, want Failed with the outcome failed",
			a.State, a.Outcome, a.ErrorClass, a.Output)
	}
	if outputExists(t, runDir, id) {
		t.Error("output.json was written for a failed Turn")
	}
	rec := readTurnRecord(t, runDir, id)
	if rec.Outcome != domain.OutcomeFailed || exitCodeOf(t, rec) != 1 || rec.Stop != "" {
		t.Errorf("the Turn record has outcome %q, exit code %v and stop %q", rec.Outcome, rec.ExitCode, rec.Stop)
	}
}

// R-RUN-06: the calls that the host refused are recorded with the Turn. They never
// fail an Attempt that produced valid output; for an Attempt that failed without
// acceptable output they make the error class MissingEnvironment.
func TestE2ERefusedCallsAreRecorded(t *testing.T) {
	denial := claudestub.Denial{Tool: "Bash", ToolUseID: "toolu_e2e_01"}
	want := []domain.PermissionDenial{{Tool: "Bash", ToolUseID: "toolu_e2e_01"}}
	for _, tc := range []struct {
		name  string
		sc    claudestub.Scenario
		state domain.AttemptState
		class domain.ErrorClass
	}{
		{"valid output", claudestub.Scenario{Denials: []claudestub.Denial{denial}}, domain.AttemptStateFinished, ""},
		{"no acceptable output", claudestub.Scenario{Result: claudestub.ResultAPIError, Denials: []claudestub.Denial{denial}},
			domain.AttemptStateFailed, domain.ErrorClassMissingEnvironment},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newE2E(t, "", nil)
			run := v.ready(t, phase1)
			id := v.start(t, run, phase1, gitrepo.New(t), tc.sc)
			a := awaitEnd(t, run, id)
			if a.State != tc.state || a.ErrorClass != tc.class {
				t.Errorf("the Attempt is %s with the error class %q, want %s with %q", a.State, a.ErrorClass, tc.state, tc.class)
			}
			if rec := readTurnRecord(t, v.runDir(run.ID()), id); !slices.Equal(rec.PermissionDenials, want) {
				t.Errorf("the Turn record lists the refused calls %+v, want %+v", rec.PermissionDenials, want)
			}
		})
	}
}

// R-ERR-05, R-BUD-02, R-REC-05: the per-Turn step cap reaches the host and its
// exhaustion fails the Attempt without suspending the Run; a retry is a new
// Attempt in a new session and leaves the first Attempt's files as they were.
func TestE2ETurnCapAndRetry(t *testing.T) {
	v := newE2E(t, `"maxAgentSteps": 3`, nil)
	run := v.ready(t, phase1)
	runDir := v.runDir(run.ID())
	workspace := gitrepo.New(t)

	first := v.start(t, run, phase1, workspace, claudestub.Scenario{Result: claudestub.ResultMaxTurns, ReportArgs: true})
	a := awaitEnd(t, run, first)
	if a.State != domain.AttemptStateFailed || a.ErrorClass != domain.ErrorClassTurnLimitReached || a.Outcome != domain.OutcomeLimitReached {
		t.Fatalf("the Attempt is %s with the error class %q and outcome %q, want Failed with TurnLimitReached", a.State, a.ErrorClass, a.Outcome)
	}
	args := stdoutRecord(t, runDir, first, "stub_args")["args"].([]any)
	var steps string
	for i, arg := range args {
		if arg == "--max-turns" && i+1 < len(args) {
			steps, _ = args[i+1].(string)
		}
	}
	if steps != "3" {
		t.Errorf("the host's arguments are %v, want --max-turns 3", args)
	}
	rec := readTurnRecord(t, runDir, first)
	if want := []artifact.CapRecord{{Limit: domain.LimitMaxAgentSteps, Value: "3", Applied: true}}; !slices.Equal(rec.Request.Caps, want) {
		t.Errorf("the Turn record has the caps %+v, want %+v", rec.Request.Caps, want)
	}
	s := stateOf(t, run)
	if s.Run.State != domain.RunStateExecuting || len(s.Run.Suspensions) != 0 {
		t.Errorf("the Run is %s with %d suspensions: a Turn that reached its cap does not suspend it", s.Run.State, len(s.Run.Suspensions))
	}

	// The retry decision is the driver's (M3); the test authorizes it. The second
	// Attempt gets a new ID and a new session.
	mustPropose(t, run, domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseAttemptFailed})
	mustPropose(t, run, domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
	firstDir := filepath.Join(runDir, filepath.FromSlash(domain.AttemptDir(first)))
	before := fileSet(t, firstDir)

	second := v.start(t, run, phase1, workspace, claudestub.Scenario{})
	b := awaitEnd(t, run, second)
	if b.State != domain.AttemptStateFinished || b.ID == a.ID || b.SessionID == "" || b.SessionID == a.SessionID {
		t.Errorf("the retry is %s as %s in session %q, the first Attempt was %s in session %q",
			b.State, b.ID, b.SessionID, a.ID, a.SessionID)
	}
	sameFiles(t, "the first Attempt after the retry", before, fileSet(t, firstDir))
	lines := launchesOf(v.record)
	if len(lines) != 2 || lines[0].session != string(a.SessionID) || lines[1].session != string(b.SessionID) {
		t.Errorf("the stub recorded the launches %+v, want one in each session", lines)
	}
}

// R-RUN-04, R-RUN-09 (T-08): Create refuses the settings that the real adapter's
// description rules out, creates no Run directory and launches nothing.
func TestE2ECreateRefusesWhatTheAdapterRulesOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		role   domain.Role
		agents string
		kind   error
		names  string
	}{
		{"owned argument --model x", domain.RoleImplementer, `"args": ["--model", "x"]`, agent.ErrOwnedArgument, "agents.implementer.args[0]"},
		{"owned argument -p", domain.RoleImplementer, `"args": ["-p"]`, agent.ErrOwnedArgument, "agents.implementer.args[0]"},
		{"owned argument --session-id=abc", domain.RoleImplementer, `"args": ["--session-id=abc"]`, agent.ErrOwnedArgument, "agents.implementer.args[0]"},
		{"scopeEnforcement host", domain.RoleImplementer, `"scopeEnforcement": "host"`, agent.ErrCapabilityMissing, "agents.implementer.scopeEnforcement"},
		{"planner subagents readOnly", domain.RolePlanner, `"subagents": "readOnly"`, agent.ErrCapabilityMissing, "agents.planner.subagents"},
		{"owned environment variable", domain.RoleImplementer, `"env": ["CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"]`, agent.ErrOwnedEnvironment, "agents.implementer.env[0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newE2E(t, "", nil)
			v.cfg = configWith(t, agentsJSON(map[domain.Role]string{tc.role: tc.agents}))
			_, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: v.cfg})
			if err == nil {
				t.Fatal("Create succeeded, want it to refuse the Run")
			}
			for _, kind := range settingsKinds(tc.kind) {
				requireIs(t, err, kind)
			}
			if !strings.Contains(err.Error(), tc.names) {
				t.Errorf("the error does not name the setting %s: %v", tc.names, err)
			}
			requireNoRunDirectory(t, v.env)
			if n := v.adapter.launches.Load(); n != 0 {
				t.Errorf("the adapter started %d agents", n)
			}
			if lines := launchesOf(v.record); len(lines) != 0 {
				t.Errorf("the stub recorded the launches %+v", lines)
			}
		})
	}
}

// R-BUD-03: a host that reports no usage leaves every usage member absent, in the
// completion event, the Turn record and the aggregates. None is not 0.
func TestE2EUsageThatIsNotReportedIsAbsent(t *testing.T) {
	v := newE2E(t, "", nil)
	run := v.ready(t, phase1)
	runDir := v.runDir(run.ID())
	id := v.start(t, run, phase1, gitrepo.New(t), claudestub.Scenario{Usage: claudestub.UsageNone})
	a := awaitEnd(t, run, id)
	if a.State != domain.AttemptStateFinished {
		t.Fatalf("the Attempt is %s: %s", a.State, a.Detail)
	}

	finished, _ := payloadOf(t, runDir, id, func(p domain.AttemptFinished) domain.AttemptID { return p.AttemptID })
	requireNoUsage(t, "the completion event", finished.Usage)
	requireNoUsage(t, "the Attempt", a.Usage)
	rec := readTurnRecord(t, runDir, id)
	requireNoUsage(t, "the Turn record", rec.Usage)
	// The files carry no member at all: not a zero, not a form.
	turnData, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.TurnRecordPath(id, 1))))
	if err != nil {
		t.Fatal(err)
	}
	events, err := os.ReadFile(filepath.Join(runDir, domain.EventsPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{`"usage"`, "costUsd", "Tokens"} {
		if bytes.Contains(turnData, []byte(word)) {
			t.Errorf("turn.json holds %s:\n%s", word, turnData)
		}
	}
	var completions int
	for line := range strings.Lines(string(events)) {
		if strings.Contains(line, `"`+string(domain.EventAttemptFinished)+`"`) && strings.Contains(line, string(id)) {
			completions++
			if strings.Contains(line, `"usage"`) {
				t.Errorf("the completion event holds a usage member: %s", line)
			}
		}
	}
	if completions != 1 {
		t.Errorf("the journal has %d AttemptFinished lines for the Attempt, want 1", completions)
	}

	// The aggregates are absent too. The Run's own total is absent anyway, because
	// the planner Attempt of the test reported nothing, so the session is checked.
	s := stateOf(t, run)
	requireNoTotals(t, "the Run", s.RunUsage())
	var sessions int
	for _, su := range s.SessionUsage() {
		if su.SessionID == a.SessionID {
			sessions++
			requireNoTotals(t, "the session of the Attempt", su.Totals)
		}
	}
	if sessions != 1 {
		t.Errorf("the usage lists %d sessions for the Attempt's session, want 1", sessions)
	}
}

// R-REC-01, T-12: a crash between the launch intent and the confirmed launch leaves
// the Attempt Scheduled and uncertain, and Open launches nothing.
func TestE2ECrashBetweenLaunchIntentAndConfirmedLaunch(t *testing.T) {
	var armed atomic.Bool
	var torn atomic.Int32
	var v *e2eEnv
	v = newE2E(t, "", nil, func(o *Options) {
		o.Faults = func(p storage.CrashPoint) bool {
			// After the injector is armed the first torn append is AttemptScheduled and the
			// second is AttemptStarted, which is committed after the process was started.
			if !armed.Load() || p != storage.CrashEventTorn || torn.Add(1) != 2 {
				return false
			}
			// The control loop stops the workers when it fails, and the adapter then
			// interrupts the host. Wait until the host has recorded its launch, so
			// that the interrupt cannot come before it. This runs in the loop, so it
			// only polls, and the bound keeps a failing test from hanging.
			deadline := time.Now().Add(time.Minute)
			for len(launchesOf(v.record)) == 0 && time.Now().Before(deadline) {
				runtime.Gosched()
			}
			return true
		}
	})
	run := v.ready(t, phase1)
	runDir := v.runDir(run.ID())
	workspace := gitrepo.New(t)

	armed.Store(true)
	id := v.start(t, run, phase1, workspace, claudestub.Scenario{})
	_, err := run.AwaitAttempt(testCtx(t), id)
	requireIs(t, err, ErrRunFailed)
	requireIs(t, err, storage.ErrInjectedCrash)

	lines := launchesOf(v.record)
	if len(lines) != 1 || v.adapter.launches.Load() != 1 {
		t.Fatalf("the stub recorded the launches %+v and the adapter started %d, want one", lines, v.adapter.launches.Load())
	}
	// The host was interrupted by the failing handle: wait until it is reaped, so
	// that nothing runs while the Run is recovered.
	waitFor(t, "the host to be reaped", func() bool { return processGone(lines[0].pid) })
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}

	reopened, rep := v.open(v.engineOn(t), run.ID(), OpenParams{})
	if rep.RecoveredTail == nil {
		t.Error("Open did not recover the torn record of AttemptStarted")
	}
	if want := []domain.AttemptID{id}; !slices.Equal(rep.UncertainAttempts, want) {
		t.Errorf("Open reports the uncertain Attempts %v, want %v", rep.UncertainAttempts, want)
	}
	s := stateOf(t, reopened)
	if at, ok := s.Attempt(id); !ok || at.State != domain.AttemptStateScheduled || at.SessionID != domain.SessionID(lines[0].session) {
		t.Errorf("the Attempt after Open is %+v, want Scheduled in the session of the launch", at)
	}
	if _, at := payloadOf(t, runDir, id, func(p domain.AttemptStarted) domain.AttemptID { return p.AttemptID }); at >= 0 {
		t.Error("the journal holds AttemptStarted, which the crash tore")
	}
	equalStates(t, "Replay(events.jsonl) against the reopened state", replayed(t, runDir), s)
	if got := len(launchesOf(v.record)); got != 1 || v.adapter.launches.Load() != 1 {
		t.Errorf("Open launched: the stub recorded %d launches and the adapter started %d, want 1 and 1", got, v.adapter.launches.Load())
	}

	// A second launch for the Phase is refused: the Phase is Running for the first.
	_, err = reopened.StartAttempt(testCtx(t), AttemptSpec{
		Role: domain.RoleImplementer, PhaseID: phase1, Workspace: workspace, BaseCommit: testBase, Instructions: v.instructions(claudestub.Scenario{}),
	})
	requireIs(t, err, fsm.ErrIllegalTransition)
	if got := len(launchesOf(v.record)); got != 1 || v.adapter.launches.Load() != 1 {
		t.Errorf("the refused launch started something: %d recorded launches, %d started", got, v.adapter.launches.Load())
	}
}

// T-15, R-PROC-02: a host that gives no sign of life is stopped by the startup
// timeout, which is a failure without an error class, and the Turn record holds no
// receipt.
func TestE2EStartupTimeoutFailsTheAttempt(t *testing.T) {
	v := newE2E(t, "", nil)
	run := v.ready(t, phase1)
	runDir := v.runDir(run.ID())
	id := v.start(t, run, phase1, gitrepo.New(t), claudestub.Scenario{HangBeforeInit: true})
	// The marker proves that the host handles the interrupt; the timer was armed
	// before Start returned.
	v.awaitLogLine(t, run, id, domain.LogStderr, claudestub.HangingBeforeInitLine)
	if err := v.fc.WaitForDuration(testCtx(t), e2eStartup); err != nil {
		t.Fatal(err)
	}
	v.fc.Advance(e2eStartup)

	a := awaitEnd(t, run, id)
	if a.State != domain.AttemptStateFailed || a.ErrorClass != "" || a.Outcome != domain.OutcomeInterrupted || !a.Output.IsZero() {
		t.Fatalf("the Attempt is %s with the error class %q and outcome %q, want Failed without a class", a.State, a.ErrorClass, a.Outcome)
	}
	if !strings.Contains(a.Detail, "startup timeout of 1m30s") {
		t.Errorf("the detail %q does not name the startup timeout", a.Detail)
	}
	rec := readTurnRecord(t, runDir, id)
	if rec.Stop != domain.StopCauseStartupTimeout || !rec.Receipt.IsZero() || len(rec.ReceiptMismatches) != 0 {
		t.Errorf("the Turn record has stop %q and receipt %+v, want the startup timeout and no receipt", rec.Stop, rec.Receipt)
	}
	if got := stageActions(rec.Stages); !slices.Equal(got, []domain.StopAction{domain.StopActionInterrupt}) {
		t.Errorf("the stages are %v, want only the interrupt", got)
	}
	if outputExists(t, runDir, id) {
		t.Error("output.json was written for a host that never started")
	}
}

// R-PER-08: a host that writes more than a log may hold does not stop the Turn,
// and the Turn record counts the bytes that were dropped.
func TestE2EFloodedLogsAreCappedAndCounted(t *testing.T) {
	const logCap, flood = 1 << 20, 4 << 20
	v := newE2E(t, "", nil, func(o *Options) { o.MaxLogBytes = logCap })
	run := v.ready(t, phase1)
	runDir := v.runDir(run.ID())
	id := v.start(t, run, phase1, gitrepo.New(t), claudestub.Scenario{FloodBytes: flood})

	a := awaitEnd(t, run, id)
	if a.State != domain.AttemptStateFinished {
		t.Fatalf("the Attempt is %s: %s", a.State, a.Detail)
	}
	rec := readTurnRecord(t, runDir, id)
	for _, l := range []struct {
		name string
		log  artifact.LogRecord
	}{{"stdout.log", rec.Logs.Stdout}, {"stderr.log", rec.Logs.Stderr}} {
		if l.log.Bytes != logCap || l.log.Bytes+l.log.Dropped < flood {
			t.Errorf("%s holds %d bytes and dropped %d, want %d held and at least %d written in all", l.name, l.log.Bytes, l.log.Dropped, int64(logCap), int64(flood))
		}
		path := filepath.Join(runDir, filepath.FromSlash(l.log.Path))
		if info, err := os.Stat(path); err != nil || info.Size() != logCap {
			t.Errorf("%s is %v (%v), want %d bytes", l.name, info, err, logCap)
		}
	}
	if rec.Logs.Events.Bytes == 0 {
		t.Error("events.jsonl is empty")
	}
}
