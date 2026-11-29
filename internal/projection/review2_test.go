package projection

import (
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
)

// Tests of RunSuspended.VerificationStopped (re-review finding N-2): a Phase whose
// verification job ended without a verdict is charged up to the end of the job, not up to
// the later suspension that had to wait for other Attempts.

// stoppedSuspension is the suspension of a Run in Executing for a missing environment that
// ends the verification of the Phases in stops.
func (r *run) stoppedSuspension(stops ...domain.VerificationStop) domain.RunSuspended {
	p := r.suspendPayload(domain.RunStateBlocked)
	p.Reason = domain.SuspendReasonMissingEnvironment
	p.VerificationStopped = stops
	return p
}

// verifyingTwo returns a Run in which phase-01 is Verifying and phase-02 is Verifying too: a
// state that the engine never reaches (it verifies one Phase at a time) but that the reducer
// allows, which makes the entry of one Phase and the event time of the other tell apart.
func verifyingTwo(t testing.TB) *run {
	t.Helper()
	r := reachRun(t, domain.RunStateExecuting)
	r.toVerifying()
	r.do(domain.PhaseReady{Revision: 1, PhaseID: phase2})
	id := r.implement(phase2)
	r.finish(id)
	r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase2, AttemptID: id})
	return r
}

func TestVerificationStoppedEndsTheIntervalAtItsTime(t *testing.T) {
	for _, c := range []struct {
		name string
		at   func(start, event time.Time) time.Time
	}{
		{"in the middle", func(start, event time.Time) time.Time { return start.Add(event.Sub(start) / 3) }},
		{"at the start of the interval", func(start, _ time.Time) time.Time { return start }},
		{"at the time of the event", func(_, event time.Time) time.Time { return event }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := reachRun(t, domain.RunStateExecuting)
			r.toVerifying()
			opened, event := timeAt(r.state.LastSeq), timeAt(r.state.LastSeq+1)
			at := c.at(opened, event)
			r.do(r.stoppedSuspension(domain.VerificationStop{Revision: 1, PhaseID: phase1, At: at}))

			got := intervalsOf(r.state, 1, phase1)
			if len(got) != 1 || !got[0].Start.Equal(opened) || !got[0].End.Equal(at) {
				t.Fatalf("the intervals are %+v, want [%s, %s]", got, opened, at)
			}
			if n := len(openIntervals(r.state)); n != 0 {
				t.Errorf("%d intervals are open while the Run is Blocked", n)
			}
			if ph := phaseOf(t, r.state, phase1); ph.State != domain.PhaseStateVerifying {
				t.Errorf("phase-01 is %s: the suspension does not move a Phase", ph.State)
			}
			// The Phase is charged up to the end of the job, however late it is asked.
			impl := attemptOf(t, r.state, r.implementerOf(phase1))
			want := impl.EndedAt.Sub(impl.ScheduledAt) + at.Sub(opened)
			if got := r.state.PhaseActiveTime(1, phase1, event.Add(time.Hour), 0); got != want {
				t.Errorf("the Phase is charged %s, want %s", got, want)
			}
			if got := r.state.Run.Suspensions[0].Since; !got.Equal(event) {
				t.Errorf("the suspension has the time %s, want the time of the event %s", got, event)
			}

			// The resume opens a new interval from its own time, and the closed one stays as it is.
			r.do(domain.RunResumed{To: domain.RunStateExecuting})
			resumed := timeAt(r.state.LastSeq)
			got = intervalsOf(r.state, 1, phase1)
			if len(got) != 2 || !got[0].End.Equal(at) || !got[1].Start.Equal(resumed) || !got[1].End.IsZero() {
				t.Errorf("after the resume: %+v, want the closed interval and a new one from %s", got, resumed)
			}
		})
	}
}

// Only the Phases that the member names end early: another Verifying Phase is closed at the
// time of the event, as before.
func TestVerificationStoppedLeavesTheOtherPhasesToTheEvent(t *testing.T) {
	r := verifyingTwo(t)
	started1, started2 := intervalsOf(r.state, 1, phase1)[0].Start, intervalsOf(r.state, 1, phase2)[0].Start
	event := timeAt(r.state.LastSeq + 1)
	at := started2.Add(event.Sub(started2) / 2)
	r.do(r.stoppedSuspension(domain.VerificationStop{Revision: 1, PhaseID: phase2, At: at}))

	if got := intervalsOf(r.state, 1, phase1); len(got) != 1 || !got[0].Start.Equal(started1) || !got[0].End.Equal(event) {
		t.Errorf("phase-01 has the intervals %+v, want one that ends at the event %s", got, event)
	}
	if got := intervalsOf(r.state, 1, phase2); len(got) != 1 || !got[0].Start.Equal(started2) || !got[0].End.Equal(at) {
		t.Errorf("phase-02 has the intervals %+v, want one that ends at %s", got, at)
	}
	// Both Phases are Verifying and both get an interval again from the resume.
	r.do(domain.RunResumed{To: domain.RunStateExecuting})
	if n := len(openIntervals(r.state)); n != 2 {
		t.Errorf("%d open intervals after the resume, want one for each Phase", n)
	}
}

// A journal that holds the member replays to the same state, also through the snapshot.
func TestVerificationStoppedReplaysToTheSameState(t *testing.T) {
	r := verifyingTwo(t)
	opened := intervalsOf(r.state, 1, phase1)[0].Start
	r.do(r.stoppedSuspension(domain.VerificationStop{Revision: 1, PhaseID: phase1, At: opened.Add(250 * time.Millisecond)}))
	r.do(domain.RunResumed{To: domain.RunStateExecuting})

	replayed, err := Replay(r.events)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if !Equal(replayed, r.state) {
		t.Errorf("the replay differs from the state:\nreplay %s\nstate  %s", canon(t, replayed), canon(t, r.state))
	}
	data, err := EncodeSnapshot(r.state)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := DecodeSnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	if !Equal(dec, r.state) {
		t.Error("the decoded snapshot differs from the state")
	}
	if got, want := replayed.PhaseActiveTime(1, phase1, timeAt(r.state.LastSeq), 0), r.state.PhaseActiveTime(1, phase1, timeAt(r.state.LastSeq), 0); got != want {
		t.Errorf("the Phase is charged %s after the replay, %s before", got, want)
	}
}

func TestVerificationStoppedIsRefusedOutOfRange(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.toVerifying()
	opened, event := timeAt(r.state.LastSeq), timeAt(r.state.LastSeq+1)
	stop := func(at time.Time) domain.RunSuspended {
		return r.stoppedSuspension(domain.VerificationStop{Revision: 1, PhaseID: phase1, At: at})
	}
	for _, c := range []struct {
		name string
		p    domain.RunSuspended
		want string
	}{
		{"a time before the start of the interval", stop(opened.Add(-time.Nanosecond)), "before its interval"},
		{"a time long before the start of the interval", stop(opened.Add(-time.Hour)), "before its interval"},
		{"a time after the event", stop(event.Add(time.Nanosecond)), "after the event"},
		{"a time long after the event", stop(event.Add(time.Hour)), "after the event"},
		{"a time that is not set", stop(time.Time{}), "/verificationStopped/0/at"},
		{"a time that is not in UTC", stop(event.In(time.FixedZone("JST", 9*3600))), "/verificationStopped/0/at"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := r.reject(c.p, ErrInvalidEvent)
			if err != nil && !strings.Contains(err.Error(), c.want) {
				t.Errorf("the error does not mention %q: %v", c.want, err)
			}
		})
	}
	// The same entries at the two ends of the range are accepted, so the bounds are the ones above.
	apply(t, r.state, stop(opened))
	apply(t, r.state, stop(event))
}

func TestVerificationStoppedRefusesAPhaseTwice(t *testing.T) {
	r := verifyingTwo(t)
	at := intervalsOf(r.state, 1, phase2)[0].Start // the later of the two starts, so that both Phases are in range
	same := domain.VerificationStop{Revision: 1, PhaseID: phase1, At: at}
	err := r.reject(r.stoppedSuspension(same, domain.VerificationStop{Revision: 1, PhaseID: phase2, At: at}, same), ErrInvalidEvent)
	if err != nil && !strings.Contains(err.Error(), "/verificationStopped/2/phaseId") {
		t.Errorf("the error does not name the repeated entry: %v", err)
	}
	// Two Phases, once each, are fine.
	apply(t, r.state, r.stoppedSuspension(same, domain.VerificationStop{Revision: 1, PhaseID: phase2, At: at}))
}

func TestVerificationStoppedNeedsAVerifyingPhase(t *testing.T) {
	at := func(r *run) time.Time { return timeAt(r.state.LastSeq) }
	stop := func(r *run, id domain.PhaseID) domain.RunSuspended {
		return r.stoppedSuspension(domain.VerificationStop{Revision: 1, PhaseID: id, At: at(r)})
	}
	t.Run("a Phase that is Pending", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.reject(stop(r, phase1), ErrInvalidEvent)
	})
	t.Run("a Phase that is Running", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.do(domain.PhaseReady{Revision: 1, PhaseID: phase1})
		r.implement(phase1)
		if ph := phaseOf(t, r.state, phase1); ph.State != domain.PhaseStateRunning {
			t.Fatalf("phase-01 is %s", ph.State)
		}
		r.reject(stop(r, phase1), ErrInvalidEvent)
	})
	t.Run("a Phase that left Verifying", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.toVerifying()
		r.do(r.queued(phase1))
		if ph := phaseOf(t, r.state, phase1); ph.State != domain.PhaseStateIntegrationPending {
			t.Fatalf("phase-01 is %s", ph.State)
		}
		err := r.reject(stop(r, phase1), ErrInvalidEvent)
		if err != nil && !strings.Contains(err.Error(), "IntegrationPending") {
			t.Errorf("the error does not name the state of the Phase: %v", err)
		}
	})
	t.Run("another Phase than the one that is Verifying", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.toVerifying()
		r.reject(stop(r, phase2), ErrInvalidEvent) // phase-02 is Pending
	})
	t.Run("a Phase that the plan does not have", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.toVerifying()
		r.reject(stop(r, "phase-99"), ErrInvalidEvent)
	})
	t.Run("a revision that does not exist", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.toVerifying()
		r.reject(r.stoppedSuspension(domain.VerificationStop{Revision: 2, PhaseID: phase1, At: at(r)}), ErrInvalidEvent)
	})
	t.Run("a Run that has no Phase", func(t *testing.T) {
		r := reachRun(t, domain.RunStatePlanning)
		r.reject(r.stoppedSuspension(domain.VerificationStop{Revision: 1, PhaseID: phase1, At: at(r)}), ErrInvalidEvent)
	})
	t.Run("a Phase whose interval the Run's suspension closed already", func(t *testing.T) {
		// Blocked to RecoveryRequired: the Phase is still Verifying, but nothing is open.
		r := reachRun(t, domain.RunStateExecuting)
		r.toVerifying()
		r.suspend(domain.RunStateBlocked)
		p := domain.RunSuspended{
			To: domain.RunStateRecoveryRequired, Reason: domain.SuspendReasonUnknownOutcome, ResumeState: domain.RunStateBlocked,
			VerificationStopped: []domain.VerificationStop{{Revision: 1, PhaseID: phase1, At: timeAt(r.state.LastSeq)}},
		}
		err := r.reject(p, ErrInvalidEvent)
		if err != nil && !strings.Contains(err.Error(), "no open interval") {
			t.Errorf("the error does not say that no interval is open: %v", err)
		}
	})
	t.Run("a Run in FinalVerification", func(t *testing.T) {
		r := reachRun(t, domain.RunStateFinalVerification)
		r.reject(stop(r, phase1), ErrInvalidEvent) // phase-01 is Accepted
	})
}

// The member changes nothing when it is empty: the suspension closes every interval at the time
// of the event, as without the member.
func TestVerificationStoppedEmptyChangesNothing(t *testing.T) {
	plain := reachRun(t, domain.RunStateExecuting)
	plain.toVerifying()
	empty := reachRun(t, domain.RunStateExecuting)
	empty.toVerifying()
	plain.do(plain.suspendPayload(domain.RunStateBlocked))
	p := empty.suspendPayload(domain.RunStateBlocked)
	p.VerificationStopped = []domain.VerificationStop{}
	empty.do(p)
	if !Equal(plain.state, empty.state) {
		t.Errorf("an empty list changes the state:\nplain %s\nempty %s", canon(t, plain.state), canon(t, empty.state))
	}
}

// A suspension that stops a verification closes the interval of the Phase even if the Run
// is cancelled later: a cancelled Run keeps what it was charged.
func TestVerificationStoppedSurvivesACancellation(t *testing.T) {
	r := reachRun(t, domain.RunStateExecuting)
	r.toVerifying()
	opened := timeAt(r.state.LastSeq)
	at := opened.Add(100 * time.Millisecond)
	r.do(r.stoppedSuspension(domain.VerificationStop{Revision: 1, PhaseID: phase1, At: at}))
	r.do(domain.RunCancelled{Reason: domain.CancelReasonUserRequest})
	if got := intervalsOf(r.state, 1, phase1); len(got) != 1 || !got[0].End.Equal(at) {
		t.Errorf("the intervals are %+v, want one that ends at %s", got, at)
	}
}
