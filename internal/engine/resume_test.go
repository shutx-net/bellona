package engine

import (
	"errors"
	"slices"
	"testing"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
)

// Resume (SPEC §6.3, §12.1; rows run-23, attempt-10, phase-19 and run-24; invariant 11):
// Run.Resume continues a Blocked Run, refuses what M1b cannot continue, and Execute leaves the
// Attempts that a crash left uncertain alone.

// count returns how many events of the type the journal holds.
func count(t testing.TB, runDir string, typ domain.EventType) int {
	t.Helper()
	n := 0
	for _, got := range eventTypes(t, runDir) {
		if got == typ {
			n++
		}
	}
	return n
}

// A Run that the baseline blocked is resumed after the cause was fixed: the loop prepares it
// again in a fresh integration worktree (round 0002), with the evidence of its checks under
// run 0002, and the Run reaches Planning. Resume commits RunResumed to the recorded resume
// state, and the handle that already drives the Run goes on without a second call.
func TestResumeBlockedRunAfterTheBaselineIsFixed(t *testing.T) {
	p, run, fixed := blockedByBaselineWith(t)
	runDir := p.runDir(run.ID())
	round1 := p.worktreeRound(run, domain.IntegrationWorktree, 1)
	round2 := p.worktreeRound(run, domain.IntegrationWorktree, 2)
	if ev := readEvidence(t, runDir, domain.BaselineCheckDir(1, "environment")); ev.Passed() {
		t.Fatal("the first baseline check passed")
	}
	writeFile(t, fixed, "")

	if err := run.Resume(testCtx(t)); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	s := execute(t, run)

	if s.Run.State != domain.RunStatePlanning || len(s.Run.Suspensions) != 0 {
		t.Fatalf("the Run is %s with %+v, want Planning and no suspension", s.Run.State, s.Run.Suspensions)
	}
	lines := journalLines(t, runDir)
	i := indexOf(lines, "RunResumed")
	if i < 0 || lines[i-1] != "RunSuspended" || indexAfter(lines, i, "RunPrepared") != i+1 {
		t.Errorf("the journal is %v, want RunSuspended, RunResumed and RunPrepared in a row", lines)
	}
	if resumed := eventOf[domain.RunResumed](t, runDir); resumed.To != domain.RunStateCreated {
		t.Errorf("RunResumed returns to %s, want the recorded resume state Created", resumed.To)
	}
	if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); !slices.Equal(rounds, []int{1, 2}) {
		t.Errorf("the rounds are %v, want 1 and 2: the preparation runs in a fresh worktree", rounds)
	}
	ev := readEvidence(t, runDir, domain.BaselineCheckDir(2, "environment"))
	if !ev.Passed() || ev.Workspace != round2 {
		t.Errorf("the evidence of the second run: passed %v in %s, want passed in %s", ev.Passed(), ev.Workspace, round2)
	}
	if first := readEvidence(t, runDir, domain.BaselineCheckDir(1, "environment")); first.Passed() || first.Workspace != round1 {
		t.Errorf("the evidence of the first run changed: passed %v in %s", first.Passed(), first.Workspace)
	}
	if got, err := p.loopOf(run).preparedWorktree(); err != nil || got != round2 {
		t.Errorf("preparedWorktree = %q, %v, want %s", got, err, round2)
	}
}

// Resuming without a change blocks the Run again, with the same reason and a fresh round of
// evidence: the user reads the cause again (SPEC §6.3). Once the cause is fixed, the next
// Resume carries on, however many times the Run was blocked before.
func TestResumeWithoutAFixBlocksTheRunAgain(t *testing.T) {
	p, run, fixed := blockedByBaselineWith(t)
	runDir := p.runDir(run.ID())

	if err := run.Resume(testCtx(t)); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	s := execute(t, run)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonBaselineFailed || sus.ResumeState != domain.RunStateCreated || len(s.Run.Suspensions) != 1 {
		t.Fatalf("the Run is %s with %+v, want Blocked again by baseline_failed with one suspension", s.Run.State, s.Run.Suspensions)
	}
	if count(t, runDir, domain.EventRunSuspended) != 2 || count(t, runDir, domain.EventRunResumed) != 1 {
		t.Errorf("the journal is %v, want two suspensions and one resume", journalLines(t, runDir))
	}
	if ev := readEvidence(t, runDir, domain.BaselineCheckDir(2, "environment")); ev.Passed() {
		t.Error("the check passed without a fix")
	}
	if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); !slices.Equal(rounds, []int{1, 2}) {
		t.Errorf("the rounds are %v, want 1 and 2", rounds)
	}

	writeFile(t, fixed, "")
	if err := run.Resume(testCtx(t)); err != nil {
		t.Fatalf("the second Resume: %v", err)
	}
	if s := execute(t, run); s.Run.State != domain.RunStatePlanning || len(s.Run.Suspensions) != 0 {
		t.Fatalf("after the fix the Run is %s with %+v", s.Run.State, s.Run.Suspensions)
	}
	if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); !slices.Equal(rounds, []int{1, 2, 3}) {
		t.Errorf("the rounds are %v, want 1, 2 and 3", rounds)
	}
}

// Resume does what the state calls for: it continues a Blocked Run, refuses the states whose
// continuation is M2 or M3, tells a terminal Run so, and does nothing for a Run that is not
// suspended. A refused Resume commits nothing.
func TestResumeRefusalsPerState(t *testing.T) {
	for _, tc := range []struct {
		state domain.RunState
		want  error
	}{
		{domain.RunStateRecoveryRequired, ErrNotAvailable},
		{domain.RunStateWaitingForUser, ErrNotAvailable},
		{domain.RunStateWaitingApproval, ErrNotAvailable},
		{domain.RunStateCompleted, ErrTerminal},
		{domain.RunStateCancelled, ErrTerminal},
		{domain.RunStateCreated, nil},
		{domain.RunStateStrategySelection, nil},
		{domain.RunStatePlanning, nil},
		{domain.RunStatePlanValidation, nil},
		{domain.RunStateExecuting, nil},
		{domain.RunStateFinalVerification, nil},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			// The loop has no store: a Resume that tried to commit would panic.
			l := &loop{state: projection.State{Run: projection.Run{State: tc.state}}}
			err := l.resume()
			switch {
			case tc.want == nil && err != nil:
				t.Errorf("resume of a Run in %s = %v, want nothing to do", tc.state, err)
			case tc.want != nil && !errors.Is(err, tc.want):
				t.Errorf("resume of a Run in %s = %v, want %v", tc.state, err, tc.want)
			}
		})
	}
	t.Run("a handle that is closed, failed or cancelling", func(t *testing.T) {
		state := projection.State{Run: projection.Run{State: domain.RunStateBlocked}}
		requireIs(t, (&loop{state: state, closing: true}).resume(), ErrClosed)
		requireIs(t, (&loop{state: state, failed: errors.New("disk")}).resume(), ErrRunFailed)
		requireIs(t, (&loop{state: state, cancel: &cancellation{}}).resume(), ErrCancelling)
	})
	t.Run("a Blocked Run that records no suspension", func(t *testing.T) {
		l := &loop{state: projection.State{Run: projection.Run{State: domain.RunStateBlocked}}}
		requireIs(t, l.resume(), ErrInconsistentRun)
	})
	t.Run("through the handle", func(t *testing.T) {
		p := driven(t, completing(t))
		run := p.create(planBytes(t, samplePlan()))
		runDir := p.runDir(run.ID())
		events := len(readEvents(t, runDir))
		if err := run.Resume(testCtx(t)); err != nil {
			t.Errorf("Resume of a Run that is not suspended: %v", err)
		}
		if got := len(readEvents(t, runDir)); got != events {
			t.Errorf("Resume committed %d events for a Run that is not suspended", got-events)
		}
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		requireIs(t, run.Resume(testCtx(t)), ErrClosed)
	})
}

// An Implementer that a crash left Running is never launched again (invariant 11): Open reports
// it and commits nothing; Execute marks it Unknown (row attempt-10), suspends its Phase to
// RecoveryRequired with the resume state Running (phase-19) and the Run to RecoveryRequired
// with unknown_outcome and the resume state Executing (run-24), and starts nothing. M1b cannot
// resume such a Run, and neither Resume nor a later Execute, nor another Open, changes it.
func TestUncertainImplementerLeftByACrashIsMarkedUnknownAndNeverLaunchedAgain(t *testing.T) {
	p, id, events := crashedImplementer(t)
	runDir := p.runDir(id)
	left := onlyAttempt(t, replayed(t, runDir), domain.RoleImplementer)
	if left.State != domain.AttemptStateRunning && left.State != domain.AttemptStateScheduled {
		t.Fatalf("the crash left the Attempt %s", left.State)
	}

	reopened, rep := p.open(p.engine(), id, OpenParams{})
	if !slices.Equal(rep.UncertainAttempts, []domain.AttemptID{left.ID}) || len(readEvents(t, runDir)) != events {
		t.Errorf("Open reports %v and the journal has %d events (had %d): it reports and commits nothing", rep.UncertainAttempts, len(readEvents(t, runDir)), events)
	}
	s := execute(t, reopened)

	got := readEvents(t, runDir)[events:]
	if len(got) != 3 {
		t.Fatalf("Execute committed %d events, want AttemptOutcomeUnknown, PhaseSuspended and RunSuspended: %v", len(got), eventTypes(t, runDir)[events:])
	}
	if unknown, ok := got[0].Payload.(domain.AttemptOutcomeUnknown); !ok || unknown.AttemptID != left.ID {
		t.Errorf("the first event is %+v, want AttemptOutcomeUnknown for %s", got[0].Payload, left.ID)
	}
	if ph, ok := got[1].Payload.(domain.PhaseSuspended); !ok || ph.PhaseID != phase1 || ph.To != domain.PhaseStateRecoveryRequired || ph.ResumeState != domain.PhaseStateRunning {
		t.Errorf("the second event is %+v, want PhaseSuspended of phase-01 to RecoveryRequired, resume Running", got[1].Payload)
	}
	if su, ok := got[2].Payload.(domain.RunSuspended); !ok || su.To != domain.RunStateRecoveryRequired || su.Reason != domain.SuspendReasonUnknownOutcome ||
		su.ResumeState != domain.RunStateExecuting {
		t.Errorf("the third event is %+v, want RunSuspended to RecoveryRequired with unknown_outcome, resume Executing", got[2].Payload)
	}
	if a, _ := s.Attempt(left.ID); a.State != domain.AttemptStateUnknown {
		t.Errorf("the Attempt is %s, want Unknown", a.State)
	}
	if p.rt.Starts() != 1 {
		t.Errorf("%d executions were started, want only the first: the Attempt is not launched again", p.rt.Starts())
	}
	if got := phaseOf(t, s, phase2).State; got != domain.PhaseStatePending {
		t.Errorf("phase-02 is %s: nothing may be dispatched around an Attempt of unknown outcome", got)
	}

	// M1b cannot resume it, and nothing changes it.
	events = len(readEvents(t, runDir))
	requireIs(t, reopened.Resume(testCtx(t)), ErrNotAvailable)
	if again := execute(t, reopened); again.Run.State != domain.RunStateRecoveryRequired {
		t.Errorf("a second Execute returned %s", again.Run.State)
	}
	if err := reopened.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	last, _ := p.open(p.engine(), id, OpenParams{})
	if again := execute(t, last); again.Run.State != domain.RunStateRecoveryRequired {
		t.Errorf("Execute after another Open returned %s", again.Run.State)
	}
	if got := len(readEvents(t, runDir)); got != events || p.rt.Starts() != 1 {
		t.Errorf("a later Resume, Execute or Open committed %d events and started %d executions", got-events, p.rt.Starts()-1)
	}
}

// The driver marks every Attempt that a crash left Scheduled or Running, not only the first
// one, before it decides anything else, so that no Phase is judged while another Attempt is
// still uncertain; the dispatch of a Run in Executing stays stopped.
func TestUncertainAttemptsAreAllMarkedBeforeAnythingIsDecided(t *testing.T) {
	p, id, _ := crashedTwoImplementers(t)
	runDir := p.runDir(id)
	reopened, rep := p.open(p.engine(), id, OpenParams{})
	if len(rep.UncertainAttempts) != 2 {
		t.Fatalf("Open reports %v, want both Attempts", rep.UncertainAttempts)
	}

	execute(t, reopened)

	lines := journalLines(t, runDir)
	first := indexOf(lines, "AttemptOutcomeUnknown")
	if first < 0 || lines[first+1] != "AttemptOutcomeUnknown" {
		t.Errorf("the journal is %v, want the two AttemptOutcomeUnknown in a row before any Phase event", lines)
	}
	if n := count(t, runDir, domain.EventPhaseSuspended); n != 2 {
		t.Errorf("%d Phases were suspended, want 2", n)
	}
	if n := count(t, runDir, domain.EventRunSuspended); n != 1 {
		t.Errorf("%d suspensions of the Run, want one", n)
	}
}

// crashedTwoImplementers is crashedImplementer for two independent Phases that run together.
func crashedTwoImplementers(t *testing.T) (*pipeline, domain.RunID, int) {
	t.Helper()
	started := make(chan fake.Call, 2)
	gate := make(chan struct{})
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Gate: gate, Started: started, Output: validOutput(t)}
	})
	p := driven(t, rt, withConcurrency(2))
	run := p.create(planBytes(t, independentPlan(phase1, phase2)))
	waiting := executeAsync(t, run)
	receiveCall(t, started, "the first Implementer")
	receiveCall(t, started, "the second Implementer")
	crashHandle(t, run, gate, waiting)
	return p, run.ID(), len(readEvents(t, p.runDir(run.ID())))
}
