package engine

import (
	"encoding/json/jsontext"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/claudecode"
	"github.com/shutx-net/bellona/internal/testutil/claudestub"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
	"github.com/shutx-net/bellona/roles"
)

// The end-to-end tests of milestone M1b (SPEC §18): the engine, its workflow
// driver, the Claude Code adapter and the stub host (internal/testutil/claudestub)
// run together against a real Git repository, with real processes. The agents of
// every role that the stub serves are processes that the adapter starts; the
// checks and the setup are processes that the command lane starts; the repository
// is a temporary Git repository whose hooks leave a mark when one runs. Nothing
// here starts the real CLI: the adapter's executable is the link that
// claudestub.Install makes to this test binary (main_test.go).
//
// The acceptance conditions of M1b are shown as four scenarios:
//
//   - TestEndToEndM1bSequential: a hand-written plan of two Phases, the second
//     depending on the first, is executed through final verification. The plan is
//     the Planner's output: the stub serves the Planner through the adapter, and
//     the plan travels in the request as one directive of the stub
//     (Scenario.Output), which is how SPEC §18 lets a hand-written plan enter. The
//     Implementers are stub processes that write files into their worktrees. Every
//     integration is a fast-forward, the final checks run in a fresh worktree, and
//     the Run completes at the commit that the integration ref names.
//   - TestEndToEndM1bConcurrent: two independent Phases run at maxConcurrency 2.
//     Both Implementer processes wait at one barrier, which proves that two agent
//     processes were supervised at the same time. One candidate is integrated by
//     fast-forward; the other stays IntegrationPending (OQ2: M1b never merges), so
//     the Run is Blocked with no_progress and is never Completed.
//   - TestEndToEndM1bFailedCheck: a required check that fails on the candidate
//     keeps the Phase from being accepted although the Implementer reported
//     implemented, so the Run ends Blocked and never Completed.
//   - TestEndToEndM1bCancelThroughTheRequestFile: a second engine cancels a Run
//     whose Implementer waits at a barrier, through the request file, and the
//     stub process is reaped.
//
// The last three take the plan through CreateParams.Plan and
// Options.PlannerRuntime wrapping planfile.New, the path of bellona run --plan.
// The engine freezes the plan and builds the plan runtime from the frozen bytes.
//
// Requirements shown end to end: R-SCH-03, R-SCH-06, R-INT-01 to R-INT-04,
// R-INT-06, R-INT-09, R-INT-10, R-INT-12, R-WS-02, R-WS-03, R-WS-07, R-VER-01,
// R-VER-04, R-FSM-05, R-ROLE-02 and R-CLI-08, and the test items T-06, T-18 and
// T-19 as far as M1b goes: one candidate is integrated at a time and only by
// fast-forward, and nothing is merged. R-WS-01 and R-WS-09 are carried by the
// repository the Runs work in (a Git repository with a clean working tree, and
// Git worktrees as the only separation), and R-WS-10 by the fact that nothing is
// removed: the worktrees remain and no test, and no code, purges the host's session
// data. The refusals, the crash seams and the failure endpoints that these
// scenarios do not reach, among them the reconciliation after a crash around the
// integration (T-20), are tested in the files of the packages that own them
// (create_repo_test.go, prepare_test.go, verify_test.go, integrate_test.go and
// cancel_test.go) with the fake runtime, which the scenarios here complement with
// the real adapter, real processes and a real repository.
//
// No test sleeps to synchronize. The time of the engine and of the adapter is one
// fakeclock.Clock. A test waits for the processes through a barrier of the stub
// (claudestub.Barrier), for the engine through the return of Execute, and for the
// request file through the poll timer of the engine (WaitForDuration, then
// Advance). Where a test needs the state of the Run to catch up with a process
// that it saw, waitForAttempt asks the control loop. Every stub that can block has
// a lifetime in real time (e2eLifetime), so that a failing test leaves no process
// behind.

// e2ePoll is the poll interval of these tests: a duration that no other timer on
// the clock has, so that fakeclock.WaitForDuration names the poll timer of the
// control loop.
const e2ePoll = 43 * time.Second

// m1b is the fixture of the M1b end-to-end tests: a pipeline (an engine with Git,
// the plan runtime hook and one fake clock) whose engine runs the Claude Code
// adapter on the stub, in a repository with hooks that leave a mark.
type m1b struct {
	*pipeline
	adapter *countedRuntime
	// record is the RecordLaunch file of the stubs, outside every repository and
	// Run directory: one line for each process that started.
	record string
	// marks is the file in which the hooks of the repository leave their mark.
	marks string
	logs  *syncBuffer // the engine's slog output at debug level
}

// newM1b makes the fixture. The configuration is pipelineConfig with the Planner
// served by the plan runtime, and mods change it.
func newM1b(t *testing.T, mods ...func(*config.Config)) *m1b {
	t.Helper()
	p := newPipeline(t, nil)
	exe, err := claudecode.New(claudecode.Options{Executable: claudestub.Install(t), Clock: p.fc})
	if err != nil {
		t.Fatal(err)
	}
	adapter := &countedRuntime{Runtime: exe}
	logs := new(syncBuffer)
	inner := p.base
	p.base = func(o *Options) {
		inner(o)
		o.Runtime = adapter
		o.PollInterval = e2ePoll
		o.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	p.eng = p.engine()
	p.cfg = pipelineConfig(t, mods...)
	var marks string
	p.repo, marks = repoWithHooks(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the log of the engine:\n%s", logs.String())
		}
	})
	return &m1b{pipeline: p, adapter: adapter, record: filepath.Join(t.TempDir(), "launches"), marks: marks, logs: logs}
}

// withStubPlanner is the modification of the configuration that gives the Planner
// to the engine's runtime, the adapter on the stub, instead of the plan runtime.
func withStubPlanner(c *config.Config) { c.Agents.Planner = nil }

// scenario completes a scenario of the stub with what every process of these
// tests records: its launch, and a life time that ends a stub that nothing
// releases.
func (m *m1b) scenario(sc claudestub.Scenario) claudestub.Scenario {
	sc.RecordLaunch = m.record
	sc.LifetimeSeconds = e2eLifetime
	return sc
}

// directive renders the scenario as the one line that the stub looks for in a
// prompt, and fails the test when it is more than one line: the prompt of the
// Planner holds the request as it is, and the stub reads the first directive
// line.
func (m *m1b) directive(sc claudestub.Scenario) string {
	m.t.Helper()
	d := claudestub.Directive(m.scenario(sc))
	if strings.Count(d, "\n") != 1 || !strings.HasSuffix(d, "\n") {
		m.t.Fatalf("the directive is not one line:\n%s", d)
	}
	return d
}

// goal is the goal of a Phase whose Implementer is a stub that writes the files
// into its worktree and reports them as it should. mod changes the scenario,
// for example to hold the process at a barrier.
func (m *m1b) goal(files map[string]string, mod ...func(*claudestub.Scenario)) string {
	m.t.Helper()
	reported := make([]string, 0, len(files))
	for name := range files {
		reported = append(reported, name)
	}
	slices.Sort(reported)
	sc := claudestub.Scenario{WriteFiles: files, Output: jsontext.Value(implementationOutputOf(m.t, reported)), ReportArgs: true}
	for _, f := range mod {
		f(&sc)
	}
	return m.directive(sc)
}

// withGoals sets the goal of each Phase of the plan.
func withGoals(goals map[domain.PhaseID]string) func(*artifact.Plan) {
	return func(pl *artifact.Plan) {
		for i := range pl.Phases {
			if g, ok := goals[pl.Phases[i].ID]; ok {
				pl.Phases[i].Goal = g
			}
		}
	}
}

// request is the request of a Run whose Planner is the stub: a sentence, and the
// directive that tells the stub to answer with the plan.
func (m *m1b) request(plan artifact.Plan) string {
	m.t.Helper()
	output := jsontext.Value(planBytes(m.t, plan))
	if err := output.Compact(); err != nil {
		m.t.Fatal(err)
	}
	return "Add the alpha and the beta files.\n" + m.directive(claudestub.Scenario{Output: output})
}

// createRun makes a Run in the repository with the request and the plan (nil for a
// Run whose Planner the stub serves) and closes it when the test ends.
func (m *m1b) createRun(request string, plan []byte) *Run {
	m.t.Helper()
	run, err := m.eng.Create(testCtx(m.t), CreateParams{Request: request, Config: m.cfg, Repository: m.repo, Plan: plan})
	if err != nil {
		m.t.Fatalf("Create: %v", err)
	}
	closeAtEnd(m.t, run)
	return run
}

// launches returns the processes that the stubs recorded, in the order in which
// they started.
func (m *m1b) launches() []launchLine { return launchesOf(m.record) }

// requireTurn checks what an Attempt that ended in Finished must have left
// behind: a Turn record of an exit with code 0 that ended in no stop, a binding
// for the adapter, the three logs of the Turn, and in stdout.log the init event
// of the host.
func (m *m1b) requireTurn(run *Run, a projection.Attempt) {
	m.t.Helper()
	runDir := m.runDir(run.ID())
	if a.State != domain.AttemptStateFinished || a.Output.IsZero() || a.Turn.IsZero() {
		m.t.Errorf("the Attempt %s is %s (outcome %q, detail %q), want Finished with an output and a Turn record", a.ID, a.State, a.Outcome, a.Detail)
		return
	}
	rec := readTurnRecord(m.t, runDir, a.ID)
	if exitCodeOf(m.t, rec) != 0 || rec.Stop != "" {
		m.t.Errorf("the Turn record of %s says exit %d and stop %q, want a normal end", a.ID, exitCodeOf(m.t, rec), rec.Stop)
	}
	if b := readBinding(m.t, runDir, a.ID); b.Runtime != claudecode.Name || b.SessionID != a.SessionID {
		m.t.Errorf("the binding of %s is %+v, want the runtime %s and the session %s", a.ID, b, claudecode.Name, a.SessionID)
	}
	for _, name := range []domain.LogName{domain.LogStdout, domain.LogStderr, domain.LogEvents} {
		if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.TurnLogPath(a.ID, 1, name)))); err != nil {
			m.t.Errorf("the log %s of %s is missing: %v", name, a.ID, err)
		}
	}
	if len(stdoutRecordsOfType(m.t, runDir, a.ID, "system")) == 0 {
		m.t.Errorf("stdout.log of %s holds no record of the host", a.ID)
	}
}

// requireRoleDefinition checks that the Implementer got the frozen definition of
// its role as the system prompt: the stub reported its arguments, and the one
// after --append-system-prompt is the text of roles/implementer.md.
func (m *m1b) requireRoleDefinition(run *Run, a projection.Attempt) {
	m.t.Helper()
	args, _ := stdoutRecord(m.t, m.runDir(run.ID()), a.ID, "stub_args")["args"].([]any)
	i := slices.Index(args, any("--append-system-prompt"))
	if i < 0 || i+1 >= len(args) {
		m.t.Errorf("the host of %s got no --append-system-prompt: %v", a.ID, args)
		return
	}
	var want string
	for _, d := range roles.Definitions() {
		if d.Role == domain.RoleImplementer {
			want = string(d.Content)
		}
	}
	if got, _ := args[i+1].(string); got != want || want == "" {
		m.t.Errorf("the system prompt of %s is %q, want the definition of the Implementer:\n%s", a.ID, got, want)
	}
}

// requireReaped fails the test when a process that the stubs recorded still
// exists: every Attempt ended, so each was reaped.
func (m *m1b) requireReaped() {
	m.t.Helper()
	for _, l := range m.launches() {
		if !processGone(l.pid) {
			m.t.Errorf("the process %d of the session %s still exists", l.pid, l.session)
		}
	}
}

// requireNoCompletion fails the test when the journal holds a final verification
// or the completion of the Run.
func requireNoCompletion(t *testing.T, runDir string) {
	t.Helper()
	for _, typ := range []domain.EventType{domain.EventFinalVerificationStarted, domain.EventRunCompleted} {
		if n := countEvents(t, runDir, typ); n != 0 {
			t.Errorf("the journal holds %d %s events: the Run must not complete", n, typ)
		}
	}
}

// requireIntegrationRef fails the test unless the integration ref of the Run names
// the commit.
func requireIntegrationRef(t *testing.T, m *m1b, run *Run, commit domain.CommitID) {
	t.Helper()
	if got := gitrepo.Git(t, m.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(commit) {
		t.Errorf("the integration ref is at %s, want %s", got, commit)
	}
}

// ---------------------------------------------------------------------------
// A hand-written plan through final verification
// ---------------------------------------------------------------------------

// R-FSM-05, R-INT-01 to R-INT-04, R-INT-06, R-INT-12, R-WS-02, R-WS-03, R-WS-07,
// R-WS-10, R-ROLE-02: a plan of two Phases that depend on each other is the output
// of the Planner, which the stub serves through the adapter, and the Implementers
// are stub processes that write files into their worktrees. The Run completes:
// each candidate is integrated by fast-forward, the final checks run in a fresh
// worktree at the final commit, and RunCompleted names the commit that the
// integration ref points at. The user's branch and working tree are as they were,
// every worktree remains, no hook of the repository ran, and each Attempt has its
// Turn record and its logs.
func TestEndToEndM1bSequential(t *testing.T) {
	m := newM1b(t, withStubPlanner, withCommands([]string{"deps"}, []string{"unit-tests"}, nil))
	plan := samplePlan(withGoals(map[domain.PhaseID]string{
		phase1: m.goal(map[string]string{"alpha/file.txt": "alpha\n"}),
		phase2: m.goal(map[string]string{"beta/file.txt": "beta\n"}),
	}))
	base := headOf(t, m.repo)
	branch := gitrepo.Git(t, m.repo, "rev-parse", "main")
	before := markRepo(t, m.repo)

	run := m.createRun(m.request(plan), nil)
	runDir := m.runDir(run.ID())
	s := execute(t, run)
	// Read before the checks below: the git status of requireCheckoutUntouched is the
	// test's own Git, which runs the hook of an index change.
	hooks := hookMarks(t, m.marks)

	// The plan entered as the output of the Planner that the adapter served, and the
	// plan runtime was never built.
	planner := onlyAttempt(t, s, domain.RolePlanner)
	if got := m.planner.received(); len(got) != 0 {
		t.Errorf("the plan runtime was built %d times for a Run whose Planner is the stub", len(got))
	}
	if mf := readManifest(t, runDir); len(mf.Runtimes) != 1 || mf.Runtimes[0].Name != claudecode.Name || !mf.Plan.IsZero() {
		t.Errorf("the manifest lists the runtimes %+v and the plan %+v, want only the adapter and no frozen plan", mf.Runtimes, mf.Plan)
	}
	accepted := eventOf[domain.PlanAccepted](t, runDir)
	if len(accepted.Phases) != 2 || accepted.Phases[0].ID != phase1 || accepted.Phases[1].ID != phase2 {
		t.Errorf("the accepted plan has the Phases %+v, want phase-01 and phase-02", accepted.Phases)
	}
	if stored := readFileOf(t, filepath.Join(runDir, filepath.FromSlash(domain.PlanPath(1)))); stored != string(canonicalPlan(t, planBytes(t, plan))) {
		t.Errorf("the accepted plan is not the hand-written plan in its canonical form:\n%s", stored)
	}

	// The Run completed, by a chain of fast-forward integrations in plan order, and the
	// integration ref is at the commit that RunCompleted names.
	order := []domain.PhaseID{phase1, phase2}
	final := requireCompleted(t, m.pipeline, run, s, base, order)
	requireWorktreesRemain(t, m.pipeline, run, order, final)
	requireFinalEvidence(t, m.pipeline, run, eventOf[domain.RunCompleted](t, runDir), final, 1, []string{"deps"}, []string{"unit-tests", "lint"})
	if lines := journalLines(t, runDir); lines[len(lines)-2] != string(domain.EventFinalVerificationStarted) || lines[len(lines)-1] != string(domain.EventRunCompleted) {
		t.Errorf("the last events are %v, want the final verification and the completion", lines[len(lines)-2:])
	}

	// Three processes ran, one for each Attempt, and none is left.
	implementers := attemptsOfRole(s, domain.RoleImplementer)
	if m.adapter.launches.Load() != 3 || len(m.launches()) != 3 || len(implementers) != 2 {
		t.Errorf("%d launches reached the adapter and %d processes started for %d Implementers, want 3 and 3 for 2", m.adapter.launches.Load(), len(m.launches()), len(implementers))
	}
	m.requireReaped()
	m.requireTurn(run, planner)
	for _, aid := range implementers {
		a, _ := s.Attempt(aid)
		m.requireTurn(run, a)
		m.requireRoleDefinition(run, a)
	}

	// Each Implementer worked in its own worktree, which holds what it wrote, and the
	// second one started from the head that the first one's integration made.
	one, two := phaseRound1(m.pipeline, run, phase1), phaseRound1(m.pipeline, run, phase2)
	if got := readFileOf(t, filepath.Join(one, "alpha", "file.txt")); got != "alpha\n" {
		t.Errorf("the worktree of phase-01 holds %q in alpha/file.txt", got)
	}
	for name, want := range map[string]string{"alpha/file.txt": "alpha\n", "beta/file.txt": "beta\n"} {
		if got := readFileOf(t, filepath.Join(two, filepath.FromSlash(name))); got != want {
			t.Errorf("the worktree of phase-02 holds %q in %s, want %q: it starts at the integration head of phase-01", got, name, want)
		}
	}
	if a, _ := s.Attempt(implementerOf(t, s, phase2).ID); a.BaseCommit != phaseOf(t, s, phase1).IntegrationCommit {
		t.Errorf("phase-02 was based on %s, want the integration commit %s of phase-01", a.BaseCommit, phaseOf(t, s, phase1).IntegrationCommit)
	}

	// The user's branch, HEAD and working tree are as they were, and no hook ran.
	requireCheckoutUntouched(t, m.repo, before)
	if got := gitrepo.Git(t, m.repo, "rev-parse", "main"); got != branch || got != string(base) {
		t.Errorf("main is at %s, want %s: the user's branch must not move", got, branch)
	}
	if hooks != "" {
		t.Errorf("hooks of the repository ran:\n%s", hooks)
	}
	equalStates(t, "the state of the handle and the replay of the journal", s, replayed(t, runDir))
}

// ---------------------------------------------------------------------------
// Two agents at the same time
// ---------------------------------------------------------------------------

// R-SCH-03, R-SCH-06, R-INT-06, R-INT-10, T-18: two independent Phases at a
// maxConcurrency of 2. Both Implementer processes wait at one barrier of the stub,
// so that the test sees both session IDs while both Attempts are Running: two
// agent processes are supervised at once. After the release one candidate is
// integrated by fast-forward and the other stays IntegrationPending, with its
// candidate, ref and evidence preserved (M1b never merges). The Run ends Blocked
// with no_progress, and no RunCompleted is committed. The two processes end in
// either order, so the test does not say which Phase is integrated.
func TestEndToEndM1bConcurrent(t *testing.T) {
	m := newM1b(t, withConcurrency(2))
	barrier := claudestub.NewBarrier(t, 2)
	hold := func(sc *claudestub.Scenario) { sc.Barrier = barrier.Name() }
	plan := independentPlan(phase1, phase2)
	withGoals(map[domain.PhaseID]string{
		phase1: m.goal(map[string]string{"alpha/one.txt": "one\n"}, hold),
		phase2: m.goal(map[string]string{"alpha/two.txt": "two\n"}, hold),
	})(&plan)
	base := headOf(t, m.repo)
	before := markRepo(t, m.repo)

	run := m.createRun(testRequest, planBytes(t, plan))
	id, runDir := run.ID(), m.runDir(run.ID())
	done := executeAsync(t, run)

	// Both stubs reach the barrier, so both processes exist at the same time, and the Run
	// has two Implementer Attempts whose sessions are the ones that arrived.
	arrived, err := barrier.Arrived(testCtx(t))
	if err != nil {
		t.Fatalf("the two Implementers did not reach the barrier: %v", err)
	}
	s := stateOf(t, run)
	implementers := attemptsOfRole(s, domain.RoleImplementer)
	if len(arrived) != 2 || len(implementers) != 2 {
		t.Fatalf("%d sessions arrived at the barrier and the Run has %d Implementer Attempts, want 2 and 2", len(arrived), len(implementers))
	}
	var sessions []string
	for _, aid := range implementers {
		a, _ := s.Attempt(aid)
		sessions = append(sessions, string(a.SessionID))
		waitForAttempt(t, run, aid, domain.AttemptStateRunning)
	}
	slices.Sort(sessions)
	if got := slices.Sorted(slices.Values(arrived)); !slices.Equal(got, sessions) || sessions[0] == sessions[1] {
		t.Errorf("the sessions at the barrier are %v, the sessions of the Attempts %v: want the same two, each its own", got, sessions)
	}
	running := m.launches()
	if len(running) != 2 || running[0].pid == running[1].pid {
		t.Fatalf("the stubs recorded %+v, want two processes", running)
	}
	for _, l := range running {
		if processGone(l.pid) {
			t.Errorf("the process %d of the session %s is gone while the barrier holds it", l.pid, l.session)
		}
	}
	for _, p := range []domain.PhaseID{phase1, phase2} {
		if got := phaseOf(t, stateOf(t, run), p).State; got != domain.PhaseStateRunning {
			t.Errorf("%s is %s while its Implementer waits at the barrier, want Running", p, got)
		}
	}

	barrier.Release()
	s = awaitSettled(t, done)
	hooks := hookMarks(t, m.marks)

	// Exactly one Phase was integrated, by fast-forward from the base, and the other one is
	// stranded with everything preserved.
	var integrated, stranded projection.Phase
	for _, p := range []domain.PhaseID{phase1, phase2} {
		switch ph := phaseOf(t, s, p); ph.State {
		case domain.PhaseStateAccepted:
			integrated = ph
		case domain.PhaseStateIntegrationPending:
			stranded = ph
		default:
			t.Fatalf("%s is %s, want Accepted or IntegrationPending", p, ph.State)
		}
	}
	if integrated.ID == "" || stranded.ID == "" {
		t.Fatalf("the Phases are %s and %s, want one Accepted and one IntegrationPending", phaseOf(t, s, phase1).State, phaseOf(t, s, phase2).State)
	}
	if integrated.IntegrationCommit != integrated.Candidate.Commit || integrated.Candidate.Base != base {
		t.Errorf("%s was integrated as %s from the candidate %+v, want a fast-forward of a candidate made on the base %s", integrated.ID, integrated.IntegrationCommit, integrated.Candidate, base)
	}
	if parent := gitrepo.Git(t, m.repo, "rev-parse", string(integrated.IntegrationCommit)+"^"); parent != string(base) {
		t.Errorf("the integrated commit has the parent %s, want the base %s", parent, base)
	}
	if stranded.Candidate.Base != base || stranded.Candidate.Commit == "" || stranded.Candidate.Commit == integrated.Candidate.Commit {
		t.Errorf("%s is IntegrationPending with the candidate %+v, want its own candidate on the base %s", stranded.ID, stranded.Candidate, base)
	}
	requireIntegrationRef(t, m, run, integrated.IntegrationCommit)
	strandedAttempt := implementerOf(t, s, stranded.ID)
	if got := gitrepo.Git(t, m.repo, "rev-parse", domain.CandidateRef(id, strandedAttempt.ID)); got != string(stranded.Candidate.Commit) {
		t.Errorf("the candidate ref of the stranded Phase is at %s, want %s", got, stranded.Candidate.Commit)
	}
	if got := candidateRefs(t, m.repo, id); len(got) != 2 {
		t.Errorf("the candidate refs are %v, want one for each Phase", got)
	}
	if n := countEvents(t, runDir, domain.EventPhaseIntegrationStarted); n != 1 {
		t.Errorf("%d integrations were started, want one", n)
	}
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNoProgress || sus.ResumeState != domain.RunStateExecuting {
		t.Fatalf("the Run is %s with %+v, want Blocked with no_progress, resume Executing", s.Run.State, sus)
	}
	if !strings.Contains(sus.Detail, string(stranded.ID)+" IntegrationPending") || !strings.Contains(sus.Detail, "stranded") {
		t.Errorf("the detail %q does not say that %s is stranded", sus.Detail, stranded.ID)
	}
	requireNoCompletion(t, runDir)
	if most := maxRunningImplementers(t, runDir); most != 2 {
		t.Errorf("at most %d Implementer Attempts were running at once, want exactly 2", most)
	}

	// Both Attempts ended with their processes reaped, and the user's repository is as it was.
	m.requireReaped()
	for _, aid := range implementers {
		a, _ := s.Attempt(aid)
		m.requireTurn(run, a)
	}
	if hooks != "" {
		t.Errorf("hooks of the repository ran:\n%s", hooks)
	}
	requireCheckoutUntouched(t, m.repo, before)
	equalStates(t, "the state of the handle and the replay of the journal", s, replayed(t, runDir))
}

// ---------------------------------------------------------------------------
// No completion on failure
// ---------------------------------------------------------------------------

// R-VER-01, R-ROLE-02, R-FSM-05, R-INT-03, R-WS-07: the Implementer reports
// implemented, and its candidate is snapshotted, but a required check that passed
// on the base commit fails on the candidate. The Phase is not accepted, nothing is
// integrated, the dependent Phase never starts, and the Run ends Blocked and never
// Completed. The candidate, its evidence and the worktree are preserved.
func TestEndToEndM1bFailedCheck(t *testing.T) {
	// The check passes on the base commit and fails once alpha/file.txt exists.
	noAlpha := map[string]config.Command{"no-alpha": shell("test ! -e alpha/file.txt")}
	m := newM1b(t, withCommands(nil, []string{"no-alpha"}, noAlpha))
	plan := samplePlan(withGoals(map[domain.PhaseID]string{
		phase1: m.goal(map[string]string{"alpha/file.txt": "alpha\n"}),
		phase2: m.goal(map[string]string{"beta/file.txt": "beta\n"}),
	}))
	base := headOf(t, m.repo)
	before := markRepo(t, m.repo)

	run := m.createRun(testRequest, planBytes(t, plan))
	id, runDir := run.ID(), m.runDir(run.ID())
	s := execute(t, run)
	hooks := hookMarks(t, m.marks)

	// The baseline passed, so the Run started, and the Implementer reported implemented.
	if prepared := eventOf[domain.RunPrepared](t, runDir); len(prepared.Evidence) != 1 || !readEvidence(t, runDir, evidenceDir(prepared.Evidence[0])).Passed() {
		t.Fatalf("the baseline did not pass: %+v", prepared)
	}
	a := implementerOf(t, s, phase1)
	m.requireTurn(run, a)

	// The check failed on the candidate: the Phase waits in Recovering, and nothing was queued,
	// integrated, accepted or verified as a whole.
	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseChecksFailed {
		t.Fatalf("phase-01 is %s (cause %q), want Recovering with checks_failed", ph.State, ph.RecoveryCause)
	}
	if got := phaseOf(t, s, phase2).State; got != domain.PhaseStatePending || len(attemptsOfRole(s, domain.RoleImplementer)) != 1 {
		t.Errorf("phase-02 is %s with %d Implementer Attempts in the Run, want Pending and 1: its dependency was never accepted", got, len(attemptsOfRole(s, domain.RoleImplementer)))
	}
	for _, typ := range []domain.EventType{domain.EventPhaseIntegrationQueued, domain.EventPhaseIntegrationStarted, domain.EventPhaseAccepted} {
		if n := countEvents(t, runDir, typ); n != 0 {
			t.Errorf("the journal holds %d %s events, want none: the check failed", n, typ)
		}
	}
	requireNoCompletion(t, runDir)
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNoProgress || !strings.Contains(sus.Detail, "phase-01 Recovering (checks_failed)") {
		t.Errorf("the Run is %s with %+v, want Blocked with no_progress naming phase-01 Recovering (checks_failed)", s.Run.State, sus)
	}
	if s.Run.State == domain.RunStateCompleted {
		t.Error("the Run completed with a failed required check")
	}

	// The failure is on record: evidence of the check that failed, and the candidate that it
	// ran on, preserved on its ref although nothing integrated it.
	recovering := eventOf[domain.PhaseRecovering](t, runDir)
	dir := domain.CandidateCheckDir(a.ID, 1, "no-alpha")
	failed := readEvidence(t, runDir, dir)
	if failed.Passed() || failed.ExitCode == nil || *failed.ExitCode != 1 || failed.Target.AttemptID != a.ID {
		t.Errorf("the evidence of the failed check is %+v, want exit code 1 for the candidate of %s", failed, a.ID)
	}
	if !slices.ContainsFunc(recovering.Evidence, func(r domain.ArtifactRef) bool { return evidenceDir(r) == dir }) {
		t.Errorf("PhaseRecovering lists the evidence %v, want the one in %s", recovering.Evidence, dir)
	}
	commit := gitrepo.Git(t, m.repo, "rev-parse", domain.CandidateRef(id, a.ID))
	if got := gitrepo.Git(t, m.repo, "diff", "--name-only", string(base), commit); got != "alpha/file.txt" || domain.CommitID(commit) != failed.Target.Commit {
		t.Errorf("the preserved candidate %s changes %q (the check ran on %s), want alpha/file.txt", commit, got, failed.Target.Commit)
	}
	requireIntegrationRef(t, m, run, base)
	if _, err := os.Stat(phaseRound1(m.pipeline, run, phase1)); err != nil {
		t.Errorf("the worktree of the failed Phase is gone: %v", err)
	}

	m.requireReaped()
	if hooks != "" {
		t.Errorf("hooks of the repository ran:\n%s", hooks)
	}
	requireCheckoutUntouched(t, m.repo, before)
	equalStates(t, "the state of the handle and the replay of the journal", s, replayed(t, runDir))
}

// ---------------------------------------------------------------------------
// Cancellation from another process
// ---------------------------------------------------------------------------

// R-CLI-08, R-PROC-04, R-WS-07: a second engine, which stands for another process,
// cancels a Run that the first engine drives while its Implementer waits at a
// barrier of the stub. The second engine can only write the request file; the
// control loop of the first finds it when its poll timer fires, stops the Implementer
// in stages, and commits RunCancelled once the Attempt has ended. The stub process is
// reaped, the worktree and the request file remain, and nothing completed.
func TestEndToEndM1bCancelThroughTheRequestFile(t *testing.T) {
	m := newM1b(t)
	barrier := claudestub.NewBarrier(t, 1)
	plan := samplePlan(withGoals(map[domain.PhaseID]string{
		phase1: m.goal(map[string]string{"alpha/file.txt": "alpha\n"}, func(sc *claudestub.Scenario) { sc.Barrier = barrier.Name() }),
	}))
	before := markRepo(t, m.repo)

	run := m.createRun(testRequest, planBytes(t, plan))
	id, runDir := run.ID(), m.runDir(run.ID())
	done := executeAsync(t, run)

	arrived, err := barrier.Arrived(testCtx(t))
	if err != nil {
		t.Fatalf("the Implementer did not reach the barrier: %v", err)
	}
	a := implementerOf(t, stateOf(t, run), phase1)
	if len(arrived) != 1 || arrived[0] != string(a.SessionID) {
		t.Fatalf("the barrier saw the sessions %v, the Attempt %s has %s", arrived, a.ID, a.SessionID)
	}
	waitForAttempt(t, run, a.ID, domain.AttemptStateRunning)
	launched := m.launches()
	if len(launched) != 1 || processGone(launched[0].pid) {
		t.Fatalf("the stub processes are %+v, want one that is alive", launched)
	}
	if err := m.fc.WaitForDuration(testCtx(t), e2ePoll); err != nil {
		t.Fatalf("the poll timer was not started: %v", err)
	}

	// The second engine holds no lock on the Run, so it writes the request and nothing else.
	outcome, err := m.engine().Cancel(testCtx(t), id)
	if err != nil || outcome != CancelRequested {
		t.Fatalf("Cancel while another engine holds the Run = %q, %v, want %q", outcome, err, CancelRequested)
	}
	request := filepath.Join(runDir, domain.CancelRequestPath)
	if _, err := os.Stat(request); err != nil {
		t.Fatalf("the request file was not written: %v", err)
	}
	if s := stateOf(t, run); s.Run.State != domain.RunStateExecuting || implementerOf(t, s, phase1).State != domain.AttemptStateRunning {
		t.Fatalf("the Run is %s before the poll: the request is looked for when the poll timer fires", s.Run.State)
	}

	m.fc.Advance(e2ePoll)
	s := awaitSettled(t, done)

	if s.Run.State != domain.RunStateCancelled || s.Run.CancelReason != domain.CancelReasonUserRequest || len(s.Run.Suspensions) != 0 {
		t.Fatalf("the Run is %s with the cancel reason %q and the suspensions %+v, want Cancelled by user_request", s.Run.State, s.Run.CancelReason, s.Run.Suspensions)
	}
	a = implementerOf(t, s, phase1)
	if a.State != domain.AttemptStateCancelled {
		t.Errorf("the Implementer Attempt is %s, want Cancelled", a.State)
	}
	if rec := readTurnRecord(t, runDir, a.ID); rec.Stop != domain.StopCauseCancelled || rec.CancelCause != artifact.CancelCauseRequested {
		t.Errorf("the Turn record says stop %q and cancel cause %q, want cancelled and requested", rec.Stop, rec.CancelCause)
	}
	if lines := journalLines(t, runDir); lines[len(lines)-2] != "AttemptCancelled" || lines[len(lines)-1] != "RunCancelled" {
		t.Errorf("the journal ends with %v, want AttemptCancelled and RunCancelled", lines[max(0, len(lines)-3):])
	}
	requireNoCompletion(t, runDir)
	if !processGone(launched[0].pid) {
		t.Errorf("the stub process %d still exists after the Attempt ended: it was not reaped", launched[0].pid)
	}
	if _, err := os.Stat(request); err != nil {
		t.Errorf("the request file is gone: Bellona never removes it (%v)", err)
	}
	if _, err := os.Stat(phaseRound1(m.pipeline, run, phase1)); err != nil {
		t.Errorf("the worktree of the cancelled Phase is gone: %v", err)
	}
	// Nothing was integrated, and the integration ref is still at the base.
	requireIntegrationRef(t, m, run, headOf(t, m.repo))
	requireCheckoutUntouched(t, m.repo, before)
	equalStates(t, "the state of the handle and the replay of the journal", s, replayed(t, runDir))
}
