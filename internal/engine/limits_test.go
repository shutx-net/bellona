package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/testutil/fakeclock"
)

// The time and retry limits of the engine (SPEC §6 invariant 8, §11.2, §14.2;
// R-FSM-06, R-BUD-01, R-PROC-02 to R-PROC-04; T-01, T-05, T-15). Every test runs
// on a fakeclock.Clock that the engine uses for both its Clock and its After, so
// no test sleeps: a test waits for the deadline timer with WaitForDuration and
// for the Attempt to be Running before it advances the clock. The active time of
// an Attempt is charged from the commit of its launch intent (AttemptScheduled),
// and the deadline is measured from the same commit. In most tests the fake clock
// does not move between AttemptScheduled and AttemptStarted, so the two coincide;
// the tests with a slow launch (slowLaunch) move it in Start and so tell the start
// of the charge apart from the commit of AttemptStarted.

// limitsStart is the time at which the fake clock of the limit tests starts.
var limitsStart = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

// limitsEnv is an env whose engine runs on a fake clock.
type limitsEnv struct {
	*env
	fc *fakeclock.Clock
}

// newLimitsEnv makes an engine on a fake clock. execution is the inside of the
// execution member of the user layer of the configuration, such as
// `"timeout": "30m"`; it may be empty. rt may be nil when a mod sets the runtime.
func newLimitsEnv(t *testing.T, rt *fake.Runtime, execution string, mods ...func(*Options)) *limitsEnv {
	t.Helper()
	fc := fakeclock.New(limitsStart)
	all := append([]func(*Options){func(o *Options) { o.Clock, o.After = fc.Now, fc.After }}, mods...)
	v := newEnv(t, rt, all...)
	if execution != "" {
		v.cfg = configWith(t, `"execution": {`+execution+`}`)
	}
	return &limitsEnv{env: v, fc: fc}
}

// ready makes a Run in Executing whose Phases are Ready.
func (v *limitsEnv) ready(t *testing.T, phases ...domain.PhaseID) *Run {
	t.Helper()
	return readyRun(t, v.env, phases...)
}

// start launches an Implementer Attempt for the Phase, waits until its deadline
// timer is pending, and waits until the Attempt is Running, so that the clock is
// not advanced before the launch is confirmed. The time of the Attempt is charged
// from its launch intent, which the fake clock has not moved from here unless the
// runtime is a slowLaunch. It returns the Attempt.
func (v *limitsEnv) start(t *testing.T, run *Run, phase domain.PhaseID, deadline time.Duration) domain.AttemptID {
	t.Helper()
	id, err := run.startAttempt(testCtx(t), implementerSpec(t, phase))
	if err != nil {
		t.Fatalf("StartAttempt for %s: %v", phase, err)
	}
	if err := v.fc.WaitForDuration(testCtx(t), deadline); err != nil {
		t.Fatalf("no deadline timer of %s for %s: %v", deadline, phase, err)
	}
	waitForAttempt(t, run, id, domain.AttemptStateRunning)
	return id
}

// payloads returns the payloads of type P of the journal, in order.
func payloads[P domain.Payload](t testing.TB, runDir string) []P {
	t.Helper()
	var out []P
	for _, ev := range readEvents(t, runDir) {
		if p, ok := ev.Payload.(P); ok {
			out = append(out, p)
		}
	}
	return out
}

// awaitCut waits for the Attempt, which a limit must have cut, and checks that it
// ended Cancelled by the cancel cause: the state, the AttemptCancelled event with
// its Turn record, and the stop, outcome and cancel cause in the record.
func (v *limitsEnv) awaitCut(t *testing.T, run *Run, id domain.AttemptID, cause artifact.CancelCause) projection.Attempt {
	t.Helper()
	a, err := run.AwaitAttempt(testCtx(t), id)
	if err != nil {
		t.Fatalf("AwaitAttempt: %v", err)
	}
	if a.State != domain.AttemptStateCancelled || a.Turn.IsZero() || !a.Output.IsZero() {
		t.Fatalf("the Attempt is %s with output %+v and Turn record %+v, want Cancelled with a record and no output", a.State, a.Output, a.Turn)
	}
	runDir := v.runDir(run.ID())
	rec := readTurnRecord(t, runDir, id)
	if rec.Stop != domain.StopCauseCancelled || rec.CancelCause != cause || rec.Outcome != domain.OutcomeInterrupted {
		t.Errorf("the Turn record has stop %q, cancel cause %q and outcome %q; want cancelled, %q and interrupted",
			rec.Stop, rec.CancelCause, rec.Outcome, cause)
	}
	var events int
	for _, p := range payloads[domain.AttemptCancelled](t, runDir) {
		if p.AttemptID == id {
			events++
			if p.Turn != a.Turn {
				t.Errorf("the AttemptCancelled event refers to %+v, the state to %+v", p.Turn, a.Turn)
			}
		}
	}
	if events != 1 {
		t.Errorf("the journal has %d AttemptCancelled events for %s, want 1", events, id)
	}
	return a
}

// requireBlockedForRunTime checks that the Run is Blocked with limit_reached for
// the Run time limit, the top of its suspensions.
func requireBlockedForRunTime(t *testing.T, s projection.State, limit string) {
	t.Helper()
	if s.Run.State != domain.RunStateBlocked || len(s.Run.Suspensions) == 0 {
		t.Fatalf("the Run is %s with %d suspensions, want Blocked", s.Run.State, len(s.Run.Suspensions))
	}
	top := s.Run.Suspensions[len(s.Run.Suspensions)-1]
	want := "the Run time limit of " + limit + " is reached"
	if top.State != domain.RunStateBlocked || top.Reason != domain.SuspendReasonLimitReached ||
		top.ResumeState != domain.RunStateExecuting || top.Detail != want {
		t.Errorf("the suspension is %+v, want Blocked, limit_reached, resume Executing, %q", top, want)
	}
}

// requireRefused starts an Attempt that a limit must refuse. It checks the error
// (it matches ErrLimitReached and names the limit) and that the refusal left the
// Run directory, the runtime and the fake clock as they were: no commit, no
// launch and no timer.
func (v *limitsEnv) requireRefused(t *testing.T, run *Run, rt *fake.Runtime, phase domain.PhaseID, names string) {
	t.Helper()
	runDir := v.runDir(run.ID())
	before, events := fileSet(t, runDir), len(readEvents(t, runDir))
	starts, timers := rt.Starts(), v.fc.Pending()
	_, err := run.startAttempt(testCtx(t), implementerSpec(t, phase))
	requireIs(t, err, ErrLimitReached)
	if !strings.Contains(err.Error(), names) {
		t.Errorf("the refusal %q does not name %q", err, names)
	}
	sameFiles(t, "a refused StartAttempt", before, fileSet(t, runDir))
	if got := len(readEvents(t, runDir)); got != events {
		t.Errorf("the refusal committed %d events", got-events)
	}
	if rt.Starts() != starts || v.fc.Pending() != timers {
		t.Errorf("the refusal started the runtime (%d to %d starts) or a timer (%d to %d pending)", starts, rt.Starts(), timers, v.fc.Pending())
	}
}

// heldRuntime returns a fake runtime whose n-th execution ends only when
// release(n) is called or the Attempt is cancelled; it completes with a valid
// Implementation result. release(n) takes the number of the call, from 1.
func heldRuntime(t *testing.T) (rt *fake.Runtime, release func(call int)) {
	t.Helper()
	out := validOutput(t)
	gates := make([]chan struct{}, 8)
	for i := range gates {
		gates[i] = make(chan struct{})
	}
	rt = fakeRuntime(func(c fake.Call) fake.Behavior {
		return fake.Behavior{Gate: gates[c.Seq-1], Output: out}
	})
	return rt, func(call int) { close(gates[call-1]) }
}

// slowLaunch wraps a runtime so that every Start first moves the fake clock of the
// test forward by delay and then delegates: the launch takes delay of fake time, so
// AttemptStarted is committed delay after AttemptScheduled. Only Start is wrapped;
// Describe and Resume are the runtime's own.
type slowLaunch struct {
	agent.Runtime
	fc    *fakeclock.Clock
	delay time.Duration
}

func (r *slowLaunch) Start(ctx context.Context, req agent.Request) (agent.Execution, error) {
	r.fc.Advance(r.delay)
	return r.Runtime.Start(ctx, req)
}

// newSlowLaunchEnv makes a limitsEnv whose engine runs rt behind a slowLaunch that
// takes delay per launch.
func newSlowLaunchEnv(t *testing.T, rt *fake.Runtime, execution string, delay time.Duration) *limitsEnv {
	t.Helper()
	wrapper := &slowLaunch{Runtime: rt, delay: delay}
	v := newLimitsEnv(t, nil, execution, func(o *Options) { o.Runtime = wrapper })
	// No launch has happened yet, and the first request to the control loop that
	// follows is what starts the goroutine that reads fc, so the write is ordered.
	wrapper.fc = v.fc
	return v
}

// R-FSM-06, R-BUD-01, R-PROC-03, SPEC §11.2: the Run time cut leaves the used time
// at the limit although the launch took time. The deadline is measured when the
// launch intent is committed; an Attempt that is charged only from AttemptStarted
// would be charged limit minus the launch, the limit would not be reached, the Run
// would not be blocked, and the next launch would be accepted.
func TestRunTimeLimitCutBlocksTheRunAfterASlowLaunch(t *testing.T) {
	const launch = time.Second
	rt, _ := heldRuntime(t)
	v := newSlowLaunchEnv(t, rt, `"timeout": "10m"`, launch)
	run := v.ready(t, phase1, phase2)

	id := v.start(t, run, phase1, 10*time.Minute) // the clock is now one second past the intent
	started, ok := stateOf(t, run).Attempt(id)
	if !ok {
		t.Fatalf("the state has no Attempt %s", id)
	}
	if got := started.StartedAt.Sub(started.ScheduledAt); got != launch {
		t.Fatalf("the launch took %s between AttemptScheduled and AttemptStarted, want %s", got, launch)
	}
	v.fc.Advance(10*time.Minute - launch) // the deadline falls at ScheduledAt + 10m
	a := v.awaitCut(t, run, id, artifact.CancelCauseRunTimeLimit)
	if got := a.EndedAt.Sub(a.ScheduledAt); got != 10*time.Minute {
		t.Fatalf("the Attempt ended %s after its launch intent, want 10m", got)
	}

	s := stateOf(t, run)
	if got := s.RunActiveTime(v.fc.Now(), time.Hour); got < 10*time.Minute {
		t.Errorf("the Run active time is %s after the cut, below the limit of 10m", got)
	}
	requireBlockedForRunTime(t, s, "10m0s")
	// A further launch is refused for the Run time limit and changes nothing.
	v.requireRefused(t, run, rt, phase2, "Run time limit of 10m0s")
	equalStates(t, "Replay against the live state", stateOf(t, run), replayed(t, v.runDir(run.ID())))
}

// R-FSM-06, R-BUD-01, R-PROC-04, SPEC §11.2: the same for the Phase time cut. The
// Phase's next launch is refused with ErrLimitReached, where a charge from
// AttemptStarted would leave the Phase one launch short of its limit and accept it.
func TestPhaseTimeLimitCutRefusesTheNextLaunchAfterASlowLaunch(t *testing.T) {
	const launch = time.Second
	rt, _ := heldRuntime(t)
	v := newSlowLaunchEnv(t, rt, `"phaseTimeout": "10m"`, launch)
	run := v.ready(t, phase1)

	id := v.start(t, run, phase1, 10*time.Minute)
	v.fc.Advance(10*time.Minute - launch)
	a := v.awaitCut(t, run, id, artifact.CancelCausePhaseTimeLimit)
	if got := a.EndedAt.Sub(a.ScheduledAt); got != 10*time.Minute {
		t.Fatalf("the Attempt ended %s after its launch intent, want 10m", got)
	}
	s := stateOf(t, run)
	if got := s.PhaseActiveTime(1, phase1, v.fc.Now(), time.Hour); got < 10*time.Minute {
		t.Errorf("the Phase active time is %s after the cut, below the limit of 10m", got)
	}

	// The retry decision is the driver's; the test authorizes it, so that the limit
	// is the only reason for the refusal.
	mustPropose(t, run, domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseAttemptFailed})
	mustPropose(t, run, domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
	v.requireRefused(t, run, rt, phase1, "Phase time limit of 10m0s")
}

// R-PROC-02, R-PROC-04, R-FSM-06 (T-05): the Phase time limit cuts the running
// Attempt in stages, and the Phase's next launch is refused while the Run goes on.
func TestPhaseTimeLimitCutsTheAttemptAndRefusesTheNextLaunch(t *testing.T) {
	rt, _ := heldRuntime(t)
	v := newLimitsEnv(t, rt, `"phaseTimeout": "10m"`)
	run := v.ready(t, phase1, phase2)
	runDir := v.runDir(run.ID())

	id := v.start(t, run, phase1, 10*time.Minute)
	v.fc.Advance(10 * time.Minute)
	a := v.awaitCut(t, run, id, artifact.CancelCausePhaseTimeLimit)
	if got := a.EndedAt.Sub(a.StartedAt); got != 10*time.Minute {
		t.Errorf("the Attempt ran %s, want 10m", got)
	}

	s := stateOf(t, run)
	if s.Run.State != domain.RunStateExecuting || len(s.Run.Suspensions) != 0 {
		t.Errorf("the Run is %s with %d suspensions: a Phase limit does not block the Run", s.Run.State, len(s.Run.Suspensions))
	}
	if ph, _ := s.Phase(1, phase1); ph.State != domain.PhaseStateRunning {
		t.Errorf("the Phase is %s, want Running: the engine does not move it (the driver of M3 does)", ph.State)
	}
	if got := s.PhaseActiveTime(1, phase1, v.fc.Now(), time.Hour); got != 10*time.Minute {
		t.Errorf("the Phase active time is %s, want 10m", got)
	}

	// The retry decision is the driver's; the test authorizes it, so that the limit
	// is the only reason for the refusal.
	mustPropose(t, run, domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseAttemptFailed})
	mustPropose(t, run, domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
	v.requireRefused(t, run, rt, phase1, "Phase time limit of 10m0s")

	// Another Phase launches, with its own Phase time and the rest of the Run time.
	other := v.start(t, run, phase2, 10*time.Minute)
	v.fc.Advance(10 * time.Minute)
	v.awaitCut(t, run, other, artifact.CancelCausePhaseTimeLimit)
	s = stateOf(t, run)
	if s.Run.State != domain.RunStateExecuting {
		t.Errorf("the Run is %s after two Phase cuts, want Executing", s.Run.State)
	}
	if got := s.RunActiveTime(v.fc.Now(), time.Hour); got != 20*time.Minute {
		t.Errorf("the Run active time is %s, want 20m", got)
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// R-PROC-03, R-PROC-04, R-BUD-01 (T-01, T-15): two Attempts that run in parallel
// share one Run limit. They are cut together, the Run is blocked once, and the
// Run active time is 30m, not 55m.
func TestRunTimeLimitCutsParallelAttemptsTogether(t *testing.T) {
	rt, _ := heldRuntime(t)
	v := newLimitsEnv(t, rt, `"timeout": "30m"`)
	run := v.ready(t, phase1, phase2)
	runDir := v.runDir(run.ID())

	first := v.start(t, run, phase1, 30*time.Minute)
	v.fc.Advance(5 * time.Minute)
	// The second Attempt gets the remaining 25 minutes: the limit is wall-clock time.
	second := v.start(t, run, phase2, 25*time.Minute)
	v.fc.Advance(25 * time.Minute) // both deadlines fall at minute 30

	v.awaitCut(t, run, first, artifact.CancelCauseRunTimeLimit)
	v.awaitCut(t, run, second, artifact.CancelCauseRunTimeLimit)

	s := stateOf(t, run)
	requireBlockedForRunTime(t, s, "30m0s")
	if got := s.RunActiveTime(v.fc.Now(), time.Hour); got != 30*time.Minute {
		t.Errorf("the Run active time is %s, want 30m (not the 55m that adding the Attempts gives)", got)
	}
	if got := len(s.Run.Suspensions); got != 1 {
		t.Errorf("the Run has %d suspensions, want 1", got)
	}
	// The suspension follows the last completion: it is committed once nothing runs.
	events := readEvents(t, runDir)
	if last := events[len(events)-1]; last.Type != domain.EventRunSuspended {
		t.Errorf("the last event is %s, want RunSuspended", last.Type)
	}
	if n := len(payloads[domain.RunSuspended](t, runDir)); n != 1 {
		t.Errorf("the journal has %d RunSuspended events, want 1", n)
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
	if rt.Active() != 0 {
		t.Errorf("%d executions are still active", rt.Active())
	}
}

// R-PROC-03 (T-15): time in which no Attempt runs is not charged, so an Attempt
// after a pause gets the limit minus what the earlier Attempts ran.
func TestIdleTimeIsNotChargedToTheRunTimeLimit(t *testing.T) {
	rt, release := heldRuntime(t)
	v := newLimitsEnv(t, rt, `"timeout": "30m"`)
	run := v.ready(t, phase1, phase2)

	first := v.start(t, run, phase1, 30*time.Minute)
	v.fc.Advance(20 * time.Minute)
	release(1)
	if a, err := run.AwaitAttempt(testCtx(t), first); err != nil || a.State != domain.AttemptStateFinished {
		t.Fatalf("the first Attempt: %v, %+v", err, a)
	}
	if s := stateOf(t, run); s.Run.State != domain.RunStateExecuting {
		t.Fatalf("the Run is %s after 20m of a 30m limit", s.Run.State)
	}

	v.fc.Advance(15 * time.Minute) // nothing runs; the first Attempt's timer fires and changes nothing
	if got := stateOf(t, run).RunActiveTime(v.fc.Now(), time.Hour); got != 20*time.Minute {
		t.Errorf("after the pause the Run active time is %s, want 20m", got)
	}

	// 10 minutes of the limit remain, however long the pause was.
	second := v.start(t, run, phase2, 10*time.Minute)
	v.fc.Advance(10 * time.Minute)
	v.awaitCut(t, run, second, artifact.CancelCauseRunTimeLimit)
	s := stateOf(t, run)
	requireBlockedForRunTime(t, s, "30m0s")
	if got := s.RunActiveTime(v.fc.Now(), time.Hour); got != 30*time.Minute {
		t.Errorf("the Run active time is %s, want 30m", got)
	}
}

// R-FSM-06, R-BUD-01 (T-15): the retry limit refuses the launch that would be one
// Attempt too many, without a commit, and a policy amendment lifts it.
func TestRetryLimitRefusesTheThirdImplementerAttempt(t *testing.T) {
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Outcome: domain.OutcomeFailed, Detail: "the agent failed"}
	})
	v := newLimitsEnv(t, rt, `"maxPhaseRetries": 1`)
	run := v.ready(t, phase1, phase2)
	retry := func() {
		mustPropose(t, run, domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseAttemptFailed})
		mustPropose(t, run, domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
	}

	for n := 1; n <= 2; n++ { // the first Attempt and its one retry
		_, a := startAndAwait(t, run, implementerSpec(t, phase1))
		if a.State != domain.AttemptStateFailed {
			t.Fatalf("Attempt %d is %s, want Failed", n, a.State)
		}
		retry()
	}
	v.requireRefused(t, run, rt, phase1, "retry limit")
	if s := stateOf(t, run); s.Run.State != domain.RunStateExecuting {
		t.Errorf("the Run is %s: the retry limit of one Phase does not block the Run", s.Run.State)
	}
	if n := stateOf(t, run).PhaseAttemptCount(1, phase1, domain.RoleImplementer); n != 2 {
		t.Errorf("the Phase has %d Implementer Attempts, want 2", n)
	}

	// The limit is per Phase: another Phase has its own Attempts.
	if _, a := startAndAwait(t, run, implementerSpec(t, phase2)); a.State != domain.AttemptStateFailed {
		t.Errorf("the Attempt of the other Phase is %s", a.State)
	}

	// An amendment of maxPhaseRetries, made while the Run is Blocked, lifts the
	// refusal: the limit is read from the projected state.
	mustPropose(t, run, domain.RunSuspended{
		To: domain.RunStateBlocked, Reason: domain.SuspendReasonLimitReached, ResumeState: domain.RunStateExecuting,
		Detail: "the retry limit of phase-01 is reached",
	})
	mustPropose(t, run, domain.PolicyAmended{Changes: []domain.LimitChange{{Limit: domain.LimitMaxPhaseRetries, Previous: "1", New: "2"}}})
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	if _, a := startAndAwait(t, run, implementerSpec(t, phase1)); a.State != domain.AttemptStateFailed {
		t.Errorf("the third Attempt is %s", a.State)
	}
	retry()
	v.requireRefused(t, run, rt, phase1, "retry limit")
}

// A deadline that fires after the Attempt ended changes nothing, and one that
// fires while the process is still running asks the runtime to cancel but cannot
// change an outcome that the host reports for a process that ended on its own.
func TestDeadlineThatFiresAfterTheAttemptEndedChangesNothing(t *testing.T) {
	t.Run("after the end", func(t *testing.T) {
		rt, release := heldRuntime(t)
		v := newLimitsEnv(t, rt, `"phaseTimeout": "10m"`)
		run := v.ready(t, phase1)
		runDir := v.runDir(run.ID())
		id := v.start(t, run, phase1, 10*time.Minute)
		v.fc.Advance(time.Minute)
		release(1)
		before, err := run.AwaitAttempt(testCtx(t), id)
		if err != nil || before.State != domain.AttemptStateFinished {
			t.Fatalf("the Attempt: %v, %+v", err, before)
		}
		events := len(readEvents(t, runDir))
		stateBefore := stateOf(t, run)

		v.fc.Advance(time.Hour) // the deadline of 10m fires into a worker that is gone
		if _, err := run.AwaitAttempt(testCtx(t), id); err != nil {
			t.Fatal(err)
		}
		equalStates(t, "the state after the stale deadline", stateBefore, stateOf(t, run))
		if got := len(readEvents(t, runDir)); got != events {
			t.Errorf("the stale deadline committed %d events", got-events)
		}
		if rec := readTurnRecord(t, runDir, id); rec.Stop != "" || rec.CancelCause != "" || rec.OutputDiscarded {
			t.Errorf("record %+v: the Attempt ended on its own", rec)
		}
	})

	t.Run("while running, for a process that ends on its own", func(t *testing.T) {
		slow := newSlowRuntime(t, validOutput(t))
		v := newLimitsEnv(t, nil, `"phaseTimeout": "10m"`, func(o *Options) { o.Runtime = slow })
		run := v.ready(t, phase1)
		id := v.start(t, run, phase1, 10*time.Minute)
		v.fc.Advance(10 * time.Minute)
		waitFor(t, "the worker to cancel the execution at the deadline", func() bool { return slow.cancels.Load() == 1 })
		close(slow.release) // the host ignored the stop and ended with its result
		a, err := run.AwaitAttempt(testCtx(t), id)
		if err != nil {
			t.Fatal(err)
		}
		if a.State != domain.AttemptStateFinished {
			t.Fatalf("the Attempt is %s: the host reported a completion with no stop cause", a.State)
		}
		if rec := readTurnRecord(t, v.runDir(run.ID()), id); rec.Stop != "" || rec.CancelCause != "" || rec.OutputDiscarded || rec.Detail != "" {
			t.Errorf("record %+v: a cancel cause is allowed only for a stop that happened", rec)
		}
	})
}

// The deadline is the smallest remaining Phase or Run time, and the Run limit is
// named on a tie. With no limit that applies there is no deadline timer at all.
func TestDeadlineNamesTheNearestLimit(t *testing.T) {
	for _, tc := range []struct {
		name, execution string
		deadline        time.Duration
		cause           artifact.CancelCause
	}{
		{"the Run limit is nearer", `"timeout": "20m", "phaseTimeout": "30m"`, 20 * time.Minute, artifact.CancelCauseRunTimeLimit},
		{"the Phase limit is nearer", `"timeout": "40m", "phaseTimeout": "30m"`, 30 * time.Minute, artifact.CancelCausePhaseTimeLimit},
		{"a tie names the Run", `"timeout": "30m", "phaseTimeout": "30m"`, 30 * time.Minute, artifact.CancelCauseRunTimeLimit},
		{"only the Run limit is set", `"timeout": "45m"`, 45 * time.Minute, artifact.CancelCauseRunTimeLimit},
		{"the Phase limit is below the default Run limit", `"phaseTimeout": "15m"`, 15 * time.Minute, artifact.CancelCausePhaseTimeLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, _ := heldRuntime(t)
			v := newLimitsEnv(t, rt, tc.execution)
			run := v.ready(t, phase1)
			id := v.start(t, run, phase1, tc.deadline)
			if got := v.fc.Pending(); got != 1 {
				t.Errorf("%d timers are pending, want the one deadline", got)
			}
			v.fc.Advance(tc.deadline)
			v.awaitCut(t, run, id, tc.cause)
		})
	}

	t.Run("no time limit applies", func(t *testing.T) {
		rt, release := heldRuntime(t)
		v := newLimitsEnv(t, rt, "")
		run := v.ready(t, phase1)
		// The Run limit is lifted while the Run is Blocked, as a user may.
		mustPropose(t, run, domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonLimitReached, ResumeState: domain.RunStateExecuting})
		mustPropose(t, run, domain.PolicyAmended{Changes: []domain.LimitChange{{Limit: domain.LimitTimeout, Previous: "2h0m0s", New: "unlimited"}}})
		mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})

		id, err := run.startAttempt(testCtx(t), implementerSpec(t, phase1))
		if err != nil {
			t.Fatal(err)
		}
		waitForAttempt(t, run, id, domain.AttemptStateRunning)
		if got := v.fc.Pending(); got != 0 {
			t.Errorf("%d timers are pending, want none: no limit applies", got)
		}
		v.fc.Advance(1000 * time.Hour)
		release(1)
		if a, err := run.AwaitAttempt(testCtx(t), id); err != nil || a.State != domain.AttemptStateFinished {
			t.Fatalf("the Attempt: %v, %+v", err, a)
		}
		if s := stateOf(t, run); s.Run.State != domain.RunStateExecuting {
			t.Errorf("the Run is %s: with no limit it is never blocked", s.Run.State)
		}
	})
}

// SPEC §6.3: an amendment of the Run time limit, accepted while the Run is
// Blocked, followed by RunResumed lets the Run launch again; a resume without one
// finds the limit still exhausted and blocks the Run again at the next launch.
func TestPolicyAmendmentOfTheRunTimeLimitLetsTheRunContinue(t *testing.T) {
	rt, _ := heldRuntime(t)
	v := newLimitsEnv(t, rt, `"timeout": "30m"`)
	run := v.ready(t, phase1, phase2)
	runDir := v.runDir(run.ID())

	first := v.start(t, run, phase1, 30*time.Minute)
	v.fc.Advance(30 * time.Minute)
	v.awaitCut(t, run, first, artifact.CancelCauseRunTimeLimit)
	requireBlockedForRunTime(t, stateOf(t, run), "30m0s")

	// Resuming without an amendment: the next launch is refused and blocks the Run again.
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	events := len(readEvents(t, runDir))
	starts := rt.Starts()
	_, err := run.startAttempt(testCtx(t), implementerSpec(t, phase2))
	requireIs(t, err, ErrLimitReached)
	if !strings.Contains(err.Error(), "Run time limit of 30m0s") {
		t.Errorf("the refusal %q does not name the Run time limit", err)
	}
	all := readEvents(t, runDir)
	if len(all) != events+1 || all[events].Type != domain.EventRunSuspended || rt.Starts() != starts {
		t.Errorf("the refusal committed %d events (the last %s) and started %d executions; want only RunSuspended",
			len(all)-events, all[len(all)-1].Type, rt.Starts()-starts)
	}
	s := stateOf(t, run)
	requireBlockedForRunTime(t, s, "30m0s")
	if len(s.Run.Suspensions) != 1 {
		t.Errorf("the Run has %d suspensions, want 1", len(s.Run.Suspensions))
	}

	// The amendment: the limit is read from the projected state, so it applies.
	mustPropose(t, run, domain.PolicyAmended{Changes: []domain.LimitChange{{Limit: domain.LimitTimeout, Previous: "30m0s", New: "1h0m0s"}}})
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	if got := stateOf(t, run).Limits.Timeout; got != "1h0m0s" {
		t.Fatalf("the projected Run limit is %q", got)
	}
	second := v.start(t, run, phase2, 30*time.Minute) // 1h less the 30m that ran
	v.fc.Advance(30 * time.Minute)
	v.awaitCut(t, run, second, artifact.CancelCauseRunTimeLimit)
	s = stateOf(t, run)
	requireBlockedForRunTime(t, s, "1h0m0s")
	if got := s.RunActiveTime(v.fc.Now(), time.Hour); got != time.Hour {
		t.Errorf("the Run active time is %s, want 1h", got)
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// The Run is blocked only when nothing runs any more: a refusal for the Run limit
// while an execution still runs does not block it, and the last result does.
func TestRunTimeLimitBlocksTheRunOnlyWhenNothingRuns(t *testing.T) {
	slow := newSlowRuntime(t, validOutput(t)) // takes no notice of the stop
	v := newLimitsEnv(t, nil, `"timeout": "30m"`, func(o *Options) { o.Runtime = slow })
	run := v.ready(t, phase1, phase2)
	runDir := v.runDir(run.ID())

	id := v.start(t, run, phase1, 30*time.Minute)
	v.fc.Advance(30 * time.Minute)
	waitFor(t, "the worker to cancel the execution at the deadline", func() bool { return slow.cancels.Load() == 1 })

	// The limit is used up, and the execution has not ended: refuse, and do not block.
	events := len(readEvents(t, runDir))
	_, err := run.startAttempt(testCtx(t), implementerSpec(t, phase2))
	requireIs(t, err, ErrLimitReached)
	if got := len(readEvents(t, runDir)); got != events {
		t.Errorf("the refusal committed %d events while an execution was still running", got-events)
	}
	if s := stateOf(t, run); s.Run.State != domain.RunStateExecuting {
		t.Fatalf("the Run is %s while an execution is running", s.Run.State)
	}

	close(slow.release) // the host ends, on its own
	if a, err := run.AwaitAttempt(testCtx(t), id); err != nil || a.State != domain.AttemptStateFinished {
		t.Fatalf("the Attempt: %v, %+v", err, a)
	}
	s := stateOf(t, run)
	requireBlockedForRunTime(t, s, "30m0s")
	if got := s.RunActiveTime(v.fc.Now(), time.Hour); got != 30*time.Minute {
		t.Errorf("the Run active time is %s, want 30m", got)
	}
}

// R-FSM-06, R-PROC-03, SPEC §11.2: an Attempt that a crash left Running is
// charged up to the Turn timeout, so a Run that crashed during a Turn does not
// look unused. The Attempt is still uncertain, so the Run is refused its next
// launch but is not blocked: a Blocked Run must have no agent process, and the
// reconciliation of M3 decides.
func TestCrashedAttemptIsChargedUpToTheTurnTimeoutAndPreventsTheBlock(t *testing.T) {
	rt, _ := heldRuntime(t)
	v := newLimitsEnv(t, rt, `"timeout": "1h", "turnTimeout": "1h"`)
	run := v.ready(t, phase1, phase2)
	runDir := v.runDir(run.ID())
	crashed := v.start(t, run, phase1, time.Hour)

	// The crash: the handle stops at once, and the Attempt stays Running in the journal.
	done, cancel := context.WithCancel(context.Background())
	cancel()
	if err := run.Close(done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close with a done context: %v", err)
	}
	v.fc.Advance(3 * time.Hour)

	reopened, rep := v.open(v.eng, run.ID(), OpenParams{})
	if len(rep.UncertainAttempts) != 1 || rep.UncertainAttempts[0] != crashed {
		t.Fatalf("the uncertain Attempts are %v, want [%s]", rep.UncertainAttempts, crashed)
	}
	s := stateOf(t, reopened)
	if got := s.RunActiveTime(v.fc.Now(), time.Hour); got != time.Hour {
		t.Errorf("the Run active time is %s, want the Turn timeout of 1h, not the 3h that passed", got)
	}

	before, events, starts := fileSet(t, runDir), len(readEvents(t, runDir)), rt.Starts()
	_, err := reopened.startAttempt(testCtx(t), implementerSpec(t, phase2))
	requireIs(t, err, ErrLimitReached)
	if !strings.Contains(err.Error(), "Run time limit of 1h0m0s") {
		t.Errorf("the refusal %q does not name the Run time limit", err)
	}
	sameFiles(t, "the refused StartAttempt", before, fileSet(t, runDir))
	if got := len(readEvents(t, runDir)); got != events || len(payloads[domain.RunSuspended](t, runDir)) != 0 {
		t.Errorf("the refusal committed %d events; no RunSuspended may be committed while the Attempt is uncertain", got-events)
	}
	if s := stateOf(t, reopened); s.Run.State != domain.RunStateExecuting {
		t.Errorf("the Run is %s, want Executing", s.Run.State)
	}
	if rt.Starts() != starts {
		t.Errorf("the refusal started the runtime")
	}
}
