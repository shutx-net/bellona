package projection

import (
	"slices"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
)

// Active time (SPEC §11.2, R-PROC-03): the wall-clock time during which at least
// one agent process that Bellona supervises is running for a Phase or for the Run.
// Processes that run in parallel are not added together, so the active time is
// the length of the union of their intervals.
//
// The measurement lives in the projection and takes the current time as an
// argument, because the projection reads no clock. The seams for later
// milestones: M1b adds the intervals of the verification processes, and M2 adds
// one interval per continuation Turn of an Attempt.

// interval is a half-open stretch of wall-clock time.
type interval struct{ start, end time.Time }

// activeInterval returns the interval during which the Attempt may have had a
// process running, and whether it has one.
//
// Every interval starts at ScheduledAt, the commit of the launch intent, and not
// at StartedAt. The engine measures the deadline of a Run or Phase limit when it
// commits the launch intent and arms the timer right after, so an Attempt that is
// cut by its deadline has run for at least the remaining time when it is charged
// from the same point: the used time is then at or above the limit by
// construction, however long the launch took. Charging from StartedAt would leave
// the used time below the limit by the length of the launch, and the Run would not
// be blocked. The launch itself is charged, which is right too: the process may
// exist from the moment the intent is durable, and an Attempt in Scheduled or in
// Unknown, or one that reconciliation took out of Unknown, may have had one.
//
// An Abandoned Attempt that never started (no StartedAt) has no interval: it
// never ran. The interval ends at EndedAt, or at UpdatedAt for an Attempt that
// waits for the user. Any other Attempt has no recorded end, and is charged up to
// now, but at most up to its ScheduledAt plus the Turn timeout when turnTimeout is
// positive: that is the case of a Run that crashed during the Turn. An interval
// whose end is not after its start is empty.
func activeInterval(a Attempt, now time.Time, turnTimeout time.Duration) (interval, bool) {
	if a.StartedAt.IsZero() && a.State == domain.AttemptStateAbandoned {
		return interval{}, false
	}
	start := a.ScheduledAt
	var end time.Time
	switch {
	case !a.EndedAt.IsZero():
		end = a.EndedAt
	case a.State == domain.AttemptStateWaitingForUser:
		end = a.UpdatedAt
	default:
		end = now
		if turnTimeout > 0 {
			end = minTime(end, start.Add(turnTimeout))
		}
	}
	if !end.After(start) {
		return interval{}, false
	}
	return interval{start: start, end: end}, true
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// ActiveTime returns the length of the union of the active intervals of the
// Attempts for which match is true (see activeInterval for the interval of one
// Attempt). now is the current time, which the caller supplies, and turnTimeout is
// the Turn timeout, or 0 for none. Intervals that overlap are counted once: two
// Attempts that ran for the same ten minutes give ten minutes.
func (s State) ActiveTime(now time.Time, turnTimeout time.Duration, match func(Attempt) bool) time.Duration {
	var intervals []interval
	for _, a := range s.Attempts {
		if match != nil && !match(a) {
			continue
		}
		if iv, ok := activeInterval(a, now, turnTimeout); ok {
			intervals = append(intervals, iv)
		}
	}
	slices.SortFunc(intervals, func(x, y interval) int { return x.start.Compare(y.start) })
	var total time.Duration
	var current interval
	open := false
	for _, iv := range intervals {
		switch {
		case !open:
			current, open = iv, true
		case iv.start.After(current.end):
			total += current.end.Sub(current.start)
			current = iv
		case iv.end.After(current.end):
			current.end = iv.end
		}
	}
	if open {
		total += current.end.Sub(current.start)
	}
	return total
}

// RunActiveTime is the active time of every Attempt of the Run.
func (s State) RunActiveTime(now time.Time, turnTimeout time.Duration) time.Duration {
	return s.ActiveTime(now, turnTimeout, func(Attempt) bool { return true })
}

// PhaseActiveTime is the active time of the Attempts of one Phase of one Plan
// Revision: the Implementer Attempts and the Evaluator Attempts of its review.
func (s State) PhaseActiveTime(revision int, phaseID domain.PhaseID, now time.Time, turnTimeout time.Duration) time.Duration {
	return s.ActiveTime(now, turnTimeout, func(a Attempt) bool {
		return a.Revision == revision && a.PhaseID == phaseID
	})
}

// PhaseAttemptCount counts the Attempts of the role that belong to the Phase of
// the revision and are not Abandoned: an Attempt that was Abandoned never ran
// and does not consume a retry (SPEC §6, R-BUD-01).
func (s State) PhaseAttemptCount(revision int, id domain.PhaseID, role domain.Role) int {
	n := 0
	for _, a := range s.Attempts {
		if a.Revision == revision && a.PhaseID == id && a.Role == role && a.State != domain.AttemptStateAbandoned {
			n++
		}
	}
	return n
}
