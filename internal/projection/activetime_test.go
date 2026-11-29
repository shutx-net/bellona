package projection

import (
	"reflect"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
)

// at returns the time that is the given number of minutes after baseTime.
func at(minutes float64) time.Time {
	return baseTime.Add(time.Duration(minutes * float64(time.Minute)))
}

func minutes(m float64) time.Duration { return time.Duration(m * float64(time.Minute)) }

// span builds an Attempt that started at start and ended at end (in minutes
// after baseTime), for the Phase of the revision.
func span(n int, role domain.Role, revision int, phase domain.PhaseID, start, end float64) Attempt {
	return Attempt{
		ID: attemptID(n), Role: role, Revision: revision, PhaseID: phase, State: domain.AttemptStateFinished,
		ScheduledAt: at(start), StartedAt: at(start), EndedAt: at(end), UpdatedAt: at(end),
	}
}

// launched builds an Attempt that was scheduled at scheduled, started at started
// and ended at end (in minutes after baseTime): its launch took some time.
func launched(n int, role domain.Role, revision int, phase domain.PhaseID, scheduled, started, end float64) Attempt {
	a := span(n, role, revision, phase, scheduled, end)
	a.StartedAt = at(started)
	return a
}

func TestActiveTimeIsTheUnionOfTheIntervals(t *testing.T) {
	const impl = domain.RoleImplementer
	tests := []struct {
		name     string
		attempts []Attempt
		want     time.Duration
	}{
		{"no Attempt", nil, 0},
		{"one Attempt", []Attempt{span(1, impl, 1, phase1, 0, 10)}, minutes(10)},
		{"two fully overlapping 10-minute Attempts count once (R-PROC-03)",
			[]Attempt{span(1, impl, 1, phase1, 0, 10), span(2, domain.RoleEvaluator, 1, phase1, 0, 10)}, minutes(10)},
		{"partly overlapping Attempts", []Attempt{span(1, impl, 1, phase1, 0, 10), span(2, impl, 1, phase1, 5, 20)}, minutes(20)},
		{"disjoint Attempts add up", []Attempt{span(1, impl, 1, phase1, 0, 10), span(2, impl, 1, phase1, 20, 30)}, minutes(20)},
		{"touching Attempts add up", []Attempt{span(1, impl, 1, phase1, 0, 10), span(2, impl, 1, phase1, 10, 20)}, minutes(20)},
		{"an Attempt inside another", []Attempt{span(1, impl, 1, phase1, 0, 30), span(2, impl, 1, phase1, 5, 10)}, minutes(30)},
		{"three Attempts, two of them overlapping", []Attempt{
			span(1, impl, 1, phase1, 0, 10), span(2, impl, 1, phase1, 8, 12), span(3, impl, 1, phase1, 30, 33)}, minutes(15)},
		{"the order of the Attempts does not matter", []Attempt{
			span(3, impl, 1, phase1, 30, 33), span(2, impl, 1, phase1, 8, 12), span(1, impl, 1, phase1, 0, 10)}, minutes(15)},
		{"an Attempt is charged from its launch intent, not from its start", []Attempt{launched(1, impl, 1, phase1, 0, 4, 10)}, minutes(10)},
		{"the launch of one Attempt overlaps the run of another", []Attempt{
			span(1, impl, 1, phase1, 0, 10), launched(2, impl, 1, phase1, 8, 12, 20)}, minutes(20)},
		{"an interval whose end is not after its start is empty", []Attempt{span(1, impl, 1, phase1, 5, 5)}, 0},
		{"an interval that ends before it starts is empty", []Attempt{span(1, impl, 1, phase1, 9, 5)}, 0},
	}
	now := at(1000)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := State{Attempts: tt.attempts}
			if got := s.RunActiveTime(now, 0); got != tt.want {
				t.Errorf("RunActiveTime = %v, want %v", got, tt.want)
			}
			if got := s.ActiveTime(now, 0, func(Attempt) bool { return true }, nil); got != tt.want {
				t.Errorf("ActiveTime = %v, want %v", got, tt.want)
			}
			if got := s.ActiveTime(now, 0, nil, nil); got != tt.want {
				t.Errorf("ActiveTime without a filter = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestActiveTimeChargesAnAttemptWithoutAnEnd(t *testing.T) {
	running := func(started float64) Attempt {
		return Attempt{ID: attemptID(1), Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1, State: domain.AttemptStateRunning,
			ScheduledAt: at(started - 1), StartedAt: at(started), UpdatedAt: at(started)}
	}
	scheduled := Attempt{ID: attemptID(2), Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1, State: domain.AttemptStateScheduled,
		ScheduledAt: at(10), UpdatedAt: at(10)}
	unknown := Attempt{ID: attemptID(3), Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1, State: domain.AttemptStateUnknown,
		ScheduledAt: at(10), UpdatedAt: at(12)}
	unknownStarted := unknown
	unknownStarted.StartedAt = at(11)
	waiting := Attempt{ID: attemptID(4), Role: domain.RolePlanner, State: domain.AttemptStateWaitingForUser,
		ScheduledAt: at(0), StartedAt: at(1), UpdatedAt: at(8)}
	reconciled := Attempt{ID: attemptID(5), Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1, State: domain.AttemptStateFinished,
		ScheduledAt: at(10), EndedAt: at(25), UpdatedAt: at(25)} // out of Unknown without StartedAt
	abandoned := Attempt{ID: attemptID(6), Role: domain.RoleImplementer, Revision: 1, PhaseID: phase1, State: domain.AttemptStateAbandoned,
		ScheduledAt: at(10), EndedAt: at(30), UpdatedAt: at(30)}
	abandonedAfterStart := abandoned
	abandonedAfterStart.StartedAt = at(12)

	tests := []struct {
		name    string
		attempt Attempt
		now     float64
		timeout time.Duration
		want    time.Duration
	}{
		// running(n) was scheduled at n-1 and started at n: the launch is charged.
		{"a Running Attempt is charged from ScheduledAt up to now", running(10), 17, 0, minutes(8)},
		{"a Running Attempt that crashed three hours ago is charged the Turn timeout from ScheduledAt, not three hours", running(0), 180, time.Hour, time.Hour},
		{"without a Turn timeout the whole time from ScheduledAt is charged", running(0), 180, 0, minutes(181)},
		{"a Running Attempt within the Turn timeout is charged from ScheduledAt up to now", running(0), 30, time.Hour, minutes(31)},
		{"a Scheduled Attempt is charged from ScheduledAt", scheduled, 25, 0, minutes(15)},
		{"a Scheduled Attempt is capped at the Turn timeout too", scheduled, 600, 30 * time.Minute, minutes(30)},
		{"an Unknown Attempt without StartedAt is charged from ScheduledAt", unknown, 40, 0, minutes(30)},
		{"an Unknown Attempt that had started is charged from ScheduledAt, not from StartedAt", unknownStarted, 40, 0, minutes(30)},
		{"a WaitingForUser Attempt is charged from ScheduledAt to UpdatedAt", waiting, 500, time.Hour, minutes(8)},
		{"a reconciled Attempt without StartedAt runs from ScheduledAt to its end", reconciled, 500, time.Hour, minutes(15)},
		{"an Abandoned Attempt that never started contributes nothing", abandoned, 500, 0, 0},
		{"an Abandoned Attempt that had started is charged from ScheduledAt to its end", abandonedAfterStart, 500, 0, minutes(20)},
		{"the Turn timeout does not cut an interval whose end is recorded", span(7, domain.RoleImplementer, 1, phase1, 0, 90), 500, time.Hour, minutes(90)},
		{"now before ScheduledAt charges nothing", running(10), 5, 0, 0},
		{"now between ScheduledAt and StartedAt charges the launch", running(10), 9.5, 0, minutes(0.5)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := State{Attempts: []Attempt{tt.attempt}}
			if got := s.RunActiveTime(at(tt.now), tt.timeout); got != tt.want {
				t.Errorf("RunActiveTime = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestActiveTimeOfAPhaseSelectsByRevisionAndPhase(t *testing.T) {
	s := State{Attempts: []Attempt{
		span(1, domain.RolePlanner, 0, "", 0, 5),           // belongs to no Phase
		span(2, domain.RoleImplementer, 1, phase1, 10, 20), // phase-01, revision 1
		span(3, domain.RoleEvaluator, 1, phase1, 15, 30),   // its review, overlapping
		span(4, domain.RoleImplementer, 1, phase2, 40, 50), // phase-02
		span(5, domain.RoleImplementer, 2, phase1, 60, 90), // phase-01 of revision 2
		span(6, domain.RoleEvaluator, 0, "", 100, 110),     // the final evaluation
	}}
	now := at(1000)
	for _, tt := range []struct {
		name     string
		revision int
		phase    domain.PhaseID
		want     time.Duration
	}{
		{"phase-01 of revision 1: the Implementer and its review, unioned", 1, phase1, minutes(20)},
		{"phase-02 of revision 1", 1, phase2, minutes(10)},
		{"phase-01 of revision 2", 2, phase1, minutes(30)},
		{"a Phase without Attempts", 1, "phase-99", 0},
		{"a revision without Attempts", 3, phase1, 0},
	} {
		if got := s.PhaseActiveTime(tt.revision, tt.phase, now, 0); got != tt.want {
			t.Errorf("%s: PhaseActiveTime = %v, want %v", tt.name, got, tt.want)
		}
	}
	// The Run counts every Attempt: 5 + (10..30 = 20) + 10 + 30 + 10 = 75.
	if got, want := s.RunActiveTime(now, 0), minutes(75); got != want {
		t.Errorf("RunActiveTime = %v, want %v", got, want)
	}
	// A filter by role. The Attempts have no verification interval to select.
	if got, want := s.ActiveTime(now, 0, func(a Attempt) bool { return a.Role == domain.RoleEvaluator }, nil), minutes(25); got != want {
		t.Errorf("ActiveTime of the evaluators = %v, want %v", got, want)
	}
}

// TestActiveTimeOfAnEventDrivenRun measures a State that the reducer built. The
// Attempt is charged from its launch intent: the stretch between AttemptScheduled
// and AttemptStarted counts, and AttemptStarted does not change what was charged.
func TestActiveTimeOfAnEventDrivenRun(t *testing.T) {
	r := reachPhase(t, domain.PhaseStateRunning) // the Implementer Attempt is Scheduled
	id := r.lastAttempt()
	a := attemptOf(t, r.state, id)
	now := a.ScheduledAt.Add(12 * time.Minute)
	if got, want := r.state.PhaseActiveTime(1, phase1, now, 0), 12*time.Minute; got != want {
		t.Errorf("a Scheduled Attempt: PhaseActiveTime = %v, want %v", got, want)
	}
	r.do(domain.AttemptStarted{AttemptID: id})
	started := attemptOf(t, r.state, id)
	if !started.StartedAt.After(started.ScheduledAt) {
		t.Fatalf("the Attempt started at %v, not after its launch intent at %v", started.StartedAt, started.ScheduledAt)
	}
	if got, want := r.state.PhaseActiveTime(1, phase1, now, 0), 12*time.Minute; got != want {
		t.Errorf("a Running Attempt at the same time: PhaseActiveTime = %v, want %v: the start changes nothing", got, want)
	}
	if got, want := r.state.PhaseActiveTime(1, phase1, started.StartedAt.Add(3*time.Minute), 0), started.StartedAt.Add(3*time.Minute).Sub(started.ScheduledAt); got != want {
		t.Errorf("a Running Attempt: PhaseActiveTime = %v, want %v, from ScheduledAt", got, want)
	}
	r.do(domain.AttemptFinished{AttemptID: id, Output: ref(t, domain.AttemptOutputPath(id, 1))})
	ended := attemptOf(t, r.state, id)
	if got, want := r.state.PhaseActiveTime(1, phase1, ended.EndedAt.Add(time.Hour), 0), ended.EndedAt.Sub(ended.ScheduledAt); got != want {
		t.Errorf("an ended Attempt: PhaseActiveTime = %v, want %v, from ScheduledAt", got, want)
	}
	if ended.EndedAt.Sub(ended.ScheduledAt) <= ended.EndedAt.Sub(ended.StartedAt) {
		t.Fatalf("the test does not tell the two starts apart: scheduled %v, started %v, ended %v", ended.ScheduledAt, ended.StartedAt, ended.EndedAt)
	}
}

func TestPhaseAttemptCount(t *testing.T) {
	mk := func(n int, role domain.Role, revision int, phase domain.PhaseID, state domain.AttemptState) Attempt {
		return Attempt{ID: attemptID(n), Role: role, Revision: revision, PhaseID: phase, State: state}
	}
	s := State{Attempts: []Attempt{
		mk(1, domain.RoleImplementer, 1, phase1, domain.AttemptStateFailed),
		mk(2, domain.RoleImplementer, 1, phase1, domain.AttemptStateAbandoned), // never ran: not counted
		mk(3, domain.RoleImplementer, 1, phase1, domain.AttemptStateRunning),
		mk(4, domain.RoleEvaluator, 1, phase1, domain.AttemptStateFinished),
		mk(5, domain.RoleImplementer, 1, phase2, domain.AttemptStateFinished),
		mk(6, domain.RoleImplementer, 2, phase1, domain.AttemptStateScheduled),
		mk(7, domain.RoleImplementer, 1, phase1, domain.AttemptStateUnknown),
		mk(8, domain.RolePlanner, 0, "", domain.AttemptStateFinished),
	}}
	for _, tt := range []struct {
		name     string
		revision int
		phase    domain.PhaseID
		role     domain.Role
		want     int
	}{
		{"implementers of phase-01, revision 1: Abandoned is not counted", 1, phase1, domain.RoleImplementer, 3},
		{"evaluators of phase-01", 1, phase1, domain.RoleEvaluator, 1},
		{"implementers of phase-02", 1, phase2, domain.RoleImplementer, 1},
		{"another revision", 2, phase1, domain.RoleImplementer, 1},
		{"no such Phase", 1, "phase-99", domain.RoleImplementer, 0},
		{"a role without Attempts there", 1, phase2, domain.RoleEvaluator, 0},
		{"the planner belongs to no Phase", 1, phase1, domain.RolePlanner, 0},
	} {
		if got := s.PhaseAttemptCount(tt.revision, tt.phase, tt.role); got != tt.want {
			t.Errorf("%s: PhaseAttemptCount = %d, want %d", tt.name, got, tt.want)
		}
	}
	if got := (State{}).PhaseAttemptCount(1, phase1, domain.RoleImplementer); got != 0 {
		t.Errorf("the empty State: %d", got)
	}
}

// verifying builds a verification interval of the Phase of the revision from
// start to end, in minutes after baseTime. A negative end leaves it open.
func verifying(revision int, phase domain.PhaseID, start, end float64) VerificationInterval {
	v := VerificationInterval{Revision: revision, PhaseID: phase, Start: at(start)}
	if end >= 0 {
		v.End = at(end)
	}
	return v
}

// The verification intervals count as active time next to the Attempts, and
// overlapping intervals count once (SPEC §11.2).
func TestActiveTimeIncludesTheVerificationIntervals(t *testing.T) {
	const impl = domain.RoleImplementer
	finalCheck := verifying(0, "", 100, 130) // the final verification belongs to no Phase
	tests := []struct {
		name          string
		attempts      []Attempt
		verifications []VerificationInterval
		run           time.Duration
		phase1        time.Duration // PhaseActiveTime of phase-01 of revision 1
	}{
		{"a verification alone", nil, []VerificationInterval{verifying(1, phase1, 0, 7)}, minutes(7), minutes(7)},
		{"a verification after the Attempt ended adds to it",
			[]Attempt{span(1, impl, 1, phase1, 0, 10)}, []VerificationInterval{verifying(1, phase1, 10, 25)}, minutes(25), minutes(25)},
		{"a verification apart from the Attempt adds up",
			[]Attempt{span(1, impl, 1, phase1, 0, 10)}, []VerificationInterval{verifying(1, phase1, 20, 25)}, minutes(15), minutes(15)},
		{"a verification that overlaps an Attempt counts the overlap once",
			[]Attempt{span(1, impl, 1, phase1, 0, 10)}, []VerificationInterval{verifying(1, phase1, 5, 15)}, minutes(15), minutes(15)},
		{"a verification inside an Attempt of the same Phase adds nothing",
			[]Attempt{span(1, impl, 1, phase1, 0, 30)}, []VerificationInterval{verifying(1, phase1, 5, 10)}, minutes(30), minutes(30)},
		{"verifications of two Phases that run together are not added together",
			nil, []VerificationInterval{verifying(1, phase1, 0, 10), verifying(1, phase2, 0, 10)}, minutes(10), minutes(10)},
		{"the verification of another Phase is not the Phase's",
			[]Attempt{span(1, impl, 1, phase1, 0, 10)}, []VerificationInterval{verifying(1, phase2, 20, 30)}, minutes(20), minutes(10)},
		{"the verification of the same Phase in another revision is not the Phase's",
			nil, []VerificationInterval{verifying(2, phase1, 0, 10)}, minutes(10), 0},
		{"two verifications of one Phase, one after a retry", nil,
			[]VerificationInterval{verifying(1, phase1, 0, 4), verifying(1, phase1, 20, 26)}, minutes(10), minutes(10)},
		{"the final verification counts for the Run, and for no Phase",
			[]Attempt{span(1, impl, 1, phase1, 0, 10)}, []VerificationInterval{finalCheck}, minutes(40), minutes(10)},
		{"the final verification overlapping a verification counts once",
			nil, []VerificationInterval{verifying(1, phase1, 90, 110), finalCheck}, minutes(40), minutes(20)},
		{"an interval whose end is not after its start is empty", nil, []VerificationInterval{verifying(1, phase1, 5, 5)}, 0, 0},
		{"an interval that ends before it starts is empty", nil, []VerificationInterval{verifying(1, phase1, 9, 5)}, 0, 0},
	}
	now := at(1000)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := State{Attempts: tt.attempts, Verifications: tt.verifications}
			if got := s.RunActiveTime(now, 0); got != tt.run {
				t.Errorf("RunActiveTime = %v, want %v", got, tt.run)
			}
			if got := s.PhaseActiveTime(1, phase1, now, 0); got != tt.phase1 {
				t.Errorf("PhaseActiveTime = %v, want %v", got, tt.phase1)
			}
			// The Attempt filter and the verification filter select independently.
			attemptsOnly := s.ActiveTime(now, 0, nil, func(VerificationInterval) bool { return false })
			verificationsOnly := s.ActiveTime(now, 0, func(Attempt) bool { return false }, nil)
			if got, want := (State{Attempts: tt.attempts}).RunActiveTime(now, 0), attemptsOnly; got != want {
				t.Errorf("the Attempts alone: %v, ActiveTime without the verifications %v", got, want)
			}
			if got, want := (State{Verifications: tt.verifications}).RunActiveTime(now, 0), verificationsOnly; got != want {
				t.Errorf("the verifications alone: %v, ActiveTime without the Attempts %v", got, want)
			}
		})
	}
}

// A verification interval that was never closed is charged up to now and at most
// up to its start plus the Turn timeout, like an Attempt without a recorded end:
// the Run crashed while it verified, or the process is still running.
func TestActiveTimeChargesAnOpenVerificationInterval(t *testing.T) {
	open := verifying(1, phase1, 10, -1)
	tests := []struct {
		name    string
		now     float64
		timeout time.Duration
		want    time.Duration
	}{
		{"up to now", 17, 0, minutes(7)},
		{"up to now within the Turn timeout", 17, time.Hour, minutes(7)},
		{"a crash three hours ago costs the Turn timeout, not three hours", 190, time.Hour, time.Hour},
		{"without a Turn timeout the whole time is charged", 190, 0, minutes(180)},
		{"now before the start charges nothing", 5, 0, 0},
		{"now at the start charges nothing", 10, time.Hour, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := State{Verifications: []VerificationInterval{open}}
			if got := s.RunActiveTime(at(tt.now), tt.timeout); got != tt.want {
				t.Errorf("RunActiveTime = %v, want %v", got, tt.want)
			}
			if got := s.PhaseActiveTime(1, phase1, at(tt.now), tt.timeout); got != tt.want {
				t.Errorf("PhaseActiveTime = %v, want %v", got, tt.want)
			}
		})
	}
	// A closed interval is not cut by the Turn timeout.
	closed := State{Verifications: []VerificationInterval{verifying(1, phase1, 0, 90)}}
	if got, want := closed.RunActiveTime(at(500), time.Hour), minutes(90); got != want {
		t.Errorf("a closed interval: %v, want %v", got, want)
	}
}

// TestVerificationIntervalsOfAnEventDrivenRun: the reducer opens the interval of a
// Phase at PhaseVerificationStarted and closes it at the event that moves the
// Phase out of Verifying, whichever that is, and does the same for the Run at
// FinalVerificationStarted and the event that leaves FinalVerification.
func TestVerificationIntervalsOfAnEventDrivenRun(t *testing.T) {
	intervalsOf := func(s State) []VerificationInterval { return s.Verifications }
	// runIntervals returns the intervals of the Run itself: the Phases of a Run in
	// FinalVerification are Accepted and have intervals of their own.
	runIntervals := func(s State) []VerificationInterval {
		var out []VerificationInterval
		for _, v := range s.Verifications {
			if v.PhaseID == "" {
				out = append(out, v)
			}
		}
		return out
	}
	t.Run("a Phase is verified, then queued", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateRunning)
		if got := intervalsOf(r.state); len(got) != 0 {
			t.Fatalf("intervals before verification: %+v", got)
		}
		id := r.lastAttempt()
		r.finish(id)
		r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: id})
		started := timeAt(r.state.LastSeq)
		want := []VerificationInterval{{Revision: 1, PhaseID: phase1, Start: started}}
		if got := intervalsOf(r.state); !reflect.DeepEqual(got, want) {
			t.Fatalf("open interval %+v, want %+v", got, want)
		}
		if got := r.state.PhaseActiveTime(1, phase1, started.Add(time.Minute), 0); got < time.Minute {
			t.Errorf("the open interval is not charged: %v", got)
		}
		r.do(r.queued(phase1))
		queued := timeAt(r.state.LastSeq)
		want[0].End = queued
		if got := intervalsOf(r.state); !reflect.DeepEqual(got, want) {
			t.Fatalf("closed interval %+v, want %+v", got, want)
		}
		// The interval is charged for what it lasted, whenever it is measured.
		if got := r.state.PhaseActiveTime(1, phase1, queued.Add(24*time.Hour), time.Hour); got < queued.Sub(started) {
			t.Errorf("the closed interval is charged %v, want at least %v", got, queued.Sub(started))
		}
		r.do(r.intent(phase1))
		r.do(r.accepted(phase1))
		if got := intervalsOf(r.state); !reflect.DeepEqual(got, want) {
			t.Errorf("integrating changed the intervals: %+v", got)
		}
	})
	t.Run("whatever leaves Verifying closes the interval", func(t *testing.T) {
		for name, leave := range map[string]func(r *run) domain.Payload{
			"a failed check": func(r *run) domain.Payload {
				return domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseChecksFailed}
			},
			"a review": func(r *run) domain.Payload { return domain.PhaseEvaluationStarted{Revision: 1, PhaseID: phase1} },
			"an unknown state": func(r *run) domain.Payload {
				return domain.PhaseSuspended{Revision: 1, PhaseID: phase1, To: domain.PhaseStateRecoveryRequired, ResumeState: domain.PhaseStateVerifying}
			},
			"supersession": func(r *run) domain.Payload { return domain.PhaseSuperseded{Revision: 1, PhaseID: phase1} },
		} {
			t.Run(name, func(t *testing.T) {
				r := reachPhase(t, domain.PhaseStateVerifying)
				r.do(leave(r))
				got := intervalsOf(r.state)
				if len(got) != 1 || !got[0].End.Equal(timeAt(r.state.LastSeq)) {
					t.Errorf("intervals %+v, want one that ends at the event", got)
				}
			})
		}
	})
	t.Run("a second verification opens a second interval", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateVerifying)
		r.do(domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseChecksFailed})
		r.do(domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
		id := r.implement(phase1)
		r.finish(id)
		r.do(domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: id})
		got := intervalsOf(r.state)
		if len(got) != 2 || got[0].End.IsZero() || !got[1].End.IsZero() {
			t.Fatalf("intervals %+v, want a closed one and an open one", got)
		}
	})
	t.Run("a Phase that is reconciled into Verifying is charged again", func(t *testing.T) {
		r := reachPhase(t, domain.PhaseStateVerifying)
		r.do(domain.PhaseSuspended{Revision: 1, PhaseID: phase1, To: domain.PhaseStateRecoveryRequired, ResumeState: domain.PhaseStateVerifying})
		r.do(domain.PhaseReconciled{Revision: 1, PhaseID: phase1, To: domain.PhaseStateVerifying})
		got := intervalsOf(r.state)
		if len(got) != 2 || got[0].End.IsZero() || !got[1].End.IsZero() {
			t.Fatalf("intervals %+v, want a closed one and an open one", got)
		}
	})
	t.Run("final verification", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting).acceptAll()
		r.do(r.finalStarted())
		started := timeAt(r.state.LastSeq)
		if got, want := runIntervals(r.state), []VerificationInterval{{Start: started}}; !reflect.DeepEqual(got, want) {
			t.Fatalf("open interval %+v, want %+v", got, want)
		}
		// The Planner Attempt of the prefix is charged as well; the open interval
		// adds what has passed since its start.
		if got := r.state.RunActiveTime(started.Add(time.Minute), 0) - r.state.RunActiveTime(started, 0); got != time.Minute {
			t.Errorf("the open interval is charged %v after a minute, want a minute", got)
		}
		if got := r.state.PhaseActiveTime(1, phase1, started.Add(time.Minute), 0) - r.state.PhaseActiveTime(1, phase1, started, 0); got != 0 {
			t.Errorf("a Phase is charged the final verification: %v", got)
		}
		r.do(r.completed())
		got := runIntervals(r.state)
		if len(got) != 1 || !got[0].End.Equal(timeAt(r.state.LastSeq)) || got[0].PhaseID != "" || got[0].Revision != 0 {
			t.Errorf("intervals %+v, want the final verification, closed at RunCompleted", got)
		}
	})
	t.Run("the Run leaves final verification by suspension, resumes into it and by cancellation", func(t *testing.T) {
		r := reachRun(t, domain.RunStateFinalVerification)
		r.suspend(domain.RunStateBlocked)
		if got := runIntervals(r.state); len(got) != 1 || !got[0].End.Equal(timeAt(r.state.LastSeq)) {
			t.Fatalf("after the suspension: %+v", got)
		}
		r.do(domain.RunResumed{To: domain.RunStateFinalVerification})
		if got := runIntervals(r.state); len(got) != 2 || !got[1].End.IsZero() || !got[1].Start.Equal(timeAt(r.state.LastSeq)) {
			t.Fatalf("after the resumption: %+v", got)
		}
		r.do(domain.RunCancelled{Reason: domain.CancelReasonUserRequest})
		if got := runIntervals(r.state); len(got) != 2 || !got[1].End.Equal(timeAt(r.state.LastSeq)) {
			t.Fatalf("after the cancellation: %+v", got)
		}
	})
	t.Run("final verification that fails returns to Planning", func(t *testing.T) {
		r := reachRun(t, domain.RunStateFinalVerification)
		r.do(domain.ReplanningStarted{Cause: domain.ReplanCauseFinalVerificationFailed})
		if got := runIntervals(r.state); len(got) != 1 || !got[0].End.Equal(timeAt(r.state.LastSeq)) {
			t.Fatalf("intervals %+v", got)
		}
	})
	t.Run("a Run that goes to the final evaluation closes it", func(t *testing.T) {
		r := reachRun(t, domain.RunStateFinalVerification)
		r.do(domain.FinalEvaluationStarted{})
		if got := runIntervals(r.state); len(got) != 1 || !got[0].End.Equal(timeAt(r.state.LastSeq)) {
			t.Fatalf("intervals %+v", got)
		}
	})
	t.Run("a rejected event opens nothing", func(t *testing.T) {
		r := reachRun(t, domain.RunStateExecuting)
		r.reject(domain.FinalVerificationStarted{Commit: commitFrom("not the head")}, ErrInvalidEvent)
		if got := intervalsOf(r.state); len(got) != 0 {
			t.Errorf("intervals %+v", got)
		}
	})
}
