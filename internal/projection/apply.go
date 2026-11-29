package projection

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/fsm"
)

// ErrInvalidEvent is matched, under errors.Is, by the error of an event that
// breaks a rule that depends on the state or on the event itself rather than
// on the transition tables: a wrong sequence number or Run ID, an unknown
// Attempt, Phase or revision, an event after the Run ended, a payload that
// does not validate, a limit that does not match, and so on. A transition
// that the tables do not list matches fsm.ErrIllegalTransition instead; the
// two classes are disjoint.
var ErrInvalidEvent = errors.New("event is not valid in the current state")

// ApplyError is the error of Apply and Replay for a rejected event. Seq and
// Type identify the offending record; Err is the reason and matches
// ErrInvalidEvent or fsm.ErrIllegalTransition under errors.Is.
type ApplyError struct {
	Seq  uint64
	Type domain.EventType
	Err  error
}

// Error implements the error interface.
func (e *ApplyError) Error() string {
	return fmt.Sprintf("projection: event %d (%s) rejected: %v", e.Seq, e.Type, e.Err)
}

// Unwrap returns the reason.
func (e *ApplyError) Unwrap() error { return e.Err }

// invalid returns an error that wraps ErrInvalidEvent.
func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidEvent, fmt.Sprintf(format, args...))
}

// Apply returns the state that follows s when the committed event e is
// applied. It never modifies s: it works on a deep copy and, for an event that
// is illegal or invalid, returns s itself with an *ApplyError. The success
// result shares no memory with s.
//
// The checks run in a fixed order, which decides the class of the error when
// an event breaks more than one rule: (1) the event itself and the global
// rules (a value payload that validates, the Run ID, the sequence number, no
// event after the Run ended, RunCreated only first, ManifestFrozen only
// second), then, per event type, (2) the entity whose machine the event moves
// (the Attempt of an Attempt event, the revision and the Phase of a Phase
// event; for AttemptScheduled the new ID, the Run state, the revision and the
// Phase), (3) the transition tables of package fsm, and (4) the rules that
// relate the payload to the state, including the Attempts that an event cites
// as evidence (the planner Attempt of PlanGenerated, the failed Evaluator
// Attempt of a retry, the Implementer Attempt of PhaseVerificationStarted and
// PhaseAccepted), the cause or reason that names the source state, and the
// resume state. Classes (1), (2) and (4) yield ErrInvalidEvent; (3) yields
// fsm.ErrIllegalTransition. So an unknown cited Attempt in a state that the
// tables do not allow is an illegal transition, not an invalid event.
//
// The rules of the workspace pipeline (M1b) are class (4), so they come after
// the table check:
//
//   - RunPrepared records the base commit, which is the first integration head;
//   - AttemptScheduled stores the base commit and the input, and refuses a session
//     that another Attempt uses while it is Scheduled, Running, WaitingForUser or
//     Unknown, or that an Attempt of another role used (R-RUN-12);
//   - PhaseIntegrationQueued names the latest Implementer Attempt of the Phase,
//     which must be Finished, and records the candidate with the base commit of
//     that Attempt, replacing the integration intent of an earlier candidate;
//   - PhaseIntegrationStarted names the candidate of the Phase and an expected
//     commit that is the integration head, and records the intent (R-INT-09);
//   - PhaseAccepted names the Attempt of the candidate and an integration commit
//     that is the target of the intent, while the integration head is still the
//     expected commit; it then moves the head and records the integration, so
//     the head only moves forward through a recorded intent (R-INT-10);
//   - FinalVerificationStarted and RunCompleted name the integration head;
//   - FinalVerificationStarted also enforces the condition of row run-11 and
//     invariant 7 (R-FSM-05): every Phase of the current revision is Accepted or
//     Superseded, no Attempt is Scheduled, Running, WaitingForUser or Unknown, and
//     no Phase is Integrating. The driver of the engine keeps the same rule, but
//     the reducer does not trust it: a journal that breaks the rule is refused on
//     replay, and a Run never reaches Completed without its Phases accepted.
//
// The verification intervals of the projection follow the machines: a Phase
// that enters Verifying opens one and a Phase that leaves it closes it, and the
// Run does the same for FinalVerification. A Phase is not charged while the Run
// is suspended (SPEC §11.2): RunSuspended closes the open interval of every
// Phase, a Phase that enters Verifying while the Run is suspended opens none, and
// RunResumed opens a new one for every Phase that is still Verifying when the Run
// is no longer suspended. RunCancelled closes them too. So a Phase has an open
// interval if and only if it is Verifying and the Run is neither suspended nor
// cancelled. A RunSuspended can end the interval of a Phase before its own time: its
// verificationStopped member names the Phases whose verification job ended earlier
// without a verdict, and the interval of each closes at the time that the member gives,
// which lies between the start of the interval and the time of the event.
//
// Apply reads no clock: every timestamp of the new state is e.Time.
func Apply(s State, e domain.Event) (State, error) {
	next := s.Clone()
	if err := next.apply(e); err != nil {
		return s, &ApplyError{Seq: e.Seq, Type: e.Type, Err: err}
	}
	return next, nil
}

// apply applies e to s in place. When it fails, s may have been changed
// partially and must be discarded.
func (s *State) apply(e domain.Event) error {
	if err := checkEvent(e); err != nil {
		return err
	}
	if s.LastSeq == 0 {
		return s.start(e)
	}
	switch {
	case e.RunID != s.RunID:
		return invalid("the event belongs to run %s, this is run %s", e.RunID, s.RunID)
	case e.Seq != s.LastSeq+1:
		return invalid("sequence number %d, want %d", e.Seq, s.LastSeq+1)
	case s.Run.State.Terminal():
		return invalid("the Run is %s and accepts no further event", s.Run.State)
	case e.Type == domain.EventRunCreated:
		return invalid("RunCreated is the first event of a Run and cannot be applied again")
	case e.Seq == 2 && e.Type != domain.EventManifestFrozen:
		return invalid("the second event of a Run is ManifestFrozen, not %s", e.Type)
	case e.Type == domain.EventManifestFrozen && e.Seq != 2:
		return invalid("ManifestFrozen is the second event of a Run, not event %d", e.Seq)
	}

	var err error
	switch p := e.Payload.(type) {
	case domain.ManifestFrozen:
		err = s.manifestFrozen(p)
	case domain.PolicyAmended:
		err = s.policyAmended(e, p)
	case domain.AttemptScheduled:
		err = s.attemptScheduled(e, p)

	case domain.RunPrepared:
		if err = s.moveRun(e, domain.RunStateStrategySelection); err == nil {
			s.Run.BaseCommit, s.Run.IntegrationHead = p.BaseCommit, p.BaseCommit
		}
	case domain.StrategySelected:
		err = s.moveRun(e, domain.RunStatePlanning)
	case domain.PlanGenerated:
		err = s.planGenerated(e, p)
	case domain.PlanValidationFailed:
		if err = s.moveRun(e, domain.RunStatePlanning); err == nil {
			s.Run.PendingPlan = domain.ArtifactRef{}
		}
	case domain.PlanApprovalRequested:
		if err = s.moveRun(e, domain.RunStateWaitingApproval); err == nil && p.Artifact != s.Run.PendingPlan {
			err = invalid("the approval is requested for %s, but the plan under validation is %s", p.Artifact.Path, s.Run.PendingPlan.Path)
		}
	case domain.PlanAccepted:
		err = s.planAccepted(e, p)
	case domain.PlanChangesRequested:
		if err = s.moveRun(e, domain.RunStatePlanning); err == nil {
			s.Run.PendingPlan = domain.ArtifactRef{}
			s.Run.ChangeRequestCount++
		}
	case domain.FinalVerificationStarted:
		if err = s.moveRun(e, domain.RunStateFinalVerification); err == nil {
			err = s.checkFinalVerification(p)
		}
	case domain.ReplanningStarted:
		err = s.replanningStarted(e, p)
	case domain.FinalEvaluationStarted:
		err = s.moveRun(e, domain.RunStateFinalEvaluation)
	case domain.RunCompleted:
		if err = s.moveRun(e, domain.RunStateCompleted); err == nil && p.IntegrationCommit != s.Run.IntegrationHead {
			err = invalid("the Run completes at %s, but the integration head is %s", p.IntegrationCommit, s.Run.IntegrationHead)
		}
	case domain.FinalEvaluationRetried:
		err = s.finalEvaluationRetried(e, p)
	case domain.RunSuspended:
		err = s.runSuspended(e, p)
	case domain.RunResumed:
		err = s.runResumed(e, p)
	case domain.RunCancelled:
		err = s.runCancelled(e, p)

	case domain.PhaseReady:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateReady, nil)
	case domain.PhaseVerificationStarted:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateVerifying, func(ph *Phase, _ domain.PhaseState) error {
			if n := len(ph.Attempts); n == 0 || ph.Attempts[n-1] != p.AttemptID {
				return invalid("attempt %s is not the latest Attempt of phase %s", p.AttemptID, ph.ID)
			}
			return s.requireAttempt(p.AttemptID, domain.RoleImplementer, domain.AttemptStateFinished)
		})
	case domain.PhaseRecovering:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateRecovering, func(ph *Phase, from domain.PhaseState) error {
			if p.Cause.Source() != from {
				return invalid("recovery cause %s applies to a Phase in %s, not in %s", p.Cause, p.Cause.Source(), from)
			}
			ph.RecoveryCause = p.Cause
			return nil
		})
	case domain.PhaseEvaluationStarted:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateEvaluating, nil)
	case domain.PhaseIntegrationQueued:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateIntegrationPending, func(ph *Phase, _ domain.PhaseState) error {
			return s.queueCandidate(ph, p)
		})
	case domain.PhaseEvaluationRetried:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateEvaluating, func(ph *Phase, _ domain.PhaseState) error {
			return s.requirePhaseAttempt(p.FailedAttemptID, p.Revision, ph.ID, domain.RoleEvaluator,
				domain.AttemptStateFailed, domain.AttemptStateTimedOut)
		})
	case domain.PhaseIntegrationStarted:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateIntegrating, func(ph *Phase, _ domain.PhaseState) error {
			return s.startIntegration(ph, p)
		})
	case domain.PhaseAccepted:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateAccepted, func(ph *Phase, _ domain.PhaseState) error {
			return s.acceptPhase(e, ph, p)
		})
	case domain.PhaseRetryAuthorized:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateReady, nil)
	case domain.PhaseFailed:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateFailed, nil)
	case domain.PhaseSuspended:
		err = s.phaseMove(e, p.Revision, p.PhaseID, p.To, func(ph *Phase, from domain.PhaseState) error {
			if p.ResumeState != from {
				return invalid("the resume state %s is not the state %s that phase %s leaves", p.ResumeState, from, ph.ID)
			}
			if p.To == domain.PhaseStateWaitingForUser {
				ph.ResumeState = p.ResumeState
			}
			return nil
		})
	case domain.PhaseResumed:
		err = s.phaseMove(e, p.Revision, p.PhaseID, p.To, nil)
	case domain.PhaseReconciled:
		err = s.phaseMove(e, p.Revision, p.PhaseID, p.To, nil)
	case domain.PhaseSuperseded:
		err = s.phaseMove(e, p.Revision, p.PhaseID, domain.PhaseStateSuperseded, nil)

	case domain.AttemptStarted:
		err = s.attemptMove(e, p.AttemptID, domain.AttemptStateRunning, func(a *Attempt, _ domain.AttemptState) error {
			if p.SessionID != "" {
				if a.SessionID != "" && a.SessionID != p.SessionID {
					return invalid("attempt %s runs in session %s, not in %s", a.ID, a.SessionID, p.SessionID)
				}
				a.SessionID = p.SessionID
			}
			a.StartedAt = e.Time
			return nil
		})
	case domain.AttemptAbandoned:
		err = s.attemptMove(e, p.AttemptID, domain.AttemptStateAbandoned, func(a *Attempt, from domain.AttemptState) error {
			if p.Reason.Source() != from {
				return invalid("abandon reason %s applies to an Attempt in %s, not in %s", p.Reason, p.Reason.Source(), from)
			}
			a.AbandonReason = p.Reason
			a.EndedAt = e.Time
			return nil
		})
	case domain.AttemptFinished:
		err = s.attemptMove(e, p.AttemptID, domain.AttemptStateFinished, func(a *Attempt, _ domain.AttemptState) error {
			a.Output = p.Output
			a.EndedAt = e.Time
			a.recordTurn(p.Turn, p.Usage)
			return nil
		})
	case domain.AttemptFailed:
		err = s.attemptMove(e, p.AttemptID, domain.AttemptStateFailed, func(a *Attempt, _ domain.AttemptState) error {
			a.Outcome = p.Outcome
			a.ErrorClass = p.ErrorClass
			a.Detail = p.Detail
			a.EndedAt = e.Time
			a.recordTurn(p.Turn, p.Usage)
			return nil
		})
	case domain.AttemptTimedOut:
		err = s.attemptMove(e, p.AttemptID, domain.AttemptStateTimedOut, func(a *Attempt, _ domain.AttemptState) error {
			a.EndedAt = e.Time
			a.recordTurn(p.Turn, p.Usage)
			return nil
		})
	case domain.AttemptCancelled:
		err = s.attemptMove(e, p.AttemptID, domain.AttemptStateCancelled, func(a *Attempt, _ domain.AttemptState) error {
			a.EndedAt = e.Time
			a.recordTurn(p.Turn, p.Usage)
			return nil
		})
	case domain.AttemptAwaitingInput:
		err = s.attemptMove(e, p.AttemptID, domain.AttemptStateWaitingForUser, func(a *Attempt, _ domain.AttemptState) error {
			a.RequestID = p.RequestID
			return nil
		})
	case domain.AttemptResumed:
		err = s.attemptMove(e, p.AttemptID, domain.AttemptStateRunning, nil)
	case domain.AttemptOutcomeUnknown:
		err = s.attemptMove(e, p.AttemptID, domain.AttemptStateUnknown, nil)
	case domain.AttemptReconciled:
		err = s.attemptMove(e, p.AttemptID, p.To, func(a *Attempt, _ domain.AttemptState) error {
			if p.To == domain.AttemptStateFinished {
				a.Output = p.Output
			}
			a.EndedAt = e.Time
			return nil
		})

	default:
		err = invalid("unsupported payload type %T for event type %s", e.Payload, e.Type)
	}
	if err != nil {
		return err
	}
	return s.commit(e)
}

// checkEvent checks what can be decided from the event alone: the schema
// version, a payload of the type that the event type names, a UTC time, and
// the validity of the payload (which includes the rules that the catalogue
// puts on every payload, such as an acyclic Phase graph in PlanAccepted).
func checkEvent(e domain.Event) error {
	switch {
	case e.SchemaVersion != domain.EventSchemaVersion:
		return invalid("schema version %d, want %d", e.SchemaVersion, domain.EventSchemaVersion)
	case e.Payload == nil:
		return invalid("%s event has no payload", e.Type)
	case reflect.TypeOf(e.Payload).Kind() == reflect.Pointer:
		// Checked before any method is called: the methods of a payload have
		// value receivers, so calling one on a nil pointer would panic.
		return invalid("the payload of a %s event is a %T; payloads are values", e.Type, e.Payload)
	case e.Payload.EventType() != e.Type:
		return invalid("a payload of event type %s in an event of type %s", e.Payload.EventType(), e.Type)
	case e.Time.IsZero():
		return invalid("the event time is not set")
	case e.Time.Location() != time.UTC:
		return invalid("the event time %s is not in UTC", e.Time.Format(time.RFC3339Nano))
	}
	if err := e.Payload.Validate(); err != nil {
		return fmt.Errorf("%w: %s payload: %w", ErrInvalidEvent, e.Type, err)
	}
	return nil
}

// start applies the first event of a Run to the empty State.
func (s *State) start(e domain.Event) error {
	p, ok := e.Payload.(domain.RunCreated)
	switch {
	case e.Seq != 1:
		return invalid("the first event of a Run has sequence number 1, not %d", e.Seq)
	case !ok:
		return invalid("the first event of a Run is RunCreated, not %s", e.Type)
	}
	if err := e.RunID.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidEvent, err)
	}
	*s = State{
		RunID: e.RunID,
		Run: Run{State: domain.RunStateCreated, Suspensions: []Suspension{}, Integrations: []Integration{},
			CreatedAt: e.Time, Task: p.Task},
		Amendments:    []Amendment{},
		Revisions:     []Revision{},
		Attempts:      []Attempt{},
		Verifications: []VerificationInterval{},
		Artifacts:     []domain.ArtifactRef{},
	}
	return s.commit(e)
}

// commit registers the artifact references of e, then records the sequence
// number and the time of e.
func (s *State) commit(e domain.Event) error {
	for _, ref := range e.Payload.ArtifactRefs() {
		if err := s.register(ref); err != nil {
			return err
		}
	}
	s.LastSeq = e.Seq
	s.Run.UpdatedAt = e.Time
	return nil
}

// register adds an artifact reference to s.Artifacts (R-PER-07). An identical
// reference that is already there is not added again; a known path with another
// size or hash is rejected, because finalized artifacts are immutable, and so
// is a path that the engine owns.
func (s *State) register(ref domain.ArtifactRef) error {
	if domain.IsReservedPath(ref.Path) {
		return invalid("%q is reserved for the engine and cannot be an artifact", ref.Path)
	}
	for _, known := range s.Artifacts {
		switch {
		case known.Path != ref.Path:
		case known == ref:
			return nil
		default:
			return invalid("artifact %q is already registered with size %d and sha256 %s, not with size %d and sha256 %s",
				ref.Path, known.Size, known.SHA256, ref.Size, ref.SHA256)
		}
	}
	s.Artifacts = append(s.Artifacts, ref)
	return nil
}

// ---------------------------------------------------------------------------
// Run
// ---------------------------------------------------------------------------

// resumeState returns the state that a RunResumed must return to: the
// ResumeState of the top Suspension, or the empty state when the Run is not
// suspended.
func (s *State) resumeState() domain.RunState {
	if n := len(s.Run.Suspensions); n > 0 {
		return s.Run.Suspensions[n-1].ResumeState
	}
	return ""
}

// moveRun moves the Run to the given state when the Run table allows it for
// the event, with the recorded resume state as the resume argument.
func (s *State) moveRun(e domain.Event, to domain.RunState) error {
	from := s.Run.State
	if _, err := fsm.CheckRun(from, to, e.Type, s.resumeState()); err != nil {
		return err
	}
	s.Run.State = to
	switch {
	case from != domain.RunStateFinalVerification && to == domain.RunStateFinalVerification:
		s.openVerification(0, "", e.Time)
	case from == domain.RunStateFinalVerification && to != domain.RunStateFinalVerification:
		s.closeVerification(0, "", e.Time)
	}
	return nil
}

func (s *State) manifestFrozen(p domain.ManifestFrozen) error {
	if s.Run.State != domain.RunStateCreated {
		return invalid("ManifestFrozen applies to a Run in Created, not in %s", s.Run.State)
	}
	s.Run.Manifest = p.Manifest
	s.Run.Policy = p.Policy
	s.Limits = p.Limits
	return nil
}

// policyAmended applies the changes of a user policy amendment in order. It is
// the only way in which the execution limits change after ManifestFrozen
// (R-CFG-01, SPEC §6.3). It requires a Blocked Run, and the previous value of
// every change must be the value in force at that point.
func (s *State) policyAmended(e domain.Event, p domain.PolicyAmended) error {
	if s.Run.State != domain.RunStateBlocked {
		return invalid("a policy amendment applies to a Blocked Run, not to one in %s", s.Run.State)
	}
	limits := s.Limits
	for i, c := range p.Changes {
		if have := limits.Value(c.Limit); c.Previous != have {
			return invalid("change %d: the previous value of %s is %q, but the limit is %q", i, c.Limit, c.Previous, have)
		}
		next, err := limits.With(c.Limit, c.New)
		if err != nil {
			return fmt.Errorf("%w: change %d: %w", ErrInvalidEvent, i, err)
		}
		limits = next
	}
	s.Limits = limits
	s.Amendments = append(s.Amendments, Amendment{Seq: e.Seq, Time: e.Time, Changes: slices.Clone(p.Changes)})
	return nil
}

func (s *State) planGenerated(e domain.Event, p domain.PlanGenerated) error {
	if err := s.moveRun(e, domain.RunStatePlanValidation); err != nil {
		return err
	}
	a := s.attempt(p.AttemptID)
	switch {
	case a == nil:
		return invalid("unknown attempt %s", p.AttemptID)
	case a.Role != domain.RolePlanner:
		return invalid("attempt %s is a %s Attempt, not a planner Attempt", a.ID, a.Role)
	case a.State != domain.AttemptStateFinished:
		return invalid("planner attempt %s is %s, not Finished", a.ID, a.State)
	case a.Output != p.Artifact:
		return invalid("planner attempt %s produced %s, not %s", a.ID, a.Output.Path, p.Artifact.Path)
	}
	s.Run.PendingPlan = p.Artifact
	return nil
}

func (s *State) planAccepted(e domain.Event, p domain.PlanAccepted) error {
	if err := s.moveRun(e, domain.RunStateExecuting); err != nil {
		return err
	}
	if p.Revision != s.Run.PlanRevision+1 {
		return invalid("plan revision %d, want %d", p.Revision, s.Run.PlanRevision+1)
	}
	phases := make([]Phase, len(p.Phases))
	for i, def := range p.Phases {
		phases[i] = Phase{
			ID:        def.ID,
			DependsOn: append([]domain.PhaseID{}, def.DependsOn...),
			State:     domain.PhaseStatePending,
			Attempts:  []domain.AttemptID{},
			UpdatedAt: e.Time,
		}
	}
	s.Revisions = append(s.Revisions, Revision{Number: p.Revision, Plan: p.Plan, AcceptedAt: e.Time, Phases: phases})
	s.Run.PlanRevision = p.Revision
	s.Run.PendingPlan = domain.ArtifactRef{}
	return nil
}

func (s *State) replanningStarted(e domain.Event, p domain.ReplanningStarted) error {
	from := s.Run.State
	if err := s.moveRun(e, domain.RunStatePlanning); err != nil {
		return err
	}
	if p.Cause.Source() != from {
		return invalid("replan cause %s applies to a Run in %s, not in %s", p.Cause, p.Cause.Source(), from)
	}
	s.Run.ReplanCount++
	return nil
}

func (s *State) finalEvaluationRetried(e domain.Event, p domain.FinalEvaluationRetried) error {
	if err := s.moveRun(e, domain.RunStateFinalEvaluation); err != nil {
		return err
	}
	a := s.attempt(p.FailedAttemptID)
	switch {
	case a == nil:
		return invalid("unknown attempt %s", p.FailedAttemptID)
	case a.Role != domain.RoleEvaluator || a.PhaseID != "":
		return invalid("attempt %s is not a Run-level evaluator Attempt", a.ID)
	case a.State != domain.AttemptStateFailed && a.State != domain.AttemptStateTimedOut:
		return invalid("evaluator attempt %s is %s, not Failed or TimedOut", a.ID, a.State)
	}
	return nil
}

// checkFinalVerification checks FinalVerificationStarted against the state: the
// commit is the integration head, and the condition of row run-11 holds (R-FSM-05,
// invariant 7). Every Phase of the current revision is Accepted or Superseded, so
// that none is Integrating or waits for an integration, and no Attempt is
// Scheduled, Running, WaitingForUser or Unknown. The Run is in Executing here, so
// the revision exists.
func (s *State) checkFinalVerification(p domain.FinalVerificationStarted) error {
	if p.Commit != s.Run.IntegrationHead {
		return invalid("final verification starts at %s, but the integration head is %s", p.Commit, s.Run.IntegrationHead)
	}
	if rev := s.revision(s.Run.PlanRevision); rev != nil {
		for _, ph := range rev.Phases {
			switch ph.State {
			case domain.PhaseStateAccepted, domain.PhaseStateSuperseded:
			case domain.PhaseStateIntegrating:
				return invalid("phase %s is Integrating, so final verification cannot start while an integration is pending", ph.ID)
			default:
				return invalid("phase %s is %s, but final verification needs every Phase of revision %d Accepted or Superseded",
					ph.ID, ph.State, rev.Number)
			}
		}
	}
	for _, a := range s.Attempts {
		if activeAttemptState(a.State) {
			return invalid("attempt %s is %s, so final verification cannot start while an Attempt is active", a.ID, a.State)
		}
	}
	return nil
}

func (s *State) runSuspended(e domain.Event, p domain.RunSuspended) error {
	from := s.Run.State
	if err := s.moveRun(e, p.To); err != nil {
		return err
	}
	if p.ResumeState != from {
		return invalid("the resume state %s is not the state %s that the Run leaves", p.ResumeState, from)
	}
	if err := s.stopVerifications(p.VerificationStopped, e.Time); err != nil {
		return err
	}
	s.closePhaseVerifications(e.Time)
	s.Run.Suspensions = append(s.Run.Suspensions, Suspension{
		State:       p.To,
		ResumeState: p.ResumeState,
		Reason:      p.Reason,
		Detail:      p.Detail,
		RequestID:   p.RequestID,
		Seq:         e.Seq,
		Since:       e.Time,
	})
	return nil
}

func (s *State) runResumed(e domain.Event, p domain.RunResumed) error {
	// The table accepts the event only when p.To is the recorded resume state,
	// so a non-empty stack is guaranteed once moveRun succeeds.
	if err := s.moveRun(e, p.To); err != nil {
		return err
	}
	n := len(s.Run.Suspensions)
	top := s.Run.Suspensions[n-1]
	if p.RequestID != "" && p.RequestID != top.RequestID {
		return invalid("the Run waited for request %q, not for %q", top.RequestID, p.RequestID)
	}
	s.Run.Suspensions = s.Run.Suspensions[:n-1]
	if !p.To.Suspended() {
		s.reopenPhaseVerifications(e.Time)
	}
	return nil
}

func (s *State) runCancelled(e domain.Event, p domain.RunCancelled) error {
	from := s.Run.State
	if err := s.moveRun(e, domain.RunStateCancelled); err != nil {
		return err
	}
	if p.Reason == domain.CancelReasonPlanRejected && from != domain.RunStateWaitingApproval {
		return invalid("a plan can be rejected only while the Run is WaitingApproval, not in %s", from)
	}
	s.Run.Suspensions = []Suspension{}
	s.Run.CancelReason = p.Reason
	s.closePhaseVerifications(e.Time)
	return nil
}

// ---------------------------------------------------------------------------
// Phase
// ---------------------------------------------------------------------------

// phaseMove applies an event of the Phase table to one Phase. It looks the
// Phase up (every Phase event but PhaseSuperseded must name the current Plan
// Revision), moves it to the given state when the Phase table allows the
// event, and then calls after, if any, with the Phase and the state that it
// left, for the rules that relate the payload to the state. A Phase that is
// not WaitingForUser keeps no resume state.
func (s *State) phaseMove(e domain.Event, revision int, id domain.PhaseID, to domain.PhaseState,
	after func(ph *Phase, from domain.PhaseState) error) error {
	ph, err := s.lookupPhase(revision, id, e.Type != domain.EventPhaseSuperseded)
	if err != nil {
		return err
	}
	from := ph.State
	if err := s.movePhase(e, revision, ph, to); err != nil {
		return err
	}
	if after != nil {
		return after(ph, from)
	}
	return nil
}

// lookupPhase returns the Phase, which must exist; when current is set its
// revision must be the current Plan Revision.
func (s *State) lookupPhase(revision int, id domain.PhaseID, current bool) (*Phase, error) {
	if s.revision(revision) == nil {
		return nil, invalid("unknown plan revision %d", revision)
	}
	if current && revision != s.Run.PlanRevision {
		return nil, invalid("plan revision %d is not the current revision %d", revision, s.Run.PlanRevision)
	}
	ph := s.phase(revision, id)
	if ph == nil {
		return nil, invalid("unknown phase %s in plan revision %d", id, revision)
	}
	return ph, nil
}

// movePhase moves ph, the Phase of the given revision, to the given state when
// the Phase table allows it for the event, with the recorded resume state of the
// Phase as the resume argument. A Phase that enters Verifying opens a
// verification interval, and one that leaves it closes the interval. While the
// Run is suspended no interval opens: RunResumed opens it for every Phase that is
// still Verifying (reopenPhaseVerifications).
func (s *State) movePhase(e domain.Event, revision int, ph *Phase, to domain.PhaseState) error {
	from := ph.State
	if _, err := fsm.CheckPhase(from, to, e.Type, ph.ResumeState); err != nil {
		return err
	}
	ph.State = to
	if to != domain.PhaseStateWaitingForUser {
		ph.ResumeState = ""
	}
	ph.UpdatedAt = e.Time
	switch {
	case from != domain.PhaseStateVerifying && to == domain.PhaseStateVerifying:
		if !s.Run.State.Suspended() {
			s.openVerification(revision, ph.ID, e.Time)
		}
	case from == domain.PhaseStateVerifying && to != domain.PhaseStateVerifying:
		s.closeVerification(revision, ph.ID, e.Time)
	}
	return nil
}

// openVerification starts a verification interval of the Phase, or of the Run
// when the Phase is empty.
func (s *State) openVerification(revision int, id domain.PhaseID, at time.Time) {
	s.Verifications = append(s.Verifications, VerificationInterval{Revision: revision, PhaseID: id, Start: at})
}

// stopVerifications ends the verification intervals that RunSuspended.VerificationStopped
// names, each at the time that its entry gives instead of the time of the event: the job that
// verified the Phase ended then, and the suspension had to wait for other Attempts. Every
// entry must name a Phase of the current Plan Revision that is Verifying and has an open
// interval, and its time must not lie before the start of that interval or after the time of
// the event; an entry that breaks the rule makes the event invalid, since a journal that says
// so describes no verification that happened. The other intervals are closed by
// closePhaseVerifications.
func (s *State) stopVerifications(stops []domain.VerificationStop, eventTime time.Time) error {
	for _, stop := range stops {
		ph, err := s.lookupPhase(stop.Revision, stop.PhaseID, true)
		if err != nil {
			return err
		}
		if ph.State != domain.PhaseStateVerifying {
			return invalid("the verification of phase %s was stopped, but the Phase is %s", ph.ID, ph.State)
		}
		v := s.openInterval(stop.Revision, stop.PhaseID)
		switch {
		case v == nil:
			return invalid("the verification of phase %s was stopped, but it has no open interval", ph.ID)
		case stop.At.Before(v.Start):
			return invalid("the verification of phase %s stopped at %s, before its interval started at %s",
				ph.ID, stop.At.Format(time.RFC3339Nano), v.Start.Format(time.RFC3339Nano))
		case stop.At.After(eventTime):
			return invalid("the verification of phase %s stopped at %s, after the event at %s",
				ph.ID, stop.At.Format(time.RFC3339Nano), eventTime.Format(time.RFC3339Nano))
		}
		v.End = stop.At
	}
	return nil
}

// openInterval returns the open verification interval of the Phase, or nil.
func (s *State) openInterval(revision int, id domain.PhaseID) *VerificationInterval {
	for i := len(s.Verifications) - 1; i >= 0; i-- {
		if v := &s.Verifications[i]; v.Revision == revision && v.PhaseID == id && v.End.IsZero() {
			return v
		}
	}
	return nil
}

// closePhaseVerifications ends the open verification interval of every Phase, at
// the time of the event that suspends or cancels the Run: a Phase that is still
// Verifying is not charged while no process runs for it (SPEC §11.2). The
// interval of the final verification belongs to the Run and is closed by moveRun.
func (s *State) closePhaseVerifications(at time.Time) {
	for i := range s.Verifications {
		if v := &s.Verifications[i]; v.PhaseID != "" && v.End.IsZero() {
			v.End = at
		}
	}
}

// reopenPhaseVerifications opens a verification interval for every Phase that is
// Verifying, at the time of the event that resumes the Run, so that the Phase is
// charged again from there. The interval that the suspension closed stays closed.
func (s *State) reopenPhaseVerifications(at time.Time) {
	for _, rev := range s.Revisions {
		for _, ph := range rev.Phases {
			if ph.State == domain.PhaseStateVerifying {
				s.openVerification(rev.Number, ph.ID, at)
			}
		}
	}
}

// closeVerification ends the open verification interval of the Phase, or of the
// Run when the Phase is empty. A Phase or Run can leave the state only after it
// entered it, so an open interval exists; one that is missing is ignored.
func (s *State) closeVerification(revision int, id domain.PhaseID, at time.Time) {
	if v := s.openInterval(revision, id); v != nil {
		v.End = at
	}
}

// queueCandidate records the candidate of PhaseIntegrationQueued for the Phase.
// The Attempt must be the Phase's latest Implementer Attempt and Finished: an
// Evaluator Attempt of a phase review does not count, and a later Implementer
// Attempt supersedes the candidate of an earlier one. The intent of an earlier
// candidate is dropped.
func (s *State) queueCandidate(ph *Phase, p domain.PhaseIntegrationQueued) error {
	if err := s.requirePhaseAttempt(p.AttemptID, p.Revision, ph.ID, domain.RoleImplementer, domain.AttemptStateFinished); err != nil {
		return err
	}
	for i := len(ph.Attempts) - 1; i >= 0; i-- {
		later := s.attempt(ph.Attempts[i])
		if later == nil || later.Role != domain.RoleImplementer {
			continue
		}
		if later.ID != p.AttemptID {
			return invalid("attempt %s is not the latest Implementer Attempt of phase %s, which is %s", p.AttemptID, ph.ID, later.ID)
		}
		break
	}
	ph.Candidate = Candidate{AttemptID: p.AttemptID, Commit: p.Candidate, Tree: p.Tree, Base: s.attempt(p.AttemptID).BaseCommit}
	ph.Integration = IntegrationIntent{}
	return nil
}

// startIntegration records the integration intent of PhaseIntegrationStarted. The
// candidate must be the one of the Phase, and the expected commit the
// integration head: the update that follows compares the ref with it.
func (s *State) startIntegration(ph *Phase, p domain.PhaseIntegrationStarted) error {
	switch {
	case ph.Candidate.Commit != p.Candidate:
		return invalid("the candidate %s is not the candidate %s of phase %s", p.Candidate, ph.Candidate.Commit, ph.ID)
	case s.Run.IntegrationHead != p.Expected:
		return invalid("the expected integration commit %s is not the integration head %s", p.Expected, s.Run.IntegrationHead)
	}
	ph.Integration = IntegrationIntent{Candidate: p.Candidate, Expected: p.Expected, Target: p.Target}
	return nil
}

// acceptPhase checks PhaseAccepted against the recorded intent and applies it:
// the Attempt is the one of the candidate, the integration commit is the target
// of the intent and the integration head is still the expected commit. The head
// then moves to the integration commit.
func (s *State) acceptPhase(e domain.Event, ph *Phase, p domain.PhaseAccepted) error {
	if err := s.requirePhaseAttempt(p.AttemptID, p.Revision, ph.ID, domain.RoleImplementer, domain.AttemptStateFinished); err != nil {
		return err
	}
	switch {
	case ph.Integration == (IntegrationIntent{}):
		return invalid("phase %s has no recorded integration intent", ph.ID)
	case p.AttemptID != ph.Candidate.AttemptID:
		return invalid("attempt %s is not the Attempt %s of the candidate of phase %s", p.AttemptID, ph.Candidate.AttemptID, ph.ID)
	case p.IntegrationCommit != ph.Integration.Target:
		return invalid("the integration commit %s is not the target %s of the recorded intent", p.IntegrationCommit, ph.Integration.Target)
	case s.Run.IntegrationHead != ph.Integration.Expected:
		return invalid("the integration head %s is not the expected commit %s of the recorded intent", s.Run.IntegrationHead, ph.Integration.Expected)
	}
	ph.IntegrationCommit = p.IntegrationCommit
	s.Run.IntegrationHead = p.IntegrationCommit
	s.Run.Integrations = append(s.Run.Integrations, Integration{
		Seq: e.Seq, Revision: p.Revision, PhaseID: ph.ID, AttemptID: p.AttemptID, Commit: p.IntegrationCommit, At: e.Time,
	})
	return nil
}

// requireAttempt checks that the Attempt exists, has the role and is in one of
// the states.
func (s *State) requireAttempt(id domain.AttemptID, role domain.Role, states ...domain.AttemptState) error {
	a := s.attempt(id)
	switch {
	case a == nil:
		return invalid("unknown attempt %s", id)
	case a.Role != role:
		return invalid("attempt %s is a %s Attempt, not a %s Attempt", id, a.Role, role)
	case !slices.Contains(states, a.State):
		return invalid("attempt %s is %s, want one of %v", id, a.State, states)
	}
	return nil
}

// requirePhaseAttempt is requireAttempt for an Attempt that must also belong to
// the given Phase of the given revision.
func (s *State) requirePhaseAttempt(id domain.AttemptID, revision int, phase domain.PhaseID, role domain.Role, states ...domain.AttemptState) error {
	if err := s.requireAttempt(id, role, states...); err != nil {
		return err
	}
	if a := s.attempt(id); a.PhaseID != phase || a.Revision != revision {
		return invalid("attempt %s does not belong to phase %s of plan revision %d", id, phase, revision)
	}
	return nil
}

// attemptScheduled creates an Attempt in Scheduled. An Implementer Attempt
// also moves its Phase to Running (row phase-02 of the Phase table).
func (s *State) attemptScheduled(e domain.Event, p domain.AttemptScheduled) error {
	switch {
	case s.attemptIndex(p.AttemptID) >= 0:
		return invalid("attempt %s already exists", p.AttemptID)
	case s.Run.State == domain.RunStateCreated || s.Run.State.Suspended():
		return invalid("no Attempt can be scheduled while the Run is %s", s.Run.State)
	case p.Revision != 0 && p.Revision != s.Run.PlanRevision:
		return invalid("plan revision %d is not the current revision %d", p.Revision, s.Run.PlanRevision)
	}
	var ph *Phase
	if p.PhaseID != "" {
		var err error
		if ph, err = s.lookupPhase(p.Revision, p.PhaseID, true); err != nil {
			return err
		}
	}
	switch p.Role {
	case domain.RoleImplementer:
		if err := s.movePhase(e, p.Revision, ph, domain.PhaseStateRunning); err != nil {
			return err
		}
		ph.Attempts = append(ph.Attempts, p.AttemptID)
	case domain.RoleEvaluator:
		switch {
		case ph != nil && ph.State != domain.PhaseStateEvaluating:
			return invalid("an evaluator Attempt reviews a Phase in Evaluating, but phase %s is %s", ph.ID, ph.State)
		case ph != nil:
			ph.Attempts = append(ph.Attempts, p.AttemptID)
			ph.UpdatedAt = e.Time
		case s.Run.State != domain.RunStateFinalEvaluation:
			return invalid("a Run-level evaluator Attempt needs a Run in FinalEvaluation, not in %s", s.Run.State)
		}
	}
	if err := s.checkSession(p); err != nil {
		return err
	}
	s.Attempts = append(s.Attempts, Attempt{
		ID:          p.AttemptID,
		Role:        p.Role,
		Revision:    p.Revision,
		PhaseID:     p.PhaseID,
		SessionID:   p.SessionID,
		BaseCommit:  p.BaseCommit,
		Binding:     p.Binding,
		Input:       p.Input,
		State:       domain.AttemptStateScheduled,
		ScheduledAt: e.Time,
		UpdatedAt:   e.Time,
	})
	return nil
}

// checkSession enforces R-RUN-12 for the session of a new Attempt: a session
// belongs to one role, and two Attempts never run in it at once. It rejects a
// session that an Attempt of another role has, and one that another Attempt
// holds while it is Scheduled, Running, WaitingForUser or Unknown. A session that
// ended Attempts of the same role used before may be used again: a later Turn
// continues it. An Attempt without a session is never refused.
func (s *State) checkSession(p domain.AttemptScheduled) error {
	if p.SessionID == "" {
		return nil
	}
	for _, other := range s.Attempts {
		if other.SessionID != p.SessionID {
			continue
		}
		switch {
		case other.Role != p.Role:
			return invalid("session %s belongs to the %s attempt %s and cannot serve a %s attempt", p.SessionID, other.Role, other.ID, p.Role)
		case activeAttemptState(other.State):
			return invalid("session %s is in use by attempt %s, which is %s", p.SessionID, other.ID, other.State)
		}
	}
	return nil
}

// activeAttemptState reports whether an Attempt in the state may have an
// external execution or a session in use: Scheduled, Running, WaitingForUser or
// Unknown.
func activeAttemptState(st domain.AttemptState) bool {
	switch st {
	case domain.AttemptStateScheduled, domain.AttemptStateRunning, domain.AttemptStateWaitingForUser, domain.AttemptStateUnknown:
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// Attempt
// ---------------------------------------------------------------------------

// recordTurn stores the Turn record and the usage that a completion event
// carries. An absent member leaves what the Attempt already has, so that the
// Attempt keeps the latest Turn that reported them. The usage is copied, so the
// state shares no pointer with the event.
func (a *Attempt) recordTurn(turn domain.ArtifactRef, usage domain.Usage) {
	if !turn.IsZero() {
		a.Turn = turn
	}
	if !usage.IsZero() {
		a.Usage = usage.Clone()
	}
}

// attemptMove applies an event of the Attempt table to one Attempt: the
// Attempt must exist and the Attempt table must allow the event to move it
// from its state to the given state. Then after, if any, runs with the Attempt
// and the state that it left.
func (s *State) attemptMove(e domain.Event, id domain.AttemptID, to domain.AttemptState,
	after func(a *Attempt, from domain.AttemptState) error) error {
	a := s.attempt(id)
	if a == nil {
		return invalid("unknown attempt %s", id)
	}
	from := a.State
	if _, err := fsm.CheckAttempt(from, to, e.Type); err != nil {
		return err
	}
	a.State = to
	a.UpdatedAt = e.Time
	if after != nil {
		return after(a, from)
	}
	return nil
}
