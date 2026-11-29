package projection

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
)

// ---------------------------------------------------------------------------
// Fixtures: a Run whose Phases are Accepted
// ---------------------------------------------------------------------------

// acceptPhase takes a Pending Phase of revision 1 through its whole pipeline: an
// Implementer Attempt that finishes, verification, the candidate, the integration
// intent and acceptance. The integration head moves to the target of the Phase.
func (r *run) acceptPhase(phase domain.PhaseID) *run {
	r.tb.Helper()
	r.do(domain.PhaseReady{Revision: 1, PhaseID: phase})
	id := r.implement(phase)
	r.finish(id)
	r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase, AttemptID: id})
	return r.integrate(phase)
}

// acceptAll accepts every Pending Phase of the current revision (revision 1), in
// plan order: the state in which row run-11 may start the final verification.
func (r *run) acceptAll() *run {
	r.tb.Helper()
	rev, ok := r.state.CurrentRevision()
	if !ok {
		r.tb.Fatal("acceptAll: no plan revision")
	}
	for _, ph := range rev.Phases {
		if ph.State == domain.PhaseStatePending {
			r.acceptPhase(ph.ID)
		}
	}
	return r
}

// supersedeAll supersedes every Phase of revision 1 that is not Accepted.
func (r *run) supersedeAll() *run {
	r.tb.Helper()
	rev, _ := r.state.CurrentRevision()
	for _, ph := range rev.Phases {
		if ph.State != domain.PhaseStateAccepted {
			r.do(domain.PhaseSuperseded{Revision: 1, PhaseID: ph.ID})
		}
	}
	return r
}

// ---------------------------------------------------------------------------
// Row run-11: the reducer enforces the condition (E-F4, invariant 7)
// ---------------------------------------------------------------------------

// TestReducerCompletesNoRunWithoutAcceptedPhases ports the reproduction of the
// review: a Run whose Phases are all still Pending used to reach Completed
// through FinalVerificationStarted and RunCompleted. The reducer refuses
// FinalVerificationStarted, so the Run never completes.
func TestReducerCompletesNoRunWithoutAcceptedPhases(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	rev, _ := r.state.CurrentRevision()
	for _, ph := range rev.Phases {
		if ph.State != domain.PhaseStatePending {
			t.Fatalf("%s is %s, want Pending", ph.ID, ph.State)
		}
	}
	err := r.reject(r.finalStarted(), inv)
	t.Logf("%v", err)
	r.reject(r.completed(), ill)
	if r.state.Run.State != domain.RunStateExecuting {
		t.Errorf("the Run is %s, want Executing", r.state.Run.State)
	}
}

// TestReplayRefusesAJournalThatCompletesWithoutAcceptedPhases: a journal that
// forged the two events replays into an error at FinalVerificationStarted, with
// the sequence number of that event, instead of into a Completed Run.
func TestReplayRefusesAJournalThatCompletesWithoutAcceptedPhases(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	events := slices.Clone(r.events)
	started := mkEvent(r.state.LastSeq+1, r.finalStarted())
	completed := mkEvent(r.state.LastSeq+2, r.completed())
	events = append(events, started, completed)
	_, err := Replay(events)
	var ae *ApplyError
	if !errors.As(err, &ae) || ae.Seq != started.Seq || ae.Type != domain.EventFinalVerificationStarted || !errors.Is(err, inv) {
		t.Fatalf("Replay returned %v, want an invalid FinalVerificationStarted at seq %d", err, started.Seq)
	}
	// The same journal with the Phases accepted replays.
	ok := reachRun(t, domain.RunStateExecuting).acceptAll()
	ok.do(ok.finalStarted()).do(ok.completed())
	got, err := Replay(ok.events)
	if err != nil || got.Run.State != domain.RunStateCompleted {
		t.Errorf("Replay of the accepted journal: %v, state %s", err, got.Run.State)
	}
}

// TestFinalVerificationNeedsEveryPhaseAcceptedOrSuperseded walks one Phase through
// the states and checks that only Accepted and Superseded (with the other Phase
// Accepted or Superseded too) let the final verification start.
func TestFinalVerificationNeedsEveryPhaseAcceptedOrSuperseded(t *testing.T) {
	for _, state := range []domain.PhaseState{
		domain.PhaseStatePending, domain.PhaseStateReady, domain.PhaseStateRunning, domain.PhaseStateVerifying,
		domain.PhaseStateEvaluating, domain.PhaseStateIntegrationPending, domain.PhaseStateIntegrating,
		domain.PhaseStateRecovering, domain.PhaseStateFailed, domain.PhaseStateWaitingForUser, domain.PhaseStateRecoveryRequired,
	} {
		t.Run("phase-01 is "+string(state), func(t *testing.T) {
			// phase-01 is in the state, phase-02 is Superseded, no Attempt is active.
			r := reachPhase(t, state)
			if state == domain.PhaseStateRunning || state == domain.PhaseStateWaitingForUser || state == domain.PhaseStateRecoveryRequired {
				// The Implementer Attempt of these fixtures is still Scheduled: end it, so
				// that only the Phase state is what the guard sees.
				id := r.implementerOf(phase1)
				r.do(domain.AttemptStarted{AttemptID: id}).do(domain.AttemptFailed{AttemptID: id, Outcome: domain.OutcomeFailed})
			}
			r.do(domain.PhaseSuperseded{Revision: 1, PhaseID: phase2})
			err := r.reject(r.finalStarted(), inv)
			if err == nil || !strings.Contains(err.Error(), "phase-01") || !strings.Contains(err.Error(), string(state)) {
				t.Errorf("the refusal %v does not name phase-01 and its state %s", err, state)
			}
		})
	}
	t.Run("both Phases Accepted", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting).acceptAll()
		r.do(r.finalStarted())
		if r.state.Run.State != domain.RunStateFinalVerification {
			t.Errorf("the Run is %s", r.state.Run.State)
		}
	})
	t.Run("both Phases Superseded", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting).supersedeAll()
		r.do(r.finalStarted())
	})
	t.Run("one Accepted, one Superseded", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.acceptPhase(phase1)
		r.do(domain.PhaseSuperseded{Revision: 1, PhaseID: phase2})
		r.do(r.finalStarted())
	})
	t.Run("one Accepted, one Pending", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.acceptPhase(phase1)
		r.reject(r.finalStarted(), inv)
	})
}

// TestFinalVerificationRefusesAPhaseThatIsIntegrating names the integration case
// of row run-11 on its own: a Phase that waits for its integration, or sits
// between the intent and the acceptance.
func TestFinalVerificationRefusesAPhaseThatIsIntegrating(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.acceptPhase(phase1)
	r.do(domain.PhaseReady{Revision: 1, PhaseID: phase2})
	id := r.implement(phase2)
	r.finish(id)
	r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase2, AttemptID: id})
	r.do(r.queued(phase2))
	r.reject(r.finalStarted(), inv) // IntegrationPending
	r.do(r.intent(phase2))
	err := r.reject(r.finalStarted(), inv) // Integrating
	if err == nil || !strings.Contains(err.Error(), "Integrating") {
		t.Errorf("the refusal of an Integrating Phase is %v", err)
	}
	r.do(r.accepted(phase2))
	r.do(r.finalStarted())
}

// TestFinalVerificationRefusesAnActiveAttempt checks that an Attempt in
// Scheduled, Running, WaitingForUser or Unknown keeps the final verification from
// starting, wherever it belongs, while an ended Attempt does not.
func TestFinalVerificationRefusesAnActiveAttempt(t *testing.T) {
	schedulers := map[string]func(r *run) domain.AttemptID{
		// A Coordinator Attempt belongs to no Phase and is not counted by any Phase.
		"Scheduled": func(r *run) domain.AttemptID { return r.schedule(domain.RoleCoordinator, 0, "") },
		"Running": func(r *run) domain.AttemptID {
			id := r.schedule(domain.RoleCoordinator, 0, "")
			r.do(domain.AttemptStarted{AttemptID: id})
			return id
		},
		"WaitingForUser": func(r *run) domain.AttemptID {
			id := r.schedule(domain.RoleCoordinator, 0, "")
			r.do(domain.AttemptStarted{AttemptID: id}).do(domain.AttemptAwaitingInput{AttemptID: id, RequestID: r.newRequest()})
			return id
		},
		"Unknown": func(r *run) domain.AttemptID {
			id := r.schedule(domain.RoleCoordinator, 0, "")
			r.do(domain.AttemptStarted{AttemptID: id}).do(domain.AttemptOutcomeUnknown{AttemptID: id})
			return id
		},
	}
	for name, schedule := range schedulers {
		t.Run(name, func(t *testing.T) {
			r := reachRun(t, domain.RunStateExecuting).acceptAll()
			id := schedule(r)
			err := r.reject(r.finalStarted(), inv)
			if err == nil || !strings.Contains(err.Error(), string(id)) {
				t.Errorf("the refusal %v does not name the Attempt %s", err, id)
			}
		})
	}
	t.Run("an ended Attempt does not", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting).acceptAll()
		id := r.schedule(domain.RoleCoordinator, 0, "")
		r.fail(id)
		r.do(r.finalStarted())
	})
	t.Run("a Finished and an Abandoned Attempt do not", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting).acceptAll()
		r.finish(r.schedule(domain.RoleCoordinator, 0, ""))
		abandoned := r.schedule(domain.RoleCoordinator, 0, "")
		r.do(domain.AttemptAbandoned{AttemptID: abandoned, Reason: domain.AbandonReasonLaunchNotOccurred})
		r.do(r.finalStarted())
	})
}

// ---------------------------------------------------------------------------
// A suspension closes the verification intervals of the Phases (E-F1)
// ---------------------------------------------------------------------------

// openIntervals returns the open verification intervals of Phases.
func openIntervals(s State) []VerificationInterval {
	var out []VerificationInterval
	for _, v := range s.Verifications {
		if v.PhaseID != "" && v.End.IsZero() {
			out = append(out, v)
		}
	}
	return out
}

// intervalsOf returns the verification intervals of the Phase in order.
func intervalsOf(s State, revision int, id domain.PhaseID) []VerificationInterval {
	var out []VerificationInterval
	for _, v := range s.Verifications {
		if v.Revision == revision && v.PhaseID == id {
			out = append(out, v)
		}
	}
	return out
}

func TestSuspensionClosesTheVerificationIntervalOfAPhase(t *testing.T) {
	for _, to := range []domain.RunState{domain.RunStateBlocked, domain.RunStateWaitingForUser, domain.RunStateRecoveryRequired} {
		t.Run(string(to), func(t *testing.T) {
			r := reachRun(t, domain.RunStateExecuting)
			r.toVerifying()
			opened := r.state.LastSeq
			if got := openIntervals(r.state); len(got) != 1 || !got[0].Start.Equal(timeAt(opened)) {
				t.Fatalf("open intervals %+v, want one that starts at event %d", got, opened)
			}
			r.suspend(to)
			suspended := r.state.LastSeq
			got := intervalsOf(r.state, 1, phase1)
			if len(got) != 1 || !got[0].Start.Equal(timeAt(opened)) || !got[0].End.Equal(timeAt(suspended)) {
				t.Errorf("after the suspension: %+v, want [event %d, event %d]", got, opened, suspended)
			}
			if n := len(openIntervals(r.state)); n != 0 {
				t.Errorf("%d intervals are open while the Run is %s", n, to)
			}
			if ph := phaseOf(t, r.state, phase1); ph.State != domain.PhaseStateVerifying {
				t.Errorf("phase-01 is %s: a suspension does not move a Phase", ph.State)
			}

			// The suspended Run charges nothing: the active time of the Phase stops at the
			// suspension, however late it is asked.
			r.do(domain.RunResumed{To: domain.RunStateExecuting, RequestID: r.state.Run.Suspensions[0].RequestID})
			resumed := r.state.LastSeq
			got = intervalsOf(r.state, 1, phase1)
			if len(got) != 2 || !got[0].End.Equal(timeAt(suspended)) || !got[1].Start.Equal(timeAt(resumed)) || !got[1].End.IsZero() {
				t.Errorf("after the resume: %+v, want the closed interval and a new one from event %d", got, resumed)
			}
		})
	}
}

func TestAVerifyingPhaseIsNotChargedWhileTheRunIsSuspended(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.toVerifying()
	impl := attemptOf(t, r.state, r.implementerOf(phase1))
	attempt := impl.EndedAt.Sub(impl.ScheduledAt)
	opened := timeAt(r.state.LastSeq)
	r.do(r.suspendPayload(domain.RunStateBlocked))
	suspended := timeAt(r.state.LastSeq)
	active := func(at time.Time) time.Duration { return r.state.PhaseActiveTime(1, phase1, at, 0) }
	// The verification before the suspension is charged, and an hour in which the
	// Run stays Blocked is not.
	want := attempt + suspended.Sub(opened)
	if got := active(suspended); got != want {
		t.Errorf("the Phase is charged %s at the suspension, want %s", got, want)
	}
	if got := active(suspended.Add(time.Hour)); got != want {
		t.Errorf("the Phase is charged %s an hour into the suspension, want %s", got, want)
	}
	if got, w := r.state.RunActiveTime(suspended.Add(time.Hour), 0), r.state.RunActiveTime(suspended, 0); got != w {
		t.Errorf("the Run is charged %s an hour into the suspension, but %s at it", got, w)
	}
	r.do(domain.RunResumed{To: domain.RunStateExecuting})
	resumed := timeAt(r.state.LastSeq)
	// After the resume the Phase is charged again, from the resume and not from the
	// suspension: the time between the two is not charged.
	if got := active(resumed); got != want {
		t.Errorf("the Phase is charged %s at the resume, want %s", got, want)
	}
	if got := active(resumed.Add(10 * time.Minute)); got != want+10*time.Minute {
		t.Errorf("the Phase is charged %s ten minutes after the resume, want %s", got, want+10*time.Minute)
	}
}

func TestResumeOpensAnIntervalOnlyWhenTheRunIsNoLongerSuspended(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.toVerifying()
	r.suspend(domain.RunStateBlocked)
	// Blocked to RecoveryRequired (row run-24 applies to any non-terminal state) and
	// back to Blocked: the Run is suspended throughout, so no Phase is charged.
	r.do(domain.RunSuspended{To: domain.RunStateRecoveryRequired, Reason: domain.SuspendReasonUnknownOutcome, ResumeState: domain.RunStateBlocked})
	r.do(domain.RunResumed{To: domain.RunStateBlocked})
	if n := len(openIntervals(r.state)); n != 0 {
		t.Errorf("%d open intervals while the Run is %s", n, r.state.Run.State)
	}
	r.do(domain.RunResumed{To: domain.RunStateExecuting})
	if got := openIntervals(r.state); len(got) != 1 || got[0].PhaseID != phase1 || !got[0].Start.Equal(timeAt(r.state.LastSeq)) {
		t.Errorf("open intervals %+v after the Run is Executing again", got)
	}
}

func TestAPhaseThatBecomesVerifyingWhileTheRunIsSuspendedOpensNoInterval(t *testing.T) {
	// A reconciliation during RecoveryRequired can lead a Phase into Verifying; the
	// resume then opens its interval, and there is one and not two.
	r := reachRun(t, domain.RunStateExecuting)
	r.do(domain.PhaseReady{Revision: 1, PhaseID: phase1})
	r.implement(phase1)
	r.do(domain.PhaseSuspended{Revision: 1, PhaseID: phase1, To: domain.PhaseStateRecoveryRequired, ResumeState: domain.PhaseStateRunning})
	r.suspend(domain.RunStateRecoveryRequired)
	r.do(domain.PhaseReconciled{Revision: 1, PhaseID: phase1, To: domain.PhaseStateVerifying})
	if ph := phaseOf(t, r.state, phase1); ph.State != domain.PhaseStateVerifying {
		t.Fatalf("phase-01 is %s", ph.State)
	}
	if n := len(intervalsOf(r.state, 1, phase1)); n != 0 {
		t.Errorf("%d intervals for a Phase that became Verifying while the Run is suspended", n)
	}
	r.do(domain.RunResumed{To: domain.RunStateExecuting})
	got := intervalsOf(r.state, 1, phase1)
	if len(got) != 1 || !got[0].Start.Equal(timeAt(r.state.LastSeq)) || !got[0].End.IsZero() {
		t.Errorf("intervals after the resume: %+v", got)
	}
}

func TestEveryVerifyingPhaseGetsItsOwnIntervalOnResume(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.toVerifying() // phase-01
	r.do(domain.PhaseReady{Revision: 1, PhaseID: phase2})
	id := r.implement(phase2)
	r.finish(id)
	r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase2, AttemptID: id})
	if n := len(openIntervals(r.state)); n != 2 {
		t.Fatalf("%d open intervals, want 2", n)
	}
	r.suspend(domain.RunStateBlocked)
	if n := len(openIntervals(r.state)); n != 0 {
		t.Fatalf("%d open intervals after the suspension", n)
	}
	r.do(domain.RunResumed{To: domain.RunStateExecuting})
	at := timeAt(r.state.LastSeq)
	got := openIntervals(r.state)
	if len(got) != 2 || got[0].PhaseID != phase1 || got[1].PhaseID != phase2 || !got[0].Start.Equal(at) || !got[1].Start.Equal(at) {
		t.Errorf("open intervals %+v, want one for each Phase from the resume", got)
	}
	// A Phase that left Verifying before the suspension gets none.
	r.do(r.queued(phase1))
	r.suspend(domain.RunStateBlocked)
	r.do(domain.RunResumed{To: domain.RunStateExecuting})
	if got := openIntervals(r.state); len(got) != 1 || got[0].PhaseID != phase2 {
		t.Errorf("open intervals %+v, want only phase-02", got)
	}
}

func TestCancellationClosesTheVerificationIntervalsOfPhases(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.toVerifying()
	r.do(domain.RunCancelled{Reason: domain.CancelReasonUserRequest})
	if n := len(openIntervals(r.state)); n != 0 {
		t.Errorf("%d open intervals after the Run was cancelled", n)
	}
	got := intervalsOf(r.state, 1, phase1)
	if len(got) != 1 || !got[0].End.Equal(timeAt(r.state.LastSeq)) {
		t.Errorf("intervals %+v, want one that ends at the cancellation", got)
	}
}

func TestASuspensionFromFinalVerificationStillClosesTheRunInterval(t *testing.T) {
	r := reachRun(t, domain.RunStateFinalVerification)
	if n := len(r.state.Verifications); n == 0 {
		t.Fatal("no verification interval")
	}
	r.suspend(domain.RunStateBlocked)
	for _, v := range r.state.Verifications {
		if v.End.IsZero() {
			t.Errorf("the interval %+v is open while the Run is Blocked", v)
		}
	}
	r.do(domain.RunResumed{To: domain.RunStateFinalVerification})
	open := 0
	for _, v := range r.state.Verifications {
		if v.End.IsZero() {
			open++
			if v.PhaseID != "" {
				t.Errorf("the interval %+v is a Phase's", v)
			}
		}
	}
	if open != 1 {
		t.Errorf("%d open intervals after the resume into FinalVerification, want the Run's", open)
	}
}
