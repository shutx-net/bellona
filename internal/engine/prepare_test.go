package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/manifest"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
	"github.com/shutx-net/bellona/internal/verification"
)

// The workflow driver and the preparation of a Run (SPEC §6, §9, §10.2 step 1, §13;
// R-VER-04, R-WS-03, R-INT-01, R-PER-04): Run.Execute takes a Run with a repository
// from Created to Planning, or blocks it before an agent is launched.

// Distinct values for the time limits of these tests: nothing else uses the
// Turn timeout, so fakeclock.WaitForDuration names the timer of one command.
const (
	prepareTurnTimeout = "47m"
	prepareTurn        = 47 * time.Minute
)

// preparing returns a pipeline for a Run without a plan, with the commands of
// pipelineConfig (unit-tests, lint and deps pass) unless mods replace them with
// withCommands. The Turn timeout is prepareTurnTimeout. The driver of its Runs
// stops in Planning (pipeline.hold): these tests examine the preparation, which
// ends there, and the planning has tests of its own (planning_test.go).
func preparing(t *testing.T, mods ...func(*config.Config)) *pipeline {
	t.Helper()
	p := newPipeline(t, completing(t))
	p.cfg = pipelineConfig(t, append([]func(*config.Config){func(c *config.Config) {
		c.Execution.TurnTimeout = prepareTurnTimeout
	}}, mods...)...)
	p.withoutPlanRuntime() // the engine's runtime serves the Planner; no plan is given
	p.hold = domain.RunStatePlanning
	return p
}

// recorder is the file in which the commands of a test record that they ran: each
// command appends one line. It lies outside every repository and worktree.
type recorder struct{ path string }

func newRecorder(t testing.TB) recorder { return recorder{filepath.Join(t.TempDir(), "ran")} }

// line is the shell text that appends the line to the recorder.
func (r recorder) line(text string) string { return fmt.Sprintf("echo %s >> '%s'", text, r.path) }

// lines returns what the commands recorded, in order.
func (r recorder) lines(t testing.TB) []string {
	t.Helper()
	data, err := os.ReadFile(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(data))
}

// preparedEvents returns the types of the events of the Run, which show how far
// the driver went.
func preparedEvents(t testing.TB, runDir string) []domain.EventType { return eventTypes(t, runDir) }

// lastEvent returns the payload of the last event of the Run.
func lastEvent(t testing.TB, runDir string) domain.Event {
	t.Helper()
	events := readEvents(t, runDir)
	return events[len(events)-1]
}

// suspension returns the latest suspension of the state, and fails the test when
// the Run is not suspended.
func suspension(t testing.TB, s projection.State) projection.Suspension {
	t.Helper()
	if len(s.Run.Suspensions) == 0 {
		t.Fatalf("the Run is %s and has no suspension", s.Run.State)
	}
	return s.Run.Suspensions[len(s.Run.Suspensions)-1]
}

// requireNoAgent fails the test when an Attempt was scheduled or the runtime was
// started: the preparation ends before any agent is launched.
func requireNoAgent(t testing.TB, p *pipeline, s projection.State) {
	t.Helper()
	if len(s.Attempts) != 0 {
		t.Errorf("the Run has Attempts: %+v", s.Attempts)
	}
	if p.rt != nil && p.rt.Starts() != 0 {
		t.Errorf("the runtime was started %d times", p.rt.Starts())
	}
}

// integrationRefOf returns the commit that the integration ref of the Run names,
// and false when the ref does not exist.
func (p *pipeline) integrationRefOf(t testing.TB, run *Run) (string, bool) {
	t.Helper()
	ref := domain.IntegrationRef(run.ID())
	if gitrepo.Git(t, p.repo, "for-each-ref", ref) == "" {
		return "", false
	}
	return gitrepo.Git(t, p.repo, "rev-parse", ref), true
}

// ---------------------------------------------------------------------------
// Execute: the refusals and the plumbing
// ---------------------------------------------------------------------------

func TestExecuteRefusals(t *testing.T) {
	t.Run("a Run without a repository", func(t *testing.T) {
		v := newEnv(t, completing(t))
		run := v.create()
		_, err := run.Execute(testCtx(t))
		requireIs(t, err, ErrNoRepository)
		if got := preparedEvents(t, v.runDir(run.ID())); len(got) != 2 {
			t.Errorf("the refused Execute changed the journal: %v", got)
		}
	})

	t.Run("an engine without Git", func(t *testing.T) {
		p := preparing(t)
		run := p.create(nil)
		id := run.ID()
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		eng := p.engine(func(o *Options) { o.GitPath, o.GitEnv = "", nil })
		reopened, _ := p.open(eng, id, OpenParams{})
		_, err := reopened.Execute(testCtx(t))
		requireIs(t, err, ErrNoRepository)
	})

	t.Run("a closed Run", func(t *testing.T) {
		p := preparing(t)
		run := p.create(nil)
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		_, err := run.Execute(testCtx(t))
		requireIs(t, err, ErrClosed)
	})

	t.Run("a caller whose context is done starts nothing", func(t *testing.T) {
		p := preparing(t)
		run := p.create(nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := run.Execute(ctx)
		requireIs(t, err, context.Canceled)
		if s := stateOf(t, run); s.Run.State != domain.RunStateCreated {
			t.Errorf("the Run is %s after an Execute that was refused at once", s.Run.State)
		}
		if ref, ok := p.integrationRefOf(t, run); ok {
			t.Errorf("the integration ref exists at %s", ref)
		}
	})

	// The policy of a Run is checked again when it is driven (a Run that another
	// engine created cannot start what this one cannot do). Create refuses these
	// configurations for a Run with a repository, so the loop is built by hand.
	t.Run("a frozen policy that M1b cannot honour", func(t *testing.T) {
		p := preparing(t)
		run := p.create(nil)
		m := readManifest(t, p.runDir(run.ID()))
		for _, c := range []struct {
			name string
			mod  func(*config.Config)
			want string
		}{
			{"plan approval", func(c *config.Config) { yes := true; c.Execution.RequirePlanApproval = &yes }, "requirePlanApproval"},
			{"an unset plan approval", func(c *config.Config) { c.Execution.RequirePlanApproval = nil }, "requirePlanApproval"},
			{"an independent review", func(c *config.Config) { c.Verification.IndependentReview = "final" }, "independentReview"},
			{"the standard strategy", func(c *config.Config) { c.Execution.Strategy = "standard" }, "strategy"},
		} {
			policy := p.cfg.Clone()
			c.mod(&policy)
			l := &loop{eng: p.eng, manifest: m, policy: policy}
			err := l.refuseExecute()
			if !errors.Is(err, ErrNotAvailable) || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%s: refuseExecute returned %v", c.name, err)
			}
		}
		l := &loop{eng: p.eng, manifest: m, policy: p.cfg.Clone()}
		if err := l.refuseExecute(); err != nil {
			t.Errorf("the policy of the pipeline is refused: %v", err)
		}
	})
}

// A Run that was proposed past Created is driven from where it is: no preparation,
// and StrategySelection passes without a Coordinator (SPEC §6).
func TestExecuteTakesStrategySelectionToPlanningWithoutACoordinator(t *testing.T) {
	p := preparing(t)
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	mustPropose(t, run, domain.RunPrepared{BaseCommit: headOf(t, p.repo), Evidence: []domain.ArtifactRef{}})
	if s := stateOf(t, run); s.Run.State != domain.RunStateStrategySelection {
		t.Fatalf("the Run is %s", s.Run.State)
	}

	s := execute(t, run)

	if s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s, want Planning", s.Run.State)
	}
	ev := lastEvent(t, runDir)
	selected, ok := ev.Payload.(domain.StrategySelected)
	if !ok || !selected.Decision.IsZero() {
		t.Errorf("the last event is %+v, want StrategySelected with no decision", ev)
	}
	requireNoAgent(t, p, s)
	if _, ok := p.integrationRefOf(t, run); ok {
		t.Error("a Run that was prepared already got an integration ref")
	}
}

// Execute is idempotent on a Run that is settled, and several callers share one
// drive.
func TestExecuteWithSeveralCallersPreparesOnce(t *testing.T) {
	p := preparing(t)
	run := p.create(nil)
	runDir := p.runDir(run.ID())

	const callers = 4
	states := make([]projection.State, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			states[i], errs[i] = run.Execute(testCtx(t))
		}()
	}
	wg.Wait()

	for i := range callers {
		if errs[i] != nil || states[i].Run.State != domain.RunStatePlanning {
			t.Errorf("caller %d: %v, state %s", i, errs[i], states[i].Run.State)
		}
	}
	want := []domain.EventType{domain.EventRunCreated, domain.EventManifestFrozen, domain.EventRunPrepared, domain.EventStrategySelected}
	if got := preparedEvents(t, runDir); !slices.Equal(got, want) {
		t.Errorf("the events are %v, want %v", got, want)
	}
	// A settled Run answers at once and changes nothing.
	again := execute(t, run)
	if again.LastSeq != states[0].LastSeq {
		t.Errorf("a second Execute moved the Run from event %d to %d", states[0].LastSeq, again.LastSeq)
	}
}

// A Run with a hand-written plan is prepared in the same way, and the Planner is
// not started by the preparation: the planning that follows is another step of the
// driver (planning_test.go), held back here.
func TestExecutePreparesARunWithAPlanWithoutStartingThePlanner(t *testing.T) {
	p := newPipeline(t, completing(t))
	p.cfg = pipelineConfig(t)
	p.hold = domain.RunStatePlanning
	run := p.create(planBytes(t, samplePlan()))

	s := execute(t, run)

	if s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s", s.Run.State)
	}
	requireNoAgent(t, p, s)
	if got := p.planner.received(); len(got) != 1 {
		t.Errorf("the plan runtime was built %d times, want once, at Create", len(got))
	}
	if m := readManifest(t, p.runDir(run.ID())); m.Plan.IsZero() {
		t.Error("the manifest records no plan")
	}
}

// A commit that the reducer refuses stops the driver: the Execute calls that wait
// get the error, the driver does not restart what failed, and a later Execute
// tries again.
func TestExecuteStopsTheDriverOnARejectedCommit(t *testing.T) {
	l := bareLoop(t)
	// A state that the table accepts StrategySelected in, but whose journal is
	// empty: the reducer refuses the event, as it refuses any event that does not
	// follow RunCreated.
	l.state.Run.State = domain.RunStateStrategySelection
	l.driving = true
	waiter := make(chan reply, 1)
	l.executing = []chan reply{waiter}

	l.advance()

	select {
	case rep := <-waiter:
		if rep.err == nil || !strings.Contains(rep.err.Error(), "could not commit StrategySelected") {
			t.Errorf("the waiting Execute got %v", rep.err)
		}
		if !errors.Is(rep.err, projection.ErrInvalidEvent) {
			t.Errorf("the error does not match projection.ErrInvalidEvent: %v", rep.err)
		}
	default:
		t.Fatal("the waiting Execute was not answered")
	}
	if l.driving || l.driveErr != nil || len(l.executing) != 0 {
		t.Errorf("driving %v, driveErr %v, %d waiters: the driver must stop and forget the error", l.driving, l.driveErr, len(l.executing))
	}
	if l.failed != nil {
		t.Errorf("a rejected event stopped the handle: %v", l.failed)
	}
}

// ---------------------------------------------------------------------------
// The preparation
// ---------------------------------------------------------------------------

func TestPrepareTakesTheRunToPlanning(t *testing.T) {
	order := newRecorder(t)
	const gitDir = "/nonexistent/git-dir"
	p := preparing(t, withCommands([]string{"install"}, []string{"unit-tests", "lint"}, map[string]config.Command{
		"install":    shell(order.line("install") + `; pwd -P; echo "home=$HOME git_dir=${GIT_DIR-unset}"; echo setup-error >&2`),
		"unit-tests": shell(order.line("unit-tests") + `; pwd -P; echo "git_dir=${GIT_DIR-unset} work_tree=${GIT_WORK_TREE-unset}"`),
		"lint":       shell(order.line("lint") + `; echo lint-error >&2`),
	}))
	// The command environment reaches the commands, minus the variables that tell
	// Git which repository to use.
	p.eng = p.engine(func(o *Options) {
		o.CommandEnv = append(slices.Clone(o.CommandEnv), "GIT_DIR="+gitDir, "GIT_WORK_TREE="+gitDir)
	})
	before := markRepo(t, p.repo)
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)
	// The first round: integration/0001 below the workspace root, which does not exist
	// before the preparation.
	worktree := p.worktreeRound(run, domain.IntegrationWorktree, 1)
	if want := filepath.Join(runDir, "worktrees", "integration", "0001"); worktree != want {
		t.Fatalf("the first round is %s, want %s", worktree, want)
	}

	s := execute(t, run)

	if s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s, want Planning (suspensions %+v)", s.Run.State, s.Run.Suspensions)
	}
	if got := p.integrationWorktree(run); got != worktree {
		t.Errorf("the evidence names the integration worktree %s, want %s", got, worktree)
	}
	if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); !slices.Equal(rounds, []int{1}) {
		t.Errorf("the integration worktree has the rounds %v, want only 1", rounds)
	}
	want := []domain.EventType{domain.EventRunCreated, domain.EventManifestFrozen, domain.EventRunPrepared, domain.EventStrategySelected}
	if got := preparedEvents(t, runDir); !slices.Equal(got, want) {
		t.Fatalf("the events are %v, want %v", got, want)
	}
	requireNoAgent(t, p, s)
	if s.Run.BaseCommit != base || s.Run.IntegrationHead != base {
		t.Errorf("the base commit is %s and the integration head %s, want %s", s.Run.BaseCommit, s.Run.IntegrationHead, base)
	}
	if len(s.Verifications) != 0 {
		t.Errorf("the preparation was charged to the active time: %+v", s.Verifications)
	}
	if got := order.lines(t); !slices.Equal(got, []string{"install", "unit-tests", "lint"}) {
		t.Errorf("the commands ran as %v, want the setup first and then the checks in order", got)
	}

	// The integration ref is at the base commit and the worktree is a detached
	// worktree there.
	if ref, ok := p.integrationRefOf(t, run); !ok || ref != string(base) {
		t.Errorf("the integration ref is %q (exists %v), want %s", ref, ok, base)
	}
	if got := gitrepo.Git(t, worktree, "rev-parse", "HEAD"); got != string(base) {
		t.Errorf("the integration worktree is at %s, want %s", got, base)
	}
	if got := gitrepo.Git(t, worktree, "branch", "--show-current"); got != "" {
		t.Errorf("the integration worktree is on the branch %q, want a detached HEAD", got)
	}
	if got := gitrepo.Git(t, worktree, "status", "--porcelain"); got != "" {
		t.Errorf("the integration worktree has changes:\n%s", got)
	}

	// RunPrepared carries the evidence of the setup and then of the baseline.
	prepared, ok := readEvents(t, runDir)[2].Payload.(domain.RunPrepared)
	if !ok || prepared.BaseCommit != base || len(prepared.Evidence) != 3 {
		t.Fatalf("RunPrepared is %+v", readEvents(t, runDir)[2].Payload)
	}
	wantDirs := []string{
		domain.SetupDir(domain.IntegrationWorktree, 1, "install"),
		domain.BaselineCheckDir(1, "unit-tests"),
		domain.BaselineCheckDir(1, "lint"),
	}
	tree := gitrepo.Git(t, p.repo, "rev-parse", string(base)+"^{tree}")
	for i, dir := range wantDirs {
		if got := evidenceDir(prepared.Evidence[i]); got != dir {
			t.Fatalf("evidence %d is in %s, want %s", i, got, dir)
		}
		ev := readEvidence(t, runDir, dir)
		wantKind, wantTarget := artifact.CheckKindBaseline, artifact.CheckTarget{Commit: base, Tree: domain.TreeID(tree)}
		if i == 0 {
			wantKind, wantTarget = artifact.CheckKindSetup, artifact.CheckTarget{Commit: base}
		}
		name := []string{"install", "unit-tests", "lint"}[i]
		if ev.Kind != wantKind || ev.Command != name || ev.Target != wantTarget {
			t.Errorf("%s: kind %s, command %s, target %+v; want %s, %s, %+v", dir, ev.Kind, ev.Command, ev.Target, wantKind, name, wantTarget)
		}
		if ev.Workspace != worktree || ev.Timeout != prepareTurn.String() || ev.Outcome != artifact.CheckOutcomeExited || !ev.Passed() {
			t.Errorf("%s: workspace %s, timeout %s, outcome %s, passed %v", dir, ev.Workspace, ev.Timeout, ev.Outcome, ev.Passed())
		}
		if !slices.Equal(ev.Argv, p.cfg.Commands[name].Argv) {
			t.Errorf("%s: argv %q, want the command of the policy %q", dir, ev.Argv, p.cfg.Commands[name].Argv)
		}
		if !ev.StartedAt.Equal(pipelineStart) || ev.EndedAt.Before(ev.StartedAt) {
			t.Errorf("%s: started %s, ended %s", dir, ev.StartedAt, ev.EndedAt)
		}
		stdout, stderr := readCheckLog(t, runDir, dir, domain.LogStdout), readCheckLog(t, runDir, dir, domain.LogStderr)
		if ev.Logs.Stdout != (artifact.LogRecord{Path: domain.CheckLogPath(dir, domain.LogStdout), Bytes: int64(len(stdout))}) ||
			ev.Logs.Stderr != (artifact.LogRecord{Path: domain.CheckLogPath(dir, domain.LogStderr), Bytes: int64(len(stderr))}) {
			t.Errorf("%s: the logs are %+v, the files hold %d and %d bytes", dir, ev.Logs, len(stdout), len(stderr))
		}
	}
	// The commands ran in the worktree, with the command environment and without
	// the variables that locate a Git repository.
	resolved := resolvedPath(t, worktree)
	install := readCheckLog(t, runDir, wantDirs[0], domain.LogStdout)
	if !strings.Contains(install, resolved+"\n") || !strings.Contains(install, "git_dir=unset") ||
		!strings.Contains(install, "home="+p.homeOf()) {
		t.Errorf("the setup command printed %q, want the worktree %s, a HOME of the command environment and no GIT_DIR", install, resolved)
	}
	if got := readCheckLog(t, runDir, wantDirs[0], domain.LogStderr); got != "setup-error\n" {
		t.Errorf("the setup command's standard error is %q", got)
	}
	if got := readCheckLog(t, runDir, wantDirs[1], domain.LogStdout); !strings.Contains(got, resolved+"\n") || !strings.Contains(got, "git_dir=unset work_tree=unset") {
		t.Errorf("the check printed %q", got)
	}
	if got := readCheckLog(t, runDir, wantDirs[2], domain.LogStderr); got != "lint-error\n" {
		t.Errorf("the lint check's standard error is %q", got)
	}

	// The evidence is registered, and the replay of the journal gives the state.
	for _, ref := range prepared.Evidence {
		if !slices.Contains(s.Artifacts, ref) {
			t.Errorf("the state does not register %s", ref.Path)
		}
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
	// The user's checkout: no branch, HEAD, index, working file or ref outside
	// refs/bellona/ changed, and exactly one Bellona ref exists.
	requireCheckoutUntouched(t, p.repo, before)
	if refs := gitrepo.Git(t, p.repo, "for-each-ref", "--format=%(refname)", "refs/bellona/"); refs != domain.IntegrationRef(run.ID()) {
		t.Errorf("the Bellona refs are %q, want only the integration ref", refs)
	}
}

// homeOf returns the HOME of the command environment of the pipeline.
func (p *pipeline) homeOf() string {
	p.t.Helper()
	var o Options
	p.base(&o)
	for _, entry := range o.CommandEnv {
		if v, ok := strings.CutPrefix(entry, "HOME="); ok {
			return v
		}
	}
	return ""
}

func TestPrepareWithoutSetupOrChecksTakesTheRunToPlanning(t *testing.T) {
	p := preparing(t, withCommands([]string{}, []string{}, nil))
	run := p.create(nil)
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	if s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s", s.Run.State)
	}
	prepared, ok := readEvents(t, runDir)[2].Payload.(domain.RunPrepared)
	if !ok || len(prepared.Evidence) != 0 {
		t.Errorf("RunPrepared is %+v, want no evidence", readEvents(t, runDir)[2].Payload)
	}
	if _, err := os.Stat(filepath.Join(runDir, domain.VerificationDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a preparation without commands made verification/: %v", err)
	}
	// The ref and the worktree are made all the same: with no evidence to name it,
	// the worktree of the Run is the highest existing round, which is the first.
	if ref, ok := p.integrationRefOf(t, run); !ok || ref != string(headOf(t, p.repo)) {
		t.Errorf("the integration ref is %q (exists %v)", ref, ok)
	}
	worktree := p.integrationWorktree(run)
	if want := p.worktreeRound(run, domain.IntegrationWorktree, 1); worktree != want {
		t.Errorf("the integration worktree is %s, want %s", worktree, want)
	}
	if got := gitrepo.Git(t, worktree, "rev-parse", "HEAD"); got != string(headOf(t, p.repo)) {
		t.Errorf("the integration worktree is at %s", got)
	}
}

// A setup command that does not pass ends the preparation: the Run is blocked with
// missing_environment, the later setup commands and every check stay unrun, and no
// Attempt exists (SPEC §13: a setup failure is MissingEnvironment).
func TestPrepareSetupFailureBlocksTheRunBeforeAnyCheckRuns(t *testing.T) {
	order := newRecorder(t)
	p := preparing(t, withCommands([]string{"install", "tools"}, []string{"unit-tests"}, map[string]config.Command{
		"install":    shell(order.line("install") + "; echo broken >&2; exit 3"),
		"tools":      shell(order.line("tools")),
		"unit-tests": shell(order.line("unit-tests")),
	}))
	run := p.create(nil)
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	if s.Run.State != domain.RunStateBlocked {
		t.Fatalf("the Run is %s, want Blocked", s.Run.State)
	}
	got := suspension(t, s)
	if got.Reason != domain.SuspendReasonMissingEnvironment || got.ResumeState != domain.RunStateCreated {
		t.Errorf("the suspension is %+v, want missing_environment with the resume state Created", got)
	}
	if !strings.Contains(got.Detail, "install exited with code 3") {
		t.Errorf("the detail is %q, want it to name the failed command", got.Detail)
	}
	if lines := order.lines(t); !slices.Equal(lines, []string{"install"}) {
		t.Errorf("the commands ran as %v, want only the failed setup command", lines)
	}
	suspended, ok := lastEvent(t, runDir).Payload.(domain.RunSuspended)
	if !ok || len(suspended.Evidence) != 1 {
		t.Fatalf("the last event is %+v, want RunSuspended with the evidence of the setup", lastEvent(t, runDir).Payload)
	}
	dir := domain.SetupDir(domain.IntegrationWorktree, 1, "install")
	if evidenceDir(suspended.Evidence[0]) != dir {
		t.Fatalf("the evidence is %s, want a record in %s", suspended.Evidence[0].Path, dir)
	}
	ev := readEvidence(t, runDir, dir)
	if ev.Kind != artifact.CheckKindSetup || ev.Outcome != artifact.CheckOutcomeExited || ev.ExitCode == nil || *ev.ExitCode != 3 || ev.Passed() {
		t.Errorf("the evidence is %+v, want a setup command that exited with 3", ev)
	}
	if got := readCheckLog(t, runDir, dir, domain.LogStderr); got != "broken\n" {
		t.Errorf("the standard error of the command is %q", got)
	}
	want := []domain.EventType{domain.EventRunCreated, domain.EventManifestFrozen, domain.EventRunSuspended}
	if events := preparedEvents(t, runDir); !slices.Equal(events, want) {
		t.Errorf("the events are %v, want %v", events, want)
	}
	requireNoAgent(t, p, s)
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// A baseline that fails blocks the Run before any agent is launched, and every
// required check still runs (SPEC §9; R-VER-04, T-06).
func TestPrepareBaselineFailureBlocksTheRunAndReportsEveryCheck(t *testing.T) {
	order := newRecorder(t)
	cfg := withCommands([]string{}, []string{"unit-tests", "lint"}, map[string]config.Command{
		"unit-tests": shell(order.line("unit-tests") + "; echo FAIL; exit 1"),
		"lint":       shell(order.line("lint") + "; exit 0"),
	})

	t.Run("a failing check", func(t *testing.T) {
		p := preparing(t, cfg)
		run := p.create(nil)
		runDir := p.runDir(run.ID())

		s := execute(t, run)

		if s.Run.State != domain.RunStateBlocked {
			t.Fatalf("the Run is %s, want Blocked", s.Run.State)
		}
		got := suspension(t, s)
		if got.Reason != domain.SuspendReasonBaselineFailed || got.ResumeState != domain.RunStateCreated {
			t.Errorf("the suspension is %+v, want baseline_failed with the resume state Created", got)
		}
		if !strings.Contains(got.Detail, "unit-tests exited with code 1") || strings.Contains(got.Detail, "lint") {
			t.Errorf("the detail is %q, want it to name the failed check and only that", got.Detail)
		}
		if lines := order.lines(t); !slices.Equal(lines, []string{"unit-tests", "lint"}) {
			t.Errorf("the checks ran as %v, want every one of them", lines)
		}
		suspended, ok := lastEvent(t, runDir).Payload.(domain.RunSuspended)
		if !ok || len(suspended.Evidence) != 2 {
			t.Fatalf("the last event is %+v, want RunSuspended with the evidence of both checks", lastEvent(t, runDir).Payload)
		}
		for i, c := range []struct {
			name string
			code int
		}{{"unit-tests", 1}, {"lint", 0}} {
			dir := domain.BaselineCheckDir(1, c.name)
			if evidenceDir(suspended.Evidence[i]) != dir {
				t.Fatalf("evidence %d is %s, want a record in %s", i, suspended.Evidence[i].Path, dir)
			}
			ev := readEvidence(t, runDir, dir)
			if ev.Kind != artifact.CheckKindBaseline || ev.ExitCode == nil || *ev.ExitCode != c.code {
				t.Errorf("%s: kind %s, exit code %v, want a baseline check that exited with %d", c.name, ev.Kind, ev.ExitCode, c.code)
			}
		}
		if got := readCheckLog(t, runDir, domain.BaselineCheckDir(1, "unit-tests"), domain.LogStdout); got != "FAIL\n" {
			t.Errorf("the output of the failing check is %q", got)
		}
		requireNoAgent(t, p, s)
		if len(s.Verifications) != 0 {
			t.Errorf("the baseline was charged to the active time: %+v", s.Verifications)
		}
		equalStates(t, "Replay against the live state", s, replayed(t, runDir))
	})

	// A timed-out check is a failed check (decision OQ7d): the command timeout is
	// the Turn timeout of the policy, on the clock of the engine.
	t.Run("a check that times out", func(t *testing.T) {
		p := preparing(t, withCommands([]string{}, []string{"unit-tests"}, map[string]config.Command{
			"unit-tests": {Argv: []string{"sleep", "3600"}},
		}))
		run := p.create(nil)
		runDir := p.runDir(run.ID())
		type result struct {
			state projection.State
			err   error
		}
		done := make(chan result, 1)
		go func() {
			s, err := run.Execute(testCtx(t))
			done <- result{s, err}
		}()
		// The command's timeout timer exists once the command has started.
		if err := p.fc.WaitForDuration(testCtx(t), prepareTurn); err != nil {
			t.Fatal(err)
		}
		p.fc.Advance(prepareTurn)
		res := <-done

		if res.err != nil || res.state.Run.State != domain.RunStateBlocked {
			t.Fatalf("Execute: %v, the Run is %s", res.err, res.state.Run.State)
		}
		got := suspension(t, res.state)
		if got.Reason != domain.SuspendReasonBaselineFailed || !strings.Contains(got.Detail, "unit-tests timed out after "+prepareTurn.String()) {
			t.Errorf("the suspension is %+v", got)
		}
		ev := readEvidence(t, runDir, domain.BaselineCheckDir(1, "unit-tests"))
		if ev.Outcome != artifact.CheckOutcomeTimedOut || ev.Passed() || ev.Timeout != prepareTurn.String() {
			t.Errorf("the evidence is %+v, want a command that timed out after %s", ev, prepareTurn)
		}
		if !ev.StartedAt.Equal(pipelineStart) || !ev.EndedAt.Equal(pipelineStart.Add(prepareTurn)) {
			t.Errorf("the command ran from %s to %s on the fake clock", ev.StartedAt, ev.EndedAt)
		}
		requireNoAgent(t, p, res.state)
	})
}

// A Git failure during the preparation blocks the Run with missing_environment and
// says what failed; nothing runs and no Attempt exists.
func TestPrepareGitFailureBlocksTheRun(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH")
	}

	t.Run("a Git that fails once the Run exists", func(t *testing.T) {
		order := newRecorder(t)
		// Create needs a working Git: the wrapper fails only once the marker exists.
		marker := filepath.Join(t.TempDir(), "fail")
		wrapper := filepath.Join(t.TempDir(), "git")
		script := fmt.Sprintf("#!/bin/sh\nif [ -e '%s' ]; then echo 'simulated Git failure' >&2; exit 7; fi\nexec '%s' \"$@\"\n", marker, realGit)
		if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		p := preparing(t, withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{
			"install":    shell(order.line("install")),
			"unit-tests": shell(order.line("unit-tests")),
		}))
		p.eng = p.engine(func(o *Options) { o.GitPath = wrapper })
		run := p.create(nil)
		runDir := p.runDir(run.ID())
		if err := os.WriteFile(marker, nil, 0o600); err != nil {
			t.Fatal(err)
		}

		s := execute(t, run)

		if s.Run.State != domain.RunStateBlocked {
			t.Fatalf("the Run is %s, want Blocked", s.Run.State)
		}
		got := suspension(t, s)
		if got.Reason != domain.SuspendReasonMissingEnvironment || got.ResumeState != domain.RunStateCreated {
			t.Errorf("the suspension is %+v, want missing_environment with the resume state Created", got)
		}
		for _, text := range []string{"integration ref", "simulated Git failure"} {
			if !strings.Contains(got.Detail, text) {
				t.Errorf("the detail %q does not mention %q", got.Detail, text)
			}
		}
		if suspended := lastEvent(t, runDir).Payload.(domain.RunSuspended); len(suspended.Evidence) != 0 {
			t.Errorf("the suspension has evidence: %+v", suspended.Evidence)
		}
		if lines := order.lines(t); len(lines) != 0 {
			t.Errorf("commands ran after the Git failure: %v", lines)
		}
		if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); len(rounds) != 0 {
			t.Errorf("the integration worktree has the rounds %v after a Git failure", rounds)
		}
		requireNoAgent(t, p, s)
	})
}

// Preparing again uses the same integration ref and takes the next round of the
// worktree: it writes its evidence and logs under the next run number, and leaves
// the worktree, the evidence and the logs of the first round as they were (R-WS-07).
func TestPrepareAgainTakesTheNextWorktreeRound(t *testing.T) {
	order := newRecorder(t)
	ready := filepath.Join(t.TempDir(), "ready")
	p := preparing(t, withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{
		"install":    shell(order.line("install") + "; pwd -P"),
		"unit-tests": shell(order.line("unit-tests") + fmt.Sprintf("; if [ -e '%s' ]; then exit 0; fi; echo not ready; exit 1", ready)),
	}))
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	base := string(headOf(t, p.repo))
	round1 := p.worktreeRound(run, domain.IntegrationWorktree, 1)
	round2 := p.worktreeRound(run, domain.IntegrationWorktree, 2)

	first := execute(t, run)
	if first.Run.State != domain.RunStateBlocked || suspension(t, first).Reason != domain.SuspendReasonBaselineFailed {
		t.Fatalf("the first preparation: the Run is %s with %+v", first.Run.State, first.Run.Suspensions)
	}
	firstFiles := fileSet(t, filepath.Join(runDir, domain.VerificationDir))
	firstWorktree := fileSet(t, round1)
	refBefore, _ := p.integrationRefOf(t, run)

	// The environment is fixed, and the Run resumes to Created. The driver goes on
	// by itself, so a second Execute only waits for it.
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateCreated})
	second := execute(t, run)

	if second.Run.State != domain.RunStatePlanning {
		t.Fatalf("the second preparation: the Run is %s with %+v", second.Run.State, second.Run.Suspensions)
	}
	want := []domain.EventType{
		domain.EventRunCreated, domain.EventManifestFrozen, domain.EventRunSuspended, domain.EventRunResumed,
		domain.EventRunPrepared, domain.EventStrategySelected,
	}
	if got := preparedEvents(t, runDir); !slices.Equal(got, want) {
		t.Errorf("the events are %v, want %v", got, want)
	}
	// The evidence and the logs of the first run are byte for byte what they were.
	after := fileSet(t, filepath.Join(runDir, domain.VerificationDir))
	for name, data := range firstFiles {
		if got, ok := after[name]; !ok || string(got) != string(data) {
			t.Errorf("verification/%s changed or disappeared", name)
		}
	}
	// The second round is under run number 0002, and it ran in the second worktree.
	prepared := readEvents(t, runDir)[4].Payload.(domain.RunPrepared)
	wantDirs := []string{domain.SetupDir(domain.IntegrationWorktree, 2, "install"), domain.BaselineCheckDir(2, "unit-tests")}
	if len(prepared.Evidence) != 2 || evidenceDir(prepared.Evidence[0]) != wantDirs[0] || evidenceDir(prepared.Evidence[1]) != wantDirs[1] {
		t.Fatalf("RunPrepared names the evidence %+v, want the records in %v", prepared.Evidence, wantDirs)
	}
	for _, dir := range wantDirs {
		ev := readEvidence(t, runDir, dir)
		if !ev.Passed() || ev.Workspace != round2 {
			t.Errorf("%s: passed %v, workspace %s, want a passed run in %s", dir, ev.Passed(), ev.Workspace, round2)
		}
	}
	first1 := readEvidence(t, runDir, domain.BaselineCheckDir(1, "unit-tests"))
	if first1.Passed() || first1.Workspace != round1 {
		t.Errorf("the evidence of the first run changed: %+v", first1)
	}
	// The ref is the one of the first round, and the worktrees are two.
	if refAfter, _ := p.integrationRefOf(t, run); refAfter != refBefore || refAfter != base {
		t.Errorf("the integration ref moved from %s to %s, the base commit is %s", refBefore, refAfter, base)
	}
	for n, worktree := range map[int]string{1: round1, 2: round2} {
		dir := domain.SetupDir(domain.IntegrationWorktree, n, "install")
		if got := readCheckLog(t, runDir, dir, domain.LogStdout); got != resolvedPath(t, worktree)+"\n" {
			t.Errorf("%s: the setup command ran in %q, want %s", dir, got, worktree)
		}
		if got := gitrepo.Git(t, worktree, "rev-parse", "HEAD"); got != base {
			t.Errorf("round %d is at %s, want the base commit %s", n, got, base)
		}
	}
	if list := gitrepo.Git(t, p.repo, "worktree", "list", "--porcelain"); strings.Count(list, "\nworktree ")+1 != 3 {
		t.Errorf("the repository has more than the main worktree and the two rounds:\n%s", list)
	}
	// The first round's worktree was not touched, cleaned or reset.
	sameFiles(t, "the worktree of the first round", firstWorktree, fileSet(t, round1))
	if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); !slices.Equal(rounds, []int{1, 2}) {
		t.Errorf("the integration worktree has the rounds %v, want 1 and 2", rounds)
	}
	if got := p.integrationWorktree(run); got != round2 {
		t.Errorf("the integration worktree of the prepared Run is %s, want the second round %s", got, round2)
	}
	if lines := order.lines(t); !slices.Equal(lines, []string{"install", "unit-tests", "install", "unit-tests"}) {
		t.Errorf("the commands ran as %v, want the setup and the check twice", lines)
	}
}

// byproductCheck is a check that appends one line to byproduct.txt, which Git does not ignore,
// and passes only when that file and setup.cache of its working directory have exactly one line
// each: a worktree that two rounds shared would hold two.
var byproductCheck = "echo line >> byproduct.txt; " + oneLineIn("byproduct.txt") + " && " + oneLineIn("setup.cache")

// The gap that a setup command or a check can leave a byproduct in the worktree, one that Git
// ignores (the setup command's) and one that it does not (the check's): a later round must be
// neither blocked by them nor run over them. The first round blocks with baseline_failed; the
// second prepares in a fresh worktree, where the lines of its own commands are the only ones,
// and the byproducts of the first round stay as they were.
func TestPrepareByproductOfAFailedBaselineCannotBlockTheNextRound(t *testing.T) {
	fixed := filepath.Join(t.TempDir(), "environment-fixed")
	p := preparing(t, withCommands([]string{"install"}, []string{"environment", "byproduct"}, map[string]config.Command{
		"install":     shell(setupCache),
		"environment": shell(fmt.Sprintf("test -e '%s'", fixed)),
		"byproduct":   shell(byproductCheck),
	}))
	ignoreSetupCache(t, p.repo)
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	round1 := p.worktreeRound(run, domain.IntegrationWorktree, 1)
	round2 := p.worktreeRound(run, domain.IntegrationWorktree, 2)

	first := execute(t, run)

	if first.Run.State != domain.RunStateBlocked || suspension(t, first).Reason != domain.SuspendReasonBaselineFailed {
		t.Fatalf("the first round: the Run is %s with %+v", first.Run.State, first.Run.Suspensions)
	}
	for _, name := range []string{"setup.cache", "byproduct.txt"} {
		if got := readFileOf(t, filepath.Join(round1, name)); got != "line\n" {
			t.Fatalf("the first worktree holds %q in %s", got, name)
		}
	}
	// The byproduct of the check is exactly what used to block a later round: Git does not
	// ignore it, so the worktree is not clean. The one of the setup command is ignored.
	if status := gitrepo.Git(t, round1, "status", "--porcelain"); status != "?? byproduct.txt" {
		t.Fatalf("the status of the first worktree is %q: the byproducts do not exercise the gap", status)
	}
	before := fileSet(t, round1)
	evidence1 := fileSet(t, filepath.Join(runDir, domain.VerificationDir))

	writeFile(t, fixed, "")
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateCreated})
	second := execute(t, run)

	if second.Run.State != domain.RunStatePlanning {
		t.Fatalf("the second round: the Run is %s with %+v (a reused worktree would hold two lines)", second.Run.State, second.Run.Suspensions)
	}
	prepared := readEvents(t, runDir)[4].Payload.(domain.RunPrepared)
	wantDirs := []string{
		domain.SetupDir(domain.IntegrationWorktree, 2, "install"),
		domain.BaselineCheckDir(2, "environment"),
		domain.BaselineCheckDir(2, "byproduct"),
	}
	if len(prepared.Evidence) != len(wantDirs) {
		t.Fatalf("RunPrepared names %d evidence records, want %d", len(prepared.Evidence), len(wantDirs))
	}
	for i, dir := range wantDirs {
		ev := readEvidence(t, runDir, dir)
		if evidenceDir(prepared.Evidence[i]) != dir || !ev.Passed() || ev.Workspace != round2 {
			t.Errorf("evidence %d: %s, passed %v, workspace %s; want %s, passed, %s", i, evidenceDir(prepared.Evidence[i]), ev.Passed(), ev.Workspace, dir, round2)
		}
	}
	for _, name := range []string{"setup.cache", "byproduct.txt"} {
		if got := readFileOf(t, filepath.Join(round2, name)); got != "line\n" {
			t.Errorf("the second worktree holds %q in %s, want the one line of its own command", got, name)
		}
	}
	// Round 1 and its evidence and logs are byte for byte what they were.
	sameFiles(t, "the worktree of the first round", before, fileSet(t, round1))
	for name, data := range evidence1 {
		if got, ok := fileSet(t, filepath.Join(runDir, domain.VerificationDir))[name]; !ok || string(got) != string(data) {
			t.Errorf("verification/%s changed or disappeared", name)
		}
	}
	if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); !slices.Equal(rounds, []int{1, 2}) {
		t.Errorf("the rounds are %v, want 1 and 2", rounds)
	}
	// The loop finds the worktree of the round that committed RunPrepared.
	if got, err := p.loopOf(run).preparedWorktree(); err != nil || got != round2 {
		t.Errorf("preparedWorktree = %q, %v; want %s", got, err, round2)
	}
}

// The same holds after Close: a setup command that was stopped by Close after it
// wrote its line leaves a byproduct, and the next Open and Execute prepare in the
// next round instead of finding a worktree that has one.
func TestPrepareByproductOfAnInterruptedSetupCommandCannotBlockTheNextRound(t *testing.T) {
	scratch := t.TempDir()
	pidFile, ready := filepath.Join(scratch, "pid"), filepath.Join(scratch, "ready")
	p := preparing(t, withCommands([]string{"install"}, []string{"byproduct"}, map[string]config.Command{
		// The line is written first; the command then blocks until Close stops it, or, in
		// the second round, ends.
		"install":   shell(fmt.Sprintf("%s; if [ -e '%s' ]; then exit 0; fi; echo $$ > '%s'; exec sleep 3600", setupCache, ready, pidFile)),
		"byproduct": shell(oneLineIn("setup.cache")),
	}))
	ignoreSetupCache(t, p.repo)
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	id := run.ID()
	round1 := p.worktreeRound(run, domain.IntegrationWorktree, 1)
	round2 := p.worktreeRound(run, domain.IntegrationWorktree, 2)

	done := make(chan error, 1)
	go func() {
		_, err := run.Execute(testCtx(t))
		done <- err
	}()
	// The timer of the command exists once it has started, and the process ID is
	// written after the line.
	if err := p.fc.WaitForDuration(testCtx(t), prepareTurn); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the setup command to record its process ID", func() bool {
		data, err := os.ReadFile(pidFile)
		return err == nil && strings.HasSuffix(string(data), "\n")
	})
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Fatalf("the Execute that waited returned %v, want ErrClosed", err)
	}
	if got := readFileOf(t, filepath.Join(round1, "setup.cache")); got != "line\n" {
		t.Fatalf("the interrupted setup command left %q", got)
	}
	before := fileSet(t, round1)

	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	if s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s with %+v after the second preparation", s.Run.State, s.Run.Suspensions)
	}
	prepared := readEvents(t, runDir)[2].Payload.(domain.RunPrepared)
	wantDirs := []string{domain.SetupDir(domain.IntegrationWorktree, 2, "install"), domain.BaselineCheckDir(2, "byproduct")}
	if len(prepared.Evidence) != 2 || evidenceDir(prepared.Evidence[0]) != wantDirs[0] || evidenceDir(prepared.Evidence[1]) != wantDirs[1] {
		t.Fatalf("RunPrepared names the evidence %+v, want the records in %v", prepared.Evidence, wantDirs)
	}
	for _, dir := range wantDirs {
		if ev := readEvidence(t, runDir, dir); !ev.Passed() || ev.Workspace != round2 {
			t.Errorf("%s: passed %v, workspace %s, want a passed run in %s", dir, ev.Passed(), ev.Workspace, round2)
		}
	}
	sameFiles(t, "the worktree of the interrupted round", before, fileSet(t, round1))
	if got := p.integrationWorktree(reopened); got != round2 {
		t.Errorf("the integration worktree is %s, want %s", got, round2)
	}
}

// readFileOf returns the content of a file and fails the test when it cannot be
// read.
func readFileOf(t testing.TB, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// An entry that exists at the path of a round, whatever it is, takes that round: the
// preparation uses the next round and never touches the entry. The run number of
// the logs and the round of the worktree are two counters, so the evidence is in
// run 0001 and names the worktree of a later round.
func TestPrepareRoundSkipsEveryEntryThatIsAlreadyThere(t *testing.T) {
	for _, c := range []struct {
		name  string
		place func(t *testing.T, dir string)
		round int
	}{
		{"a file", func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "0001"), "not Bellona's\n")
		}, 2},
		{"a directory with a file in it", func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, "0001"), 0o750); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "0001", "mine.txt"), "not Bellona's\n")
		}, 2},
		{"a dangling symbolic link and a file", func(t *testing.T, dir string) {
			if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, "0001")); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "0002"), "not Bellona's\n")
		}, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := preparing(t)
			run := p.create(nil)
			runDir := p.runDir(run.ID())
			dir := filepath.Join(p.workspaceRoot(run), domain.IntegrationWorktree)
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			c.place(t, dir)
			placed := fileSet(t, dir)
			want := p.worktreeRound(run, domain.IntegrationWorktree, c.round)

			s := execute(t, run)

			if s.Run.State != domain.RunStatePlanning {
				t.Fatalf("the Run is %s with %+v", s.Run.State, s.Run.Suspensions)
			}
			if got := p.integrationWorktree(run); got != want {
				t.Errorf("the integration worktree is %s, want round %d, %s", got, c.round, want)
			}
			dirOfRun := domain.BaselineCheckDir(1, "unit-tests")
			if ev := readEvidence(t, runDir, dirOfRun); ev.Workspace != want || !ev.Passed() {
				t.Errorf("%s: workspace %s, passed %v; want a passed run in %s", dirOfRun, ev.Workspace, ev.Passed(), want)
			}
			now := fileSet(t, dir)
			for name, data := range placed {
				if got, ok := now[name]; !ok || string(got) != string(data) {
					t.Errorf("the entry %s that was there before changed or disappeared", name)
				}
			}
			if got := gitrepo.Git(t, want, "rev-parse", "HEAD"); got != string(headOf(t, p.repo)) {
				t.Errorf("the worktree is at %s", got)
			}
		})
	}
}

// A path that cannot be inspected ends the preparation before anything is created:
// the directory of the integration worktrees is a file.
func TestPrepareRoundThatCannotBeChosenBlocksTheRun(t *testing.T) {
	order := newRecorder(t)
	p := preparing(t, withCommands([]string{"install"}, []string{}, map[string]config.Command{
		"install": shell(order.line("install")),
	}))
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	root := p.workspaceRoot(run)
	if err := os.MkdirAll(root, 0o750); err != nil {
		t.Fatal(err)
	}
	taken := filepath.Join(root, domain.IntegrationWorktree)
	writeFile(t, taken, "not Bellona's\n")

	s := execute(t, run)

	got := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || got.Reason != domain.SuspendReasonMissingEnvironment || got.ResumeState != domain.RunStateCreated ||
		!strings.Contains(got.Detail, "choosing the integration worktree failed") {
		t.Errorf("the Run is %s with the suspension %+v", s.Run.State, got)
	}
	if suspended := lastEvent(t, runDir).Payload.(domain.RunSuspended); len(suspended.Evidence) != 0 {
		t.Errorf("the suspension has evidence: %+v", suspended.Evidence)
	}
	if data := readFileOf(t, taken); data != "not Bellona's\n" {
		t.Errorf("the file in the way holds %q", data)
	}
	if _, err := os.Stat(filepath.Join(runDir, domain.VerificationDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("logs were created for a preparation that could not start: %v", err)
	}
	if _, ok := p.integrationRefOf(t, run); ok {
		t.Error("the integration ref was created for a preparation that could not start")
	}
	if lines := order.lines(t); len(lines) != 0 {
		t.Errorf("commands ran: %v", lines)
	}
	requireNoAgent(t, p, s)
}

// The round of the worktree and the run number of the logs are two counters. A
// round whose Git call failed took a run number and no worktree, so the retry uses
// run 0002 and the first worktree path; the evidence names the worktree that the
// command really ran in.
func TestPrepareRoundAndRunNumberAreIndependentCounters(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH")
	}
	marker := filepath.Join(t.TempDir(), "fail")
	wrapper := filepath.Join(t.TempDir(), "git")
	script := fmt.Sprintf("#!/bin/sh\nif [ -e '%s' ]; then echo 'simulated Git failure' >&2; exit 7; fi\nexec '%s' \"$@\"\n", marker, realGit)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	p := preparing(t, withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{
		"install":    shell("pwd -P"),
		"unit-tests": shell("pwd -P"),
	}))
	p.eng = p.engine(func(o *Options) { o.GitPath = wrapper })
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	round1 := p.worktreeRound(run, domain.IntegrationWorktree, 1)
	writeFile(t, marker, "")

	first := execute(t, run)
	if got := suspension(t, first); first.Run.State != domain.RunStateBlocked || got.Reason != domain.SuspendReasonMissingEnvironment {
		t.Fatalf("the first round: the Run is %s with %+v", first.Run.State, got)
	}
	if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); len(rounds) != 0 {
		t.Fatalf("the failed round created the worktree rounds %v", rounds)
	}
	// The failed round took run 0001 for its logs.
	logPath := filepath.Join(runDir, filepath.FromSlash(domain.CheckLogPath(domain.SetupDir(domain.IntegrationWorktree, 1, "install"), domain.LogStdout)))
	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("the failed round left no log: %v", err)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateCreated})
	second := execute(t, run)

	if second.Run.State != domain.RunStatePlanning {
		t.Fatalf("the second round: the Run is %s with %+v", second.Run.State, second.Run.Suspensions)
	}
	prepared := readEvents(t, runDir)[4].Payload.(domain.RunPrepared)
	wantDirs := []string{domain.SetupDir(domain.IntegrationWorktree, 2, "install"), domain.BaselineCheckDir(2, "unit-tests")}
	if len(prepared.Evidence) != 2 || evidenceDir(prepared.Evidence[0]) != wantDirs[0] || evidenceDir(prepared.Evidence[1]) != wantDirs[1] {
		t.Fatalf("RunPrepared names the evidence %+v, want the records in %v", prepared.Evidence, wantDirs)
	}
	for _, dir := range wantDirs {
		if ev := readEvidence(t, runDir, dir); ev.Workspace != round1 {
			t.Errorf("%s: the workspace is %s, want the first worktree path %s", dir, ev.Workspace, round1)
		}
		if got := readCheckLog(t, runDir, dir, domain.LogStdout); got != resolvedPath(t, round1)+"\n" {
			t.Errorf("%s: the command ran in %q, want %s", dir, got, round1)
		}
	}
	if got := p.integrationWorktree(run); got != round1 {
		t.Errorf("the integration worktree is %s, want %s", got, round1)
	}
}

// A Git that fails while it adds the worktree can leave a directory behind. The
// next round skips it and leaves it alone: it neither blocks the Run nor is reused.
func TestPrepareRoundLeftBehindByAFailedWorktreeAddIsSkipped(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH")
	}
	marker := filepath.Join(t.TempDir(), "fail")
	wrapper := filepath.Join(t.TempDir(), "git")
	// Only "worktree add --detach <path> <commit>" has --detach: the wrapper makes the
	// directory, puts a file in it and fails, as a Git that stops half way would.
	script := fmt.Sprintf(`#!/bin/sh
if [ -e '%s' ]; then
	prev=""
	for a in "$@"; do
		if [ "$prev" = "--detach" ]; then
			mkdir -p "$a" && echo partial > "$a/partial.txt"
			echo 'simulated failure while adding the worktree' >&2
			exit 7
		fi
		prev="$a"
	done
fi
exec '%s' "$@"
`, marker, realGit)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	p := preparing(t, withCommands([]string{}, []string{"unit-tests"}, map[string]config.Command{
		"unit-tests": shell("pwd -P"),
	}))
	p.eng = p.engine(func(o *Options) { o.GitPath = wrapper })
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	round1 := p.worktreeRound(run, domain.IntegrationWorktree, 1)
	round2 := p.worktreeRound(run, domain.IntegrationWorktree, 2)
	writeFile(t, marker, "")

	first := execute(t, run)

	got := suspension(t, first)
	if first.Run.State != domain.RunStateBlocked || got.Reason != domain.SuspendReasonMissingEnvironment ||
		!strings.Contains(got.Detail, "simulated failure while adding the worktree") {
		t.Fatalf("the first round: the Run is %s with %+v", first.Run.State, got)
	}
	if left := readFileOf(t, filepath.Join(round1, "partial.txt")); left != "partial\n" {
		t.Fatalf("the failed round left %q", left)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateCreated})
	second := execute(t, run)

	if second.Run.State != domain.RunStatePlanning {
		t.Fatalf("the second round: the Run is %s with %+v", second.Run.State, second.Run.Suspensions)
	}
	if left := readFileOf(t, filepath.Join(round1, "partial.txt")); left != "partial\n" {
		t.Errorf("the leftover of the failed round changed: %q", left)
	}
	if got := p.integrationWorktree(run); got != round2 {
		t.Errorf("the integration worktree is %s, want %s", got, round2)
	}
	if ev := readEvidence(t, runDir, domain.BaselineCheckDir(2, "unit-tests")); ev.Workspace != round2 || !ev.Passed() {
		t.Errorf("the evidence is %+v, want a passed run in %s", ev, round2)
	}
}

// freshWorktree takes the smallest round whose path does not exist, skips every
// kind of entry without touching it, creates nothing, and fails for a path that it
// cannot inspect and for a name whose rounds are all taken.
func TestPrepareFreshWorktreeTakesTheSmallestFreeRound(t *testing.T) {
	loopAt := func(root string) *loop {
		return &loop{manifest: manifest.Manifest{Repository: manifest.RepositoryRecord{WorkspaceRoot: root}}}
	}
	phase := domain.PhaseWorktree(1, "phase-01")

	t.Run("a workspace root that does not exist yet", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "worktrees")
		got, round, err := loopAt(root).freshWorktree(domain.IntegrationWorktree)
		if err != nil || round != 1 || got != filepath.Join(root, "integration", "0001") {
			t.Errorf("freshWorktree = %q, %d, %v", got, round, err)
		}
		if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("freshWorktree created the workspace root: %v", err)
		}
	})

	t.Run("every kind of entry takes its round and stays as it was", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "integration")
		if err := os.MkdirAll(filepath.Join(dir, "0003", "inner"), 0o750); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "0001"), "a file\n")
		if err := os.Symlink(filepath.Join(root, "nowhere"), filepath.Join(dir, "0002")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "0003", "inner", "mine.txt"), "a directory\n")
		before := fileSet(t, root)

		got, round, err := loopAt(root).freshWorktree(domain.IntegrationWorktree)

		if err != nil || round != 4 || got != filepath.Join(dir, "0004") {
			t.Errorf("freshWorktree = %q, %d, %v; want round 4", got, round, err)
		}
		sameFiles(t, "the workspace root", before, fileSet(t, root))
	})

	t.Run("the smallest free round, not the next after the highest", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "final")
		for _, n := range []string{"0001", "0003"} {
			if err := os.MkdirAll(filepath.Join(dir, n), 0o750); err != nil {
				t.Fatal(err)
			}
		}
		got, round, err := loopAt(root).freshWorktree(domain.FinalWorktree)
		if err != nil || round != 2 || got != filepath.Join(dir, "0002") {
			t.Errorf("freshWorktree = %q, %d, %v; want round 2", got, round, err)
		}
	})

	t.Run("every name counts its own rounds, and a name may hold a slash", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "integration", "0001"), 0o750); err != nil {
			t.Fatal(err)
		}
		l := loopAt(root)
		for _, c := range []struct {
			name  string
			round int
			want  string
		}{
			{domain.IntegrationWorktree, 2, filepath.Join(root, "integration", "0002")},
			{domain.FinalWorktree, 1, filepath.Join(root, "final", "0001")},
			{phase, 1, filepath.Join(root, "rev-0001", "phase-01", "0001")},
		} {
			got, round, err := l.freshWorktree(c.name)
			if err != nil || round != c.round || got != c.want {
				t.Errorf("freshWorktree(%q) = %q, %d, %v; want round %d, %s", c.name, got, round, err, c.round, c.want)
			}
		}
	})

	t.Run("a directory that is a file cannot be inspected", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, filepath.Join(root, "integration"), "a file\n")
		_, _, err := loopAt(root).freshWorktree(domain.IntegrationWorktree)
		if err == nil || !strings.Contains(err.Error(), "inspect") {
			t.Errorf("freshWorktree: %v, want an inspect error", err)
		}
		if got := readFileOf(t, filepath.Join(root, "integration")); got != "a file\n" {
			t.Errorf("the file holds %q", got)
		}
	})

	t.Run("a Run without a workspace root", func(t *testing.T) {
		if _, _, err := loopAt("").freshWorktree(domain.IntegrationWorktree); err == nil {
			t.Error("freshWorktree accepted a Run without a workspace root")
		}
	})

	t.Run("round 9999 is the last, and a name with every round taken is an error", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "integration")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		take := func(n int) {
			if err := os.Symlink("nowhere", filepath.Join(dir, fmt.Sprintf("%04d", n))); err != nil {
				t.Fatal(err)
			}
		}
		for n := 1; n < maxWorktreeRound; n++ {
			take(n)
		}
		got, round, err := loopAt(root).freshWorktree(domain.IntegrationWorktree)
		if err != nil || round != maxWorktreeRound || got != filepath.Join(dir, "9999") {
			t.Fatalf("freshWorktree = %q, %d, %v; want round 9999", got, round, err)
		}
		take(maxWorktreeRound)
		got, round, err = loopAt(root).freshWorktree(domain.IntegrationWorktree)
		if err == nil || got != "" || round != 0 || !strings.Contains(err.Error(), "9999") {
			t.Errorf("freshWorktree = %q, %d, %v; want an error that names the rounds", got, round, err)
		}
	})
}

// preparedWorktree finds the integration worktree of a prepared Run: the workspace
// of the evidence of the round that committed RunPrepared, and with no evidence the
// highest-numbered existing round. A Run whose worktree is gone gets an error.
func TestPreparedWorktreeIsTheIntegrationWorktreeOfTheRoundThatCommittedRunPrepared(t *testing.T) {
	prepared := func(t *testing.T, p *pipeline) *Run {
		t.Helper()
		run := p.create(nil)
		if s := execute(t, run); s.Run.State != domain.RunStatePlanning {
			t.Fatalf("the Run is %s with %+v", s.Run.State, s.Run.Suspensions)
		}
		return run
	}
	withEvidence := func(t *testing.T) *pipeline {
		return preparing(t, withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{
			"install": shell("exit 0"), "unit-tests": shell("exit 0"),
		}))
	}
	withoutCommands := func(t *testing.T) *pipeline {
		return preparing(t, withCommands([]string{}, []string{}, nil))
	}

	t.Run("the first round, named by the evidence", func(t *testing.T) {
		p := withEvidence(t)
		run := prepared(t, p)
		want := p.worktreeRound(run, domain.IntegrationWorktree, 1)
		if oracle := p.integrationWorktree(run); oracle != want {
			t.Fatalf("the test oracle says %s, want %s", oracle, want)
		}
		if got, err := p.loopOf(run).preparedWorktree(); err != nil || got != want {
			t.Errorf("preparedWorktree = %q, %v; want %s", got, err, want)
		}
	})

	t.Run("no evidence: the highest existing round, and only a directory counts", func(t *testing.T) {
		p := withoutCommands(t)
		run := p.create(nil)
		dir := filepath.Join(p.workspaceRoot(run), domain.IntegrationWorktree)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "0001"), "not Bellona's\n") // takes round 1: the worktree is round 2
		execute(t, run)
		round2 := p.worktreeRound(run, domain.IntegrationWorktree, 2)
		// Entries that sort higher but are no worktree: a file, a link to the worktree, a
		// directory that is not a round number.
		writeFile(t, filepath.Join(dir, "0003"), "a file\n")
		if err := os.Symlink(round2, filepath.Join(dir, "0004")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "9999x"), 0o750); err != nil {
			t.Fatal(err)
		}
		if got, err := p.loopOf(run).preparedWorktree(); err != nil || got != round2 {
			t.Errorf("preparedWorktree = %q, %v; want %s", got, err, round2)
		}
	})

	t.Run("the worktree of the prepared Run is gone", func(t *testing.T) {
		p := withEvidence(t)
		run := prepared(t, p)
		round1 := p.worktreeRound(run, domain.IntegrationWorktree, 1)
		l := p.loopOf(run)
		if err := os.RemoveAll(round1); err != nil {
			t.Fatal(err)
		}
		if got, err := l.preparedWorktree(); err == nil || got != "" || !strings.Contains(err.Error(), "no longer exists") || !strings.Contains(err.Error(), round1) {
			t.Errorf("preparedWorktree = %q, %v; want an error that says the worktree no longer exists", got, err)
		}
	})

	t.Run("the worktree is a file", func(t *testing.T) {
		p := withEvidence(t)
		run := prepared(t, p)
		round1 := p.worktreeRound(run, domain.IntegrationWorktree, 1)
		l := p.loopOf(run)
		if err := os.RemoveAll(round1); err != nil {
			t.Fatal(err)
		}
		writeFile(t, round1, "not a worktree\n")
		if _, err := l.preparedWorktree(); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Errorf("preparedWorktree: %v, want an error that says it is not a directory", err)
		}
	})

	t.Run("no evidence and no round on disk", func(t *testing.T) {
		p := withoutCommands(t)
		run := prepared(t, p)
		root := p.workspaceRoot(run)
		l := p.loopOf(run)
		if err := os.RemoveAll(p.worktreeRound(run, domain.IntegrationWorktree, 1)); err != nil {
			t.Fatal(err)
		}
		if _, err := l.preparedWorktree(); err == nil || !strings.Contains(err.Error(), "holds no round") {
			t.Errorf("preparedWorktree: %v, want an error for a directory without rounds", err)
		}
		if err := os.RemoveAll(filepath.Join(root, domain.IntegrationWorktree)); err != nil {
			t.Fatal(err)
		}
		if _, err := l.preparedWorktree(); err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Errorf("preparedWorktree: %v, want an error for a missing directory", err)
		}
	})

	t.Run("a Run that is not prepared", func(t *testing.T) {
		p := withEvidence(t)
		run := p.create(nil)
		if _, err := p.loopOf(run).preparedWorktree(); err == nil || !strings.Contains(err.Error(), "not been prepared") {
			t.Errorf("preparedWorktree: %v, want an error for a Run in Created", err)
		}
	})

	t.Run("a RunPrepared that a test proposed has no worktree", func(t *testing.T) {
		p := withEvidence(t)
		run := p.create(nil)
		moveToPlanning(t, run, headOf(t, p.repo))
		if _, err := p.loopOf(run).preparedWorktree(); err == nil {
			t.Error("preparedWorktree found a worktree that was never created")
		}
	})
}

// A state that the engine cannot have produced is an error and never a guess: the
// evidence of the last round names two workspaces, a workspace that is no round of
// the integration worktree, or a record of another kind. Evidence of an earlier
// round is ignored, whatever it says.
func TestPreparedWorktreeRefusesEvidenceThatDoesNotAgree(t *testing.T) {
	base := domain.CommitID(strings.Repeat("a", 40))
	type record struct {
		kind      artifact.CheckKind
		dir       string
		workspace func(root string) string
	}
	round := func(n int) func(string) string {
		return func(root string) string { return filepath.Join(root, "integration", fmt.Sprintf("%04d", n)) }
	}
	for _, c := range []struct {
		name    string
		records []record
		want    string // the worktree, relative to the root; empty for an error
		errText string
	}{
		{"two records that agree", []record{
			{artifact.CheckKindSetup, domain.SetupDir(domain.IntegrationWorktree, 2, "install"), round(1)},
			{artifact.CheckKindBaseline, domain.BaselineCheckDir(2, "unit-tests"), round(1)},
		}, "integration/0001", ""},
		{"two workspaces in one round", []record{
			{artifact.CheckKindSetup, domain.SetupDir(domain.IntegrationWorktree, 1, "install"), round(1)},
			{artifact.CheckKindBaseline, domain.BaselineCheckDir(1, "unit-tests"), round(2)},
		}, "", "two workspaces"},
		{"evidence of an earlier round is ignored", []record{
			{artifact.CheckKindBaseline, domain.BaselineCheckDir(1, "unit-tests"), round(9)},
			{artifact.CheckKindSetup, domain.SetupDir(domain.IntegrationWorktree, 2, "install"), round(2)},
			{artifact.CheckKindBaseline, domain.BaselineCheckDir(2, "unit-tests"), round(2)},
		}, "integration/0002", ""},
		{"a workspace outside the workspace root", []record{
			{artifact.CheckKindBaseline, domain.BaselineCheckDir(1, "unit-tests"), func(string) string { return "/elsewhere/integration/0001" }},
		}, "", "not a round of the integration worktree"},
		{"a workspace that is not a round", []record{
			{artifact.CheckKindBaseline, domain.BaselineCheckDir(1, "unit-tests"), func(root string) string { return filepath.Join(root, "integration") }},
		}, "", "not a round of the integration worktree"},
		{"a workspace below a round", []record{
			{artifact.CheckKindBaseline, domain.BaselineCheckDir(1, "unit-tests"), func(root string) string { return filepath.Join(round(1)(root), "sub") }},
		}, "", "not a round of the integration worktree"},
		{"the worktree of another name", []record{
			{artifact.CheckKindBaseline, domain.BaselineCheckDir(1, "unit-tests"), func(root string) string { return filepath.Join(root, "final", "0001") }},
		}, "", "not a round of the integration worktree"},
		{"a record of another kind", []record{
			{artifact.CheckKindFinal, domain.BaselineCheckDir(1, "unit-tests"), round(1)},
		}, "", "kind final"},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := bareLoop(t)
			root := t.TempDir()
			l.manifest.Repository.WorkspaceRoot = root
			l.state.Run.BaseCommit = base
			for _, r := range c.records {
				ws := r.workspace(root)
				target := artifact.CheckTarget{Commit: base, Tree: domain.TreeID(strings.Repeat("b", 40))}
				if r.kind == artifact.CheckKindSetup {
					target.Tree = ""
				}
				start := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
				f, err := evidenceFile(evidenceInput{kind: r.kind, workspace: ws, target: target, run: commandRun{
					name: path.Base(r.dir), argv: []string{"sh", "-c", "exit 0"}, dir: r.dir, timeout: time.Minute,
					result: verification.Result{Outcome: verification.OutcomeExited, StartedAt: start, EndedAt: start.Add(time.Second)},
				}})
				if err != nil {
					t.Fatal(err)
				}
				ref, err := l.store.WriteArtifact(f.Path, f.Data)
				if err != nil {
					t.Fatal(err)
				}
				l.state.Artifacts = append(l.state.Artifacts, ref)
				if err := os.MkdirAll(ws, 0o750); err != nil && !strings.HasPrefix(ws, "/elsewhere") {
					t.Fatal(err)
				}
			}

			got, err := l.preparedWorktree()

			if c.want == "" {
				if err == nil || got != "" || !strings.Contains(err.Error(), c.errText) {
					t.Errorf("preparedWorktree = %q, %v; want an error that mentions %q", got, err, c.errText)
				}
				return
			}
			if want := filepath.Join(root, filepath.FromSlash(c.want)); err != nil || got != want {
				t.Errorf("preparedWorktree = %q, %v; want %s", got, err, want)
			}
		})
	}

	t.Run("an evidence record that is gone", func(t *testing.T) {
		l := bareLoop(t)
		l.manifest.Repository.WorkspaceRoot = t.TempDir()
		l.state.Run.BaseCommit = base
		l.state.Artifacts = []domain.ArtifactRef{{
			Path: domain.CheckEvidencePath(domain.BaselineCheckDir(1, "unit-tests")), Size: 1, SHA256: strings.Repeat("0", 64),
		}}
		if _, err := l.preparedWorktree(); !errors.Is(err, storage.ErrArtifactMissing) {
			t.Errorf("preparedWorktree: %v, want storage.ErrArtifactMissing", err)
		}
	})
}

// Only the canonical evidence path of a setup command of the integration worktree
// or of a baseline check counts as the evidence of a preparation round.
func TestPreparationEvidenceRunKnowsTheEvidenceOfAPreparationRound(t *testing.T) {
	for _, c := range []struct {
		path string
		run  int
		ok   bool
	}{
		{"verification/baseline/0001/unit-tests/evidence.json", 1, true},
		{"verification/baseline/9999/a/evidence.json", 9999, true},
		{"verification/setup/integration/0002/install/evidence.json", 2, true},
		{"verification/setup/integration/0010/scope.json/evidence.json", 10, true},
		{"verification/baseline/1/unit/evidence.json", 0, false},
		{"verification/baseline/0000/unit/evidence.json", 0, false},
		{"verification/baseline/10000/unit/evidence.json", 0, false},
		{"verification/baseline/+001/unit/evidence.json", 0, false},
		{"verification/baseline/-001/unit/evidence.json", 0, false},
		{"verification/baseline//unit/evidence.json", 0, false},
		{"verification/baseline/0001/evidence.json", 0, false},
		{"verification/baseline/0001/unit/stdout.log", 0, false},
		{"verification/baseline/0001/unit/sub/evidence.json", 0, false},
		{"verification/final/0001/unit/evidence.json", 0, false},
		{"verification/setup/final/0001/install/evidence.json", 0, false},
		{"verification/setup/rev-0001/phase-01/0001/install/evidence.json", 0, false},
		{"verification/setup/integration/0001/a/b/evidence.json", 0, false},
		{"attempts/attempt-0123456789abcdef/evidence/0001/checks/unit/evidence.json", 0, false},
		{"evidence.json", 0, false},
		{"", 0, false},
	} {
		if run, ok := preparationEvidenceRun(c.path); run != c.run || ok != c.ok {
			t.Errorf("preparationEvidenceRun(%q) = %d, %v; want %d, %v", c.path, run, ok, c.run, c.ok)
		}
	}
}

// Close stops a running preparation command in stages and commits nothing for the
// job; the next Open and Execute prepare again, under the next run number.
func TestPrepareCloseStopsTheRunningCommandAndCommitsNothing(t *testing.T) {
	scratch := t.TempDir()
	pidFile, ready := filepath.Join(scratch, "pid"), filepath.Join(scratch, "ready")
	logs := &logRecords{}
	p := preparing(t, withCommands([]string{"install"}, []string{}, map[string]config.Command{
		"install": shell(fmt.Sprintf("if [ -e '%s' ]; then exit 0; fi; echo $$ > '%s'; exec sleep 3600", ready, pidFile)),
	}))
	p.eng = p.engine(func(o *Options) { o.Logger = slog.New(logs) })
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	id := run.ID()

	type result struct {
		state projection.State
		err   error
	}
	done := make(chan result, 1)
	go func() {
		s, err := run.Execute(testCtx(t))
		done <- result{s, err}
	}()
	// The timer of the command exists once it has started, and the helper writes
	// its process ID when it runs.
	if err := p.fc.WaitForDuration(testCtx(t), prepareTurn); err != nil {
		t.Fatal(err)
	}
	var pid int
	waitFor(t, "the setup command to record its process ID", func() bool {
		data, err := os.ReadFile(pidFile)
		if err != nil || !strings.HasSuffix(string(data), "\n") {
			return false
		}
		_, err = fmt.Sscan(string(data), &pid)
		return err == nil
	})

	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if res := <-done; !errors.Is(res.err, ErrClosed) {
		t.Errorf("the Execute that waited returned %v, want ErrClosed", res.err)
	}
	// The command was stopped and reaped before Close returned.
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Errorf("the setup command (process %d) is still there: %v", pid, err)
	}
	want := []domain.EventType{domain.EventRunCreated, domain.EventManifestFrozen}
	if got := preparedEvents(t, runDir); !slices.Equal(got, want) {
		t.Errorf("the events are %v, want only %v: the job commits nothing", got, want)
	}
	for name := range fileSet(t, filepath.Join(runDir, domain.VerificationDir)) {
		if strings.HasSuffix(name, domain.CheckEvidenceName) {
			t.Errorf("an evidence record was written: verification/%s", name)
		}
	}
	if !logs.has(slog.LevelInfo, "dropped") {
		t.Errorf("the dropped result was not logged: %v", logs.messages())
	}

	// The next Open and Execute prepare again.
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)
	if s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s after the second preparation", s.Run.State)
	}
	prepared := readEvents(t, runDir)[2].Payload.(domain.RunPrepared)
	dir := domain.SetupDir(domain.IntegrationWorktree, 2, "install")
	if len(prepared.Evidence) != 1 || evidenceDir(prepared.Evidence[0]) != dir {
		t.Errorf("RunPrepared names the evidence %+v, want the record in %s (run 0001 was cut short)", prepared.Evidence, dir)
	}
	if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.CheckLogPath(domain.SetupDir(domain.IntegrationWorktree, 1, "install"), domain.LogStdout)))); err != nil {
		t.Errorf("the log of the stopped run is gone: %v", err)
	}
}

// No Git process of the preparation runs a hook of the user's repository, and the
// user's checkout is left as it was (R-INT-01, R-INT-04).
func TestPrepareNeverRunsHooksAndLeavesTheUsersCheckoutAlone(t *testing.T) {
	p := preparing(t)
	repo, marks := repoWithHooks(t)
	p.repo = repo
	before := markRepo(t, repo)
	run := p.create(nil)

	s := execute(t, run)

	if s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s", s.Run.State)
	}
	if got := hookMarks(t, marks); got != "" {
		t.Errorf("hooks of the user's repository ran:\n%s", got)
	}
	requireCheckoutUntouched(t, repo, before)
	if refs := gitrepo.Git(t, repo, "for-each-ref", "--format=%(refname)", "refs/bellona/"); refs != domain.IntegrationRef(run.ID()) {
		t.Errorf("the Bellona refs are %q, want only the integration ref", refs)
	}
	// The hooks do run when Git is not told otherwise: the check above is not
	// vacuous.
	gitrepo.Git(t, repo, "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "control")
	if got := hookMarks(t, marks); !strings.Contains(got, "post-commit") {
		t.Errorf("a plain commit ran no hook: %q", got)
	}
}

// Every committed event is logged at Info level with the Run ID, the sequence
// number and the type.
func TestPrepareLogsEveryCommittedEventAtInfoLevel(t *testing.T) {
	logs := &logRecords{}
	p := preparing(t)
	p.eng = p.engine(func(o *Options) { o.Logger = slog.New(logs) })
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	execute(t, run)

	var want []string
	for _, ev := range readEvents(t, runDir) {
		want = append(want, fmt.Sprintf("run=%s seq=%d type=%s", run.ID(), ev.Seq, ev.Type))
	}
	if len(want) != 4 {
		t.Fatalf("the journal holds %d events, want 4", len(want))
	}
	if got := logs.committed(); !slices.Equal(got, want) {
		t.Errorf("the Info records are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A log of the preparation that cannot be created stops the Run handle, like a
// Turn log: the files stay as they were and no command runs.
func TestPrepareLogThatCannotBeCreatedStopsTheRunHandle(t *testing.T) {
	order := newRecorder(t)
	p := preparing(t, withCommands([]string{"install"}, []string{}, map[string]config.Command{"install": shell(order.line("install"))}))
	p.eng = p.engine(func(o *Options) {
		o.createLogErr = func(rel string) error {
			if strings.HasPrefix(rel, domain.VerificationDir+"/") {
				return errors.New("the disk is full")
			}
			return nil
		}
	})
	run := p.create(nil)

	_, err := run.Execute(testCtx(t))

	requireIs(t, err, ErrRunFailed)
	if _, err := run.State(testCtx(t)); !errors.Is(err, ErrRunFailed) {
		t.Errorf("State after the failure: %v, want ErrRunFailed", err)
	}
	if lines := order.lines(t); len(lines) != 0 {
		t.Errorf("a command ran: %v", lines)
	}
}

// A command that cannot be recorded in the evidence is never run: the Run is
// blocked with missing_environment and the detail names the command.
func TestPrepareCommandThatCannotBeRecordedBlocksTheRun(t *testing.T) {
	p := preparing(t, withCommands([]string{}, []string{"unit-tests"}, map[string]config.Command{
		"unit-tests": {Argv: []string{"sh", "-c", "exit 0\x00"}},
	}))
	run := p.create(nil)
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	got := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || got.Reason != domain.SuspendReasonMissingEnvironment ||
		got.ResumeState != domain.RunStateCreated || !strings.Contains(got.Detail, `"unit-tests"`) || !strings.Contains(got.Detail, "NUL byte") {
		t.Errorf("the Run is %s with the suspension %+v", s.Run.State, got)
	}
	if _, err := os.Stat(filepath.Join(runDir, domain.VerificationDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the command left files behind: %v", err)
	}
	if _, ok := p.integrationRefOf(t, run); ok {
		t.Error("the integration ref was created for a Run that cannot be prepared")
	}
	requireNoAgent(t, p, s)
}

// logRecords is a slog handler that keeps the records.
type logRecords struct {
	mu      sync.Mutex
	records []capturedRecord
}

type capturedRecord struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

func (h *logRecords) Enabled(context.Context, slog.Level) bool { return true }

func (h *logRecords) Handle(_ context.Context, r slog.Record) error {
	rec := capturedRecord{level: r.Level, msg: r.Message, attrs: map[string]string{}}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, rec)
	return nil
}

func (h *logRecords) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logRecords) WithGroup(string) slog.Handler      { return h }

// has reports whether a record of the level has a message with the text.
func (h *logRecords) has(level slog.Level, text string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.ContainsFunc(h.records, func(r capturedRecord) bool {
		return r.level == level && strings.Contains(r.msg, text)
	})
}

// messages returns the messages of every record, for a failure message.
func (h *logRecords) messages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, r := range h.records {
		out = append(out, r.level.String()+" "+r.msg)
	}
	return out
}

// committed returns "run=<id> seq=<n> type=<type>" for every Info record of a
// committed event, in order.
func (h *logRecords) committed() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, r := range h.records {
		if r.level == slog.LevelInfo && r.msg == "event committed" {
			out = append(out, fmt.Sprintf("run=%s seq=%s type=%s", r.attrs["run"], r.attrs["seq"], r.attrs["type"]))
		}
	}
	return out
}

// A Close whose context is done stops the loop at once, without waiting for the
// job: the command is stopped in the background by the cancellation of the loop,
// and the Execute that waited gets ErrClosed. Nothing is committed.
func TestPrepareForcedCloseDoesNotWaitForTheRunningCommand(t *testing.T) {
	p := preparing(t, withCommands([]string{"install"}, []string{}, map[string]config.Command{
		"install": {Argv: []string{"sleep", "3600"}},
	}))
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	done := make(chan error, 1)
	go func() {
		_, err := run.Execute(testCtx(t))
		done <- err
	}()
	// The timer of the command exists once it has started.
	if err := p.fc.WaitForDuration(testCtx(t), prepareTurn); err != nil {
		t.Fatal(err)
	}

	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if err := run.Close(expired); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close with a done context returned %v", err)
	}

	if err := <-done; !errors.Is(err, ErrClosed) {
		t.Errorf("the Execute that waited returned %v, want ErrClosed", err)
	}
	want := []domain.EventType{domain.EventRunCreated, domain.EventManifestFrozen}
	if got := preparedEvents(t, runDir); !slices.Equal(got, want) {
		t.Errorf("the events are %v, want only %v", got, want)
	}
}
