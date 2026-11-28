package projection

import (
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
			if got := s.ActiveTime(now, 0, func(Attempt) bool { return true }); got != tt.want {
				t.Errorf("ActiveTime = %v, want %v", got, tt.want)
			}
			if got := s.ActiveTime(now, 0, nil); got != tt.want {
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
		{"a Running Attempt is charged up to now", running(10), 17, 0, minutes(7)},
		{"a Running Attempt that crashed three hours ago is charged the Turn timeout, not three hours", running(0), 180, time.Hour, time.Hour},
		{"without a Turn timeout the whole time is charged", running(0), 180, 0, minutes(180)},
		{"a Running Attempt within the Turn timeout is charged up to now", running(0), 30, time.Hour, minutes(30)},
		{"a Scheduled Attempt is charged from ScheduledAt", scheduled, 25, 0, minutes(15)},
		{"a Scheduled Attempt is capped at the Turn timeout too", scheduled, 600, 30 * time.Minute, minutes(30)},
		{"an Unknown Attempt without StartedAt is charged from ScheduledAt", unknown, 40, 0, minutes(30)},
		{"an Unknown Attempt that had started is charged from StartedAt", unknownStarted, 40, 0, minutes(29)},
		{"a WaitingForUser Attempt ends at UpdatedAt", waiting, 500, time.Hour, minutes(7)},
		{"a reconciled Attempt without StartedAt runs from ScheduledAt to its end", reconciled, 500, time.Hour, minutes(15)},
		{"an Abandoned Attempt that never started contributes nothing", abandoned, 500, 0, 0},
		{"an Abandoned Attempt that had started is charged to its end", abandonedAfterStart, 500, 0, minutes(18)},
		{"the Turn timeout does not cut an interval whose end is recorded", span(7, domain.RoleImplementer, 1, phase1, 0, 90), 500, time.Hour, minutes(90)},
		{"now before the start charges nothing", running(10), 5, 0, 0},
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
	// A filter by role.
	if got, want := s.ActiveTime(now, 0, func(a Attempt) bool { return a.Role == domain.RoleEvaluator }), minutes(25); got != want {
		t.Errorf("ActiveTime of the evaluators = %v, want %v", got, want)
	}
}

// TestActiveTimeOfAnEventDrivenRun measures a State that the reducer built.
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
	if got, want := r.state.PhaseActiveTime(1, phase1, started.StartedAt.Add(3*time.Minute), 0), 3*time.Minute; got != want {
		t.Errorf("a Running Attempt: PhaseActiveTime = %v, want %v", got, want)
	}
	r.do(domain.AttemptFinished{AttemptID: id, Output: ref(t, domain.AttemptOutputPath(id, 1))})
	ended := attemptOf(t, r.state, id)
	if got, want := r.state.PhaseActiveTime(1, phase1, ended.EndedAt.Add(time.Hour), 0), ended.EndedAt.Sub(ended.StartedAt); got != want {
		t.Errorf("an ended Attempt: PhaseActiveTime = %v, want %v", got, want)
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
