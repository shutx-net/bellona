package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// Scheduling (SPEC §6 rows phase-01 to phase-04 and phase-19, §10, §10.2 step 1, §12.3,
// §13; R-SCH-03, R-SCH-06, R-SCH-04, R-INT-02, R-WS-03, R-CTX-02, R-ART-02): in Executing
// the driver makes the Phases of the accepted plan Ready, dispatches them in plan order
// while a slot is free, prepares a fresh worktree for each dispatch, launches the
// Implementer Attempt in it with its fixed input, and moves the Phase on when the Attempt
// ends. The verification of the candidate follows (verify_test.go) and then the integration
// (integrate_test.go): the Implementers of these tests change no file, so their candidates are
// empty, pass the checks of the pipeline configuration (sh scripts that exit 0), are queued and
// integrated by fast-forward, and the Run goes on to its final verification.

// driven returns a pipeline for a Run with a hand-written plan whose driver is not
// held, so that it dispatches the Phases. mods change the configuration.
func driven(t *testing.T, rt *fake.Runtime, mods ...func(*config.Config)) *pipeline {
	t.Helper()
	p := newPipeline(t, rt)
	p.cfg = pipelineConfig(t, mods...)
	return p
}

// withConcurrency sets execution.maxConcurrency.
func withConcurrency(n int) func(*config.Config) {
	return func(c *config.Config) { c.Execution.MaxConcurrency = &n }
}

// independentPlan returns a valid plan whose Phases have no dependencies, in the
// order of ids (the plan order).
func independentPlan(ids ...domain.PhaseID) artifact.Plan {
	return samplePlan(func(pl *artifact.Plan) {
		first := pl.Phases[0]
		pl.Phases = nil
		for _, id := range ids {
			ph := first
			ph.ID = id
			ph.Title = "Add " + string(id)
			ph.DependsOn = []domain.PhaseID{}
			pl.Phases = append(pl.Phases, ph)
		}
	})
}

// settled is the answer of an Execute that ran in a goroutine of the test.
type settled struct {
	state projection.State
	err   error
}

// executeAsync calls Execute in a goroutine of its own, for a test that looks at the Run
// while the driver waits for the Attempts that it started.
func executeAsync(t testing.TB, run *Run) <-chan settled {
	t.Helper()
	ctx := testCtx(t)
	out := make(chan settled, 1)
	go func() {
		s, err := run.Execute(ctx)
		out <- settled{s, err}
	}()
	return out
}

// awaitSettled waits for the Execute of executeAsync and fails the test on an error.
func awaitSettled(t testing.TB, out <-chan settled) projection.State {
	t.Helper()
	select {
	case r := <-out:
		if r.err != nil {
			t.Fatalf("Execute: %v", r.err)
		}
		return r.state
	case <-testCtx(t).Done():
		t.Fatal("timed out waiting for Execute")
		return projection.State{}
	}
}

// receiveCall waits for the next call that the fake runtime signals on started.
func receiveCall(t testing.TB, started <-chan fake.Call, what string) fake.Call {
	t.Helper()
	select {
	case c := <-started:
		return c
	case <-testCtx(t).Done():
		t.Fatalf("timed out waiting for %s", what)
		return fake.Call{}
	}
}

// phaseOfCall returns the Phase that the Implementer of the call works for: its worktree
// is <workspace root>/rev-0001/<phase>/<round>.
func phaseOfCall(c fake.Call) domain.PhaseID {
	return domain.PhaseID(filepath.Base(filepath.Dir(c.Request.Workspace)))
}

// phaseOf returns the Phase of revision 1 and fails the test when it does not exist.
func phaseOf(t testing.TB, s projection.State, id domain.PhaseID) projection.Phase {
	t.Helper()
	ph, ok := s.Phase(1, id)
	if !ok {
		t.Fatalf("the state has no phase %s", id)
	}
	return ph
}

// implementerOf returns the only Implementer Attempt of the Phase.
func implementerOf(t testing.TB, s projection.State, id domain.PhaseID) projection.Attempt {
	t.Helper()
	var found []projection.Attempt
	for _, a := range s.Attempts {
		if a.Role == domain.RoleImplementer && a.PhaseID == id {
			found = append(found, a)
		}
	}
	if len(found) != 1 {
		t.Fatalf("phase %s has %d Implementer Attempts, want one", id, len(found))
	}
	return found[0]
}

// implementationOutput is an Implementation result with the status.
func implementationOutput(t testing.TB, status artifact.ResultStatus, summary string, issues ...string) []byte {
	t.Helper()
	if issues == nil {
		issues = []string{}
	}
	out, err := strictjson.Encode(artifact.ImplementationResult{
		SchemaVersion: artifact.ImplementationResultSchemaVersion, Status: status, Summary: summary,
		ReportedChangedFiles: []string{}, Issues: issues,
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// journalLines returns the events of the Run as "Type" lines, or "Type phase-01" lines for
// the events that name a Phase, for a check of the order.
func journalLines(t testing.TB, runDir string) []string {
	t.Helper()
	var lines []string
	for _, ev := range readEvents(t, runDir) {
		line := string(ev.Type)
		switch p := ev.Payload.(type) {
		case domain.PhaseReady:
			line += " " + string(p.PhaseID)
		case domain.PhaseVerificationStarted:
			line += " " + string(p.PhaseID)
		case domain.PhaseRecovering:
			line += " " + string(p.PhaseID)
		case domain.PhaseSuspended:
			line += " " + string(p.PhaseID)
		case domain.AttemptScheduled:
			line += " " + string(p.PhaseID)
		}
		lines = append(lines, line)
	}
	return lines
}

// indexOf returns the position of the first line that starts with prefix, or -1.
func indexOf(lines []string, prefix string) int {
	return slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) })
}

// indexAfter returns the position of the first line at or after from that is exactly
// line, or -1.
func indexAfter(lines []string, from int, line string) int {
	if from < 0 || from > len(lines) {
		return -1
	}
	if i := slices.Index(lines[from:], line); i >= 0 {
		return from + i
	}
	return -1
}

// maxRunningImplementers replays the journal and returns the largest number of Implementer
// Attempts that were scheduled and had not delivered a final event at the same point of
// the journal. A slot is reserved with AttemptScheduled and released with the event that
// ends the worker.
func maxRunningImplementers(t testing.TB, runDir string) int {
	t.Helper()
	running := map[domain.AttemptID]bool{}
	most := 0
	end := func(id domain.AttemptID) { delete(running, id) }
	for _, ev := range readEvents(t, runDir) {
		switch p := ev.Payload.(type) {
		case domain.AttemptScheduled:
			if p.Role == domain.RoleImplementer {
				running[p.AttemptID] = true
				most = max(most, len(running))
			}
		case domain.AttemptFinished:
			end(p.AttemptID)
		case domain.AttemptFailed:
			end(p.AttemptID)
		case domain.AttemptTimedOut:
			end(p.AttemptID)
		case domain.AttemptCancelled:
			end(p.AttemptID)
		case domain.AttemptOutcomeUnknown:
			end(p.AttemptID)
		}
	}
	return most
}

// ---------------------------------------------------------------------------
// Readiness and dispatch order
// ---------------------------------------------------------------------------

// A Phase becomes Ready exactly when every dependency is Accepted (row phase-01,
// invariant 2): while phase-01 runs, and while it is verified and integrated, phase-02
// stays Pending, and no PhaseReady is committed for it before PhaseAccepted.
func TestScheduleReadyOnlyWhenEveryDependencyIsAccepted(t *testing.T) {
	started := make(chan fake.Call, 2)
	gates := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
	output := validOutput(t)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior {
		return fake.Behavior{Gate: gates[c.Seq-1], Started: started, Output: output}
	})
	p := driven(t, rt)
	run := p.create(planBytes(t, samplePlan()))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)

	receiveCall(t, started, "the Implementer of phase-01")
	s := stateOf(t, run)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateRunning {
		t.Errorf("phase-01 is %s while its Implementer runs, want Running", got)
	}
	if got := phaseOf(t, s, phase2).State; got != domain.PhaseStatePending {
		t.Errorf("phase-02 is %s while phase-01 runs, want Pending", got)
	}
	close(gates[0])
	// phase-02 is dispatched only after phase-01 was verified and integrated.
	receiveCall(t, started, "the Implementer of phase-02")
	s = stateOf(t, run)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateAccepted {
		t.Errorf("phase-01 is %s when phase-02 runs, want Accepted", got)
	}
	close(gates[1])
	s = awaitSettled(t, done)

	for _, id := range []domain.PhaseID{phase1, phase2} {
		if got := phaseOf(t, s, id).State; got != domain.PhaseStateAccepted {
			t.Errorf("%s is %s, want Accepted", id, got)
		}
	}
	if s.Run.State != domain.RunStateCompleted {
		t.Errorf("the Run is %s with %+v, want Completed", s.Run.State, s.Run.Suspensions)
	}
	lines := journalLines(t, runDir)
	ready2, accepted1 := indexOf(lines, "PhaseReady phase-02"), indexOf(lines, string(domain.EventPhaseAccepted))
	if indexOf(lines, "PhaseReady phase-01") < 0 || ready2 < 0 || ready2 < accepted1 {
		t.Errorf("the events are %v, want PhaseReady for phase-02 after the first PhaseAccepted", lines)
	}
	if rt.Starts() != 2 {
		t.Errorf("the runtime was started %d times, want twice", rt.Starts())
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// Ready Phases are dispatched in plan order, which is not the order of their IDs. With a
// maxConcurrency of 1 the Phases run one after the other, each integrated before the next is
// dispatched, so that all three are Accepted and the Run is completed.
func TestScheduleDispatchesReadyPhasesInPlanOrder(t *testing.T) {
	rt := completing(t)
	p := driven(t, rt, withConcurrency(1))
	run := p.create(planBytes(t, independentPlan("phase-03", "phase-01", "phase-02")))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	want := []string{"PhaseReady phase-03", "PhaseReady phase-01", "PhaseReady phase-02"}
	var ready, scheduled []string
	for _, l := range journalLines(t, runDir) {
		switch {
		case strings.HasPrefix(l, "PhaseReady"):
			ready = append(ready, l)
		case strings.HasPrefix(l, "AttemptScheduled phase"):
			scheduled = append(scheduled, strings.Replace(l, "AttemptScheduled", "PhaseReady", 1))
		}
	}
	if !slices.Equal(ready, want) || !slices.Equal(scheduled, want) {
		t.Errorf("PhaseReady came in the order %v and the Attempts were scheduled in the order %v, want the plan order %v", ready, scheduled, want)
	}
	for _, id := range []domain.PhaseID{"phase-01", "phase-02", "phase-03"} {
		if got := phaseOf(t, s, id).State; got != domain.PhaseStateAccepted {
			t.Errorf("%s is %s, want Accepted", id, got)
		}
	}
	if s.Run.State != domain.RunStateCompleted {
		t.Errorf("the Run is %s with %+v, want Completed", s.Run.State, s.Run.Suspensions)
	}
}

// ---------------------------------------------------------------------------
// Slots
// ---------------------------------------------------------------------------

// With maxConcurrency 2 and three independent Phases, two Implementer Attempts run at the
// same time and the third starts only after one of them has ended and its end has been
// committed (R-SCH-03, R-SCH-06, T-18). The journal never has more than two running.
func TestSlotsBoundTheImplementersAtMaxConcurrency(t *testing.T) {
	started := make(chan fake.Call, 3)
	gates := [3]chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	output := validOutput(t)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior {
		return fake.Behavior{Gate: gates[c.Seq-1], Started: started, Output: output}
	})
	p := driven(t, rt, withConcurrency(2))
	run := p.create(planBytes(t, independentPlan("phase-01", "phase-02", "phase-03")))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)

	// Both executions exist before either is released.
	first := receiveCall(t, started, "the first Implementer")
	second := receiveCall(t, started, "the second Implementer")
	if rt.Active() != 2 {
		t.Errorf("%d executions run at the same time, want 2", rt.Active())
	}
	if phaseOfCall(first) != "phase-01" || phaseOfCall(second) != "phase-02" {
		t.Errorf("the executions work for %s and %s, want phase-01 and phase-02", phaseOfCall(first), phaseOfCall(second))
	}
	// The third Phase is Ready and has no Attempt: every slot is taken, and nothing can
	// start before a worker's final result is committed.
	s := stateOf(t, run)
	if got := phaseOf(t, s, "phase-03").State; got != domain.PhaseStateReady {
		t.Errorf("phase-03 is %s while both slots are taken, want Ready", got)
	}
	if rt.Starts() != 2 || len(attemptsOfRole(s, domain.RoleImplementer)) != 2 {
		t.Errorf("%d executions started and %d Attempts exist, want 2 and 2", rt.Starts(), len(attemptsOfRole(s, domain.RoleImplementer)))
	}

	// Releasing the first execution frees its slot once the end is committed, and the third
	// Phase takes it; the second execution still runs.
	close(gates[0])
	third := receiveCall(t, started, "the third Implementer")
	if phaseOfCall(third) != "phase-03" {
		t.Errorf("the third execution works for %s, want phase-03", phaseOfCall(third))
	}
	if rt.Active() != 2 {
		t.Errorf("%d executions run at the same time after the first ended, want 2", rt.Active())
	}
	close(gates[1])
	close(gates[2])
	s = awaitSettled(t, done)

	if most := maxRunningImplementers(t, runDir); most != 2 {
		t.Errorf("at most %d Implementer Attempts were running at once, want exactly 2", most)
	}
	lines := journalLines(t, runDir)
	firstScheduled := slices.Index(lines, "AttemptScheduled phase-01")
	finishedFirst := indexAfter(lines, firstScheduled, string(domain.EventAttemptFinished))
	thirdScheduled := slices.Index(lines, "AttemptScheduled phase-03")
	if firstScheduled < 0 || finishedFirst < 0 || thirdScheduled < finishedFirst {
		t.Errorf("the third Attempt was scheduled at event %d, before the first end at event %d: %v", thirdScheduled, finishedFirst, lines)
	}
	sessions := map[domain.SessionID]bool{}
	for _, a := range s.Attempts {
		if a.Role != domain.RoleImplementer {
			continue
		}
		if a.SessionID == "" || sessions[a.SessionID] {
			t.Errorf("the Attempt %s has the session %q, which is empty or used by another Attempt: every Attempt has a fresh session", a.ID, a.SessionID)
		}
		sessions[a.SessionID] = true
	}
	// phase-01 was integrated before the third Phase was dispatched, which therefore started
	// from the new head and is integrated too; phase-02 started from the old head and is stranded.
	for id, want := range map[domain.PhaseID]domain.PhaseState{
		"phase-01": domain.PhaseStateAccepted, "phase-02": domain.PhaseStateIntegrationPending, "phase-03": domain.PhaseStateAccepted,
	} {
		if got := phaseOf(t, s, id).State; got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
}

// With a maxConcurrency of 1 the Scheduler keeps one Phase in flight: the second independent
// Phase is not dispatched while the first is in flight, which ends only when the first is
// Accepted (R-SCH-04), so every Phase is integrated by fast-forward. With 2 both are
// dispatched at once, and the one that is integrated second is stranded.
func TestScheduleMaxConcurrencyOneKeepsOnePhaseInFlight(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprintf("maxConcurrency %d", limit), func(t *testing.T) {
			started := make(chan fake.Call, 2)
			gates := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
			output := validOutput(t)
			rt := fakeRuntime(func(c fake.Call) fake.Behavior {
				return fake.Behavior{Gate: gates[c.Seq-1], Started: started, Output: output}
			})
			p := driven(t, rt, withConcurrency(limit))
			run := p.create(planBytes(t, independentPlan("phase-01", "phase-02")))
			done := executeAsync(t, run)

			receiveCall(t, started, "the Implementer of phase-01")
			if limit == 2 {
				receiveCall(t, started, "the Implementer of phase-02")
				if got := phaseOf(t, stateOf(t, run), "phase-02").State; got != domain.PhaseStateRunning || rt.Active() != 2 {
					t.Errorf("phase-02 is %s with %d executions running, want Running and 2", got, rt.Active())
				}
			} else {
				// The slot is taken, and phase-02 is Ready with no Attempt.
				s := stateOf(t, run)
				if got := phaseOf(t, s, "phase-02").State; got != domain.PhaseStateReady || rt.Starts() != 1 {
					t.Errorf("phase-02 is %s with %d executions started, want Ready and 1", got, rt.Starts())
				}
			}
			close(gates[0])
			if limit == 1 {
				// The second Phase is dispatched after the first was Accepted.
				receiveCall(t, started, "the Implementer of phase-02")
				if got := phaseOf(t, stateOf(t, run), "phase-01").State; got != domain.PhaseStateAccepted {
					t.Errorf("phase-01 is %s when phase-02 starts, want Accepted", got)
				}
			} else {
				// The end of the first Attempt is committed before the second is released, so that
				// the first Phase is the one that is verified and integrated first.
				if _, err := run.AwaitAttempt(testCtx(t), implementerOf(t, stateOf(t, run), "phase-01").ID); err != nil {
					t.Fatal(err)
				}
			}
			close(gates[1])
			s := awaitSettled(t, done)

			if got := phaseOf(t, s, "phase-01").State; got != domain.PhaseStateAccepted {
				t.Errorf("phase-01 is %s, want Accepted", got)
			}
			second, run2 := domain.PhaseStateAccepted, domain.RunStateCompleted
			if limit == 2 {
				second, run2 = domain.PhaseStateIntegrationPending, domain.RunStateBlocked
			}
			if got := phaseOf(t, s, "phase-02").State; got != second {
				t.Errorf("phase-02 is %s, want %s", got, second)
			}
			if rt.Starts() != 2 || s.Run.State != run2 {
				t.Errorf("%d Implementers were started and the Run is %s with %+v, want 2 and %s", rt.Starts(), s.Run.State, s.Run.Suspensions, run2)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The worktree, the binding and the input of an Implementer Attempt
// ---------------------------------------------------------------------------

// An Implementer works in a fresh round worktree at the integration head in which the
// setup commands ran first, with their evidence recorded; its binding and AttemptScheduled
// carry the worktree and the commit, and its input artifact holds the Phase.
func TestDispatchCreatesTheWorktreeAtTheIntegrationHeadAndRunsTheSetup(t *testing.T) {
	var sawSetup, sawWorktree string
	output := validOutput(t)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior {
		// The setup ran in the worktree before the Implementer was launched into it.
		if data, err := os.ReadFile(filepath.Join(c.Request.Workspace, "setup-pwd.txt")); err == nil {
			sawSetup = strings.TrimSpace(string(data))
		}
		sawWorktree = c.Request.Workspace
		return fake.Behavior{Output: output}
	})
	p := driven(t, rt, withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{
		"install": shell("echo $PWD > setup-pwd.txt"),
	}))
	// The setup of every worktree may leave only ignored files (the preparation blocks the Run
	// otherwise, see review2_git_test.go). The file is ignored, so the Phase has an empty candidate
	// and the Run goes on to integrate it: this test looks at the one Phase.
	ignoreInRepo(t, p.repo, "setup-pwd.txt")
	plan := planBytes(t, independentPlan(phase1))
	run := p.create(plan)
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)
	before := markRepo(t, p.repo)

	s := execute(t, run)

	worktree := p.worktreeRound(run, domain.PhaseWorktree(1, phase1), 1)
	if sawWorktree != worktree || sawSetup != worktree {
		t.Fatalf("the Implementer ran in %s after the setup ran in %q, want both in %s", sawWorktree, sawSetup, worktree)
	}
	if rounds := p.worktreeRounds(run, domain.PhaseWorktree(1, phase1)); !slices.Equal(rounds, []int{1}) {
		t.Errorf("the rounds of phase-01 are %v, want [1]", rounds)
	}
	// A detached worktree at the integration head of its dispatch, which is the base commit here.
	if head := gitrepo.Git(t, worktree, "rev-parse", "HEAD"); head != string(base) {
		t.Errorf("the worktree is at %s, want the integration head of its dispatch, the base commit %s", head, base)
	}
	if branch := gitrepo.Git(t, worktree, "rev-parse", "--abbrev-ref", "HEAD"); branch != "HEAD" {
		t.Errorf("the worktree is on %q, want a detached HEAD", branch)
	}

	a := implementerOf(t, s, phase1)
	var launch domain.AttemptScheduled
	for _, ev := range readEvents(t, runDir) {
		if p, ok := ev.Payload.(domain.AttemptScheduled); ok && p.Role == domain.RoleImplementer {
			launch = p
		}
	}
	if launch.AttemptID != a.ID || launch.BaseCommit != base || launch.PhaseID != phase1 || launch.Revision != 1 || launch.Input != a.Input {
		t.Errorf("AttemptScheduled is %+v, want the Implementer %s of phase-01 at %s with the input %+v", launch, a.ID, base, a.Input)
	}
	if b := readBinding(t, runDir, a.ID); b.Workspace != worktree || b.BaseCommit != base || b.Role != domain.RoleImplementer ||
		b.PhaseID != phase1 || b.PlanRevision != 1 || b.Runtime != "fake" || b.SessionID == "" {
		t.Errorf("the binding is %+v, want the Implementer of phase-01 in %s at %s", b, worktree, base)
	}

	// The evidence of the setup: kind setup, in the worktree, at the base commit, for the
	// Phase. It is recorded, and AttemptScheduled refers to it, so that it is an artifact of
	// the Run (SPEC §12.2).
	dir := domain.SetupDir(domain.PhaseWorktree(1, phase1), 1, "install")
	ev := readEvidence(t, runDir, dir)
	if ev.Kind != artifact.CheckKindSetup || ev.Command != "install" || !ev.Passed() || ev.Workspace != worktree ||
		ev.Target.Commit != base || ev.Target.Revision != 1 || ev.Target.PhaseID != phase1 {
		t.Errorf("the setup evidence is %+v, want a passed setup in %s at %s for phase-01", ev, worktree, base)
	}
	if got := readCheckLog(t, runDir, dir, domain.LogStdout); got != "" {
		t.Errorf("the setup wrote %q to stdout", got)
	}
	evidencePath := domain.CheckEvidencePath(dir)
	if i := slices.IndexFunc(s.Artifacts, func(r domain.ArtifactRef) bool { return r.Path == evidencePath }); i < 0 {
		t.Errorf("the setup evidence %s is not registered in the state, but AttemptScheduled refers to it", evidencePath)
	} else if !slices.Equal(launch.Evidence, []domain.ArtifactRef{s.Artifacts[i]}) {
		t.Errorf("AttemptScheduled refers to the evidence %+v, want the setup record %+v", launch.Evidence, s.Artifacts[i])
	}

	// The input: canonical, with the Phase of the accepted plan, no dependency and the
	// worktree and the commit.
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.AttemptInputPath(a.ID))))
	if err != nil {
		t.Fatal(err)
	}
	in, err := artifact.DecodeImplementerInput(data)
	if err != nil {
		t.Fatalf("the input does not decode: %v\n%s", err, data)
	}
	if canonical, err := strictjson.EncodeIndent(in); err != nil || !bytes.Equal(canonical, data) {
		t.Errorf("the input is not in the canonical encoding:\n%s", data)
	}
	decoded, err := artifact.DecodePlan(canonicalPlan(t, plan))
	if err != nil {
		t.Fatal(err)
	}
	wantPhase, _ := decoded.Phase(phase1)
	if in.Revision != 1 || !reflect.DeepEqual(in.Phase, wantPhase) || len(in.Dependencies) != 0 || in.Workspace != worktree || in.BaseCommit != base {
		t.Errorf("the input is %+v, want phase-01 of the accepted plan in %s at %s with no dependency", in, worktree, base)
	}
	if !bytes.Contains(data, []byte(`"dependencies": []`)) {
		t.Errorf("the input has no empty dependencies member:\n%s", data)
	}
	if want := refOf(t, newFile{Path: domain.AttemptInputPath(a.ID), Data: data}); a.Input != want {
		t.Errorf("the Attempt refers to its input as %+v, want %+v", a.Input, want)
	}
	// The request that the runtime got: the worktree, the instructions of the input and
	// the contract of the Implementer.
	call := rt.Calls()[0].Request
	if call.Role != domain.RoleImplementer || call.Workspace != worktree || call.Instructions != in.Instructions() ||
		call.OutputSchema != artifact.ImplementationResultSchema {
		t.Errorf("the runtime was asked %+v, want the Implementer in %s with the instructions of its input", call, worktree)
	}
	requireCheckoutUntouched(t, p.repo, before)
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// The Implementer of a Phase gets the results of its accepted dependencies: the summary
// that the earlier Implementer reported and the commit that integrated it. Its worktree
// is created at the integration head, which the integration of the dependency moved.
func TestDispatchHandsTheResultsOfAcceptedDependenciesToTheImplementer(t *testing.T) {
	started := make(chan fake.Call, 2)
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Started: started, Output: implementationOutput(t, artifact.StatusImplemented, "wrote the alpha files")}
	})
	p := driven(t, rt)
	run := p.create(planBytes(t, samplePlan()))
	runDir := p.runDir(run.ID())
	s := execute(t, run)

	// The engine integrated phase-01 by fast-forward onto its candidate, and then dispatched
	// phase-02 from that commit.
	first := phaseOf(t, s, phase1)
	integrated := first.IntegrationCommit
	if first.State != domain.PhaseStateAccepted || integrated == "" || integrated != first.Candidate.Commit {
		t.Fatalf("phase-01 is %s with the integration commit %q and the candidate %q, want Accepted by fast-forward", first.State, integrated, first.Candidate.Commit)
	}
	if got := phaseOf(t, s, phase2).State; got != domain.PhaseStateAccepted {
		t.Fatalf("phase-02 is %s, want Accepted", got)
	}
	lines := journalLines(t, runDir)
	if ready, accepted := indexOf(lines, "PhaseReady phase-02"), indexOf(lines, string(domain.EventPhaseAccepted)); ready < accepted {
		t.Errorf("phase-02 became Ready at event %d, before phase-01 was Accepted at event %d", ready, accepted)
	}
	a2 := implementerOf(t, s, phase2)
	worktree := p.worktreeRound(run, domain.PhaseWorktree(1, phase2), 1)
	if a2.BaseCommit != integrated || gitrepo.Git(t, worktree, "rev-parse", "HEAD") != string(integrated) {
		t.Errorf("the Attempt starts from %s and its worktree is at %s, want the integration commit %s",
			a2.BaseCommit, gitrepo.Git(t, worktree, "rev-parse", "HEAD"), integrated)
	}
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.AttemptInputPath(a2.ID))))
	if err != nil {
		t.Fatal(err)
	}
	in, err := artifact.DecodeImplementerInput(data)
	if err != nil {
		t.Fatal(err)
	}
	want := []artifact.DependencyResult{{PhaseID: phase1, Summary: "wrote the alpha files", IntegrationCommit: integrated}}
	if !slices.Equal(in.Dependencies, want) || in.BaseCommit != integrated || in.Workspace != worktree {
		t.Errorf("the input is %+v, want the dependencies %+v in %s at %s", in, want, worktree, integrated)
	}
	call := rt.Calls()[1].Request
	if !strings.Contains(call.Instructions, "wrote the alpha files") || !strings.Contains(call.Instructions, "integrated as commit "+string(integrated)) {
		t.Errorf("the instructions do not hand on the result of the dependency:\n%s", call.Instructions)
	}
}

// ---------------------------------------------------------------------------
// The end of the Implementer Attempt
// ---------------------------------------------------------------------------

// Every way an Implementer Attempt can end moves its Phase: implemented to Verifying (and,
// the candidate being empty and the checks passing, on to Accepted), any
// other status to Recovering with status_reported, an output that is invalid to
// Recovering with output_invalid, and any other failure, a timeout or a cancellation to
// Recovering with attempt_failed. No retry is ever authorized, and a Run in which the only
// Phase waits in Recovering is blocked with no_progress.
func TestImplementerAttemptEndingsMoveThePhase(t *testing.T) {
	for _, c := range []struct {
		name     string
		behavior fake.Behavior
		attempt  domain.AttemptState
		phase    domain.PhaseState
		cause    domain.PhaseRecoveryCause
		detail   []string
	}{
		{"implemented", fake.Behavior{Output: validOutput(t)}, domain.AttemptStateFinished, domain.PhaseStateAccepted, "", nil},
		{"needs_replan", fake.Behavior{Output: implementationOutput(t, artifact.StatusNeedsReplan, "the plan is wrong", "split phase-01")},
			domain.AttemptStateFinished, domain.PhaseStateRecovering, domain.PhaseRecoveryCauseStatusReported,
			[]string{"reported needs_replan", "the plan is wrong", "split phase-01"}},
		{"blocked", fake.Behavior{Output: implementationOutput(t, artifact.StatusBlocked, "no network")},
			domain.AttemptStateFinished, domain.PhaseStateRecovering, domain.PhaseRecoveryCauseStatusReported, []string{"reported blocked", "no network"}},
		{"failed", fake.Behavior{Output: implementationOutput(t, artifact.StatusFailed, "could not build")},
			domain.AttemptStateFinished, domain.PhaseStateRecovering, domain.PhaseRecoveryCauseStatusReported, []string{"reported failed", "could not build"}},
		{"an output that is invalid", fake.Behavior{Output: []byte(`{"nonsense": true}`)},
			domain.AttemptStateFailed, domain.PhaseStateRecovering, domain.PhaseRecoveryCauseOutputInvalid, []string{string(domain.ErrorClassInvalidAgentOutput)}},
		{"an execution that failed", fake.Behavior{Outcome: domain.OutcomeFailed, Detail: "the host went away"},
			domain.AttemptStateFailed, domain.PhaseStateRecovering, domain.PhaseRecoveryCauseAttemptFailed, []string{"the host went away"}},
		{"an execution that timed out", fake.Behavior{Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseTurnTimeout},
			domain.AttemptStateTimedOut, domain.PhaseStateRecovering, domain.PhaseRecoveryCauseAttemptFailed, []string{"timed out"}},
		{"an execution that was cancelled", fake.Behavior{Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseCancelled},
			domain.AttemptStateCancelled, domain.PhaseStateRecovering, domain.PhaseRecoveryCauseAttemptFailed, []string{"was cancelled"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt := fakeRuntime(func(fake.Call) fake.Behavior { return c.behavior })
			p := driven(t, rt)
			run := p.create(planBytes(t, independentPlan(phase1)))
			runDir := p.runDir(run.ID())

			s := execute(t, run)

			a := implementerOf(t, s, phase1)
			ph := phaseOf(t, s, phase1)
			if a.State != c.attempt || ph.State != c.phase || ph.RecoveryCause != c.cause {
				t.Fatalf("the Attempt is %s and the Phase %s (cause %q), want %s and %s (cause %q)",
					a.State, ph.State, ph.RecoveryCause, c.attempt, c.phase, c.cause)
			}
			if rt.Starts() != 1 {
				t.Errorf("%d executions were started, want one: no retry is ever authorized", rt.Starts())
			}
			lines := journalLines(t, runDir)
			for _, l := range lines {
				if strings.HasPrefix(l, string(domain.EventPhaseRetryAuthorized)) {
					t.Errorf("the journal holds %s", l)
				}
			}
			if c.phase == domain.PhaseStateAccepted {
				// The Phase went through Verifying, the verification queued it, and the
				// integration accepted it; the Run was verified and completed.
				want := []string{
					string(domain.EventPhaseVerificationStarted) + " phase-01", string(domain.EventPhaseIntegrationQueued),
					string(domain.EventPhaseIntegrationStarted), string(domain.EventPhaseAccepted),
					string(domain.EventFinalVerificationStarted), string(domain.EventRunCompleted),
				}
				if n := len(lines); n < len(want) || !slices.Equal(lines[n-len(want):], want) {
					t.Errorf("the last events are %q, want %q", lines, want)
				}
				if s.Run.State != domain.RunStateCompleted || len(s.Run.Suspensions) != 0 {
					t.Errorf("the Run is %s with %+v, want Completed", s.Run.State, s.Run.Suspensions)
				}
				return
			}
			recovering := eventOf[domain.PhaseRecovering](t, runDir)
			if recovering.Cause != c.cause || recovering.Revision != 1 || recovering.PhaseID != phase1 {
				t.Errorf("PhaseRecovering is %+v, want the cause %s for phase-01", recovering, c.cause)
			}
			for _, text := range append([]string{string(a.ID)}, c.detail...) {
				if !strings.Contains(recovering.Detail, text) {
					t.Errorf("the detail %q does not mention %q", recovering.Detail, text)
				}
			}
			// The only Phase waits in Recovering: nothing can progress, so the Run is blocked.
			sus := suspension(t, s)
			if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNoProgress || sus.ResumeState != domain.RunStateExecuting ||
				!strings.Contains(sus.Detail, "phase-01 Recovering ("+string(c.cause)+")") {
				t.Errorf("the Run is %s with %+v, want Blocked, no_progress, resume Executing naming phase-01 Recovering (%s)", s.Run.State, sus, c.cause)
			}
		})
	}
}

// An Attempt result is accepted only with an Attempt binding that describes the Attempt
// (invariant 4, R-ART-02): a binding that names another worktree, base commit, Plan
// Revision or Phase, or an Attempt without an input, sends the Phase to Recovering with
// output_invalid, whatever the Implementer reported. The Attempts here are proposed by
// the test, because the engine never writes a binding that does not match.
func TestImplementerResultWithABindingThatDoesNotMatchIsNotAccepted(t *testing.T) {
	const id domain.AttemptID = "attempt-eeeeeeeeeeeeee01"
	other := commitFrom("another base")
	for _, c := range []struct {
		name    string
		binding func(b *artifact.AttemptBinding, worktree string)
		noInput bool
		detail  string
	}{
		{"a binding that matches", func(*artifact.AttemptBinding, string) {}, false, ""},
		{"another workspace", func(b *artifact.AttemptBinding, worktree string) { b.Workspace = worktree + "-other" }, false, "workspace"},
		{"another base commit", func(b *artifact.AttemptBinding, _ string) { b.BaseCommit = other }, false, "base commit"},
		{"another Plan Revision", func(b *artifact.AttemptBinding, _ string) { b.PlanRevision = 2 }, false, "revision"},
		{"another phase", func(b *artifact.AttemptBinding, _ string) { b.PhaseID = phase2 }, false, "phase"},
		{"another Attempt", func(b *artifact.AttemptBinding, _ string) { b.AttemptID = "attempt-eeeeeeeeeeeeee02" }, false, "Attempt"},
		{"no input", func(*artifact.AttemptBinding, string) {}, true, "no input"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := planned(t, completing(t))
			run := p.create(planBytes(t, independentPlan(phase1)))
			runDir := p.runDir(run.ID())
			s := execute(t, run) // the planning ends in Executing, where the driver is held
			base := s.Run.IntegrationHead
			worktree := p.worktreeRound(run, domain.PhaseWorktree(1, phase1), 1)

			phase := independentPlan(phase1).Phases[0]
			inData, err := strictjson.EncodeIndent(artifact.ImplementerInput{
				SchemaVersion: artifact.RoleInputSchemaVersion, Revision: 1, Phase: phase, Dependencies: []artifact.DependencyResult{},
				Workspace: worktree, BaseCommit: base,
			})
			if err != nil {
				t.Fatal(err)
			}
			input := newFile{Path: domain.AttemptInputPath(id), Data: inData}
			binding := artifact.AttemptBinding{
				SchemaVersion: artifact.AttemptBindingSchemaVersion, AttemptID: id, Role: domain.RoleImplementer,
				PlanRevision: 1, PhaseID: phase1, Workspace: worktree, BaseCommit: base,
			}
			c.binding(&binding, worktree)
			bindingData, err := strictjson.EncodeIndent(binding)
			if err != nil {
				t.Fatal(err)
			}
			bindingFile := newFile{Path: domain.AttemptBindingPath(id), Data: bindingData}
			scheduled := domain.AttemptScheduled{
				AttemptID: id, Role: domain.RoleImplementer, PhaseID: phase1, Revision: 1, BaseCommit: base, Binding: refOf(t, bindingFile),
			}
			files := []newFile{bindingFile}
			if !c.noInput {
				scheduled.Input = refOf(t, input)
				files = append(files, input)
			}
			output := newFile{Path: domain.AttemptOutputPath(id, 1), Data: validOutput(t)}
			mustPropose(t, run, domain.PhaseReady{Revision: 1, PhaseID: phase1})
			mustPropose(t, run, scheduled, files...)
			mustPropose(t, run, domain.AttemptStarted{AttemptID: id})
			mustPropose(t, run, domain.AttemptFinished{AttemptID: id, Output: refOf(t, output)}, output)

			if err := run.holdDriverAt(testCtx(t), ""); err != nil { // the driver goes on in Executing
				t.Fatal(err)
			}
			s = execute(t, run)

			ph := phaseOf(t, s, phase1)
			if c.detail == "" {
				if ph.State != domain.PhaseStateVerifying {
					t.Fatalf("phase-01 is %s with a binding that matches, want Verifying", ph.State)
				}
				return
			}
			if ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseOutputInvalid {
				t.Fatalf("phase-01 is %s (cause %q), want Recovering with output_invalid", ph.State, ph.RecoveryCause)
			}
			recovering := eventOf[domain.PhaseRecovering](t, runDir)
			if !strings.Contains(recovering.Detail, c.detail) || !strings.Contains(recovering.Detail, string(id)) {
				t.Errorf("the detail %q does not mention %q and the Attempt", recovering.Detail, c.detail)
			}
		})
	}
}

// checkBinding compares the binding with the Attempt, the Phase, the workspace and the
// base commit that the caller expects, and reports every disagreement.
func TestImplementerBindingChecks(t *testing.T) {
	const id domain.AttemptID = "attempt-eeeeeeeeeeeeee01"
	base := commitFrom("base")
	good := artifact.AttemptBinding{
		SchemaVersion: artifact.AttemptBindingSchemaVersion, AttemptID: id, Role: domain.RoleImplementer,
		PlanRevision: 1, PhaseID: phase1, Workspace: "/w/rev-0001/phase-01/0001", BaseCommit: base,
	}
	attempt := projection.Attempt{ID: id, Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1, BaseCommit: base}
	phase := projection.Phase{ID: phase1, Attempts: []domain.AttemptID{id}}
	check := checkBinding

	if err := check(good, attempt, phase, good.Workspace, base, 1); err != nil {
		t.Fatalf("a binding that matches is refused: %v", err)
	}
	later := phase
	later.Attempts = []domain.AttemptID{id, "attempt-eeeeeeeeeeeeee02"}
	evaluator := attempt
	evaluator.Role = domain.RoleEvaluator
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"another Attempt", check(func() artifact.AttemptBinding { b := good; b.AttemptID = "attempt-eeeeeeeeeeeeee02"; return b }(),
			attempt, phase, good.Workspace, base, 1), "names the Attempt attempt-eeeeeeeeeeeeee02"},
		{"another role", check(func() artifact.AttemptBinding { b := good; b.Role = domain.RoleEvaluator; return b }(),
			attempt, phase, good.Workspace, base, 1), "not an Implementer"},
		{"an Attempt of another role", check(good, evaluator, phase, good.Workspace, base, 1), "not an Implementer"},
		{"another Plan Revision", check(good, attempt, phase, good.Workspace, base, 2), "current revision 2"},
		{"another phase in the binding", check(func() artifact.AttemptBinding { b := good; b.PhaseID = phase2; return b }(),
			attempt, phase, good.Workspace, base, 1), "phase-02"},
		{"another phase in the Attempt", check(good, func() projection.Attempt { a := attempt; a.PhaseID = phase2; return a }(),
			phase, good.Workspace, base, 1), "phase-02"},
		{"an Attempt that is not the latest", check(good, attempt, later, good.Workspace, base, 1), "not the latest"},
		{"another workspace", check(good, attempt, phase, "/w/elsewhere", base, 1), "workspace"},
		{"another base commit in the binding", check(func() artifact.AttemptBinding { b := good; b.BaseCommit = commitFrom("x"); return b }(),
			attempt, phase, good.Workspace, base, 1), "base commit"},
		{"another base commit in the Attempt", check(good, func() projection.Attempt { a := attempt; a.BaseCommit = commitFrom("y"); return a }(),
			phase, good.Workspace, base, 1), "base commit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if !errors.Is(c.err, errBindingMismatch) || !strings.Contains(c.err.Error(), c.want) {
				t.Errorf("checkBinding returned %v, want a mismatch that mentions %q", c.err, c.want)
			}
		})
	}
	// Every disagreement is named, not only the first.
	all := check(artifact.AttemptBinding{AttemptID: "attempt-eeeeeeeeeeeeee02", Role: domain.RoleImplementer}, attempt, phase, good.Workspace, base, 1)
	if all == nil || strings.Count(all.Error(), ";") < 3 {
		t.Errorf("checkBinding named %v, want every disagreement", all)
	}
}

// ---------------------------------------------------------------------------
// An unknown outcome
// ---------------------------------------------------------------------------

// An Implementer whose launch fails has an unknown outcome (the launch may have partly
// happened): its Phase is suspended as RecoveryRequired, no new Phase is dispatched, and
// once nothing runs the Run is suspended as RecoveryRequired with unknown_outcome. The
// Implementer is never launched again (invariant 11).
func TestUnknownOutcomeOfAnImplementerSuspendsThePhaseAndTheRun(t *testing.T) {
	rt := fakeRuntime(func(fake.Call) fake.Behavior { return fake.Behavior{StartErr: errors.New("the host did not start")} })
	p := driven(t, rt, withConcurrency(1))
	run := p.create(planBytes(t, independentPlan(phase1, phase2)))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	a := implementerOf(t, s, phase1)
	if a.State != domain.AttemptStateUnknown {
		t.Fatalf("the Attempt is %s, want Unknown", a.State)
	}
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateRecoveryRequired {
		t.Errorf("phase-01 is %s, want RecoveryRequired", got)
	}
	if got := phaseOf(t, s, phase2).State; got != domain.PhaseStateReady {
		t.Errorf("phase-02 is %s, want Ready and not dispatched", got)
	}
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateRecoveryRequired || sus.Reason != domain.SuspendReasonUnknownOutcome || sus.ResumeState != domain.RunStateExecuting ||
		!strings.Contains(sus.Detail, string(a.ID)) {
		t.Errorf("the Run is %s with %+v, want RecoveryRequired, unknown_outcome, resume Executing naming %s", s.Run.State, sus, a.ID)
	}
	suspended := eventOf[domain.PhaseSuspended](t, runDir)
	if suspended.PhaseID != phase1 || suspended.To != domain.PhaseStateRecoveryRequired || suspended.ResumeState != domain.PhaseStateRunning {
		t.Errorf("PhaseSuspended is %+v, want phase-01 to RecoveryRequired with the resume state Running", suspended)
	}
	if rt.Starts() != 1 {
		t.Errorf("the runtime was started %d times, want once", rt.Starts())
	}
	tail := journalLines(t, runDir)
	tail = tail[len(tail)-2:]
	if !slices.Equal(tail, []string{"PhaseSuspended phase-01", "RunSuspended"}) {
		t.Errorf("the last events are %v, want PhaseSuspended and then RunSuspended", tail)
	}
}

// An unknown outcome stops new dispatches at once, but the Run is suspended only when no
// worker runs: the other Implementer is not interrupted, its end is committed, and then
// the Run is suspended. The third Phase is never dispatched, although a slot is free.
func TestUnknownOutcomeWaitsForTheRunningImplementerBeforeSuspendingTheRun(t *testing.T) {
	started := make(chan fake.Call, 3)
	gate := make(chan struct{})
	failed := make(chan struct{}, 1)
	output := validOutput(t)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior {
		switch phaseOfCall(c) {
		case "phase-01":
			return fake.Behavior{Gate: gate, Started: started, Output: output}
		case "phase-02":
			failed <- struct{}{}
			return fake.Behavior{StartErr: errors.New("the host did not start")}
		}
		return fake.Behavior{Output: output}
	})
	p := driven(t, rt, withConcurrency(2))
	run := p.create(planBytes(t, independentPlan("phase-01", "phase-02", "phase-03")))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)

	receiveCall(t, started, "the Implementer of phase-01")
	select {
	case <-failed:
	case <-testCtx(t).Done():
		t.Fatal("the Implementer of phase-02 was not started")
	}
	// The Attempt of phase-02 ends Unknown while phase-01 still runs. The driver has
	// committed the suspension of its Phase when the loop takes the next result.
	a2 := implementerOf(t, stateOf(t, run), "phase-02")
	if got, err := run.AwaitAttempt(testCtx(t), a2.ID); err != nil || got.State != domain.AttemptStateUnknown {
		t.Fatalf("the Attempt of phase-02 is %s (%v), want Unknown", got.State, err)
	}
	close(gate)
	s := awaitSettled(t, done)

	if s.Run.State != domain.RunStateRecoveryRequired || suspension(t, s).Reason != domain.SuspendReasonUnknownOutcome {
		t.Fatalf("the Run is %s with %+v, want RecoveryRequired with unknown_outcome", s.Run.State, s.Run.Suspensions)
	}
	// Dispatch is stopped, so the verification of phase-01 does not start: the Phase waits in
	// Running with its finished Attempt, and PhaseVerificationStarted is not committed.
	for id, want := range map[domain.PhaseID]domain.PhaseState{
		"phase-01": domain.PhaseStateRunning, "phase-02": domain.PhaseStateRecoveryRequired, "phase-03": domain.PhaseStateReady,
	} {
		if got := phaseOf(t, s, id).State; got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	if rt.Starts() != 2 {
		t.Errorf("the runtime was started %d times, want twice: phase-03 is never dispatched", rt.Starts())
	}
	lines := journalLines(t, runDir)
	suspendedPhase := slices.Index(lines, "PhaseSuspended phase-02")
	finished := indexAfter(lines, suspendedPhase, string(domain.EventAttemptFinished)) // the Planner's ended long before
	verifying, suspendedRun := slices.Index(lines, "PhaseVerificationStarted phase-01"), slices.Index(lines, "RunSuspended")
	if !(suspendedPhase >= 0 && suspendedPhase < finished && finished < suspendedRun) || verifying >= 0 {
		t.Errorf("the events are %v, want the Phase suspended, then phase-01 finished without a verification, and the Run suspended last", lines)
	}
}

// An unknown outcome that arrives while another Phase is being prepared prevents the launch
// of that Phase: the worktree that the dispatch job created stays behind, as a round that
// was never used, the Phase stays Ready, and the Run is suspended as RecoveryRequired.
func TestUnknownOutcomeDuringTheSetupOfAnotherPhasePreventsItsLaunch(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "go")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	failed := make(chan struct{}, 1)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior {
		if phaseOfCall(c) == "phase-01" {
			failed <- struct{}{}
			return fake.Behavior{StartErr: errors.New("the host did not start")}
		}
		return fake.Behavior{Output: validOutput(t)}
	})
	// The setup of phase-02 blocks until the test writes to the pipe.
	install := shell(fmt.Sprintf(`case "$PWD" in */phase-02/*) read line < '%s';; esac`, fifo))
	p := driven(t, rt, withConcurrency(2), withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{"install": install}))
	run := p.create(planBytes(t, independentPlan(phase1, phase2)))
	done := executeAsync(t, run)

	select {
	case <-failed:
	case <-testCtx(t).Done():
		t.Fatal("the Implementer of phase-01 was not started")
	}
	// The Attempt of phase-01 ends Unknown while the setup of phase-02 runs. When the loop
	// has committed that, and the suspension of the Phase, the setup is let go.
	a1 := implementerOf(t, stateOf(t, run), phase1)
	if got, err := run.AwaitAttempt(testCtx(t), a1.ID); err != nil || got.State != domain.AttemptStateUnknown {
		t.Fatalf("the Attempt of phase-01 is %s (%v), want Unknown", got.State, err)
	}
	released := make(chan error, 1)
	go func() { released <- os.WriteFile(fifo, []byte("go\n"), 0o600) }()
	s := awaitSettled(t, done)
	if err := <-released; err != nil {
		t.Fatal(err)
	}

	if s.Run.State != domain.RunStateRecoveryRequired || suspension(t, s).Reason != domain.SuspendReasonUnknownOutcome {
		t.Fatalf("the Run is %s with %+v, want RecoveryRequired with unknown_outcome", s.Run.State, s.Run.Suspensions)
	}
	if got := phaseOf(t, s, phase2).State; got != domain.PhaseStateReady {
		t.Errorf("phase-02 is %s, want Ready: its Implementer must not be launched", got)
	}
	if rt.Starts() != 1 || len(attemptsOfRole(s, domain.RoleImplementer)) != 1 {
		t.Errorf("%d executions were started and %d Implementer Attempts exist, want only the first", rt.Starts(), len(attemptsOfRole(s, domain.RoleImplementer)))
	}
	if rounds := p.worktreeRounds(run, domain.PhaseWorktree(1, phase2)); !slices.Equal(rounds, []int{1}) {
		t.Errorf("the rounds of phase-02 are %v, want [1]: the prepared worktree stays behind", rounds)
	}
}

// A Run opened after a crash that left Implementers Scheduled or Running is never launched
// again (invariant 11): Execute marks each Attempt Unknown (row attempt-10) and nothing
// else, no other Phase is dispatched and no Implementer is started again; the Phases are
// suspended to RecoveryRequired (phase-19) and, once nothing runs, the Run (run-24,
// unknown_outcome). The reconciliation that resumes it is M3 (resume_test.go examines the
// events in detail).
func TestScheduleMarksACrashedImplementerAttemptUnknownAndNeverLaunchesItAgain(t *testing.T) {
	started := make(chan fake.Call, 2)
	gate := make(chan struct{})
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Gate: gate, Started: started, Output: validOutput(t)}
	})
	p := driven(t, rt, withConcurrency(2))
	run := p.create(planBytes(t, independentPlan(phase1, phase2)))
	id, runDir := run.ID(), p.runDir(run.ID())
	waiting := executeAsync(t, run)
	receiveCall(t, started, "the first Implementer")
	receiveCall(t, started, "the second Implementer")

	// A crash: the handle stops at once, with both Implementers still running.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = run.Close(ctx)
	close(gate)
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("the Execute that waited returned %v, want ErrClosed", r.err)
	}
	events := len(readEvents(t, runDir))
	crashed := replayed(t, runDir)
	var left []domain.AttemptID
	for _, a := range crashed.Attempts {
		if a.Role == domain.RoleImplementer && (a.State == domain.AttemptStateScheduled || a.State == domain.AttemptStateRunning) {
			left = append(left, a.ID)
		}
	}
	if len(left) != 2 {
		t.Fatalf("the crash left %v, want both Implementers Scheduled or Running", left)
	}

	reopened, rep := p.open(p.engine(), id, OpenParams{})
	if len(rep.UncertainAttempts) != 2 {
		t.Errorf("Open reports the uncertain Attempts %v, want both", rep.UncertainAttempts)
	}
	if got := len(readEvents(t, runDir)); got != events {
		t.Errorf("Open committed %d events: it never launches, resumes or marks an Attempt", got-events)
	}
	s := execute(t, reopened)

	if rt.Starts() != 2 {
		t.Errorf("%d executions were started, want only the first two", rt.Starts())
	}
	if got := len(readEvents(t, runDir)) - events; got != 5 {
		t.Errorf("Execute committed %d events, want 5: two AttemptOutcomeUnknown, two PhaseSuspended and RunSuspended", got)
	}
	for _, a := range left {
		if got, _ := s.Attempt(a); got.State != domain.AttemptStateUnknown {
			t.Errorf("the Attempt %s is %s, want Unknown", a, got.State)
		}
	}
	if s.Run.State != domain.RunStateRecoveryRequired || suspension(t, s).Reason != domain.SuspendReasonUnknownOutcome {
		t.Errorf("the Run is %s with %+v, want RecoveryRequired with unknown_outcome", s.Run.State, s.Run.Suspensions)
	}
}

// ---------------------------------------------------------------------------
// A setup that does not pass, and a worktree that is never reused
// ---------------------------------------------------------------------------

// failsInPhaseWorktrees is a setup command that fails in the worktrees of the Phases
// (their path holds rev-0001) unless the file ok exists, and passes in the integration
// worktree, where the preparation runs the same setup first. It writes a line to stderr.
func failsInPhaseWorktrees(ok string) config.Command {
	return shell(fmt.Sprintf(`case "$PWD" in */rev-0001/*) echo nope >&2; if [ -e '%s' ]; then exit 0; fi; exit 7;; esac`, ok))
}

// A setup command that does not pass in a Phase worktree stops the dispatch: the Phase
// stays Ready, no Implementer is launched, and once nothing runs the Run is blocked with
// missing_environment, resume Executing, and the evidence of the setup. A resumed Run
// dispatches the Phase again in a new round, and the earlier round stays as it was.
func TestDispatchSetupFailureBlocksTheRunWithMissingEnvironment(t *testing.T) {
	ok := filepath.Join(t.TempDir(), "ok")
	rt := completing(t)
	p := driven(t, rt, withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{"install": failsInPhaseWorktrees(ok)}))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	name := domain.PhaseWorktree(1, phase1)

	s := execute(t, run)

	round1 := p.worktreeRound(run, name, 1)
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateExecuting {
		t.Fatalf("the Run is %s with %+v, want Blocked, missing_environment, resume Executing", s.Run.State, sus)
	}
	for _, text := range []string{"install", "exited with code 7", "phase-01"} {
		if !strings.Contains(sus.Detail, text) {
			t.Errorf("the detail %q does not mention %q", sus.Detail, text)
		}
	}
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateReady {
		t.Errorf("phase-01 is %s, want Ready", got)
	}
	if rt.Starts() != 0 || len(attemptsOfRole(s, domain.RoleImplementer)) != 0 {
		t.Errorf("%d executions were started and %d Implementer Attempts exist, want none", rt.Starts(), len(attemptsOfRole(s, domain.RoleImplementer)))
	}
	suspended := eventOf[domain.RunSuspended](t, runDir)
	dir := domain.SetupDir(name, 1, "install")
	if len(suspended.Evidence) != 1 || evidenceDir(suspended.Evidence[0]) != dir {
		t.Fatalf("RunSuspended names the evidence %+v, want the record in %s", suspended.Evidence, dir)
	}
	ev := readEvidence(t, runDir, dir)
	if ev.Kind != artifact.CheckKindSetup || ev.Passed() || ev.ExitCode == nil || *ev.ExitCode != 7 || ev.Workspace != round1 ||
		ev.Target.PhaseID != phase1 || ev.Target.Revision != 1 {
		t.Errorf("the evidence is %+v, want a failed setup (exit code 7) in %s for phase-01", ev, round1)
	}
	if got := readCheckLog(t, runDir, dir, domain.LogStderr); got != "nope\n" {
		t.Errorf("the stderr log holds %q, want the line of the setup command", got)
	}
	if rounds := p.worktreeRounds(run, name); !slices.Equal(rounds, []int{1}) {
		t.Errorf("the rounds are %v, want [1]: the worktree of the failed dispatch stays", rounds)
	}
	before := fileSet(t, round1)

	// The user fixes the environment and resumes: the dispatch takes the next round.
	writeFile(t, ok, "")
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)

	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateAccepted {
		t.Fatalf("phase-01 is %s after the resume, want Accepted (the Run is %s: %+v)", got, s.Run.State, s.Run.Suspensions)
	}
	round2 := p.worktreeRound(run, name, 2)
	if rounds := p.worktreeRounds(run, name); !slices.Equal(rounds, []int{1, 2}) {
		t.Errorf("the rounds are %v, want [1 2]", rounds)
	}
	a := implementerOf(t, s, phase1)
	if b := readBinding(t, runDir, a.ID); b.Workspace != round2 {
		t.Errorf("the Implementer works in %s, want the second round %s", b.Workspace, round2)
	}
	dir2 := domain.SetupDir(name, 2, "install")
	if ev := readEvidence(t, runDir, dir2); !ev.Passed() || ev.Workspace != round2 {
		t.Errorf("the evidence of the second dispatch is %+v, want a passed setup in %s", ev, round2)
	}
	sameFiles(t, "the worktree of the failed dispatch", before, fileSet(t, round1))
	if got := readEvidence(t, runDir, dir); got.Passed() {
		t.Errorf("the evidence of the first dispatch changed: %+v", got)
	}
}

// A setup failure is reported only when nothing runs: the Implementer that already runs
// is not interrupted, its end is committed first, and the suspension comes last. It
// outranks the Run time limit when both apply at the same time (unknown_outcome, then
// missing_environment, then limit_reached): the second suspension is the limit.
func TestDispatchSetupFailureOutranksTheRunTimeLimit(t *testing.T) {
	const runLimit = 3 * time.Hour
	started := make(chan fake.Call, 2)
	gate := make(chan struct{})
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Gate: gate, Started: started, Output: validOutput(t)}
	})
	failPhase2 := shell(`case "$PWD" in */phase-02/*) exit 9;; esac`)
	p := driven(t, rt, withConcurrency(2), withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{"install": failPhase2}),
		func(c *config.Config) { c.Execution.Timeout = runLimit.String() })
	run := p.create(planBytes(t, independentPlan(phase1, phase2)))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)

	receiveCall(t, started, "the Implementer of phase-01")
	// The Run time limit cuts the Implementer of phase-01 at the deadline that was armed
	// when it was launched.
	if err := p.fc.WaitForDuration(testCtx(t), runLimit); err != nil {
		t.Fatal(err)
	}
	p.fc.Advance(runLimit)
	s := awaitSettled(t, done)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || !strings.Contains(sus.Detail, "phase-02") {
		t.Fatalf("the Run is %s with %+v, want Blocked with missing_environment for phase-02, before the Run time limit", s.Run.State, s.Run.Suspensions)
	}
	if got := implementerOf(t, s, phase1).State; got != domain.AttemptStateCancelled {
		t.Errorf("the Attempt of phase-01 is %s, want Cancelled by the Run time limit", got)
	}
	if lines := journalLines(t, runDir); slices.Index(lines, "RunSuspended") < indexOf(lines, "AttemptCancelled") {
		t.Errorf("the Run was suspended before the Implementer's end was committed: %v", lines)
	}

	// Resumed with the setup still failing, the Run reports the limit.
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)
	if s.Run.State != domain.RunStateBlocked || suspension(t, s).Reason != domain.SuspendReasonLimitReached {
		t.Errorf("the Run is %s with %+v, want Blocked with limit_reached after the resume", s.Run.State, s.Run.Suspensions)
	}
}

// A dispatch that Close interrupted while the setup ran leaves its round behind: no
// Attempt is scheduled, and the next Open and Execute dispatch the Phase in the next
// round. The worktree of the interrupted round is never reused, cleaned or removed.
func TestDispatchClosedDuringTheSetupLeavesItsRoundBehind(t *testing.T) {
	scratch := t.TempDir()
	fifo, ready := filepath.Join(scratch, "up"), filepath.Join(scratch, "ready")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	// In a Phase worktree the command records its round (in the change scope of the Phase,
	// because untracked files that the setup leaves enter the change set), then tells the
	// test through the pipe that it runs and blocks until Close stops it; in the second
	// round it ends.
	// The verification worktree of the candidate is below verify/ and matches */rev-0001/* too: the
	// setup does nothing there, because it would change a tracked file of the candidate.
	install := shell(fmt.Sprintf(`case "$PWD" in */verify/*) ;; */rev-0001/*) mkdir -p alpha; echo round >> alpha/marker.txt; if [ -e '%s' ]; then exit 0; fi; echo up > '%s'; exec sleep 3600;; esac`, ready, fifo))
	rt := completing(t)
	p := driven(t, rt, withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{"install": install}))
	run := p.create(planBytes(t, independentPlan(phase1)))
	id, runDir := run.ID(), p.runDir(run.ID())
	name := domain.PhaseWorktree(1, phase1)
	round1 := p.worktreeRound(run, name, 1)
	waiting := executeAsync(t, run)

	up := make(chan error, 1)
	go func() {
		f, err := os.Open(fifo) // blocks until the setup command opens the pipe for writing
		if err == nil {
			_, err = bufio.NewReader(f).ReadString('\n')
			_ = f.Close()
		}
		up <- err
	}()
	select {
	case err := <-up:
		if err != nil {
			t.Fatal(err)
		}
	case <-testCtx(t).Done():
		t.Fatal("the setup command of the Phase did not start")
	}
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("the Execute that waited returned %v, want ErrClosed", r.err)
	}
	if got := readFileOf(t, filepath.Join(round1, "alpha", "marker.txt")); got != "round\n" {
		t.Fatalf("the interrupted setup left %q", got)
	}
	if rt.Starts() != 0 {
		t.Errorf("the Implementer was started %d times before the setup ended", rt.Starts())
	}
	before := fileSet(t, round1)

	writeFile(t, ready, "")
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	round2 := p.worktreeRound(run, name, 2)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateAccepted {
		t.Fatalf("phase-01 is %s after the second dispatch, want Accepted (the Run is %s: %+v)", got, s.Run.State, s.Run.Suspensions)
	}
	if rounds := p.worktreeRounds(run, name); !slices.Equal(rounds, []int{1, 2}) {
		t.Errorf("the rounds are %v, want [1 2]", rounds)
	}
	a := implementerOf(t, s, phase1)
	if b := readBinding(t, runDir, a.ID); b.Workspace != round2 {
		t.Errorf("the Implementer works in %s, want the next round %s", b.Workspace, round2)
	}
	sameFiles(t, "the worktree of the interrupted round", before, fileSet(t, round1))
	if ev := readEvidence(t, runDir, domain.SetupDir(name, 2, "install")); !ev.Passed() || ev.Workspace != round2 {
		t.Errorf("the evidence of the second dispatch is %+v, want a passed setup in %s", ev, round2)
	}
	// The first dispatch left its logs under run number 1 and no evidence: the number is
	// taken, so the second dispatch used 2.
	if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.CheckEvidencePath(domain.SetupDir(name, 1, "install"))))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the interrupted setup left an evidence record (%v), want none", err)
	}
}

// ---------------------------------------------------------------------------
// No progress
// ---------------------------------------------------------------------------

// When nothing runs and no Phase can be made Ready, dispatched, verified or integrated,
// and not every Phase is Accepted, the Run is blocked with no_progress and a detail that
// names each Phase that is not Accepted with its state (row run-13). The Phase that
// depends on the failed one stays Pending. A resume without a change blocks it again
// (SPEC §6.3).
func TestNoProgressBlocksTheRunAndNamesEveryPhaseThatIsNotAccepted(t *testing.T) {
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Outcome: domain.OutcomeFailed, Detail: "the build broke"}
	})
	p := driven(t, rt)
	run := p.create(planBytes(t, samplePlan()))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNoProgress || sus.ResumeState != domain.RunStateExecuting {
		t.Fatalf("the Run is %s with %+v, want Blocked, no_progress, resume Executing", s.Run.State, sus)
	}
	for _, text := range []string{"phase-01 Recovering (attempt_failed)", "phase-02 Pending"} {
		if !strings.Contains(sus.Detail, text) {
			t.Errorf("the detail %q does not mention %q", sus.Detail, text)
		}
	}
	if len(sus.Detail) > domain.MaxTextBytes {
		t.Errorf("the detail has %d bytes, the limit is %d", len(sus.Detail), domain.MaxTextBytes)
	}

	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)
	if s.Run.State != domain.RunStateBlocked || suspension(t, s).Reason != domain.SuspendReasonNoProgress {
		t.Errorf("the Run is %s with %+v after a resume without a change, want Blocked with no_progress again", s.Run.State, s.Run.Suspensions)
	}
	if n := countEvents(t, runDir, domain.EventRunSuspended); n != 2 {
		t.Errorf("%d RunSuspended events, want 2", n)
	}
	if rt.Starts() != 1 {
		t.Errorf("%d executions were started, want one", rt.Starts())
	}
}

// countEvents returns the number of events of the type in the journal.
func countEvents(t testing.TB, runDir string, typ domain.EventType) int {
	t.Helper()
	n := 0
	for _, ev := range readEvents(t, runDir) {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

// A launch that the retry limit refuses leaves the Phase Ready and counts as no progress.
// The Phase failed once, and the test authorizes a retry that M1b never authorizes itself,
// to put the Phase back to Ready with maxPhaseRetries 0.
func TestNoProgressWhenTheRetryLimitRefusesTheLaunch(t *testing.T) {
	rt := fakeRuntime(func(fake.Call) fake.Behavior { return fake.Behavior{Outcome: domain.OutcomeFailed} })
	zero := 0
	p := driven(t, rt, func(c *config.Config) { c.Execution.MaxPhaseRetries = &zero })
	run := p.create(planBytes(t, independentPlan(phase1)))

	s := execute(t, run)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateRecovering {
		t.Fatalf("phase-01 is %s, want Recovering", got)
	}
	mustPropose(t, run, domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)

	sus := suspension(t, s)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateReady {
		t.Errorf("phase-01 is %s, want Ready: the launch is refused", got)
	}
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNoProgress ||
		!strings.Contains(sus.Detail, "phase-01 Ready") || !strings.Contains(sus.Detail, "retry limit") {
		t.Errorf("the Run is %s with %+v, want Blocked with no_progress naming phase-01 Ready and the retry limit", s.Run.State, sus)
	}
	if rt.Starts() != 1 || len(attemptsOfRole(s, domain.RoleImplementer)) != 1 {
		t.Errorf("%d executions were started, want only the first", rt.Starts())
	}
}

// A launch that the Phase time limit refuses leaves the Phase Ready and counts as no
// progress. The Implementer is cut by the Phase limit (the fake clock reaches it), the
// test authorizes a retry that M1b never authorizes itself, and the Phase has used its
// time.
func TestNoProgressWhenThePhaseTimeLimitRefusesTheLaunch(t *testing.T) {
	const phaseLimit = 29 * time.Minute
	started := make(chan fake.Call, 1)
	gate := make(chan struct{})
	rt := fakeRuntime(func(fake.Call) fake.Behavior { return fake.Behavior{Gate: gate, Started: started} })
	p := driven(t, rt, func(c *config.Config) { c.Execution.PhaseTimeout = phaseLimit.String() })
	run := p.create(planBytes(t, independentPlan(phase1)))
	done := executeAsync(t, run)

	receiveCall(t, started, "the Implementer")
	if err := p.fc.WaitForDuration(testCtx(t), phaseLimit); err != nil {
		t.Fatal(err)
	}
	p.fc.Advance(phaseLimit)
	s := awaitSettled(t, done)
	if got := implementerOf(t, s, phase1).State; got != domain.AttemptStateCancelled {
		t.Fatalf("the Implementer is %s, want Cancelled by the Phase time limit", got)
	}

	mustPropose(t, run, domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)

	sus := suspension(t, s)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateReady {
		t.Errorf("phase-01 is %s, want Ready: the launch is refused", got)
	}
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNoProgress ||
		!strings.Contains(sus.Detail, "phase-01 Ready") || !strings.Contains(sus.Detail, "Phase time limit") {
		t.Errorf("the Run is %s with %+v, want Blocked with no_progress naming phase-01 Ready and the Phase time limit", s.Run.State, sus)
	}
	if rt.Starts() != 1 {
		t.Errorf("%d executions were started, want only the first", rt.Starts())
	}
}

// ---------------------------------------------------------------------------
// The order of the suspensions at idle
// ---------------------------------------------------------------------------

// An Implementer that the Run time limit cuts ends Cancelled, and the driver settles its
// Phase first (PhaseRecovering, row phase-04) and only then blocks the Run for the limit,
// when nothing runs (row run-22). A resume without a change blocks the Run again.
func TestScheduleRunTimeLimitCutSettlesThePhaseBeforeBlockingTheRun(t *testing.T) {
	const limit = 3 * time.Hour
	started := make(chan fake.Call, 1)
	gate := make(chan struct{})
	rt := fakeRuntime(func(fake.Call) fake.Behavior { return fake.Behavior{Gate: gate, Started: started} })
	p := driven(t, rt, func(c *config.Config) { c.Execution.Timeout = limit.String() })
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)

	// The deadline of the Implementer is armed before its worker starts, so its timer
	// exists when the call arrives (the Planner's timer for the same limit is pending
	// too, and it is stale).
	receiveCall(t, started, "the Implementer")
	if err := p.fc.WaitForDuration(testCtx(t), limit); err != nil {
		t.Fatal(err)
	}
	p.fc.Advance(limit)
	s := awaitSettled(t, done)

	lines := journalLines(t, runDir)
	if tail := lines[len(lines)-3:]; !slices.Equal(tail, []string{"AttemptCancelled", "PhaseRecovering phase-01", "RunSuspended"}) {
		t.Errorf("the last events are %v, want the Attempt cancelled, the Phase recovering and then the Run suspended", tail)
	}
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonLimitReached || sus.ResumeState != domain.RunStateExecuting {
		t.Errorf("the Run is %s with %+v, want Blocked, limit_reached, resume Executing", s.Run.State, sus)
	}
	if ph := phaseOf(t, s, phase1); ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseAttemptFailed {
		t.Errorf("phase-01 is %s (cause %q), want Recovering with attempt_failed", ph.State, ph.RecoveryCause)
	}

	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)
	if s.Run.State != domain.RunStateBlocked || suspension(t, s).Reason != domain.SuspendReasonLimitReached {
		t.Errorf("the Run is %s with %+v after a resume without a change, want Blocked with limit_reached again", s.Run.State, s.Run.Suspensions)
	}
	if n := countEvents(t, runDir, domain.EventRunSuspended); n != 2 {
		t.Errorf("%d RunSuspended events, want 2", n)
	}
}

// The result of a worker that exhausts the Run time does not block the Run for the limit
// while a missing environment waits to be reported: that suspension outranks the limit,
// and the driver reports both, in that order, once nothing runs. The test hands the loop
// the final result of a worker, with the Run time used up by the Phase that is Verifying:
// the verification of its candidate (its check blocks) is cut short by Close, which leaves
// the Verifying interval of the Phase open and commits nothing.
func TestScheduleFinalResultDoesNotBlockTheRunForTheTimeLimitBeforeAMissingEnvironment(t *testing.T) {
	const limit = 31 * time.Minute // below the Turn timeout, which bounds an open interval
	for _, pending := range []bool{true, false} {
		t.Run(fmt.Sprintf("a missing environment pending: %v", pending), func(t *testing.T) {
			fifo := filepath.Join(t.TempDir(), "up")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			// The check of the Phase tells the test through the pipe that it runs and then
			// blocks until Close stops it; the baseline check in the integration worktree passes.
			block := shell(fmt.Sprintf(`case "$PWD" in */rev-0001/*) echo up > '%s'; exec sleep 3600;; esac`, fifo))
			p := driven(t, completing(t), withCommands(nil, []string{"unit-tests"}, map[string]config.Command{"unit-tests": block}),
				func(c *config.Config) { c.Execution.Timeout = limit.String() })
			run := p.create(planBytes(t, independentPlan(phase1)))
			waiting := executeAsync(t, run)
			awaitFifo(t, fifo)
			if err := run.Close(testCtx(t)); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if r := <-waiting; !errors.Is(r.err, ErrClosed) {
				t.Fatalf("the Execute that waited returned %v, want ErrClosed", r.err)
			}
			p.fc.Advance(2 * time.Hour) // the Verifying interval of the Phase has used the Run time
			l := p.loopOf(run)
			l.policy = p.cfg
			if got := phaseOf(t, l.state, phase1).State; got != domain.PhaseStateVerifying {
				t.Fatalf("phase-01 is %s, want Verifying", got)
			}
			if pending {
				l.sched.environment = &environmentStop{detail: "setup failed in phase-02"}
			}
			l.active = 1
			seq := l.state.LastSeq

			l.handleResult(workerResult{id: "attempt-eeeeeeeeeeeeee09", kind: resultDone})

			if !pending {
				// The control: with nothing pending the result blocks the Run for the limit.
				if sus := suspension(t, l.state); l.state.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonLimitReached {
					t.Errorf("the Run is %s with %+v, want Blocked with limit_reached", l.state.Run.State, l.state.Run.Suspensions)
				}
				return
			}
			if l.state.LastSeq != seq || l.state.Run.State != domain.RunStateExecuting {
				t.Fatalf("the Run is %s at event %d (was %d) with a missing environment pending, want Executing and no event", l.state.Run.State, l.state.LastSeq, seq)
			}
			if !l.step() {
				t.Fatal("step did nothing at idle")
			}
			if sus := suspension(t, l.state); sus.Reason != domain.SuspendReasonMissingEnvironment {
				t.Errorf("the first suspension is %+v, want missing_environment", sus)
			}
		})
	}
}

// At idle the driver takes the first of: unknown outcome, missing environment, the Run time
// limit, no progress, and it takes none while a worker or a job runs (a suspended Run has
// no agent process). The test sets up the state and calls step on a loop of its own, which
// no goroutine drives.
func TestScheduleIdleKeepsThePrecedenceOfTheSuspensions(t *testing.T) {
	const id domain.AttemptID = "attempt-eeeeeeeeeeeeee01"
	// idle returns a loop over a Run in Executing, held there, whose phase-01 is Ready, or,
	// when unknown is set, RecoveryRequired after its Implementer Attempt ended Unknown.
	idle := func(t *testing.T, unknown bool) *loop {
		p := planned(t, completing(t))
		run := p.create(planBytes(t, independentPlan(phase1)))
		s := execute(t, run)
		mustPropose(t, run, domain.PhaseReady{Revision: 1, PhaseID: phase1})
		if unknown {
			proposeScheduled(t, run, domain.AttemptScheduled{
				AttemptID: id, Role: domain.RoleImplementer, PhaseID: phase1, Revision: 1, BaseCommit: s.Run.IntegrationHead,
			})
			mustPropose(t, run, domain.AttemptOutcomeUnknown{AttemptID: id})
			mustPropose(t, run, domain.PhaseSuspended{Revision: 1, PhaseID: phase1, To: domain.PhaseStateRecoveryRequired, ResumeState: domain.PhaseStateRunning})
		}
		return p.loopOf(run)
	}
	whileRunning := func(t *testing.T, l *loop) {
		t.Helper()
		l.active = 1
		seq := l.state.LastSeq
		if l.step() || l.state.LastSeq != seq {
			t.Fatalf("step committed an event (%d, was %d) while a worker runs", l.state.LastSeq, seq)
		}
		l.active = 0
	}

	t.Run("an unknown outcome outranks a missing environment", func(t *testing.T) {
		l := idle(t, true)
		l.sched.environment = &environmentStop{detail: "setup failed in phase-01"}
		whileRunning(t, l)

		if !l.step() {
			t.Fatal("step did nothing at idle")
		}
		sus := l.state.Run.Suspensions[len(l.state.Run.Suspensions)-1]
		if l.state.Run.State != domain.RunStateRecoveryRequired || sus.Reason != domain.SuspendReasonUnknownOutcome || !strings.Contains(sus.Detail, string(id)) {
			t.Errorf("the Run is %s with %+v, want RecoveryRequired with unknown_outcome naming %s", l.state.Run.State, sus, id)
		}
		if l.sched.environment == nil {
			t.Error("the missing environment was consumed by the suspension of another reason")
		}
	})
	t.Run("a missing environment is reported with its detail and then forgotten", func(t *testing.T) {
		l := idle(t, false)
		l.sched.environment = &environmentStop{detail: "setup failed in phase-01"}
		whileRunning(t, l)

		if !l.step() {
			t.Fatal("step did nothing at idle")
		}
		sus := l.state.Run.Suspensions[len(l.state.Run.Suspensions)-1]
		if l.state.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment ||
			sus.ResumeState != domain.RunStateExecuting || sus.Detail != "setup failed in phase-01" {
			t.Errorf("the Run is %s with %+v, want Blocked with missing_environment, resume Executing and the detail", l.state.Run.State, sus)
		}
		if l.sched.environment != nil {
			t.Error("the missing environment is still pending after it was reported: a resumed Run must try again")
		}
		if l.step() {
			t.Error("step did something in a suspended Run")
		}
	})
}
