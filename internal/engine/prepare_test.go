package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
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
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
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
// withCommands. The Turn timeout is prepareTurnTimeout.
func preparing(t *testing.T, mods ...func(*config.Config)) *pipeline {
	t.Helper()
	p := newPipeline(t, completing(t))
	p.cfg = pipelineConfig(t, append([]func(*config.Config){func(c *config.Config) {
		c.Execution.TurnTimeout = prepareTurnTimeout
	}}, mods...)...)
	p.withoutPlanRuntime() // the engine's runtime serves the Planner; no plan is given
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

// integrationWorktree returns the path of the integration worktree of the Run.
func (p *pipeline) integrationWorktree(run *Run) string {
	return filepath.Join(p.runDir(run.ID()), "worktrees", domain.IntegrationWorktree)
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
// not started by the preparation: the next phase of the workflow does that.
func TestExecutePreparesARunWithAPlanWithoutStartingThePlanner(t *testing.T) {
	p := newPipeline(t, completing(t))
	p.cfg = pipelineConfig(t)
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
	worktree := p.integrationWorktree(run)

	s := execute(t, run)

	if s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s, want Planning (suspensions %+v)", s.Run.State, s.Run.Suspensions)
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
	// The ref and the worktree are made all the same.
	if ref, ok := p.integrationRefOf(t, run); !ok || ref != string(headOf(t, p.repo)) {
		t.Errorf("the integration ref is %q (exists %v)", ref, ok)
	}
	if got := gitrepo.Git(t, p.integrationWorktree(run), "rev-parse", "HEAD"); got != string(headOf(t, p.repo)) {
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
		if _, err := os.Stat(p.integrationWorktree(run)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the integration worktree exists: %v", err)
		}
		requireNoAgent(t, p, s)
	})

	// The path of the integration worktree is taken by something that is not a
	// worktree: Bellona neither uses nor removes it.
	t.Run("a path that is not a worktree", func(t *testing.T) {
		order := newRecorder(t)
		p := preparing(t, withCommands([]string{"install"}, []string{}, map[string]config.Command{
			"install": shell(order.line("install")),
		}))
		run := p.create(nil)
		taken := p.integrationWorktree(run)
		if err := os.MkdirAll(taken, 0o750); err != nil {
			t.Fatal(err)
		}
		keep := filepath.Join(taken, "mine.txt")
		if err := os.WriteFile(keep, []byte("not Bellona's\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		s := execute(t, run)

		got := suspension(t, s)
		if s.Run.State != domain.RunStateBlocked || got.Reason != domain.SuspendReasonMissingEnvironment ||
			!strings.Contains(got.Detail, "integration worktree") {
			t.Errorf("the Run is %s with the suspension %+v", s.Run.State, got)
		}
		if data, err := os.ReadFile(keep); err != nil || string(data) != "not Bellona's\n" {
			t.Errorf("the file in the way: %q, %v", data, err)
		}
		if lines := order.lines(t); len(lines) != 0 {
			t.Errorf("commands ran after the Git failure: %v", lines)
		}
		requireNoAgent(t, p, s)
	})
}

// Preparing again reuses the integration ref and the worktree, writes its evidence
// and logs under the next run number, and leaves the files of the first run as they
// were.
func TestPrepareAgainReusesTheRefAndTheWorktreeUnderTheNextRunNumber(t *testing.T) {
	order := newRecorder(t)
	ready := filepath.Join(t.TempDir(), "ready")
	p := preparing(t, withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{
		"install":    shell(order.line("install") + "; pwd -P"),
		"unit-tests": shell(order.line("unit-tests") + fmt.Sprintf("; if [ -e '%s' ]; then exit 0; fi; echo not ready; exit 1", ready)),
	}))
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	base := string(headOf(t, p.repo))

	first := execute(t, run)
	if first.Run.State != domain.RunStateBlocked || suspension(t, first).Reason != domain.SuspendReasonBaselineFailed {
		t.Fatalf("the first preparation: the Run is %s with %+v", first.Run.State, first.Run.Suspensions)
	}
	firstFiles := fileSet(t, filepath.Join(runDir, domain.VerificationDir))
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
	// Run 0001 is byte for byte what it was.
	after := fileSet(t, filepath.Join(runDir, domain.VerificationDir))
	for name, data := range firstFiles {
		if got, ok := after[name]; !ok || string(got) != string(data) {
			t.Errorf("verification/%s changed or disappeared", name)
		}
	}
	// The second round is under 0002.
	prepared := readEvents(t, runDir)[4].Payload.(domain.RunPrepared)
	wantDirs := []string{domain.SetupDir(domain.IntegrationWorktree, 2, "install"), domain.BaselineCheckDir(2, "unit-tests")}
	if len(prepared.Evidence) != 2 || evidenceDir(prepared.Evidence[0]) != wantDirs[0] || evidenceDir(prepared.Evidence[1]) != wantDirs[1] {
		t.Fatalf("RunPrepared names the evidence %+v, want the records in %v", prepared.Evidence, wantDirs)
	}
	for _, dir := range wantDirs {
		if ev := readEvidence(t, runDir, dir); !ev.Passed() {
			t.Errorf("%s: %+v", dir, ev)
		}
	}
	if got := readEvidence(t, runDir, domain.BaselineCheckDir(1, "unit-tests")); got.Passed() {
		t.Errorf("the evidence of the first run changed: %+v", got)
	}
	// The ref and the worktree are the ones of the first round.
	if refAfter, _ := p.integrationRefOf(t, run); refAfter != refBefore || refAfter != base {
		t.Errorf("the integration ref moved from %s to %s, the base commit is %s", refBefore, refAfter, base)
	}
	worktree := p.integrationWorktree(run)
	for _, dir := range []string{domain.SetupDir(domain.IntegrationWorktree, 1, "install"), wantDirs[0]} {
		if got := readCheckLog(t, runDir, dir, domain.LogStdout); got != resolvedPath(t, worktree)+"\n" {
			t.Errorf("%s: the setup command ran in %q, want %s", dir, got, worktree)
		}
	}
	if list := gitrepo.Git(t, p.repo, "worktree", "list", "--porcelain"); strings.Count(list, "\nworktree ")+1 != 2 {
		t.Errorf("the repository has more than the main worktree and the integration worktree:\n%s", list)
	}
	if lines := order.lines(t); !slices.Equal(lines, []string{"install", "unit-tests", "install", "unit-tests"}) {
		t.Errorf("the commands ran as %v, want the setup and the check twice", lines)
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
