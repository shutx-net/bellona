package projection

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/fsm"
)

var (
	inv = ErrInvalidEvent
	ill = fsm.ErrIllegalTransition
)

// ---------------------------------------------------------------------------
// Illegal transitions
// ---------------------------------------------------------------------------

func TestApplyIllegalTransitions(t *testing.T) {
	tests := []struct {
		name  string
		state func(t *testing.T) *run
		p     func(r *run) domain.Payload
	}{
		{"PhaseAccepted on a Ready Phase", func(t *testing.T) *run { return reachPhase(t, domain.PhaseStateReady) },
			func(r *run) domain.Payload {
				return r.accepted(phase1)
			}},
		{"RunCompleted from Executing", func(t *testing.T) *run { return reachRun(t, domain.RunStateExecuting) },
			func(r *run) domain.Payload { return r.completed() }},
		{"AttemptFinished on a Scheduled Attempt", func(t *testing.T) *run { return reachAttempt(t, domain.AttemptStateScheduled) },
			func(r *run) domain.Payload {
				id := r.lastAttempt()
				return domain.AttemptFinished{AttemptID: id, Output: ref(r.tb, domain.AttemptOutputPath(id, 1))}
			}},
		{"RunSuspended to Blocked while Blocked", func(t *testing.T) *run { return reachRun(t, domain.RunStateBlocked) },
			func(r *run) domain.Payload {
				return domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonLimitReached, ResumeState: domain.RunStateExecuting}
			}},
		{"RunResumed to a state other than the recorded one", func(t *testing.T) *run { return reachSuspended(t, domain.RunStateBlocked, domain.RunStateExecuting) },
			func(r *run) domain.Payload { return domain.RunResumed{To: domain.RunStatePlanning} }},
		{"RunResumed while not suspended", func(t *testing.T) *run { return reachRun(t, domain.RunStateExecuting) },
			func(r *run) domain.Payload { return domain.RunResumed{To: domain.RunStateExecuting} }},
		{"PhaseResumed to a state other than ResumeState", func(t *testing.T) *run { return reachPhase(t, domain.PhaseStateWaitingForUser) },
			func(r *run) domain.Payload {
				return domain.PhaseResumed{Revision: 1, PhaseID: phase1, To: domain.PhaseStateEvaluating}
			}},
		{"PhaseSuperseded on a Superseded Phase", func(t *testing.T) *run { return reachPhase(t, domain.PhaseStateSuperseded) },
			func(r *run) domain.Payload { return domain.PhaseSuperseded{Revision: 1, PhaseID: phase1} }},
		{"a second Implementer Attempt on a Running Phase", func(t *testing.T) *run { return reachPhase(t, domain.PhaseStateRunning) },
			func(r *run) domain.Payload {
				return withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1})
			}},
		{"an Implementer Attempt on a Pending Phase", func(t *testing.T) *run { return reachPhase(t, domain.PhaseStatePending) },
			func(r *run) domain.Payload {
				return withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1})
			}},
		{"AttemptReconciled on a Running Attempt", func(t *testing.T) *run { return reachAttempt(t, domain.AttemptStateRunning) },
			func(r *run) domain.Payload {
				return domain.AttemptReconciled{AttemptID: r.lastAttempt(), To: domain.AttemptStateFailed}
			}},
		{"PlanAccepted while Planning", func(t *testing.T) *run { return reachRun(t, domain.RunStatePlanning) },
			func(r *run) domain.Payload {
				return domain.PlanAccepted{Revision: 1, Plan: ref(r.tb, domain.PlanPath(1)), Phases: planDefs()}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.state(t)
			r.reject(tt.p(r), ill)
		})
	}
}

// ---------------------------------------------------------------------------
// Entities that the payload names
// ---------------------------------------------------------------------------

func TestApplyUnknownEntities(t *testing.T) {
	t.Run("attempt", func(t *testing.T) {
		r := reachAttempt(t, domain.AttemptStateRunning)
		unknown := attemptID(77)
		for _, p := range []domain.Payload{
			domain.AttemptStarted{AttemptID: unknown},
			domain.AttemptFinished{AttemptID: unknown, Output: ref(t, domain.AttemptOutputPath(unknown, 1))},
			domain.AttemptFailed{AttemptID: unknown, Outcome: domain.OutcomeFailed},
			domain.AttemptTimedOut{AttemptID: unknown},
			domain.AttemptCancelled{AttemptID: unknown},
			domain.AttemptAwaitingInput{AttemptID: unknown, RequestID: requestID(1)},
			domain.AttemptResumed{AttemptID: unknown},
			domain.AttemptAbandoned{AttemptID: unknown, Reason: domain.AbandonReasonLaunchNotOccurred},
			domain.AttemptOutcomeUnknown{AttemptID: unknown},
			domain.AttemptReconciled{AttemptID: unknown, To: domain.AttemptStateFailed},
		} {
			r.reject(p, inv)
		}
	})
	t.Run("phase and revision", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateReady)
		for _, p := range []domain.Payload{
			domain.PhaseReady{Revision: 1, PhaseID: "phase-99"},
			domain.PhaseReady{Revision: 2, PhaseID: phase1},
			domain.PhaseSuperseded{Revision: 2, PhaseID: phase1},
			domain.PhaseSuperseded{Revision: 1, PhaseID: "phase-99"},
			domain.PhaseFailed{Revision: 1, PhaseID: "phase-99"},
			withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleImplementer, Revision: 1, PhaseID: "phase-99"}),
		} {
			r.reject(p, inv)
		}
	})
	t.Run("no revision before the first plan", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanning)
		r.reject(domain.PhaseReady{Revision: 1, PhaseID: phase1}, inv)
	})
}

// twoRevisions returns a run that accepted revision 1, replanned, and accepted
// revision 2 with the same graph. Revision 1 is then an old revision.
func twoRevisions(t *testing.T) *run {
	t.Helper()
	r := reachRun(t, domain.RunStateExecuting)
	r.do(domain.ReplanningStarted{Cause: domain.ReplanCauseReplanAuthorized})
	r.planCandidate()
	r.accept()
	if r.state.Run.PlanRevision != 2 || len(r.state.Revisions) != 2 {
		t.Fatalf("PlanRevision %d, %d revisions", r.state.Run.PlanRevision, len(r.state.Revisions))
	}
	return r
}

func TestApplyOldRevision(t *testing.T) {
	r := twoRevisions(t)
	// Phase events other than PhaseSuperseded must name the current revision,
	// and so must the Attempts that work for a Phase.
	r.reject(domain.PhaseReady{Revision: 1, PhaseID: phase1}, inv)
	r.reject(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1}), inv)
	r.reject(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleEvaluator, Revision: 1, PhaseID: phase1}), inv)
	r.reject(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RolePlanner, Revision: 1}), inv)
	// The current revision works, and an old Phase can still be superseded.
	r.do(domain.PhaseReady{Revision: 2, PhaseID: phase1})
	r.do(domain.PhaseSuperseded{Revision: 1, PhaseID: phase1})
	if got := phaseOf(t, r.state, phase1).State; got != domain.PhaseStateSuperseded {
		t.Errorf("phase-01 of revision 1 is %s, want Superseded", got)
	}
	p2, ok := r.state.Phase(2, phase1)
	if !ok || p2.State != domain.PhaseStateReady {
		t.Errorf("phase-01 of revision 2 is %+v, want Ready", p2)
	}
	if rev, ok := r.state.CurrentRevision(); !ok || rev.Number != 2 {
		t.Errorf("CurrentRevision() = %+v, %v", rev, ok)
	}
}

// ---------------------------------------------------------------------------
// AttemptScheduled
// ---------------------------------------------------------------------------

func TestApplyAttemptScheduled(t *testing.T) {
	t.Run("not while Created, Blocked, WaitingForUser or RecoveryRequired", func(t *testing.T) {
		for _, state := range []domain.RunState{
			domain.RunStateCreated, domain.RunStateBlocked, domain.RunStateWaitingForUser, domain.RunStateRecoveryRequired,
		} {
			r := reachRun(t, state)
			r.reject(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleCoordinator}), inv)
		}
	})
	t.Run("a new Attempt ID", func(t *testing.T) {
		r := reachAttempt(t, domain.AttemptStateScheduled)
		r.reject(withBinding(domain.AttemptScheduled{AttemptID: r.lastAttempt(), Role: domain.RoleCoordinator}), inv)
	})
	t.Run("a revision that is not the current one", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanning)
		r.reject(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RolePlanner, Revision: 1}), inv)
		r = reachRun(t, domain.RunStateExecuting)
		r.reject(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RolePlanner, Revision: 2}), inv)
		r.do(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleCoordinator, Revision: 1}))
	})
	t.Run("a phase review needs an Evaluating Phase", func(t *testing.T) {
		for _, state := range []domain.PhaseState{domain.PhaseStateRunning, domain.PhaseStateVerifying, domain.PhaseStateIntegrationPending, domain.PhaseStateRecovering} {
			r := reachPhase(t, state)
			r.reject(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleEvaluator, Revision: 1, PhaseID: phase1}), inv)
		}
		r := reachPhase(t, domain.PhaseStateEvaluating)
		before := phaseOf(t, r.state, phase1)
		id := r.schedule(domain.RoleEvaluator, 1, phase1)
		after := phaseOf(t, r.state, phase1)
		if after.State != domain.PhaseStateEvaluating {
			t.Errorf("the Phase moved to %s", after.State)
		}
		if got, want := len(after.Attempts), len(before.Attempts)+1; got != want || after.Attempts[got-1] != id {
			t.Errorf("Phase.Attempts is %v, want %s appended to %v", after.Attempts, id, before.Attempts)
		}
		if !after.UpdatedAt.Equal(timeAt(r.state.LastSeq)) {
			t.Errorf("Phase.UpdatedAt is %s, want the event time", after.UpdatedAt)
		}
	})
	t.Run("the final evaluation needs a FinalEvaluation Run", func(t *testing.T) {
		for _, state := range []domain.RunState{domain.RunStateExecuting, domain.RunStateFinalVerification, domain.RunStatePlanning} {
			r := reachRun(t, state)
			r.reject(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleEvaluator}), inv)
		}
		r := reachRun(t, domain.RunStateFinalEvaluation)
		id := r.schedule(domain.RoleEvaluator, 0, "")
		if a := attemptOf(t, r.state, id); a.PhaseID != "" || a.State != domain.AttemptStateScheduled {
			t.Errorf("the final evaluator Attempt is %+v", a)
		}
	})
	t.Run("a planner, a coordinator and the payload fields", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanning)
		id := r.newAttempt()
		input := ref(t, domain.AttemptInputPath(id))
		r.do(withBinding(domain.AttemptScheduled{AttemptID: id, Role: domain.RolePlanner, SessionID: session1, BaseCommit: commitFrom("a base"), Input: input}))
		got := attemptOf(t, r.state, id)
		want := Attempt{ID: id, Role: domain.RolePlanner, SessionID: session1, BaseCommit: commitFrom("a base"), Binding: bindingRef(id), Input: input,
			State: domain.AttemptStateScheduled, ScheduledAt: timeAt(r.state.LastSeq), UpdatedAt: timeAt(r.state.LastSeq)}
		if got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
		r.do(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleCoordinator}))
	})
}

// Results of Attempts that are still running are saved while the Run is
// suspended (SPEC §6.1): only new Attempts are refused.
func TestApplyAttemptEventsWhileSuspended(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.do(domain.PhaseReady{Revision: 1, PhaseID: phase1})
	id := r.implement(phase1)
	r.do(domain.AttemptStarted{AttemptID: id})
	r.suspend(domain.RunStateBlocked)
	out := ref(t, domain.AttemptOutputPath(id, 1))
	r.do(domain.AttemptFinished{AttemptID: id, Output: out})
	r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: id})
	if got := r.state.Run.State; got != domain.RunStateBlocked {
		t.Errorf("the Run is %s", got)
	}
}

// ---------------------------------------------------------------------------
// Rules that relate a payload to the state
// ---------------------------------------------------------------------------

func TestApplyPlanGenerated(t *testing.T) {
	newRunInPlanning := func(t *testing.T) *run { return reachRun(t, domain.RunStatePlanning) }
	t.Run("unknown attempt", func(t *testing.T) {
		r := newRunInPlanning(t)
		r.reject(domain.PlanGenerated{AttemptID: attemptID(9), Artifact: ref(t, domain.AttemptOutputPath(attemptID(9), 1))}, inv)
	})
	t.Run("not a planner Attempt", func(t *testing.T) {
		r := newRunInPlanning(t)
		id := r.schedule(domain.RoleCoordinator, 0, "")
		out := r.finish(id)
		r.reject(domain.PlanGenerated{AttemptID: id, Artifact: out}, inv)
	})
	t.Run("an unfinished planner Attempt", func(t *testing.T) {
		for _, state := range []domain.AttemptState{domain.AttemptStateScheduled, domain.AttemptStateRunning, domain.AttemptStateFailed, domain.AttemptStateWaitingForUser} {
			r := reachAttempt(t, state)
			id := r.lastAttempt()
			r.reject(domain.PlanGenerated{AttemptID: id, Artifact: ref(t, domain.AttemptOutputPath(id, 1))}, inv)
		}
	})
	t.Run("a different artifact", func(t *testing.T) {
		r := newRunInPlanning(t)
		id, out := r.plannerFinished()
		other := refWith(t, out.Path, "other content")
		r.reject(domain.PlanGenerated{AttemptID: id, Artifact: other}, inv)
		other = ref(t, "plans/rev-0001/other.json")
		r.reject(domain.PlanGenerated{AttemptID: id, Artifact: other}, inv)
		r.do(domain.PlanGenerated{AttemptID: id, Artifact: out})
		if r.state.Run.PendingPlan != out {
			t.Errorf("PendingPlan is %v, want %v", r.state.Run.PendingPlan, out)
		}
	})
}

func TestApplyPlanApprovalAndAcceptance(t *testing.T) {
	t.Run("approval is bound to the plan under validation", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanValidation)
		r.reject(domain.PlanApprovalRequested{Artifact: ref(t, "plans/rev-0001/other.json")}, inv)
		r.reject(domain.PlanApprovalRequested{Artifact: refWith(t, r.state.Run.PendingPlan.Path, "changed")}, inv)
		r.do(domain.PlanApprovalRequested{Artifact: r.state.Run.PendingPlan})
	})
	t.Run("the revision follows the current one", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.do(domain.ReplanningStarted{Cause: domain.ReplanCauseReplanAuthorized})
		r.planCandidate()
		for _, rev := range []int{1, 3, 4} {
			r.reject(domain.PlanAccepted{Revision: rev, Plan: ref(t, domain.PlanPath(rev)), Phases: planDefs()}, inv)
		}
		r.accept()
		if r.state.Run.PlanRevision != 2 || r.state.Run.ReplanCount != 1 {
			t.Errorf("PlanRevision %d, ReplanCount %d", r.state.Run.PlanRevision, r.state.Run.ReplanCount)
		}
	})
	t.Run("the first revision is 1", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanValidation)
		r.reject(domain.PlanAccepted{Revision: 2, Plan: ref(t, domain.PlanPath(2)), Phases: planDefs()}, inv)
	})
	t.Run("changes requested leave the replan counter alone", func(t *testing.T) {
		r := reachRun(t, domain.RunStateWaitingApproval)
		r.do(domain.PlanChangesRequested{Feedback: ref(t, "plans/rev-0001/feedback.json")})
		if r.state.Run.ReplanCount != 0 || r.state.Run.ChangeRequestCount != 1 || !r.state.Run.PendingPlan.IsZero() {
			t.Errorf("ReplanCount %d, ChangeRequestCount %d, PendingPlan %v", r.state.Run.ReplanCount, r.state.Run.ChangeRequestCount, r.state.Run.PendingPlan)
		}
	})
}

// T-01 (M0 share): the reducer refuses a plan whose Phase dependencies are
// cyclic, and the other defects of a Phase graph.
func TestApplyRejectsCyclicPhaseDependencies(t *testing.T) {
	def := func(id domain.PhaseID, deps ...domain.PhaseID) domain.PhaseDefinition {
		if deps == nil {
			deps = []domain.PhaseID{}
		}
		return domain.PhaseDefinition{ID: id, DependsOn: deps}
	}
	graphs := map[string][]domain.PhaseDefinition{
		"a cycle of two":      {def("a", "b"), def("b", "a")},
		"a cycle of three":    {def("a"), def("b", "a", "d"), def("c", "b"), def("d", "c")},
		"a self dependency":   {def("a", "a")},
		"an unknown phase":    {def("a", "x")},
		"a duplicate phase":   {def("a"), def("a")},
		"a repeated depends":  {def("a"), def("b", "a", "a")},
		"no phase":            {},
		"an invalid phase ID": {def("a/b")},
	}
	r := reachRun(t, domain.RunStatePlanValidation)
	for name, phases := range graphs {
		t.Run(name, func(t *testing.T) {
			r.reject(domain.PlanAccepted{Revision: 1, Plan: ref(t, domain.PlanPath(1)), Phases: phases}, inv)
		})
	}
	// A dependency may be listed before the phase that it names.
	r.do(domain.PlanAccepted{Revision: 1, Plan: ref(t, domain.PlanPath(1)),
		Phases: []domain.PhaseDefinition{def("b", "a"), def("a")}})
	rev, _ := r.state.CurrentRevision()
	if len(rev.Phases) != 2 || rev.Phases[0].ID != "b" || len(rev.Phases[0].DependsOn) != 1 {
		t.Errorf("revision %+v", rev)
	}
}

func TestApplyReplanningStarted(t *testing.T) {
	cases := []struct {
		from  domain.RunState
		cause domain.ReplanCause
		ok    bool
	}{
		{domain.RunStateExecuting, domain.ReplanCauseReplanAuthorized, true},
		{domain.RunStateExecuting, domain.ReplanCauseFinalVerificationFailed, false},
		{domain.RunStateExecuting, domain.ReplanCauseFinalEvaluationRejected, false},
		{domain.RunStateFinalVerification, domain.ReplanCauseFinalVerificationFailed, true},
		{domain.RunStateFinalVerification, domain.ReplanCauseReplanAuthorized, false},
		{domain.RunStateFinalEvaluation, domain.ReplanCauseFinalEvaluationRejected, true},
		{domain.RunStateFinalEvaluation, domain.ReplanCauseFinalVerificationFailed, false},
	}
	for _, c := range cases {
		t.Run(string(c.from)+"/"+string(c.cause), func(t *testing.T) {
			r := reachRun(t, c.from)
			p := domain.ReplanningStarted{Cause: c.cause}
			if !c.ok {
				r.reject(p, inv)
				return
			}
			r.do(p)
			if r.state.Run.State != domain.RunStatePlanning || r.state.Run.ReplanCount != 1 {
				t.Errorf("state %s, ReplanCount %d", r.state.Run.State, r.state.Run.ReplanCount)
			}
		})
	}
}

func TestApplyFinalEvaluationRetried(t *testing.T) {
	r := reachRun(t, domain.RunStateFinalEvaluation)
	failed := r.schedule(domain.RoleEvaluator, 0, "")
	r.reject(domain.FinalEvaluationRetried{FailedAttemptID: failed}, inv) // Scheduled
	r.fail(failed)
	timedOut := r.schedule(domain.RoleEvaluator, 0, "")
	r.do(domain.AttemptStarted{AttemptID: timedOut}).do(domain.AttemptTimedOut{AttemptID: timedOut})
	finished := r.schedule(domain.RoleEvaluator, 0, "")
	r.finish(finished)
	r.reject(domain.FinalEvaluationRetried{FailedAttemptID: finished}, inv)
	r.reject(domain.FinalEvaluationRetried{FailedAttemptID: attemptID(70)}, inv)
	planner := reachRun(t, domain.RunStateExecuting)
	pid := planner.newAttempt()
	planner.do(withBinding(domain.AttemptScheduled{AttemptID: pid, Role: domain.RoleCoordinator}))
	planner.do(domain.AttemptStarted{AttemptID: pid}).do(domain.AttemptFailed{AttemptID: pid, Outcome: domain.OutcomeFailed})
	planner.acceptAll().do(planner.finalStarted()).do(domain.FinalEvaluationStarted{})
	planner.reject(domain.FinalEvaluationRetried{FailedAttemptID: pid}, inv) // not an evaluator
	r.do(domain.FinalEvaluationRetried{FailedAttemptID: failed})
	r.do(domain.FinalEvaluationRetried{FailedAttemptID: timedOut})
	if r.state.Run.State != domain.RunStateFinalEvaluation {
		t.Errorf("the Run is %s", r.state.Run.State)
	}

	// An evaluator Attempt of a Phase review is not a Run-level one.
	pr := reachPhase(t, domain.PhaseStateEvaluating)
	eval := pr.schedule(domain.RoleEvaluator, 1, phase1)
	pr.fail(eval)
	pr.do(domain.PhaseEvaluationRetried{Revision: 1, PhaseID: phase1, FailedAttemptID: eval})
	pr.supersedeAll().do(pr.finalStarted()).do(domain.FinalEvaluationStarted{})
	pr.reject(domain.FinalEvaluationRetried{FailedAttemptID: eval}, inv)
}

func TestApplyRunCancelled(t *testing.T) {
	t.Run("plan_rejected only from WaitingApproval", func(t *testing.T) {
		for _, state := range []domain.RunState{domain.RunStateExecuting, domain.RunStatePlanning, domain.RunStateBlocked, domain.RunStateCreated} {
			r := reachRun(t, state)
			r.reject(domain.RunCancelled{Reason: domain.CancelReasonPlanRejected}, inv)
		}
		r := reachRun(t, domain.RunStateWaitingApproval)
		r.do(domain.RunCancelled{Reason: domain.CancelReasonPlanRejected})
		if r.state.Run.State != domain.RunStateCancelled || r.state.Run.CancelReason != domain.CancelReasonPlanRejected {
			t.Errorf("state %s, reason %s", r.state.Run.State, r.state.Run.CancelReason)
		}
	})
	t.Run("user_request from any nonterminal state", func(t *testing.T) {
		for _, state := range []domain.RunState{domain.RunStateWaitingApproval, domain.RunStateExecuting, domain.RunStateRecoveryRequired} {
			r := reachRun(t, state)
			r.do(domain.RunCancelled{Reason: domain.CancelReasonUserRequest})
			if len(r.state.Run.Suspensions) != 0 || r.state.Run.CancelReason != domain.CancelReasonUserRequest {
				t.Errorf("from %s: %d suspensions, reason %s", state, len(r.state.Run.Suspensions), r.state.Run.CancelReason)
			}
		}
	})
}

func TestApplyPhaseRules(t *testing.T) {
	t.Run("PhaseVerificationStarted names the latest implementer Attempt, finished", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.do(domain.PhaseReady{Revision: 1, PhaseID: phase1})
		id := r.implement(phase1)
		r.reject(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: id}, inv) // Scheduled
		r.do(domain.AttemptStarted{AttemptID: id})
		r.reject(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: id}, inv) // Running
		r.reject(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: attemptID(70)}, inv)
		r.reject(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: attemptID(1)}, inv) // the planner, finished
		r.do(domain.AttemptFinished{AttemptID: id, Output: ref(t, domain.AttemptOutputPath(id, 1))})
		r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: id})
	})
	t.Run("PhaseVerificationStarted needs the Attempt of that Phase", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.do(domain.PhaseReady{Revision: 1, PhaseID: phase1})
		first := r.implement(phase1)
		r.finish(first)
		// A finished Attempt of another Phase does not do.
		r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: first})
		r.integrate(phase1)
		r.do(domain.PhaseReady{Revision: 1, PhaseID: phase2})
		second := r.implement(phase2)
		r.finish(second)
		r.reject(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase2, AttemptID: first}, inv)
		r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase2, AttemptID: second})
		r.do(r.queued(phase2))
		r.do(r.intent(phase2))
		wrong := r.accepted(phase2)
		wrong.AttemptID = first
		r.reject(wrong, inv)
		r.do(r.accepted(phase2))
	})
	t.Run("PhaseRecovering's cause names the source state", func(t *testing.T) {
		for _, from := range []domain.PhaseState{domain.PhaseStateRunning, domain.PhaseStateVerifying, domain.PhaseStateEvaluating, domain.PhaseStateIntegrating} {
			r := reachPhase(t, from)
			for _, cause := range domain.PhaseRecoveryCauses() {
				p := domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: cause}
				if cause.Source() == from {
					got := apply(t, r.state, p)
					if ph := phaseOf(t, got, phase1); ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != cause {
						t.Errorf("%s from %s: Phase %+v", cause, from, ph)
					}
				} else {
					r.reject(p, inv)
				}
			}
		}
	})
	t.Run("PhaseEvaluationRetried names a failed evaluator Attempt of the Phase", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateEvaluating)
		scheduled := r.schedule(domain.RoleEvaluator, 1, phase1)
		r.reject(domain.PhaseEvaluationRetried{Revision: 1, PhaseID: phase1, FailedAttemptID: scheduled}, inv) // not failed
		r.fail(scheduled)
		implementer := attemptID(2)
		r.reject(domain.PhaseEvaluationRetried{Revision: 1, PhaseID: phase1, FailedAttemptID: implementer}, inv) // not an evaluator
		r.reject(domain.PhaseEvaluationRetried{Revision: 1, PhaseID: phase1, FailedAttemptID: attemptID(70)}, inv)
		r.do(domain.PhaseEvaluationRetried{Revision: 1, PhaseID: phase1, FailedAttemptID: scheduled})
		timedOut := r.schedule(domain.RoleEvaluator, 1, phase1)
		r.do(domain.AttemptStarted{AttemptID: timedOut}).do(domain.AttemptTimedOut{AttemptID: timedOut})
		r.do(domain.PhaseEvaluationRetried{Revision: 1, PhaseID: phase1, FailedAttemptID: timedOut})
		if got := phaseOf(t, r.state, phase1); got.State != domain.PhaseStateEvaluating || len(got.Attempts) != 3 {
			t.Errorf("Phase %+v", got)
		}
	})
	t.Run("PhaseSuspended records the state it leaves", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateRunning)
		r.reject(domain.PhaseSuspended{Revision: 1, PhaseID: phase1, To: domain.PhaseStateWaitingForUser,
			ResumeState: domain.PhaseStateEvaluating, RequestID: requestID(3)}, inv)
		r.reject(domain.PhaseSuspended{Revision: 1, PhaseID: phase1, To: domain.PhaseStateRecoveryRequired,
			ResumeState: domain.PhaseStateReady}, inv)
		r.do(domain.PhaseSuspended{Revision: 1, PhaseID: phase1, To: domain.PhaseStateWaitingForUser,
			ResumeState: domain.PhaseStateRunning, RequestID: requestID(3)})
		if got := phaseOf(t, r.state, phase1); got.State != domain.PhaseStateWaitingForUser || got.ResumeState != domain.PhaseStateRunning {
			t.Errorf("Phase %+v", got)
		}
		r.do(domain.PhaseResumed{Revision: 1, PhaseID: phase1, To: domain.PhaseStateRunning})
		if got := phaseOf(t, r.state, phase1); got.State != domain.PhaseStateRunning || got.ResumeState != "" {
			t.Errorf("Phase %+v", got)
		}
	})
	t.Run("RecoveryRequired keeps no resume state, and reconciliation chooses the target", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateRecoveryRequired)
		if got := phaseOf(t, r.state, phase1); got.ResumeState != "" {
			t.Errorf("ResumeState is %q", got.ResumeState)
		}
		r.do(domain.PhaseReconciled{Revision: 1, PhaseID: phase1, To: domain.PhaseStateEvaluating})
	})
	t.Run("a superseded Waiting Phase keeps no resume state", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateWaitingForUser)
		r.do(domain.PhaseSuperseded{Revision: 1, PhaseID: phase1})
		if got := phaseOf(t, r.state, phase1); got.State != domain.PhaseStateSuperseded || got.ResumeState != "" {
			t.Errorf("Phase %+v", got)
		}
	})
}

func TestApplyAttemptRules(t *testing.T) {
	t.Run("a session that differs from the recorded one", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanning)
		id := r.schedule(domain.RolePlanner, 0, "") // scheduled with sessionOf(id)
		r.reject(domain.AttemptStarted{AttemptID: id, SessionID: "another-session"}, inv)
		r.do(domain.AttemptStarted{AttemptID: id, SessionID: sessionOf(id)})
		if got := attemptOf(t, r.state, id).SessionID; got != sessionOf(id) {
			t.Errorf("SessionID is %q", got)
		}
	})
	t.Run("a session reported at launch is recorded", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanning)
		id := r.newAttempt()
		r.do(withBinding(domain.AttemptScheduled{AttemptID: id, Role: domain.RolePlanner}))
		r.do(domain.AttemptStarted{AttemptID: id, SessionID: "host-session-1"})
		if got := attemptOf(t, r.state, id).SessionID; got != "host-session-1" {
			t.Errorf("SessionID is %q", got)
		}
	})
	t.Run("no session reported keeps the assigned one", func(t *testing.T) {
		r := reachAttempt(t, domain.AttemptStateRunning)
		if got := attemptOf(t, r.state, r.lastAttempt()).SessionID; got != sessionOf(r.lastAttempt()) {
			t.Errorf("SessionID is %q", got)
		}
	})
	t.Run("the abandon reason names the state", func(t *testing.T) {
		r := reachAttempt(t, domain.AttemptStateScheduled)
		r.reject(domain.AttemptAbandoned{AttemptID: r.lastAttempt(), Reason: domain.AbandonReasonSessionUnavailable}, inv)
		r = reachAttempt(t, domain.AttemptStateWaitingForUser)
		r.reject(domain.AttemptAbandoned{AttemptID: r.lastAttempt(), Reason: domain.AbandonReasonLaunchNotOccurred}, inv)
		r.do(domain.AttemptAbandoned{AttemptID: r.lastAttempt(), Reason: domain.AbandonReasonSessionUnavailable})
		if got := attemptOf(t, r.state, r.lastAttempt()); got.State != domain.AttemptStateAbandoned || got.AbandonReason != domain.AbandonReasonSessionUnavailable {
			t.Errorf("Attempt %+v", got)
		}
	})
	t.Run("an Attempt finishes only once", func(t *testing.T) {
		r := reachAttempt(t, domain.AttemptStateFinished)
		id := r.lastAttempt()
		r.reject(domain.AttemptFinished{AttemptID: id, Output: ref(t, domain.AttemptOutputPath(id, 2))}, ill)
	})
	t.Run("a reconciliation to Finished records the output", func(t *testing.T) {
		r := reachAttempt(t, domain.AttemptStateUnknown)
		id := r.lastAttempt()
		out := ref(t, domain.AttemptOutputPath(id, 1))
		r.do(domain.AttemptReconciled{AttemptID: id, To: domain.AttemptStateFinished, Output: out})
		if got := attemptOf(t, r.state, id); got.State != domain.AttemptStateFinished || got.Output != out || got.EndedAt.IsZero() {
			t.Errorf("Attempt %+v", got)
		}
	})
	t.Run("the failure fields are recorded", func(t *testing.T) {
		r := reachAttempt(t, domain.AttemptStateFailed)
		got := attemptOf(t, r.state, r.lastAttempt())
		if got.Outcome != domain.OutcomeFailed || got.ErrorClass != domain.ErrorClassTransientError || got.Detail != "the host exited" {
			t.Errorf("Attempt %+v", got)
		}
	})
	t.Run("UncertainAttempts lists Scheduled, Running and Unknown Attempts in commit order", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanning)
		scheduled := r.schedule(domain.RoleCoordinator, 0, "")
		running := r.schedule(domain.RoleCoordinator, 0, "")
		r.do(domain.AttemptStarted{AttemptID: running})
		unknown := r.schedule(domain.RoleCoordinator, 0, "")
		r.do(domain.AttemptStarted{AttemptID: unknown}).do(domain.AttemptOutcomeUnknown{AttemptID: unknown})
		finished := r.schedule(domain.RoleCoordinator, 0, "")
		r.finish(finished)
		waiting := r.schedule(domain.RoleCoordinator, 0, "")
		r.do(domain.AttemptStarted{AttemptID: waiting}).do(domain.AttemptAwaitingInput{AttemptID: waiting, RequestID: requestID(1)})
		got := r.state.UncertainAttempts()
		want := []domain.AttemptID{scheduled, running, unknown}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("UncertainAttempts() = %v, want %v", got, want)
		}
		if got := reachRun(t, domain.RunStateCreated).state.UncertainAttempts(); len(got) != 0 {
			t.Errorf("UncertainAttempts() of a new Run = %v", got)
		}
	})
}

// ---------------------------------------------------------------------------
// Suspension and policy amendment
// ---------------------------------------------------------------------------

func TestApplyNestedSuspension(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.do(domain.RunSuspended{To: domain.RunStateRecoveryRequired, Reason: domain.SuspendReasonUnknownOutcome, ResumeState: domain.RunStateExecuting})
	blocked := domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonAuthenticationFailed,
		ResumeState: domain.RunStateRecoveryRequired, Detail: "login expired"}
	r.reject(domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonLimitReached, ResumeState: domain.RunStateExecuting}, inv)
	r.do(blocked)
	stack := r.state.Run.Suspensions
	if len(stack) != 2 || stack[0].State != domain.RunStateRecoveryRequired || stack[1].State != domain.RunStateBlocked ||
		stack[1].ResumeState != domain.RunStateRecoveryRequired || stack[1].Detail != "login expired" {
		t.Fatalf("stack %+v", stack)
	}
	// The recorded resume state is the top one.
	r.reject(domain.RunResumed{To: domain.RunStateExecuting}, ill)
	r.do(domain.RunResumed{To: domain.RunStateRecoveryRequired})
	if r.state.Run.State != domain.RunStateRecoveryRequired || len(r.state.Run.Suspensions) != 1 {
		t.Fatalf("state %s, %d suspensions", r.state.Run.State, len(r.state.Run.Suspensions))
	}
	r.reject(domain.RunResumed{To: domain.RunStateBlocked}, ill)
	r.do(domain.RunResumed{To: domain.RunStateExecuting})
	if r.state.Run.State != domain.RunStateExecuting || len(r.state.Run.Suspensions) != 0 {
		t.Fatalf("state %s, %d suspensions", r.state.Run.State, len(r.state.Run.Suspensions))
	}
	// A suspended Run can be suspended again from the other suspended state: a
	// WaitingForUser Run that needs reconciliation.
	r.suspend(domain.RunStateWaitingForUser)
	r.do(domain.RunSuspended{To: domain.RunStateRecoveryRequired, Reason: domain.SuspendReasonUnknownOutcome, ResumeState: domain.RunStateWaitingForUser})
	// WaitingForUser is reachable only from the four states of row run-20.
	r.reject(domain.RunSuspended{To: domain.RunStateWaitingForUser, Reason: domain.SuspendReasonUserInput,
		ResumeState: domain.RunStateRecoveryRequired, RequestID: requestID(9)}, ill)
}

func TestApplyRunResumedRequestID(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.suspend(domain.RunStateWaitingForUser)
	req := r.state.Run.Suspensions[0].RequestID
	r.reject(domain.RunResumed{To: domain.RunStateExecuting, RequestID: requestID(40)}, inv)
	// The request ID may be left out, but if it is given it must match.
	got := apply(t, r.state, domain.RunResumed{To: domain.RunStateExecuting, RequestID: req})
	if got.Run.State != domain.RunStateExecuting {
		t.Errorf("state %s", got.Run.State)
	}
	got = apply(t, r.state, domain.RunResumed{To: domain.RunStateExecuting})
	if got.Run.State != domain.RunStateExecuting {
		t.Errorf("state %s", got.Run.State)
	}
	// A Blocked Run has no request.
	b := reachRun(t, domain.RunStateBlocked)
	b.reject(domain.RunResumed{To: domain.RunStateExecuting, RequestID: req}, inv)
	b.do(domain.RunResumed{To: domain.RunStateExecuting})
}

func TestApplyRunSuspendedResumeState(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.reject(domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonLimitReached, ResumeState: domain.RunStatePlanning}, inv)
	r.reject(domain.RunSuspended{To: domain.RunStateRecoveryRequired, Reason: domain.SuspendReasonUnknownOutcome, ResumeState: domain.RunStateBlocked}, inv)
	r.do(domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonNoProgress, ResumeState: domain.RunStateExecuting})
	if got := r.state.Run.Suspensions[0]; got.Reason != domain.SuspendReasonNoProgress || got.Seq != r.state.LastSeq || !got.Since.Equal(timeAt(r.state.LastSeq)) {
		t.Errorf("suspension %+v", got)
	}
}

func TestApplyPolicyAmended(t *testing.T) {
	t.Run("only while Blocked", func(t *testing.T) {
		for _, state := range []domain.RunState{domain.RunStateExecuting, domain.RunStateWaitingForUser, domain.RunStateRecoveryRequired, domain.RunStateCreated, domain.RunStatePlanning} {
			r := reachRun(t, state)
			r.reject(domain.PolicyAmended{Changes: []domain.LimitChange{{Limit: domain.LimitMaxReplans, Previous: "1", New: "3"}}}, inv)
		}
	})
	t.Run("the previous value must be the one in force", func(t *testing.T) {
		r := reachRun(t, domain.RunStateBlocked)
		r.reject(domain.PolicyAmended{Changes: []domain.LimitChange{{Limit: domain.LimitMaxReplans, Previous: "2", New: "3"}}}, inv)
		r.reject(domain.PolicyAmended{Changes: []domain.LimitChange{{Limit: domain.LimitTimeout, Previous: "unlimited", New: "2h0m0s"}}}, inv)
		r.reject(domain.PolicyAmended{Changes: []domain.LimitChange{
			{Limit: domain.LimitMaxReplans, Previous: "1", New: "3"},
			{Limit: domain.LimitMaxPhaseRetries, Previous: "5", New: "6"},
		}}, inv)
		if len(r.state.Amendments) != 0 || r.state.Limits.MaxReplans != 1 {
			t.Errorf("a rejected amendment left %+v and %+v", r.state.Amendments, r.state.Limits)
		}
	})
	t.Run("changes apply in order and are recorded", func(t *testing.T) {
		r := reachRun(t, domain.RunStateBlocked)
		before := r.state.Limits
		changes := []domain.LimitChange{
			{Limit: domain.LimitMaxReplans, Previous: "1", New: "3"},
			{Limit: domain.LimitTimeout, Previous: "1h30m0s", New: "unlimited"},
			{Limit: domain.LimitMaxTurnCostUSD, Previous: "1.5", New: "2.25"},
		}
		r.do(domain.PolicyAmended{Changes: changes})
		want := before
		want.MaxReplans, want.Timeout, want.MaxTurnCostUSD = 3, "", 2.25
		if r.state.Limits != want {
			t.Errorf("Limits %+v, want %+v", r.state.Limits, want)
		}
		if len(r.state.Amendments) != 1 {
			t.Fatalf("%d amendments", len(r.state.Amendments))
		}
		a := r.state.Amendments[0]
		if a.Seq != r.state.LastSeq || !a.Time.Equal(timeAt(r.state.LastSeq)) || !reflect.DeepEqual(a.Changes, changes) {
			t.Errorf("amendment %+v", a)
		}
		if r.state.Run.State != domain.RunStateBlocked || len(r.state.Run.Suspensions) != 1 {
			t.Errorf("the Run is %s with %d suspensions", r.state.Run.State, len(r.state.Run.Suspensions))
		}
		// The amendment does not alias the payload.
		changes[0].New = "99"
		if r.state.Amendments[0].Changes[0].New != "3" {
			t.Errorf("the recorded amendment follows a change of the payload")
		}
		// The previous value of a second amendment is the amended one.
		r.reject(domain.PolicyAmended{Changes: []domain.LimitChange{{Limit: domain.LimitMaxReplans, Previous: "1", New: "4"}}}, inv)
		r.do(domain.PolicyAmended{Changes: []domain.LimitChange{{Limit: domain.LimitMaxReplans, Previous: "3", New: "4"}}})
		if len(r.state.Amendments) != 2 || r.state.Limits.MaxReplans != 4 {
			t.Errorf("%d amendments, MaxReplans %d", len(r.state.Amendments), r.state.Limits.MaxReplans)
		}
		r.do(domain.RunResumed{To: domain.RunStateExecuting})
	})
	t.Run("a value that is not valid", func(t *testing.T) {
		r := reachRun(t, domain.RunStateBlocked)
		r.reject(domain.PolicyAmended{Changes: []domain.LimitChange{{Limit: domain.LimitMaxReplans, Previous: "1", New: "-1"}}}, inv)
	})
}

// ---------------------------------------------------------------------------
// Envelope and global rules
// ---------------------------------------------------------------------------

func TestApplyGlobalRules(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	s := r.state
	good := domain.PhaseReady{Revision: 1, PhaseID: phase1}

	t.Run("sequence number", func(t *testing.T) {
		for _, seq := range []uint64{0, 1, s.LastSeq - 1, s.LastSeq, s.LastSeq + 2, s.LastSeq + 100} {
			mustRejectEvent(t, s, mkEvent(seq, good), inv)
		}
		apply(t, s, good)
	})
	t.Run("run ID", func(t *testing.T) {
		e := nextEvent(s, good)
		e.RunID = "run-fedcba9876543210"
		mustRejectEvent(t, s, e, inv)
	})
	t.Run("envelope", func(t *testing.T) {
		e := nextEvent(s, good)
		bad := e
		bad.SchemaVersion = domain.EventSchemaVersion + 1
		mustRejectEvent(t, s, bad, inv)
		bad = e
		bad.Payload = nil
		mustRejectEvent(t, s, bad, inv)
		bad = e
		bad.Type = domain.EventPhaseFailed
		mustRejectEvent(t, s, bad, inv)
		bad = e
		bad.Time = time.Time{}
		mustRejectEvent(t, s, bad, inv)
		bad = e
		bad.Time = e.Time.In(time.FixedZone("JST", 9*3600))
		mustRejectEvent(t, s, bad, inv)
		bad = e
		bad.Time = e.Time.In(time.Local) // the zone is not UTC, even if the offset is zero
		mustRejectEvent(t, s, bad, inv)
	})
	t.Run("payload that does not validate", func(t *testing.T) {
		mustReject(t, s, domain.PhaseReady{Revision: 0, PhaseID: phase1}, inv)
		mustReject(t, s, domain.PhaseReady{Revision: 1, PhaseID: "not a phase id"}, inv)
		mustReject(t, s, domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonUserInput, ResumeState: domain.RunStateExecuting}, inv)
	})
	t.Run("a pointer payload", func(t *testing.T) {
		e := nextEvent(s, good)
		e.Payload = &good
		mustRejectEvent(t, s, e, inv)
		// A nil pointer must be rejected, not called: the methods of a payload
		// have value receivers and panic on a nil pointer.
		var nilPointer *domain.PhaseReady
		e.Payload = nilPointer
		mustRejectEvent(t, s, e, inv)
		first := mkEvent(1, domain.RunCreated{Task: ref(t, domain.TaskPath)})
		first.Payload = (*domain.RunCreated)(nil)
		mustRejectEvent(t, State{}, first, inv)
	})
	t.Run("a second RunCreated", func(t *testing.T) {
		mustReject(t, s, domain.RunCreated{Task: ref(t, domain.TaskPath)}, inv)
		mustRejectEvent(t, s, mkEvent(1, domain.RunCreated{Task: ref(t, domain.TaskPath)}), inv)
	})
	t.Run("ManifestFrozen is the second event only", func(t *testing.T) {
		mf := domain.ManifestFrozen{Manifest: ref(t, domain.ManifestPath), Policy: ref(t, domain.PolicyPath), Limits: domain.Limits{}}
		mustReject(t, s, mf, inv)
		first := apply(t, State{}, domain.RunCreated{Task: ref(t, domain.TaskPath)})
		mustReject(t, first, preparedPayload(), inv)
		mustReject(t, first, domain.PhaseReady{Revision: 1, PhaseID: phase1}, inv)
		mustReject(t, first, withBinding(domain.AttemptScheduled{AttemptID: attemptID(1), Role: domain.RoleCoordinator}), inv)
		second := apply(t, first, mf)
		if second.Run.State != domain.RunStateCreated || second.Run.Manifest != mf.Manifest || second.Run.Policy != mf.Policy || second.Limits != mf.Limits {
			t.Errorf("state after ManifestFrozen: %+v", second.Run)
		}
		mustReject(t, second, mf, inv)
	})
	t.Run("the first event", func(t *testing.T) {
		empty := State{}
		task := domain.RunCreated{Task: ref(t, domain.TaskPath)}
		mustRejectEvent(t, empty, mkEvent(2, task), inv)
		mustRejectEvent(t, empty, mkEvent(0, task), inv)
		mustRejectEvent(t, empty, mkEvent(1, preparedPayload()), inv)
		mustRejectEvent(t, empty, mkEvent(1, domain.ManifestFrozen{Manifest: ref(t, domain.ManifestPath), Policy: ref(t, domain.PolicyPath)}), inv)
		bad := mkEvent(1, task)
		bad.RunID = "not-a-run-id"
		mustRejectEvent(t, empty, bad, inv)
		got := apply(t, empty, task)
		if got.RunID != testRunID || got.LastSeq != 1 || got.Run.State != domain.RunStateCreated || got.Run.Task != task.Task ||
			!got.Run.CreatedAt.Equal(timeAt(1)) || !got.Run.UpdatedAt.Equal(timeAt(1)) {
			t.Errorf("state after RunCreated: %+v", got)
		}
		if !reflect.DeepEqual(got.Artifacts, []domain.ArtifactRef{task.Task}) {
			t.Errorf("Artifacts is %v", got.Artifacts)
		}
	})
}

// No event is accepted once the Run is Completed or Cancelled.
func TestApplyNothingAfterTheRunEnded(t *testing.T) {
	completed := reachRun(t, domain.RunStateExecuting)
	completed.acceptAll().do(completed.finalStarted()).do(completed.completed())
	cancelled := reachRun(t, domain.RunStatePlanning)
	cancelled.do(domain.RunCancelled{Reason: domain.CancelReasonUserRequest})
	for name, r := range map[string]*run{"Completed": completed, "Cancelled": cancelled} {
		t.Run(name, func(t *testing.T) {
			payloads := catalogueSamples(t)
			if len(payloads) != len(domain.EventTypes()) {
				t.Fatalf("%d samples for %d event types", len(payloads), len(domain.EventTypes()))
			}
			for _, p := range payloads {
				err := r.reject(p, inv)
				if !strings.Contains(err.Error(), "no further event") {
					t.Errorf("%s: %v\n is not the rejection of an event after the end", p.EventType(), err)
				}
			}
		})
	}
}

// catalogueSamples returns one valid payload per event type, in the order of
// domain.EventTypes. Their entities need not exist in a state.
func catalogueSamples(tb testing.TB) []domain.Payload {
	tb.Helper()
	a1, a2, req := attemptID(1), attemptID(2), requestID(1)
	out := ref(tb, domain.AttemptOutputPath(a1, 1))
	samples := []domain.Payload{
		domain.RunCreated{Task: ref(tb, domain.TaskPath)},
		domain.ManifestFrozen{Manifest: ref(tb, domain.ManifestPath), Policy: ref(tb, domain.PolicyPath), Limits: domain.Limits{MaxPhaseRetries: 1, MaxReplans: 1}},
		domain.PolicyAmended{Changes: []domain.LimitChange{{Limit: domain.LimitMaxReplans, Previous: "1", New: "2"}}},
		withBinding(domain.AttemptScheduled{AttemptID: a2, Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1, SessionID: sessionOf(a2),
			Input: ref(tb, domain.AttemptInputPath(a2))}),

		preparedPayload(),
		domain.StrategySelected{Decision: ref(tb, domain.AttemptOutputPath(a2, 1))},
		domain.PlanGenerated{AttemptID: a1, Artifact: out},
		domain.PlanValidationFailed{Summary: "invalid", Report: ref(tb, "plans/rev-0001/validation.json")},
		domain.PlanApprovalRequested{Artifact: out},
		domain.PlanAccepted{Revision: 1, Plan: ref(tb, domain.PlanPath(1)), Phases: planDefs()},
		domain.PlanChangesRequested{Feedback: ref(tb, "plans/rev-0001/feedback.json")},
		domain.FinalVerificationStarted{Commit: testBase},
		domain.ReplanningStarted{Cause: domain.ReplanCauseReplanAuthorized},
		domain.FinalEvaluationStarted{},
		domain.RunCompleted{IntegrationCommit: testBase, Evidence: []domain.ArtifactRef{}},
		domain.FinalEvaluationRetried{FailedAttemptID: a1},
		domain.RunSuspended{To: domain.RunStateWaitingForUser, Reason: domain.SuspendReasonUserInput, ResumeState: domain.RunStatePlanning, RequestID: req},
		domain.RunResumed{To: domain.RunStatePlanning, RequestID: req},
		domain.RunCancelled{Reason: domain.CancelReasonUserRequest},

		domain.PhaseReady{Revision: 1, PhaseID: phase1},
		domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: a1},
		domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseChecksFailed},
		domain.PhaseEvaluationStarted{Revision: 1, PhaseID: phase1},
		queuedPayload(tb, phase1, a1),
		domain.PhaseEvaluationRetried{Revision: 1, PhaseID: phase1, FailedAttemptID: a2},
		domain.PhaseIntegrationStarted{Revision: 1, PhaseID: phase1, Candidate: candidateOf(a1), Expected: testBase, Target: targetOf(a1)},
		domain.PhaseAccepted{Revision: 1, PhaseID: phase1, AttemptID: a1, IntegrationCommit: targetOf(a1)},
		domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1},
		domain.PhaseFailed{Revision: 1, PhaseID: phase1},
		domain.PhaseSuspended{Revision: 1, PhaseID: phase1, To: domain.PhaseStateWaitingForUser, ResumeState: domain.PhaseStateRunning, RequestID: req},
		domain.PhaseResumed{Revision: 1, PhaseID: phase1, To: domain.PhaseStateRunning},
		domain.PhaseReconciled{Revision: 1, PhaseID: phase1, To: domain.PhaseStateVerifying},
		domain.PhaseSuperseded{Revision: 1, PhaseID: phase1},

		domain.AttemptStarted{AttemptID: a1, SessionID: sessionOf(a1)},
		domain.AttemptAbandoned{AttemptID: a1, Reason: domain.AbandonReasonLaunchNotOccurred},
		domain.AttemptFinished{AttemptID: a1, Output: out},
		domain.AttemptFailed{AttemptID: a1, Outcome: domain.OutcomeFailed, ErrorClass: domain.ErrorClassTransientError, Detail: "failed"},
		domain.AttemptTimedOut{AttemptID: a1},
		domain.AttemptCancelled{AttemptID: a1},
		domain.AttemptAwaitingInput{AttemptID: a1, RequestID: req},
		domain.AttemptResumed{AttemptID: a1},
		domain.AttemptOutcomeUnknown{AttemptID: a1},
		domain.AttemptReconciled{AttemptID: a2, To: domain.AttemptStateFinished, Output: ref(tb, domain.AttemptOutputPath(a2, 2))},
	}
	for i, typ := range domain.EventTypes() {
		if i >= len(samples) || samples[i].EventType() != typ {
			tb.Fatalf("sample %d does not match the event type %s", i, typ)
		}
		if err := samples[i].Validate(); err != nil {
			tb.Fatalf("the sample for %s is not valid: %v", typ, err)
		}
	}
	return samples
}

// Every event type of the catalogue has a case in the reducer: none falls
// through to the "unsupported payload" rejection.
func TestApplyHandlesEveryEventType(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	for _, p := range catalogueSamples(t) {
		_, err := Apply(r.state, nextEvent(r.state, p))
		if err != nil && strings.Contains(err.Error(), "unsupported payload") {
			t.Errorf("%s: %v", p.EventType(), err)
		}
	}
}

func TestApplyErrorValue(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	e := nextEvent(r.state, r.completed())
	_, err := Apply(r.state, e)
	var ae *ApplyError
	if !errors.As(err, &ae) {
		t.Fatalf("%T is not an *ApplyError", err)
	}
	if ae.Seq != e.Seq || ae.Type != domain.EventRunCompleted {
		t.Errorf("ApplyError{Seq: %d, Type: %s}", ae.Seq, ae.Type)
	}
	var te *fsm.TransitionError
	if !errors.As(err, &te) || te.From != "Executing" || te.To != "Completed" {
		t.Errorf("the transition error is %+v", te)
	}
	if !strings.Contains(err.Error(), "RunCompleted") || !strings.Contains(err.Error(), "10") {
		t.Errorf("Error() = %q", err.Error())
	}
	// Success returns a literal nil error, not a typed nil.
	accepted := reachRun(t, domain.RunStateExecuting).acceptAll()
	if _, err := Apply(accepted.state, nextEvent(accepted.state, accepted.finalStarted())); err != nil {
		t.Errorf("Apply returned %v", err)
	}
}

// The state keeps no reference into the payload of an event: the slices of the
// payload may be reused by the caller after the event was applied.
func TestApplyDoesNotAliasThePayload(t *testing.T) {
	r := reachRun(t, domain.RunStatePlanValidation)
	phases := planDefs()
	r.do(domain.PlanAccepted{Revision: 1, Plan: ref(t, domain.PlanPath(1)), Phases: phases})
	before := canon(t, r.state)
	phases[0].ID = "changed"
	phases[1].DependsOn[0] = "changed"
	phases[1].DependsOn = append(phases[1].DependsOn, "more")
	if after := canon(t, r.state); !bytes.Equal(before, after) {
		t.Errorf("a change of the payload reached the state:\nbefore %s\nafter  %s", before, after)
	}

	b := reachRun(t, domain.RunStateBlocked)
	changes := []domain.LimitChange{{Limit: domain.LimitMaxReplans, Previous: "1", New: "3"}}
	b.do(domain.PolicyAmended{Changes: changes})
	before = canon(t, b.state)
	changes[0].New = "changed"
	if after := canon(t, b.state); !bytes.Equal(before, after) {
		t.Errorf("a change of the payload reached the amendment")
	}

	// Replay does not alias the events either.
	pv := reachRun(t, domain.RunStatePlanValidation)
	events := append([]domain.Event(nil), pv.events...)
	phases = planDefs()
	events = append(events, mkEvent(pv.state.LastSeq+1, domain.PlanAccepted{Revision: 1, Plan: ref(t, domain.PlanPath(1)), Phases: phases}))
	got, err := Replay(events)
	if err != nil {
		t.Fatal(err)
	}
	before = canon(t, got)
	phases[1].DependsOn[0] = "changed"
	if after := canon(t, got); !bytes.Equal(before, after) {
		t.Errorf("a change of an event reached the replayed state")
	}
}

// ---------------------------------------------------------------------------
// Artifacts
// ---------------------------------------------------------------------------

func TestApplyArtifactReferences(t *testing.T) {
	t.Run("a path is bound to one size and hash", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanValidation)
		report := ref(t, "plans/rev-0001/validation.json")
		r.do(domain.PlanValidationFailed{Summary: "invalid", Report: report})
		n := len(r.state.Artifacts)
		r.planCandidate()
		n2 := len(r.state.Artifacts)
		// A different hash on a known path is refused, a different size too.
		r.reject(domain.PlanValidationFailed{Summary: "invalid", Report: refWith(t, report.Path, "other content of the same path")}, inv)
		changed := report
		changed.Size++
		r.reject(domain.PlanValidationFailed{Summary: "invalid", Report: changed}, inv)
		// The identical reference is accepted and not listed twice.
		r.do(domain.PlanValidationFailed{Summary: "invalid again", Report: report})
		if got := countRef(r.state.Artifacts, report); got != 1 {
			t.Errorf("the report is listed %d times", got)
		}
		if len(r.state.Artifacts) != n2 {
			t.Errorf("%d artifacts, want %d (and %d before the second plan)", len(r.state.Artifacts), n2, n)
		}
	})
	t.Run("artifacts are listed in commit order, unique by path", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		var paths []string
		for _, a := range r.state.Artifacts {
			paths = append(paths, a.Path)
		}
		want := []string{
			domain.TaskPath, domain.ManifestPath, domain.PolicyPath,
			domain.AttemptBindingPath(attemptID(1)), domain.AttemptOutputPath(attemptID(1), 1), domain.PlanPath(1),
		}
		if !reflect.DeepEqual(paths, want) {
			t.Errorf("artifacts %v, want %v", paths, want)
		}
	})
	t.Run("the paths of the engine are not artifacts", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanValidation)
		for _, p := range []string{domain.EventsPath, domain.SnapshotPath, domain.LockPath, "logs/agent.log", "worktrees/w1/file"} {
			r.reject(domain.PlanValidationFailed{Summary: "invalid", Report: ref(t, p)}, inv)
		}
	})
	t.Run("a rejected event registers nothing", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanValidation)
		before := len(r.state.Artifacts)
		r.reject(domain.PlanApprovalRequested{Artifact: ref(t, "plans/rev-0001/new.json")}, inv)
		if len(r.state.Artifacts) != before {
			t.Errorf("%d artifacts, want %d", len(r.state.Artifacts), before)
		}
	})
}

// ---------------------------------------------------------------------------
// Accessors and Clone
// ---------------------------------------------------------------------------

func TestStateAccessorsReturnCopies(t *testing.T) {
	r := reachPhase(t, domain.PhaseStateRunning)
	ph := phaseOf(t, r.state, phase2)
	if len(ph.DependsOn) != 1 {
		t.Fatalf("phase-02 depends on %v", ph.DependsOn)
	}
	ph.DependsOn[0] = "changed"
	if got := phaseOf(t, r.state, phase2).DependsOn[0]; got != phase1 {
		t.Errorf("a change of the returned Phase reached the state: %s", got)
	}
	rev, ok := r.state.CurrentRevision()
	if !ok {
		t.Fatal("no current revision")
	}
	rev.Phases[0].Attempts = append(rev.Phases[0].Attempts, "attempt-ffffffffffffffff")
	rev.Phases[1].DependsOn[0] = "changed"
	if got, _ := r.state.Phase(1, phase2); got.DependsOn[0] != phase1 {
		t.Errorf("a change of the current revision reached the state")
	}
	if _, ok := r.state.Phase(2, phase1); ok {
		t.Error("found a Phase in a revision that does not exist")
	}
	if _, ok := r.state.Phase(1, "phase-99"); ok {
		t.Error("found a Phase that does not exist")
	}
	if _, ok := r.state.Attempt(attemptID(99)); ok {
		t.Error("found an Attempt that does not exist")
	}
	if _, ok := (State{}).CurrentRevision(); ok {
		t.Error("the empty State has a current revision")
	}
}

// richState returns a state in which every slice has content and every
// optional field that the reducer sets is set.
func richState(t *testing.T) State {
	t.Helper()
	r := reachRun(t, domain.RunStateExecuting)
	// phase-01 is accepted, so that the Run has an integration, a candidate with
	// its intent and a closed verification interval; the Attempt of phase-02,
	// which comes last, has the full usage.
	r.do(domain.PhaseReady{Revision: 1, PhaseID: phase1})
	first := r.implement(phase1)
	r.finish(first)
	r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: first})
	r.integrate(phase1)
	r.do(domain.PhaseReady{Revision: 1, PhaseID: phase2})
	id := r.schedule(domain.RoleImplementer, 1, phase2)
	r.do(domain.AttemptStarted{AttemptID: id, SessionID: sessionOf(id)})
	r.do(domain.AttemptFinished{AttemptID: id, Output: ref(t, domain.AttemptOutputPath(id, 1)),
		Turn: ref(t, domain.TurnRecordPath(id, 1)), Usage: fullUsage()})
	r.do(domain.PhaseSuspended{Revision: 1, PhaseID: phase2, To: domain.PhaseStateWaitingForUser,
		ResumeState: domain.PhaseStateRunning, RequestID: r.newRequest()})
	r.suspend(domain.RunStateBlocked)
	r.do(domain.PolicyAmended{Changes: []domain.LimitChange{
		{Limit: domain.LimitMaxReplans, Previous: "1", New: "2"},
		{Limit: domain.LimitMaxPhaseRetries, Previous: "2", New: "3"},
	}})
	return r.state
}

// fullUsage is a usage in which every member is set, so that every pointer of
// the type has a target to share.
func fullUsage() domain.Usage {
	in, out, creation, read, cost := int64(100), int64(40), int64(7), int64(0), 0.5
	return domain.Usage{InputTokens: &in, OutputTokens: &out, CacheCreationInputTokens: &creation, CacheReadInputTokens: &read,
		CostUSD: &cost, Form: domain.UsageFormTurn}
}

// slicePaths lists the path of every slice in the type tree of t, and of every
// struct type in a slice, in the form "Revisions[].Phases[].DependsOn". A path
// that ends in a star is a pointer.
func slicePaths(t reflect.Type, path string, out map[string]bool) {
	switch t.Kind() {
	case reflect.Struct:
		if t == reflect.TypeFor[time.Time]() {
			return
		}
		for f := range t.Fields() {
			next := f.Name
			if path != "" {
				next = path + "." + f.Name
			}
			slicePaths(f.Type, next, out)
		}
	case reflect.Slice:
		out[path] = true
		slicePaths(t.Elem(), path+"[]", out)
	case reflect.Pointer:
		out[path+"*"] = true
		slicePaths(t.Elem(), path+"*", out)
	case reflect.Map, reflect.Interface, reflect.Chan, reflect.Func, reflect.Array:
		out["unsupported kind "+t.Kind().String()+" at "+path] = true
	}
}

// Clone shares no memory with the original: every slice of the clone, at every
// depth, has its own backing array, and nil stays nil. The fixture fills every
// slice that the type tree of State has, so a slice added to a type without a
// line in Clone fails here.
func TestCloneSharesNothing(t *testing.T) {
	s := richState(t)
	c := s.Clone()
	if !Equal(s, c) {
		t.Fatalf("the clone differs from the original")
	}
	found := make(map[string]bool)
	var walk func(path string, a, b reflect.Value)
	walk = func(path string, a, b reflect.Value) {
		switch a.Kind() {
		case reflect.Struct:
			if a.Type() == reflect.TypeFor[time.Time]() {
				return
			}
			for i := range a.NumField() {
				next := a.Type().Field(i).Name
				if path != "" {
					next = path + "." + next
				}
				walk(next, a.Field(i), b.Field(i))
			}
		case reflect.Slice:
			if a.IsNil() != b.IsNil() {
				t.Errorf("%s: nil-ness differs", path)
			}
			if a.Len() == 0 {
				return
			}
			found[path] = true
			if a.Pointer() == b.Pointer() {
				t.Errorf("%s: the clone shares the backing array", path)
			}
			for i := range a.Len() {
				walk(path+"[]", a.Index(i), b.Index(i))
			}
		case reflect.Pointer:
			if a.IsNil() != b.IsNil() {
				t.Errorf("%s: nil-ness differs", path)
			}
			if a.IsNil() {
				return
			}
			found[path+"*"] = true
			if a.Pointer() == b.Pointer() {
				t.Errorf("%s: the clone shares the pointer target", path)
			}
			walk(path+"*", a.Elem(), b.Elem())
		}
	}
	walk("", reflect.ValueOf(s), reflect.ValueOf(c))

	want := make(map[string]bool)
	slicePaths(reflect.TypeFor[State](), "", want)
	for path := range want {
		if strings.HasPrefix(path, "unsupported") {
			t.Errorf("%s: Clone does not know how to copy it", path)
		}
		if !found[path] {
			t.Errorf("the fixture leaves %s empty, so Clone is not tested for it", path)
		}
	}
	if len(want) != 16 {
		t.Errorf("State has %d slices and pointers %v, want 16; update Clone and this test together", len(want), want)
	}

	// And a change of the clone does not reach the original.
	before := canon(t, s)
	c.Run.Suspensions[0].Detail = "changed"
	c.Amendments[0].Changes[0].New = "changed"
	c.Revisions[0].Phases[0].Attempts[0] = "attempt-ffffffffffffffff"
	c.Revisions[0].Phases[1].DependsOn[0] = "changed"
	c.Attempts[0].Detail = "changed"
	c.Run.Integrations[0].Commit = commitFrom("changed")
	c.Verifications[0].PhaseID = "changed"
	c.Artifacts[0].Size++
	// A change through a pointer of the usage must not reach the original: the
	// clone has its own targets.
	u := &c.Attempts[len(c.Attempts)-1].Usage
	*u.InputTokens++
	*u.OutputTokens++
	*u.CacheCreationInputTokens++
	*u.CacheReadInputTokens++
	*u.CostUSD++
	if after := canon(t, s); string(before) != string(after) {
		t.Errorf("a change of the clone reached the original")
	}
}

func TestCanonicalAndEqual(t *testing.T) {
	s := richState(t)
	if !Equal(s, s) || !Equal(s, s.Clone()) {
		t.Error("a state differs from itself or from its clone")
	}
	other := s.Clone()
	other.Run.ReplanCount++
	if Equal(s, other) {
		t.Error("states that differ are equal")
	}
	// A nil slice and an empty slice have the same canonical encoding.
	a, b := s.Clone(), s.Clone()
	a.Run.Suspensions, b.Run.Suspensions = nil, []Suspension{}
	if !Equal(a, b) {
		t.Error("a nil slice and an empty slice are not equal")
	}
	// The empty State is equal to itself and to nothing else.
	if !Equal(State{}, State{}) || Equal(State{}, s) {
		t.Error("equality of the empty State")
	}
	if b, err := Canonical(State{}); err != nil || string(b) != "{}" {
		t.Errorf("Canonical(State{}) = %q, %v", b, err)
	}
	// A State that cannot be encoded is never equal, not even to itself.
	broken := s.Clone()
	broken.Run.State = "Nonsense"
	if _, err := Canonical(broken); err == nil {
		t.Error("Canonical accepted an invalid Run state")
	}
	if Equal(broken, broken) || Equal(broken, s) || Equal(s, broken) {
		t.Error("a State that cannot be encoded is equal to something")
	}
	partial := State{LastSeq: 3}
	if _, err := Canonical(partial); err == nil {
		t.Error("Canonical accepted a State with a sequence number and no Run ID")
	}
}

// ---------------------------------------------------------------------------
// M1a: the Attempt binding, the Turn record and the usage
// ---------------------------------------------------------------------------

func TestApplyStoresTheBindingTheTurnAndTheUsage(t *testing.T) {
	t.Run("AttemptScheduled stores the binding", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanning)
		id := r.schedule(domain.RolePlanner, 0, "")
		if got, want := attemptOf(t, r.state, id).Binding, bindingRef(id); got != want {
			t.Errorf("Binding is %+v, want %+v", got, want)
		}
		// The binding is registered as an artifact, in the order of the commit.
		if n := len(r.state.Artifacts); r.state.Artifacts[n-1] != bindingRef(id) {
			t.Errorf("the last artifact is %+v, want the binding", r.state.Artifacts[n-1])
		}
	})

	kinds := []struct {
		name  string
		state domain.AttemptState
		build func(id domain.AttemptID, turn domain.ArtifactRef, usage domain.Usage) domain.Payload
	}{
		{"AttemptFinished", domain.AttemptStateFinished, func(id domain.AttemptID, turn domain.ArtifactRef, usage domain.Usage) domain.Payload {
			return domain.AttemptFinished{AttemptID: id, Output: ref(t, domain.AttemptOutputPath(id, 1)), Turn: turn, Usage: usage}
		}},
		{"AttemptFailed", domain.AttemptStateFailed, func(id domain.AttemptID, turn domain.ArtifactRef, usage domain.Usage) domain.Payload {
			return domain.AttemptFailed{AttemptID: id, Outcome: domain.OutcomeFailed, Turn: turn, Usage: usage}
		}},
		{"AttemptTimedOut", domain.AttemptStateTimedOut, func(id domain.AttemptID, turn domain.ArtifactRef, usage domain.Usage) domain.Payload {
			return domain.AttemptTimedOut{AttemptID: id, Turn: turn, Usage: usage}
		}},
		{"AttemptCancelled", domain.AttemptStateCancelled, func(id domain.AttemptID, turn domain.ArtifactRef, usage domain.Usage) domain.Payload {
			return domain.AttemptCancelled{AttemptID: id, Turn: turn, Usage: usage}
		}},
	}
	for _, kind := range kinds {
		t.Run(kind.name+" stores the Turn record and the usage", func(t *testing.T) {
			r := reachAttempt(t, domain.AttemptStateRunning)
			id := r.lastAttempt()
			turn := ref(t, domain.TurnRecordPath(id, 1))
			usage := fullUsage()
			r.do(kind.build(id, turn, usage))
			got := attemptOf(t, r.state, id)
			if got.State != kind.state || got.Turn != turn || !reflect.DeepEqual(got.Usage, usage) {
				t.Errorf("Attempt %+v, want state %s, Turn %+v, usage %+v", got, kind.state, turn, usage)
			}
			// The Turn record is registered as an artifact.
			if !slices.Contains(r.state.Artifacts, turn) {
				t.Errorf("the Turn record %+v is not registered", turn)
			}
			// The state does not alias the payload: changing a pointer target of
			// the event does not reach the state.
			*usage.InputTokens = 99999
			if got := attemptOf(t, r.state, id); *got.Usage.InputTokens == 99999 {
				t.Error("the state shares a pointer target with the event")
			}
		})
		t.Run(kind.name+" without a Turn record or usage leaves them absent", func(t *testing.T) {
			r := reachAttempt(t, domain.AttemptStateRunning)
			id := r.lastAttempt()
			r.do(kind.build(id, domain.ArtifactRef{}, domain.Usage{}))
			if got := attemptOf(t, r.state, id); !got.Turn.IsZero() || !got.Usage.IsZero() {
				t.Errorf("Attempt %+v has a Turn record or usage", got)
			}
		})
		t.Run(kind.name+" refuses a Turn record that is not valid for the Attempt", func(t *testing.T) {
			r := reachAttempt(t, domain.AttemptStateRunning)
			id := r.lastAttempt()
			for _, p := range []string{
				domain.TurnRecordPath(attemptID(99), 1),     // another Attempt
				domain.TurnLogPath(id, 1, domain.LogStdout), // a reserved Turn log
				domain.TurnLogPath(id, 1, domain.LogEvents),
				domain.AttemptOutputPath(id, 1),
			} {
				r.reject(kind.build(id, ref(t, p), domain.Usage{}), inv)
			}
			r.reject(kind.build(id, ref(t, domain.TurnRecordPath(id, 1)), domain.Usage{InputTokens: i64(-1), Form: domain.UsageFormTurn}), inv)
			r.reject(kind.build(id, ref(t, domain.TurnRecordPath(id, 1)), domain.Usage{InputTokens: i64(1)}), inv)
			if got := attemptOf(t, r.state, id); got.State != domain.AttemptStateRunning || !got.Turn.IsZero() {
				t.Errorf("a rejected event changed the Attempt: %+v", got)
			}
		})
	}

	t.Run("a path that another artifact already uses with other content is refused", func(t *testing.T) {
		// The report of a failed plan validation may name any path. It takes the
		// path of the Turn record that the next Attempt will report.
		r := reachRun(t, domain.RunStatePlanValidation)
		next := attemptID(r.attempts + 1)
		r.do(domain.PlanValidationFailed{Summary: "invalid", Report: refWith(t, domain.TurnRecordPath(next, 1), "something else")})
		id := r.schedule(domain.RoleCoordinator, 0, "")
		if id != next {
			t.Fatalf("the Attempt is %s, want %s", id, next)
		}
		r.do(domain.AttemptStarted{AttemptID: id})
		r.reject(domain.AttemptTimedOut{AttemptID: id, Turn: ref(t, domain.TurnRecordPath(id, 1))}, inv)
		// The same reference is accepted and registered once.
		r.do(domain.AttemptTimedOut{AttemptID: id, Turn: refWith(t, domain.TurnRecordPath(id, 1), "something else")})
		if got := countRef(r.state.Artifacts, refWith(t, domain.TurnRecordPath(id, 1), "something else")); got != 1 {
			t.Errorf("the Turn record is listed %d times", got)
		}
	})

	t.Run("the reducer refuses to register a Turn log as an artifact", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanValidation)
		for _, name := range []domain.LogName{domain.LogStdout, domain.LogStderr, domain.LogEvents} {
			r.reject(domain.PlanValidationFailed{Summary: "invalid", Report: ref(t, domain.TurnLogPath(attemptID(1), 1, name))}, inv)
		}
		// The other files of a Turn directory are ordinary artifacts.
		r.do(domain.PlanValidationFailed{Summary: "invalid", Report: ref(t, domain.TurnRecordPath(attemptID(1), 1))})
	})

	t.Run("the Attempt accessor returns a copy of the usage", func(t *testing.T) {
		r := reachAttempt(t, domain.AttemptStateRunning)
		id := r.lastAttempt()
		r.do(domain.AttemptTimedOut{AttemptID: id, Turn: ref(t, domain.TurnRecordPath(id, 1)), Usage: fullUsage()})
		got := attemptOf(t, r.state, id)
		*got.Usage.InputTokens = 99999
		*got.Usage.CostUSD = 99999
		if again := attemptOf(t, r.state, id); *again.Usage.InputTokens == 99999 || *again.Usage.CostUSD == 99999 {
			t.Error("a change of the returned Attempt reached the state")
		}
	})

	t.Run("a later report keeps the latest Turn that reported it", func(t *testing.T) {
		// recordTurn leaves what the Attempt has when an event carries nothing.
		a := Attempt{Turn: ref(t, domain.TurnRecordPath(attemptID(1), 1)), Usage: fullUsage()}
		a.recordTurn(domain.ArtifactRef{}, domain.Usage{})
		if a.Turn.IsZero() || a.Usage.IsZero() {
			t.Error("an event without a Turn record or usage cleared them")
		}
		next := ref(t, domain.TurnRecordPath(attemptID(1), 2))
		a.recordTurn(next, perTurn(2, 20))
		if a.Turn != next || *a.Usage.CostUSD != 2 {
			t.Errorf("Attempt %+v did not take the later Turn", a)
		}
	})
}

// ---------------------------------------------------------------------------
// M1b: the workspace pipeline
// ---------------------------------------------------------------------------

func TestApplyRunPreparedRecordsTheBaseCommit(t *testing.T) {
	r := reachRun(t, domain.RunStateCreated)
	if run := r.state.Run; run.BaseCommit != "" || run.IntegrationHead != "" || run.Integrations == nil || len(run.Integrations) != 0 {
		t.Fatalf("a Created Run has the base commit %q, the head %q and the integrations %v", run.BaseCommit, run.IntegrationHead, run.Integrations)
	}
	evidence := []domain.ArtifactRef{
		ref(t, domain.CheckEvidencePath(domain.SetupDir(domain.IntegrationWorktree, 1, "install"))),
		ref(t, domain.CheckEvidencePath(domain.BaselineCheckDir(1, "unit-tests"))),
	}
	r.do(domain.RunPrepared{BaseCommit: testBase, Evidence: evidence})
	if run := r.state.Run; run.BaseCommit != testBase || run.IntegrationHead != testBase || len(run.Integrations) != 0 {
		t.Errorf("a prepared Run has the base commit %q, the head %q and the integrations %v", run.BaseCommit, run.IntegrationHead, run.Integrations)
	}
	for _, ev := range evidence {
		if !slices.Contains(r.state.Artifacts, ev) {
			t.Errorf("the evidence %s is not registered", ev.Path)
		}
	}
	// A prepared Run cannot be prepared again, whatever the commit.
	r.reject(domain.RunPrepared{BaseCommit: commitFrom("another base"), Evidence: []domain.ArtifactRef{}}, ill)
}

func TestApplyAttemptScheduledStoresTheBaseCommitAndTheInput(t *testing.T) {
	r := reachRun(t, domain.RunStatePlanning)
	id := r.newAttempt()
	input := ref(t, domain.AttemptInputPath(id))
	base := commitFrom("another base commit")
	r.do(withBinding(domain.AttemptScheduled{AttemptID: id, Role: domain.RolePlanner, BaseCommit: base, Input: input}))
	a := attemptOf(t, r.state, id)
	if a.BaseCommit != base || a.Input != input {
		t.Errorf("the Attempt has the base commit %q and the input %+v", a.BaseCommit, a.Input)
	}
	if !slices.Contains(r.state.Artifacts, input) || !slices.Contains(r.state.Artifacts, bindingRef(id)) {
		t.Errorf("the input or the binding is not registered: %v", r.state.Artifacts)
	}
	// An Attempt without an input has none.
	second := r.schedule(domain.RoleCoordinator, 0, "")
	if a := attemptOf(t, r.state, second); !a.Input.IsZero() || a.BaseCommit != testBase {
		t.Errorf("the second Attempt has the base commit %q and the input %+v", a.BaseCommit, a.Input)
	}
}

// R-RUN-12: a session belongs to one role, and two Attempts never run in it at
// once.
func TestApplyAttemptScheduledSessionRules(t *testing.T) {
	shared := func(p *domain.AttemptScheduled) { p.SessionID = session1 }
	scheduled := func(t *testing.T, r *run, role domain.Role, session domain.SessionID) domain.AttemptScheduled {
		t.Helper()
		return withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: role, SessionID: session})
	}
	active := []struct {
		name  string
		reach func(t *testing.T) *run
	}{
		{"Scheduled", func(t *testing.T) *run {
			r := reachRun(t, domain.RunStatePlanning)
			r.scheduleWith(domain.RolePlanner, 0, "", shared)
			return r
		}},
		{"Running", func(t *testing.T) *run {
			r := reachRun(t, domain.RunStatePlanning)
			r.do(domain.AttemptStarted{AttemptID: r.scheduleWith(domain.RolePlanner, 0, "", shared)})
			return r
		}},
		{"WaitingForUser", func(t *testing.T) *run {
			r := reachRun(t, domain.RunStatePlanning)
			id := r.scheduleWith(domain.RolePlanner, 0, "", shared)
			r.do(domain.AttemptStarted{AttemptID: id}).do(domain.AttemptAwaitingInput{AttemptID: id, RequestID: r.newRequest()})
			return r
		}},
		{"Unknown", func(t *testing.T) *run {
			r := reachRun(t, domain.RunStatePlanning)
			id := r.scheduleWith(domain.RolePlanner, 0, "", shared)
			r.do(domain.AttemptStarted{AttemptID: id}).do(domain.AttemptOutcomeUnknown{AttemptID: id})
			return r
		}},
	}
	for _, tt := range active {
		t.Run("refused while the Attempt that holds the session is "+tt.name, func(t *testing.T) {
			r := tt.reach(t)
			err := r.reject(scheduled(t, r, domain.RolePlanner, session1), inv)
			if !strings.Contains(err.Error(), "session") {
				t.Errorf("the rejection does not name the session: %v", err)
			}
			// Another session is fine, and so is no session at all.
			r.do(scheduled(t, r, domain.RolePlanner, "another-session"))
			r.do(scheduled(t, r, domain.RolePlanner, ""))
		})
	}

	ended := []struct {
		name string
		end  func(r *run, id domain.AttemptID)
	}{
		{"Finished", func(r *run, id domain.AttemptID) { r.finish(id) }},
		{"Failed", func(r *run, id domain.AttemptID) { r.fail(id) }},
		{"TimedOut", func(r *run, id domain.AttemptID) {
			r.do(domain.AttemptStarted{AttemptID: id}).do(domain.AttemptTimedOut{AttemptID: id})
		}},
		{"Cancelled", func(r *run, id domain.AttemptID) {
			r.do(domain.AttemptStarted{AttemptID: id}).do(domain.AttemptCancelled{AttemptID: id})
		}},
		{"Abandoned", func(r *run, id domain.AttemptID) {
			r.do(domain.AttemptAbandoned{AttemptID: id, Reason: domain.AbandonReasonLaunchNotOccurred})
		}},
	}
	for _, tt := range ended {
		t.Run("allowed again for the same role once the Attempt is "+tt.name, func(t *testing.T) {
			r := reachRun(t, domain.RunStatePlanning)
			tt.end(r, r.scheduleWith(domain.RolePlanner, 0, "", shared))
			// A later Turn of the session continues it with an Attempt of the same
			// role; a second Attempt in it, while that one runs, is refused again.
			again := r.scheduleWith(domain.RolePlanner, 0, "", shared)
			r.reject(scheduled(t, r, domain.RolePlanner, session1), inv)
			if got := attemptOf(t, r.state, again).SessionID; got != session1 {
				t.Errorf("the second Attempt has the session %q", got)
			}
		})
		t.Run("never for another role, even once the Attempt is "+tt.name, func(t *testing.T) {
			// Each target is a state in which the only rule that can refuse the
			// Attempt is the one of the session.
			for _, target := range []struct {
				name     string
				reach    func(t *testing.T) *run
				role     domain.Role
				revision int
				phase    domain.PhaseID
			}{
				{"a coordinator", func(t *testing.T) *run { return reachRun(t, domain.RunStatePlanning) }, domain.RoleCoordinator, 0, ""},
				{"the final evaluator", func(t *testing.T) *run { return reachRun(t, domain.RunStateFinalEvaluation) }, domain.RoleEvaluator, 0, ""},
				{"a phase reviewer", func(t *testing.T) *run { return reachPhase(t, domain.PhaseStateEvaluating) }, domain.RoleEvaluator, 1, phase1},
				{"an implementer", func(t *testing.T) *run { return reachPhase(t, domain.PhaseStateReady) }, domain.RoleImplementer, 1, phase1},
			} {
				r := target.reach(t)
				tt.end(r, r.scheduleWith(domain.RolePlanner, 0, "", shared))
				p := withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: target.role, Revision: target.revision, PhaseID: target.phase, SessionID: session1})
				err := r.reject(p, inv)
				if !strings.Contains(err.Error(), "session "+string(session1)) || !strings.Contains(err.Error(), "planner") {
					t.Errorf("%s: the rejection does not name the session and its role: %v", target.name, err)
				}
				// Without the session the same Attempt is scheduled.
				p.SessionID = ""
				r.do(p)
			}
		})
	}

	t.Run("an Evaluator never reuses the session of an Implementer", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateRunning)
		impl := r.lastAttempt()
		r.finish(impl)
		r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: impl})
		r.do(domain.PhaseEvaluationStarted{Revision: 1, PhaseID: phase1})
		session := attemptOf(t, r.state, impl).SessionID
		reuse := withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleEvaluator, Revision: 1, PhaseID: phase1, SessionID: session})
		err := r.reject(reuse, inv)
		if !strings.Contains(err.Error(), "implementer") {
			t.Errorf("the rejection does not name the role of the session: %v", err)
		}
		r.do(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleEvaluator, Revision: 1, PhaseID: phase1, SessionID: "evaluator-session"}))
	})

	t.Run("the table check comes first", func(t *testing.T) {
		// An Implementer Attempt for a Phase that is not Ready is an illegal
		// transition, whatever its session.
		r := reachPhase(t, domain.PhaseStatePending)
		r.reject(withBinding(domain.AttemptScheduled{AttemptID: r.newAttempt(), Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1, SessionID: session1}), ill)
	})
}

// phasesInIntegration returns a run in which phase-01 and phase-02 are both
// Verifying, each with a finished Implementer Attempt, and returns the two
// Attempts. Neither Phase depends on the other for the reducer.
func phasesVerifying(t *testing.T) (*run, domain.AttemptID, domain.AttemptID) {
	t.Helper()
	r := reachRun(t, domain.RunStateExecuting)
	var ids [2]domain.AttemptID
	for i, ph := range []domain.PhaseID{phase1, phase2} {
		r.do(domain.PhaseReady{Revision: 1, PhaseID: ph})
		ids[i] = r.implement(ph)
		r.finish(ids[i])
		r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: ph, AttemptID: ids[i]})
	}
	return r, ids[0], ids[1]
}

func TestApplyPhaseIntegrationQueuedRecordsTheCandidate(t *testing.T) {
	t.Run("the candidate of the latest Implementer Attempt", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateVerifying)
		id := r.implementerOf(phase1)
		p := r.queued(phase1)
		r.do(p)
		ph := phaseOf(t, r.state, phase1)
		want := Candidate{AttemptID: id, Commit: candidateOf(id), Tree: treeOf(id), Base: testBase}
		if ph.State != domain.PhaseStateIntegrationPending || ph.Candidate != want || ph.Integration != (IntegrationIntent{}) {
			t.Errorf("the Phase is %s with the candidate %+v and the intent %+v, want %+v", ph.State, ph.Candidate, ph.Integration, want)
		}
		for _, ev := range p.Evidence {
			if !slices.Contains(r.state.Artifacts, ev) {
				t.Errorf("the evidence %s is not registered", ev.Path)
			}
		}
	})
	t.Run("the base commit is the one of the Attempt, not the head", func(t *testing.T) {
		r, first, second := phasesVerifying(t)
		r.do(r.queued(phase1))
		r.do(r.intent(phase1))
		r.do(r.accepted(phase1))
		if r.head() == testBase {
			t.Fatal("the head did not move")
		}
		// phase-02's Attempt started from the old base; its candidate keeps it.
		r.do(r.queued(phase2))
		if got := phaseOf(t, r.state, phase2).Candidate.Base; got != testBase {
			t.Errorf("the candidate of phase-02 has the base %q, want the base %q of its Attempt", got, testBase)
		}
		_, _ = first, second
	})
	t.Run("an Attempt that is not finished", func(t *testing.T) {
		// A Phase can be Verifying only with a Finished Attempt; reconciliation can
		// also lead a Phase here, so the Attempt is checked again.
		r := reachPhase(t, domain.PhaseStateRecoveryRequired) // the Implementer Attempt is Scheduled
		r.do(domain.PhaseReconciled{Revision: 1, PhaseID: phase1, To: domain.PhaseStateVerifying})
		r.reject(r.queued(phase1), inv)
	})
	t.Run("an Attempt of another role", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateEvaluating)
		eval := r.schedule(domain.RoleEvaluator, 1, phase1)
		r.finish(eval)
		p := r.queued(phase1)
		p.AttemptID, p.Candidate, p.Tree = eval, candidateOf(eval), treeOf(eval)
		p.Evidence = queuedPayload(t, phase1, eval).Evidence
		r.reject(p, inv)
		// The Evaluator Attempt of the phase review does not count as the latest
		// Implementer Attempt: the queue names the Implementer.
		r.do(r.queued(phase1))
	})
	t.Run("an Attempt that is not the latest of the Phase", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateVerifying)
		first := r.implementerOf(phase1)
		r.do(domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseChecksFailed})
		r.do(domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
		second := r.implement(phase1)
		r.finish(second)
		r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: second})
		stale := queuedPayload(t, phase1, first)
		err := r.reject(stale, inv)
		if !strings.Contains(err.Error(), "latest") {
			t.Errorf("the rejection does not say that the Attempt is not the latest: %v", err)
		}
		r.do(r.queued(phase1))
		if got := phaseOf(t, r.state, phase1).Candidate.AttemptID; got != second {
			t.Errorf("the candidate is the one of %s, want %s", got, second)
		}
	})
	t.Run("an Attempt of another Phase", func(t *testing.T) {
		r, _, second := phasesVerifying(t)
		wrong := queuedPayload(t, phase1, second)
		r.reject(wrong, inv)
	})
	t.Run("an unknown Attempt", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateVerifying)
		r.reject(queuedPayload(t, phase1, attemptID(70)), inv)
	})
	t.Run("a Phase that is not Verifying or Evaluating is an illegal transition", func(t *testing.T) {
		for _, state := range []domain.PhaseState{domain.PhaseStateRunning, domain.PhaseStateIntegrationPending, domain.PhaseStateAccepted} {
			r := reachPhase(t, state)
			r.reject(r.queued(phase1), ill)
		}
	})
	t.Run("a second candidate replaces the first and drops its intent", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateIntegrating)
		first := r.implementerOf(phase1)
		r.do(domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseIntegrationConflict})
		r.do(domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
		second := r.implement(phase1)
		r.finish(second)
		r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: second})
		if got := phaseOf(t, r.state, phase1); got.Candidate.AttemptID != first || got.Integration == (IntegrationIntent{}) {
			t.Fatalf("the Phase lost the record of the first candidate early: %+v", got)
		}
		r.do(r.queued(phase1))
		if got := phaseOf(t, r.state, phase1); got.Candidate.AttemptID != second || got.Integration != (IntegrationIntent{}) {
			t.Errorf("the candidate is %+v and the intent %+v after the second candidate", got.Candidate, got.Integration)
		}
	})
}

func TestApplyPhaseIntegrationStartedRecordsTheIntent(t *testing.T) {
	t.Run("the intent names the head and the target", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateIntegrationPending)
		p := r.intent(phase1)
		r.do(p)
		ph := phaseOf(t, r.state, phase1)
		want := IntegrationIntent{Candidate: p.Candidate, Expected: testBase, Target: p.Target}
		if ph.State != domain.PhaseStateIntegrating || ph.Integration != want {
			t.Errorf("the Phase is %s with the intent %+v, want %+v", ph.State, ph.Integration, want)
		}
		if got := r.state.Run.IntegrationHead; got != testBase {
			t.Errorf("recording the intent moved the head to %q", got)
		}
	})
	t.Run("a candidate that is not the Phase's", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateIntegrationPending)
		p := r.intent(phase1)
		p.Candidate = commitFrom("some other commit")
		err := r.reject(p, inv)
		if !strings.Contains(err.Error(), "candidate") {
			t.Errorf("the rejection does not name the candidate: %v", err)
		}
	})
	t.Run("an expected commit that is not the head", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateIntegrationPending)
		p := r.intent(phase1)
		p.Expected = commitFrom("not the head")
		err := r.reject(p, inv)
		if !strings.Contains(err.Error(), "integration head") {
			t.Errorf("the rejection does not name the head: %v", err)
		}
	})
	t.Run("an expected commit that the head left behind", func(t *testing.T) {
		r, _, _ := phasesVerifying(t)
		r.do(r.queued(phase1))
		r.do(r.queued(phase2))
		stale := r.intent(phase2) // expects the base commit
		r.do(r.intent(phase1))
		r.do(r.accepted(phase1)) // the head moves
		r.reject(stale, inv)
		fresh := r.intent(phase2)
		if fresh.Expected != r.state.Run.IntegrationHead || fresh.Expected == stale.Expected {
			t.Fatalf("the fresh intent expects %q, the head is %q", fresh.Expected, r.state.Run.IntegrationHead)
		}
		r.do(fresh)
	})
	t.Run("a Phase without a candidate", func(t *testing.T) {
		// Reconciliation can lead a Phase to IntegrationPending without one.
		r := reachPhase(t, domain.PhaseStateRecoveryRequired)
		r.do(domain.PhaseReconciled{Revision: 1, PhaseID: phase1, To: domain.PhaseStateIntegrationPending})
		r.reject(r.intent(phase1), inv)
	})
	t.Run("a Phase that is not IntegrationPending is an illegal transition", func(t *testing.T) {
		for _, state := range []domain.PhaseState{domain.PhaseStateVerifying, domain.PhaseStateIntegrating, domain.PhaseStateAccepted} {
			r := reachPhase(t, state)
			r.reject(r.intent(phase1), ill)
		}
	})
}

func TestApplyPhaseAcceptedMovesTheHeadForward(t *testing.T) {
	t.Run("the head moves to the integration commit and the integration is recorded", func(t *testing.T) {
		r, first, second := phasesVerifying(t)
		heads := []domain.CommitID{r.head()}
		for i, ph := range []domain.PhaseID{phase1, phase2} {
			r.do(r.queued(ph))
			r.do(r.intent(ph))
			p := r.accepted(ph)
			r.do(p)
			heads = append(heads, p.IntegrationCommit)
			run := r.state.Run
			if run.IntegrationHead != p.IntegrationCommit || len(run.Integrations) != i+1 {
				t.Fatalf("after %s the head is %q and the Run has %d integrations", ph, run.IntegrationHead, len(run.Integrations))
			}
			want := Integration{Seq: r.state.LastSeq, Revision: 1, PhaseID: ph, AttemptID: []domain.AttemptID{first, second}[i], Commit: p.IntegrationCommit, At: timeAt(r.state.LastSeq)}
			if run.Integrations[i] != want {
				t.Errorf("integration %d is %+v, want %+v", i, run.Integrations[i], want)
			}
			if got := phaseOf(t, r.state, ph); got.IntegrationCommit != p.IntegrationCommit || got.State != domain.PhaseStateAccepted {
				t.Errorf("the Phase is %+v", got)
			}
		}
		// The head moved forward through three distinct commits, in order.
		if heads[0] == heads[1] || heads[1] == heads[2] || heads[0] == heads[2] {
			t.Errorf("the heads are %v", heads)
		}
		if r.state.Run.BaseCommit != testBase {
			t.Errorf("the base commit changed to %q", r.state.Run.BaseCommit)
		}
	})
	t.Run("an integration commit that is not the target", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateIntegrating)
		p := r.accepted(phase1)
		p.IntegrationCommit = commitFrom("observed something else")
		err := r.reject(p, inv)
		if !strings.Contains(err.Error(), "target") {
			t.Errorf("the rejection does not name the target: %v", err)
		}
		if got := r.state.Run.IntegrationHead; got != testBase {
			t.Errorf("a rejected acceptance moved the head to %q", got)
		}
		r.do(r.accepted(phase1))
	})
	t.Run("the head is the commit before the integration commit", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateIntegrating)
		p := r.accepted(phase1)
		p.IntegrationCommit = testBase // the head: an update that moved nothing
		r.reject(p, inv)
	})
	t.Run("an Attempt that is not the candidate's", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateIntegrating)
		first := r.implementerOf(phase1)
		// A second Finished Implementer Attempt of the Phase, which is not the candidate's.
		r.do(domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseIntegrationConflict})
		r.do(domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
		second := r.implement(phase1)
		r.finish(second)
		r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: second})
		r.do(r.queued(phase1))
		r.do(r.intent(phase1))
		wrong := r.accepted(phase1)
		wrong.AttemptID = first
		err := r.reject(wrong, inv)
		if !strings.Contains(err.Error(), "candidate") {
			t.Errorf("the rejection does not name the candidate: %v", err)
		}
		r.do(r.accepted(phase1))
	})
	t.Run("a Phase without an intent", func(t *testing.T) {
		// Reconciliation can lead a Phase to Integrating without one.
		r := reachPhase(t, domain.PhaseStateVerifying)
		r.do(domain.PhaseSuspended{Revision: 1, PhaseID: phase1, To: domain.PhaseStateRecoveryRequired, ResumeState: domain.PhaseStateVerifying})
		r.do(domain.PhaseReconciled{Revision: 1, PhaseID: phase1, To: domain.PhaseStateIntegrating})
		err := r.reject(r.accepted(phase1), inv)
		if !strings.Contains(err.Error(), "intent") {
			t.Errorf("the rejection does not name the intent: %v", err)
		}
	})
	t.Run("the head moved since the intent", func(t *testing.T) {
		// Both Phases recorded an intent from the base commit; the first acceptance
		// moves the head, and the second no longer matches the expected commit.
		r, _, _ := phasesVerifying(t)
		r.do(r.queued(phase1))
		r.do(r.queued(phase2))
		r.do(r.intent(phase1))
		r.do(r.intent(phase2))
		r.do(r.accepted(phase1))
		err := r.reject(r.accepted(phase2), inv)
		if !strings.Contains(err.Error(), "expected") {
			t.Errorf("the rejection does not name the expected commit: %v", err)
		}
		if got := len(r.state.Run.Integrations); got != 1 {
			t.Errorf("%d integrations, want 1", got)
		}
	})
	t.Run("a Phase that is not Integrating is an illegal transition", func(t *testing.T) {
		for _, state := range []domain.PhaseState{domain.PhaseStateIntegrationPending, domain.PhaseStateVerifying, domain.PhaseStateAccepted} {
			r := reachPhase(t, state)
			r.reject(r.accepted(phase1), ill)
		}
	})
	t.Run("the head never moves back", func(t *testing.T) {
		r, _, _ := phasesVerifying(t)
		var seen []domain.CommitID
		for _, ph := range []domain.PhaseID{phase1, phase2} {
			r.integrate(ph)
			if h := r.head(); slices.Contains(seen, h) {
				t.Errorf("the head %q was the head before", h)
			} else {
				seen = append(seen, h)
			}
		}
		// A recorded integration is never undone by a later event.
		for _, p := range []domain.Payload{
			domain.PhaseSuperseded{Revision: 1, PhaseID: phase1},
		} {
			before := r.state.Run.IntegrationHead
			r.do(p)
			if r.state.Run.IntegrationHead != before || len(r.state.Run.Integrations) != 2 {
				t.Errorf("%s changed the integration record", p.EventType())
			}
		}
	})
}

func TestApplyFinalVerificationAndCompletionNameTheHead(t *testing.T) {
	t.Run("FinalVerificationStarted at the head", func(t *testing.T) {
		r, _, _ := phasesVerifying(t)
		r.integrate(phase1)
		r.integrate(phase2)
		head := r.head()
		r.reject(domain.FinalVerificationStarted{Commit: testBase}, inv)                  // the base, which is behind
		r.reject(domain.FinalVerificationStarted{Commit: candidateOf(attemptID(2))}, inv) // a candidate that was integrated
		r.reject(domain.FinalVerificationStarted{Commit: commitFrom("unrelated")}, inv)
		r.do(domain.FinalVerificationStarted{Commit: head})
		if r.state.Run.State != domain.RunStateFinalVerification {
			t.Errorf("the Run is %s", r.state.Run.State)
		}
		if got := r.state.Run.IntegrationHead; got != head {
			t.Errorf("final verification moved the head to %q", got)
		}
	})
	t.Run("RunCompleted at the head", func(t *testing.T) {
		r, _, _ := phasesVerifying(t)
		r.integrate(phase1)
		r.integrate(phase2)
		r.do(r.finalStarted())
		r.reject(domain.RunCompleted{IntegrationCommit: testBase, Evidence: []domain.ArtifactRef{}}, inv)
		r.reject(domain.RunCompleted{IntegrationCommit: commitFrom("unrelated"), Evidence: []domain.ArtifactRef{}}, inv)
		evidence := []domain.ArtifactRef{ref(t, domain.CheckEvidencePath(domain.FinalCheckDir(1, "unit-tests")))}
		r.do(domain.RunCompleted{IntegrationCommit: r.head(), Evidence: evidence})
		if r.state.Run.State != domain.RunStateCompleted || !slices.Contains(r.state.Artifacts, evidence[0]) {
			t.Errorf("the Run is %s and the evidence is registered: %v", r.state.Run.State, slices.Contains(r.state.Artifacts, evidence[0]))
		}
	})
	t.Run("RunCompleted after the final evaluation names the head too", func(t *testing.T) {
		r := reachRun(t, domain.RunStateFinalEvaluation)
		r.reject(domain.RunCompleted{IntegrationCommit: commitFrom("unrelated"), Evidence: []domain.ArtifactRef{}}, inv)
		r.do(r.completed())
	})
	t.Run("the commit is checked after the table", func(t *testing.T) {
		// RunCompleted from Executing is an illegal transition even at the wrong commit.
		r := reachRun(t, domain.RunStateExecuting)
		r.reject(domain.RunCompleted{IntegrationCommit: commitFrom("unrelated"), Evidence: []domain.ArtifactRef{}}, ill)
		r.reject(domain.RunCompleted{IntegrationCommit: r.head(), Evidence: []domain.ArtifactRef{}}, ill)
	})
	t.Run("a rejected commit leaves the state as it was", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		before := canon(t, r.state)
		r.reject(domain.FinalVerificationStarted{Commit: commitFrom("unrelated")}, inv)
		if after := canon(t, r.state); !bytes.Equal(before, after) {
			t.Error("a rejected FinalVerificationStarted changed the state")
		}
	})
}

// The evidence that RunSuspended, PhaseRecovering and the other payloads carry is
// registered as artifacts, and two references to one path must agree.
func TestApplyEvidenceReferencesAreRegistered(t *testing.T) {
	t.Run("RunSuspended", func(t *testing.T) {
		r := reachRun(t, domain.RunStateCreated)
		ev := ref(t, domain.CheckEvidencePath(domain.BaselineCheckDir(1, "unit-tests")))
		p := domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonBaselineFailed, ResumeState: domain.RunStateCreated,
			Evidence: []domain.ArtifactRef{ev}}
		r.do(p)
		if !slices.Contains(r.state.Artifacts, ev) {
			t.Errorf("the evidence %s is not registered", ev.Path)
		}
		// The same path with other content is refused, the same reference accepted.
		r.do(domain.RunResumed{To: domain.RunStateCreated})
		other := domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonBaselineFailed, ResumeState: domain.RunStateCreated,
			Evidence: []domain.ArtifactRef{refWith(t, ev.Path, "another run of the check")}}
		r.reject(other, inv)
		r.do(p)
		if got := countRef(r.state.Artifacts, ev); got != 1 {
			t.Errorf("the evidence is listed %d times", got)
		}
	})
	t.Run("PhaseRecovering", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateVerifying)
		id := r.implementerOf(phase1)
		evidence := []domain.ArtifactRef{
			ref(t, domain.ScopeReportPath(id, 1)),
			ref(t, domain.CheckEvidencePath(domain.CandidateCheckDir(id, 1, "unit-tests"))),
		}
		r.do(domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseScopeViolation, Detail: "internal/x.go is out of scope", Evidence: evidence})
		for _, ev := range evidence {
			if !slices.Contains(r.state.Artifacts, ev) {
				t.Errorf("the evidence %s is not registered", ev.Path)
			}
		}
	})
	t.Run("PhaseRecovering with the setup of the verification worktree", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateVerifying)
		id := r.implementerOf(phase1)
		setup := ref(t, domain.CheckEvidencePath(domain.CandidateSetupDir(id, 1, "deps")))
		r.do(domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseChecksFailed,
			Detail: "the setup of the verification worktree failed", Evidence: []domain.ArtifactRef{setup}})
		if !slices.Contains(r.state.Artifacts, setup) {
			t.Errorf("the setup evidence %s is not registered", setup.Path)
		}
	})
	t.Run("PhaseIntegrationQueued with the setup of the verification worktree", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateVerifying)
		id := r.implementerOf(phase1)
		p := r.queued(phase1)
		setup := ref(t, domain.CheckEvidencePath(domain.CandidateSetupDir(id, 1, "deps")))
		p.Evidence = append([]domain.ArtifactRef{setup}, p.Evidence...)
		r.do(p)
		for _, ev := range p.Evidence {
			if !slices.Contains(r.state.Artifacts, ev) {
				t.Errorf("the evidence %s is not registered", ev.Path)
			}
		}
	})
	t.Run("AttemptScheduled", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateReady)
		id := r.newAttempt()
		worktree := domain.PhaseWorktree(1, phase1)
		deps := ref(t, domain.CheckEvidencePath(domain.SetupDir(worktree, 1, "deps")))
		build := ref(t, domain.CheckEvidencePath(domain.SetupDir(worktree, 1, "build")))
		input := ref(t, domain.AttemptInputPath(id))
		p := withBinding(domain.AttemptScheduled{AttemptID: id, Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1,
			SessionID: sessionOf(id), Input: input, Evidence: []domain.ArtifactRef{deps, build}})
		before := len(r.state.Artifacts)
		r.do(p)
		// The references are registered in the order of ArtifactRefs: the binding, the
		// input and then the evidence.
		want := []domain.ArtifactRef{p.Binding, input, deps, build}
		if got := r.state.Artifacts[before:]; !slices.Equal(got, want) {
			t.Errorf("registered %v, want %v", got, want)
		}
		// The evidence of an earlier Attempt of the same worktree is shared when the
		// content agrees, and a path with other content is refused.
		other := r.newAttempt()
		again := withBinding(domain.AttemptScheduled{AttemptID: other, Role: domain.RoleCoordinator, SessionID: sessionOf(other),
			Evidence: []domain.ArtifactRef{refWith(t, deps.Path, "another run of the setup command")}})
		r.reject(again, inv)
		again.Evidence = []domain.ArtifactRef{deps}
		r.do(again)
		if got := countRef(r.state.Artifacts, deps); got != 1 {
			t.Errorf("the setup evidence is listed %d times", got)
		}
	})
}
