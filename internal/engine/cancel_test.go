package engine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/storage"
)

// Cancellation (SPEC §6 row run-26, invariants 11 and 16, §15; R-CLI-08): Run.Cancel, the
// request file that another process writes and the control loop polls, and Engine.Cancel,
// which writes the request while another process holds the Run and cancels a Run that nobody
// holds under the lock.

// cancelPoll is the poll interval of these tests: a duration that nothing else of a pipeline
// uses, so that a test waits for the poll timer with fakeclock.WaitForDuration and never
// counts timers.
const cancelPoll = 7 * time.Second

// held starts a Run whose first Implementer is held by a gate that nothing ever closes, so
// that it ends only when it is cancelled (the fake runtime lets a cancellation win over an
// open gate). The Run is driven by an Execute that waits in a goroutine: it returns the
// pipeline, the Run and the channel that the Execute answers on. The Implementer of phase-01
// is Running when it returns, and the Run is idle. The engine polls every cancelPoll.
func held(t *testing.T, mods ...func(*config.Config)) (*pipeline, *Run, <-chan settled) {
	t.Helper()
	started := make(chan fake.Call, 4)
	gate := make(chan struct{})
	output := validOutput(t)
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Gate: gate, Started: started, Output: output}
	})
	p := newPipeline(t, rt, func(o *Options) { o.PollInterval = cancelPoll })
	p.cfg = pipelineConfig(t, mods...)
	run := p.create(planBytes(t, samplePlan()))
	done := executeAsync(t, run)
	receiveCall(t, started, "the Implementer of phase-01")
	// The loop commits AttemptStarted after the worker reports the launch: a test that looks at
	// the journal waits until the Run is idle.
	waitForAttempt(t, run, onlyAttempt(t, stateOf(t, run), domain.RoleImplementer).ID, domain.AttemptStateRunning)
	return p, run, done
}

// requireCancelledWhileImplementing checks everything that a cancellation of a Run whose
// Implementer of phase-01 runs must leave: the Run is Cancelled with the reason user_request,
// the Attempt ended Cancelled with the cancel cause requested in its Turn record, the journal
// ends with AttemptCancelled and RunCancelled and holds no suspension and no recovery of a
// Phase (the driver took no step while the cancellation was under way), the Phase keeps the
// state that it had, the state and its replay agree, and the worktree of the Phase is still
// there: Bellona deletes nothing.
func requireCancelledWhileImplementing(t *testing.T, p *pipeline, run *Run, s projection.State) {
	t.Helper()
	runDir := p.runDir(run.ID())
	if s.Run.State != domain.RunStateCancelled || s.Run.CancelReason != domain.CancelReasonUserRequest || len(s.Run.Suspensions) != 0 {
		t.Fatalf("the Run is %s with the cancel reason %q and suspensions %+v, want Cancelled by user_request", s.Run.State, s.Run.CancelReason, s.Run.Suspensions)
	}
	a := implementerOf(t, s, phase1)
	if a.State != domain.AttemptStateCancelled {
		t.Errorf("the Implementer Attempt is %s, want Cancelled", a.State)
	}
	if rec := readTurnRecord(t, runDir, a.ID); rec.Stop != domain.StopCauseCancelled || rec.CancelCause != artifact.CancelCauseRequested {
		t.Errorf("the Turn record says stop %q and cancel cause %q, want cancelled and requested", rec.Stop, rec.CancelCause)
	}
	lines := journalLines(t, runDir)
	if n := len(lines); n < 2 || lines[n-2] != "AttemptCancelled" || lines[n-1] != "RunCancelled" {
		t.Errorf("the journal ends with %v, want AttemptCancelled and RunCancelled", lines[max(0, len(lines)-3):])
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "RunSuspended") || strings.HasPrefix(l, "PhaseRecovering") || strings.HasPrefix(l, "PhaseSuspended") {
			t.Errorf("the journal holds %q: nothing but the completion events of the Attempts is committed while a cancellation is under way", l)
		}
	}
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateRunning {
		t.Errorf("phase-01 is %s, want Running: a cancellation decides nothing about a Phase", got)
	}
	equalStates(t, "the state of the handle and the replay of the journal", s, replayed(t, runDir))
	if _, err := os.Stat(p.worktreeRound(run, domain.PhaseWorktree(1, phase1), 1)); err != nil {
		t.Errorf("the worktree of the cancelled Phase is gone: %v", err)
	}
	if p.rt.Starts() != 1 {
		t.Errorf("%d executions were started, want only the first Implementer", p.rt.Starts())
	}
}

// Run.Cancel stops dispatch, cancels the running Attempt (the cause is requested), waits for
// its completion event, commits RunCancelled and answers the Execute that waited, which
// returns the Cancelled state. A Run that is cancelled can be cancelled and resumed no more.
func TestCancelRunStopsTheRunningAttemptAndCancelsTheRun(t *testing.T) {
	p, run, done := held(t)

	if err := run.Cancel(testCtx(t)); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	s := awaitSettled(t, done)

	requireCancelledWhileImplementing(t, p, run, s)
	if got := stateOf(t, run); got.Run.State != domain.RunStateCancelled {
		t.Errorf("State after Cancel is %s, want Cancelled", got.Run.State)
	}
	requireIs(t, run.Cancel(testCtx(t)), ErrTerminal)
	requireIs(t, run.Resume(testCtx(t)), ErrTerminal)
	// Execute on a Cancelled Run returns its state, like on a Completed one, and does nothing.
	events := len(readEvents(t, p.runDir(run.ID())))
	if again := execute(t, run); again.Run.State != domain.RunStateCancelled {
		t.Errorf("a later Execute returned the state %s", again.Run.State)
	}
	if got := len(readEvents(t, p.runDir(run.ID()))); got != events {
		t.Errorf("a later Execute committed %d events", got-events)
	}
	// Nothing launches in a Run that is gone.
	if _, err := run.startAttempt(testCtx(t), implementerSpec(t, phase2)); err == nil {
		t.Error("an Attempt was launched in a Cancelled Run")
	}
}

// While a cancellation is under way the driver takes no step: with two Implementers running, the
// one that ends first is not settled (no PhaseRecovering, no suspension, no dispatch), and
// RunCancelled follows the completion event of the second.
func TestCancelRunHoldsTheDriverWhileTheOtherAttemptsEnd(t *testing.T) {
	started := make(chan fake.Call, 2)
	gate := make(chan struct{}) // never closed: the Implementers end only when cancelled
	output := validOutput(t)
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Gate: gate, Started: started, Output: output}
	})
	p := driven(t, rt, withConcurrency(2))
	run := p.create(planBytes(t, independentPlan(phase1, phase2)))
	done := executeAsync(t, run)
	receiveCall(t, started, "the first Implementer")
	receiveCall(t, started, "the second Implementer")

	if err := run.Cancel(testCtx(t)); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	s := awaitSettled(t, done)

	runDir := p.runDir(run.ID())
	if s.Run.State != domain.RunStateCancelled || len(s.Run.Suspensions) != 0 {
		t.Fatalf("the Run is %s with %+v, want Cancelled", s.Run.State, s.Run.Suspensions)
	}
	// The loop may commit AttemptStarted of the second Implementer after the first one ended, so
	// the order of the Attempt events among themselves is not fixed: the journal ends with
	// RunCancelled, and every event before it that is not an Attempt event of a worker is older
	// than the cancellation.
	lines := journalLines(t, runDir)
	cancelled := 0
	for _, l := range lines {
		if l == "AttemptCancelled" {
			cancelled++
		}
	}
	if n := len(lines); n == 0 || lines[n-1] != "RunCancelled" || cancelled != 2 {
		t.Errorf("the journal ends with %v and holds %d AttemptCancelled, want RunCancelled last and two AttemptCancelled", lines[max(0, len(lines)-4):], cancelled)
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "PhaseRecovering") || strings.HasPrefix(l, "RunSuspended") {
			t.Errorf("the journal holds %q: the driver took a step during the cancellation", l)
		}
	}
	for _, id := range []domain.PhaseID{phase1, phase2} {
		if got := phaseOf(t, s, id).State; got != domain.PhaseStateRunning {
			t.Errorf("%s is %s, want Running: a cancellation decides nothing about a Phase", id, got)
		}
	}
}

// The Planner is cancelled like any other Attempt: the Run is cancelled, not blocked with
// limit_reached, which is what a Planner that ended Cancelled leads to when nothing stops the
// driver (the driver cannot tell a user cancellation from a limit).
func TestCancelRunCancelsAPlannerAttemptWithoutBlockingTheRun(t *testing.T) {
	started := make(chan fake.Call, 1)
	rt := plannerReturns(planBytes(t, samplePlan()), func(b *fake.Behavior) {
		b.Gate, b.Started = make(chan struct{}), started
	})
	p := plannedByTheEngine(t, rt)
	run := p.create(nil)
	done := executeAsync(t, run)
	receiveCall(t, started, "the Planner")

	if err := run.Cancel(testCtx(t)); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	s := awaitSettled(t, done)

	runDir := p.runDir(run.ID())
	if s.Run.State != domain.RunStateCancelled || len(s.Run.Suspensions) != 0 {
		t.Fatalf("the Run is %s with %+v, want Cancelled", s.Run.State, s.Run.Suspensions)
	}
	planner := onlyAttempt(t, s, domain.RolePlanner)
	if planner.State != domain.AttemptStateCancelled {
		t.Errorf("the Planner Attempt is %s, want Cancelled", planner.State)
	}
	lines := journalLines(t, runDir)
	if n := len(lines); n < 2 || lines[n-2] != "AttemptCancelled" || lines[n-1] != "RunCancelled" {
		t.Errorf("the journal ends with %v, want AttemptCancelled and RunCancelled", lines[max(0, len(lines)-3):])
	}
	requireNoImplementer(t, s)
}

// A Run that nothing runs is cancelled at once, with or without a driver: a Run that was
// never executed, whose preparation was never started, and a Blocked Run.
func TestCancelRunOfAnIdleRun(t *testing.T) {
	t.Run("a Run that was never executed", func(t *testing.T) {
		p := driven(t, completing(t))
		run := p.create(planBytes(t, samplePlan()))
		runDir := p.runDir(run.ID())
		if err := run.Cancel(testCtx(t)); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		s := stateOf(t, run)
		if s.Run.State != domain.RunStateCancelled || s.Run.CancelReason != domain.CancelReasonUserRequest {
			t.Errorf("the Run is %s (%q)", s.Run.State, s.Run.CancelReason)
		}
		if got := eventTypes(t, runDir); len(got) != 3 || got[2] != domain.EventRunCancelled {
			t.Errorf("the journal holds %v, want RunCreated, ManifestFrozen and RunCancelled", got)
		}
		// Nothing was prepared: Execute on the Cancelled Run does nothing.
		if after := execute(t, run); after.Run.State != domain.RunStateCancelled {
			t.Errorf("Execute returned %s", after.Run.State)
		}
		requireNoBellonaRef(t, p.repo)
		if _, err := os.Stat(p.workspaceRoot(run)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a worktree root was made for a Run that never ran: %v", err)
		}
	})
	t.Run("a Blocked Run", func(t *testing.T) {
		p, run := blockedByBaseline(t)
		runDir := p.runDir(run.ID())
		if err := run.Cancel(testCtx(t)); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		s := stateOf(t, run)
		if s.Run.State != domain.RunStateCancelled || len(s.Run.Suspensions) != 0 {
			t.Errorf("the Run is %s with %+v, want Cancelled and no suspension", s.Run.State, s.Run.Suspensions)
		}
		if last := lastEvent(t, runDir); last.Type != domain.EventRunCancelled {
			t.Errorf("the last event is %s", last.Type)
		}
		// The worktree of the failed preparation is still there.
		if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); len(rounds) != 1 {
			t.Errorf("the rounds are %v, want the one of the preparation", rounds)
		}
	})
}

// blockedByBaseline returns a pipeline and a Run whose baseline check fails, so that Execute
// leaves the Run Blocked with baseline_failed and the resume state Created. The driver stops
// in Planning (preparing).
func blockedByBaseline(t *testing.T) (*pipeline, *Run) {
	t.Helper()
	p, run, _ := blockedByBaselineWith(t)
	return p, run
}

// blockedByBaselineWith is blockedByBaseline that also returns the path of a file outside
// the repository: the baseline check passes when the file exists.
func blockedByBaselineWith(t *testing.T) (*pipeline, *Run, string) {
	t.Helper()
	fixed := filepath.Join(t.TempDir(), "environment-fixed")
	p := preparing(t, withCommands(nil, []string{"environment"}, map[string]config.Command{
		"environment": shell("test -e '" + fixed + "'"),
	}))
	run := p.create(nil)
	s := execute(t, run)
	if s.Run.State != domain.RunStateBlocked || suspension(t, s).Reason != domain.SuspendReasonBaselineFailed {
		t.Fatalf("the Run is %s with %+v, want Blocked by baseline_failed", s.Run.State, s.Run.Suspensions)
	}
	return p, run, fixed
}

// A job on the command lane is stopped and its result is dropped: a Run whose baseline check
// runs when it is cancelled ends Cancelled with nothing of the preparation committed (no
// RunPrepared, no suspension, no Attempt), and its worktree stays.
func TestCancelRunStopsTheJobOnTheCommandLane(t *testing.T) {
	fifo := newFifo(t)
	p := preparing(t, withCommands(nil, []string{"environment"}, map[string]config.Command{
		"environment": shell("echo up > '" + fifo + "'; exec sleep 3600"),
	}))
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)
	awaitFifo(t, fifo)

	if err := run.Cancel(testCtx(t)); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	s := awaitSettled(t, done)

	if s.Run.State != domain.RunStateCancelled || len(s.Run.Suspensions) != 0 || len(s.Attempts) != 0 {
		t.Fatalf("the Run is %s with %+v and %d Attempts, want Cancelled", s.Run.State, s.Run.Suspensions, len(s.Attempts))
	}
	if got := eventTypes(t, runDir); len(got) != 3 || got[2] != domain.EventRunCancelled {
		t.Errorf("the journal holds %v: the result of the stopped job commits nothing", got)
	}
	if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); len(rounds) != 1 {
		t.Errorf("the rounds are %v, want the one that the stopped job created", rounds)
	}
}

// The poll: another process writes the request file through Engine.Cancel, which reports
// CancelRequested while the first engine holds the Run; nothing happens until the loop polls,
// and advancing the fake clock by the poll interval makes it cancel the Run as Run.Cancel
// does. The request file stays where it is.
func TestCancelRequestFileCancelsTheRunThatAnotherEngineExecutes(t *testing.T) {
	p, run, done := held(t)
	id, runDir := run.ID(), p.runDir(run.ID())
	if err := p.fc.WaitForDuration(testCtx(t), cancelPoll); err != nil {
		t.Fatalf("the poll timer was not started: %v", err)
	}

	outcome, err := p.engine().Cancel(testCtx(t), id)

	if err != nil || outcome != CancelRequested {
		t.Fatalf("Cancel while another engine holds the Run = %q, %v, want %q", outcome, err, CancelRequested)
	}
	request := filepath.Join(runDir, domain.CancelRequestPath)
	if _, err := os.Stat(request); err != nil {
		t.Fatalf("the request file was not written: %v", err)
	}
	if s := stateOf(t, run); s.Run.State != domain.RunStateExecuting || implementerOf(t, s, phase1).State != domain.AttemptStateRunning {
		t.Fatalf("the Run is %s before the poll: the request is looked for when the poll timer fires", s.Run.State)
	}

	p.fc.Advance(cancelPoll)
	s := awaitSettled(t, done)

	requireCancelledWhileImplementing(t, p, run, s)
	if _, err := os.Stat(request); err != nil {
		t.Errorf("the request file is gone: Bellona never removes it (%v)", err)
	}
	// Asking again is harmless, and the Run is still held by the first engine.
	if outcome, err := p.engine().Cancel(testCtx(t), id); err != nil || outcome != CancelRequested {
		t.Errorf("a second Cancel = %q, %v, want %q", outcome, err, CancelRequested)
	}
}

// The loop looks every poll interval, not once: a poll that finds nothing starts the next
// one, and the request that arrives later is found by it.
func TestPollLooksAgainAfterAPollThatFoundNothing(t *testing.T) {
	p, run, done := held(t)
	id := run.ID()
	if err := p.fc.WaitForDuration(testCtx(t), cancelPoll); err != nil {
		t.Fatal(err)
	}
	p.fc.Advance(cancelPoll) // the first poll finds no request and arms the next
	if err := p.fc.WaitForDuration(testCtx(t), cancelPoll); err != nil {
		t.Fatalf("the poll was not started again: %v", err)
	}
	if s := stateOf(t, run); s.Run.State != domain.RunStateExecuting {
		t.Fatalf("the Run is %s: nothing was requested", s.Run.State)
	}

	if outcome, err := p.engine().Cancel(testCtx(t), id); err != nil || outcome != CancelRequested {
		t.Fatalf("Cancel = %q, %v", outcome, err)
	}
	p.fc.Advance(cancelPoll)
	s := awaitSettled(t, done)

	requireCancelledWhileImplementing(t, p, run, s)
}

// The default poll interval is one second, and a negative one is an error.
func TestPollIntervalDefaultsToOneSecond(t *testing.T) {
	started := make(chan fake.Call, 1)
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Gate: make(chan struct{}), Started: started, Output: validOutput(t)}
	})
	p := driven(t, rt)
	run := p.create(planBytes(t, samplePlan()))
	done := executeAsync(t, run)
	receiveCall(t, started, "the Implementer")
	if err := p.fc.WaitForDuration(testCtx(t), time.Second); err != nil {
		t.Fatalf("no poll timer of one second: %v", err)
	}
	if _, err := p.engine().Cancel(testCtx(t), run.ID()); err != nil {
		t.Fatal(err)
	}
	p.fc.Advance(time.Second)
	if s := awaitSettled(t, done); s.Run.State != domain.RunStateCancelled {
		t.Errorf("the Run is %s", s.Run.State)
	}

	if _, err := New(Options{StateRoot: p.root, PollInterval: -time.Second}); err == nil {
		t.Error("New accepted a negative poll interval")
	}
}

// A request that is found when Execute starts cancels the Run before anything else happens:
// a request that was written while no engine held the Run, or that an engine left behind.
func TestCancelRequestFoundWhenExecuteStartsCancelsBeforeAnythingElse(t *testing.T) {
	t.Run("a Run that was never prepared", func(t *testing.T) {
		rt := completing(t)
		p := driven(t, rt)
		run := p.create(planBytes(t, samplePlan()))
		id, runDir := run.ID(), p.runDir(run.ID())
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		if err := storage.RequestCancel(runDir, time.Now()); err != nil {
			t.Fatal(err)
		}
		before := markRepo(t, p.repo)

		reopened, _ := p.open(p.engine(), id, OpenParams{})
		s := execute(t, reopened)

		if s.Run.State != domain.RunStateCancelled || s.Run.CancelReason != domain.CancelReasonUserRequest {
			t.Fatalf("the Run is %s (%q), want Cancelled by user_request", s.Run.State, s.Run.CancelReason)
		}
		if got := eventTypes(t, runDir); len(got) != 3 || got[2] != domain.EventRunCancelled {
			t.Errorf("the journal holds %v: nothing may come before the cancellation", got)
		}
		if rt.Starts() != 0 || len(s.Attempts) != 0 {
			t.Errorf("%d executions and %d Attempts: no agent may start", rt.Starts(), len(s.Attempts))
		}
		before.requireUnchanged(t, p.repo)
		if rounds := p.worktreeRounds(reopened, domain.IntegrationWorktree); len(rounds) != 0 {
			t.Errorf("the Run was prepared (rounds %v) after the request", rounds)
		}
	})
	t.Run("a Blocked Run", func(t *testing.T) {
		p, run := blockedByBaseline(t)
		id, runDir := run.ID(), p.runDir(run.ID())
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		if err := storage.RequestCancel(runDir, time.Now()); err != nil {
			t.Fatal(err)
		}

		reopened, _ := p.open(p.engine(), id, OpenParams{})
		s := execute(t, reopened)

		if s.Run.State != domain.RunStateCancelled || len(s.Run.Suspensions) != 0 {
			t.Errorf("the Run is %s with %+v, want Cancelled", s.Run.State, s.Run.Suspensions)
		}
	})
	t.Run("a Completed Run ignores a request", func(t *testing.T) {
		p := driven(t, writing(t, chainFiles(), nil, nil))
		run := p.create(planBytes(t, samplePlan()))
		runDir := p.runDir(run.ID())
		if s := execute(t, run); s.Run.State != domain.RunStateCompleted {
			t.Fatalf("the Run is %s", s.Run.State)
		}
		if err := storage.RequestCancel(runDir, time.Now()); err != nil {
			t.Fatal(err)
		}
		events := len(readEvents(t, runDir))
		if s := execute(t, run); s.Run.State != domain.RunStateCompleted || len(readEvents(t, runDir)) != events {
			t.Errorf("a request cancelled a Completed Run: %s, %d events (were %d)", s.Run.State, len(readEvents(t, runDir)), events)
		}
	})
}

// Engine.Cancel of a Run that nobody holds opens it, commits RunCancelled for the suspended or
// idle Run, closes it and reports Cancelled, and it releases the Run lock. A Run that is
// cancelled cannot be cancelled again, and a Run that does not exist is not found.
func TestEngineCancelCancelsARunThatNobodyHolds(t *testing.T) {
	p, run := blockedByBaseline(t)
	id, runDir := run.ID(), p.runDir(run.ID())
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}

	outcome, err := p.engine().Cancel(testCtx(t), id)

	if err != nil || outcome != Cancelled {
		t.Fatalf("Cancel = %q, %v, want %q", outcome, err, Cancelled)
	}
	s := replayed(t, runDir)
	if s.Run.State != domain.RunStateCancelled || s.Run.CancelReason != domain.CancelReasonUserRequest || len(s.Run.Suspensions) != 0 {
		t.Errorf("the Run is %s (%q) with %+v", s.Run.State, s.Run.CancelReason, s.Run.Suspensions)
	}
	if _, err := os.Stat(filepath.Join(runDir, domain.CancelRequestPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a request file was written for a Run that nobody holds: %v", err)
	}
	// The lock was released: the Run opens again, and it is terminal.
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	if got := stateOf(t, reopened).Run.State; got != domain.RunStateCancelled {
		t.Errorf("the reopened Run is %s", got)
	}
	if err := reopened.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}

	if outcome, err := p.engine().Cancel(testCtx(t), id); !errors.Is(err, ErrTerminal) || outcome != "" {
		t.Errorf("Cancel of a Cancelled Run = %q, %v, want ErrTerminal", outcome, err)
	}
	if _, err := p.engine().Cancel(testCtx(t), "run-0123456789abcdef"); !errors.Is(err, storage.ErrRunNotFound) {
		t.Errorf("Cancel of a Run that does not exist: %v, want storage.ErrRunNotFound", err)
	}
	if _, err := p.engine().Cancel(testCtx(t), "not-a-run"); err == nil {
		t.Error("Cancel accepted an invalid Run ID")
	}
}

// Engine.Cancel of a Run that another process holds fails the request when it cannot be
// written: a Run directory that is a symbolic link is refused, nothing is written there.
func TestEngineCancelRefusesToWriteTheRequestThroughASymbolicLink(t *testing.T) {
	p, run, _ := held(t)
	id, runDir := run.ID(), p.runDir(run.ID())
	other := t.TempDir()
	if err := os.Rename(runDir, filepath.Join(other, string(id))); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, string(id)), runDir); err != nil {
		t.Fatal(err)
	}
	_, err := p.engine().Cancel(testCtx(t), id)
	if err == nil {
		t.Fatal("the request was written through a symbolic link")
	}
	if _, serr := os.Stat(filepath.Join(other, string(id), domain.CancelRequestPath)); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("the request reached the target: %v", serr)
	}
}

// ---------------------------------------------------------------------------
// What cancellation refuses: Attempts that are not reconciled
// ---------------------------------------------------------------------------

// crashHandle stops the handle of a Run at once, with a context that is done and with the
// Execute that waits still waiting: the Attempts that run stay Scheduled or Running in the
// journal, as a crash leaves them. It then closes the gate that holds their fake executions.
func crashHandle(t *testing.T, run *Run, gate chan struct{}, waiting <-chan settled) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = run.Close(ctx)
	close(gate)
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("the Execute that waited returned %v, want ErrClosed", r.err)
	}
}

// crashedImplementer runs a Run until its Implementer is started and then crashes the
// handle, so that the Attempt stays Running in the journal. It returns the pipeline, the Run
// ID and the number of events.
func crashedImplementer(t *testing.T) (p *pipeline, id domain.RunID, events int) {
	t.Helper()
	started := make(chan fake.Call, 1)
	gate := make(chan struct{})
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Gate: gate, Started: started, Output: validOutput(t)}
	})
	p = driven(t, rt)
	run := p.create(planBytes(t, samplePlan()))
	id = run.ID()
	waiting := executeAsync(t, run)
	receiveCall(t, started, "the Implementer")
	crashHandle(t, run, gate, waiting)
	return p, id, len(readEvents(t, p.runDir(id)))
}

// run-26 cancels a Run only when every active Attempt is terminated and reconciled. An
// Attempt that a crash left Running, and one that is Unknown, refuse the cancellation with
// ErrNeedsReconciliation and commit nothing, in the handle and through Engine.Cancel, and the
// refusal leaves the Run usable.
func TestCancelIsRefusedWhileAnAttemptIsNotReconciled(t *testing.T) {
	p, id, events := crashedImplementer(t)
	runDir := p.runDir(id)
	unchanged := func(what string) {
		t.Helper()
		if got := len(readEvents(t, runDir)); got != events {
			t.Errorf("%s committed %d events, want none", what, got-events)
		}
	}

	// A crash left the Attempt Running, with no execution in any handle.
	_, err := p.engine().Cancel(testCtx(t), id)
	requireIs(t, err, ErrNeedsReconciliation)
	if !strings.Contains(err.Error(), "a crash left it") || !strings.Contains(err.Error(), "M3") {
		t.Errorf("the refusal does not say why: %v", err)
	}
	unchanged("Engine.Cancel")

	reopened, _ := p.open(p.engine(), id, OpenParams{})
	requireIs(t, reopened.Cancel(testCtx(t)), ErrNeedsReconciliation)
	unchanged("Run.Cancel")
	if got := stateOf(t, reopened).Run.State; got != domain.RunStateExecuting {
		t.Errorf("the refused cancellation left the Run %s, want Executing", got)
	}

	// Execute marks the Attempt Unknown (attempt-10), which is no more reconciled.
	s := execute(t, reopened)
	if s.Run.State != domain.RunStateRecoveryRequired {
		t.Fatalf("the Run is %s, want RecoveryRequired", s.Run.State)
	}
	events = len(readEvents(t, runDir))
	err = reopened.Cancel(testCtx(t))
	requireIs(t, err, ErrNeedsReconciliation)
	if !strings.Contains(err.Error(), "unknown outcome") {
		t.Errorf("the refusal does not name the Attempt with the unknown outcome: %v", err)
	}
	unchanged("Run.Cancel of an Unknown Attempt")
	if err := reopened.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	_, err = p.engine().Cancel(testCtx(t), id)
	requireIs(t, err, ErrNeedsReconciliation)
	unchanged("Engine.Cancel of an Unknown Attempt")
}

// A cancelled execution that ends with an unknown outcome leaves no RunCancelled: the
// cancellation is answered with ErrNeedsReconciliation, the callers are not answered twice,
// and the driver goes on. The check is made again when nothing runs, because the Attempts
// that the cancellation asked to stop can end Unknown.
func TestCancelStepRefusesWhenACancelledExecutionEndedUnknown(t *testing.T) {
	p := newPipeline(t, nil)
	p.withoutPlanRuntime()
	run := p.env.create()
	runDir := p.runDir(run.ID())
	driveToExecuting(t, run, phase1)
	readyPhase(t, run, phase1)
	id := domain.AttemptID("attempt-ffffffffffffff02")
	proposeScheduled(t, run, domain.AttemptScheduled{AttemptID: id, Role: domain.RoleImplementer, PhaseID: phase1, Revision: 1})
	mustPropose(t, run, domain.AttemptStarted{AttemptID: id})
	mustPropose(t, run, domain.AttemptOutcomeUnknown{AttemptID: id})
	events := len(readEvents(t, runDir))
	l := p.loopOf(run) // closes the Run, which holds nothing: no execution runs

	answers := make(chan reply, 1)
	l.cancel = &cancellation{waiters: []chan reply{answers}}
	l.stepCancel()

	select {
	case r := <-answers:
		requireIs(t, r.err, ErrNeedsReconciliation)
	default:
		t.Fatal("the caller was not answered")
	}
	if l.cancel != nil {
		t.Error("the cancellation is still under way")
	}
	if got := len(readEvents(t, runDir)); got != events {
		t.Errorf("stepCancel committed %d events", got-events)
	}
	// Nothing runs: while it runs the cancellation waits.
	l.active = 1
	l.cancel = &cancellation{}
	l.stepCancel()
	if l.cancel == nil {
		t.Error("the cancellation ended while an execution still ran")
	}
}

// While a cancellation is under way nothing but the completion events of the Attempts is committed
// and nothing launches: the end of a cancelled execution does not block the Run for its time
// limit (the same end of an execution does when nobody cancels), a launch is refused with
// ErrCancelling, and so is a Resume.
func TestCancellationCommitsOnlyTheCompletionOfTheAttempts(t *testing.T) {
	// ended runs the end of a cancelled Implementer through the loop, with the Run time limit
	// used up, and returns the types of the events that it committed.
	ended := func(t *testing.T, cancelling bool) (*loop, []domain.EventType) {
		t.Helper()
		p := newPipeline(t, nil)
		p.cfg = pipelineConfig(t, func(c *config.Config) { c.Execution.Timeout = "1s" })
		p.withoutPlanRuntime()
		run := p.env.create()
		runDir := p.runDir(run.ID())
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		id := domain.AttemptID("attempt-ffffffffffffff03")
		proposeScheduled(t, run, domain.AttemptScheduled{AttemptID: id, Role: domain.RoleImplementer, PhaseID: phase1, Revision: 1})
		mustPropose(t, run, domain.AttemptStarted{AttemptID: id})
		before := len(readEvents(t, runDir))
		l := p.loopOf(run)
		l.policy = p.cfg
		l.workers = map[domain.AttemptID]*attemptWork{id: {cancel: make(chan struct{})}}
		l.active = 1
		if cancelling {
			l.cancel = &cancellation{}
		}
		p.fc.Advance(time.Minute) // the Attempt has run for longer than the Run time limit

		l.handleResult(workerResult{
			id: id, kind: resultDone, cancelCause: artifact.CancelCauseRequested,
			result: agent.Result{Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseCancelled},
		})
		return l, eventTypes(t, runDir)[before:]
	}

	l, got := ended(t, true)
	if !slices.Equal(got, []domain.EventType{domain.EventAttemptCancelled}) || l.state.Run.State != domain.RunStateExecuting {
		t.Errorf("the end of a cancelled execution committed %v and left the Run %s, want only AttemptCancelled", got, l.state.Run.State)
	}
	// The same end without a cancellation under way blocks the Run: the guard is what is tested.
	l, got = ended(t, false)
	if len(got) != 2 || got[1] != domain.EventRunSuspended || l.state.Run.State != domain.RunStateBlocked {
		t.Fatalf("without a cancellation the end committed %v and left the Run %s, want AttemptCancelled and the suspension for the Run time", got, l.state.Run.State)
	}

	// A launch and a Resume are refused while the cancellation lasts.
	l, _ = ended(t, true)
	rep := l.startAttempt(request{kind: reqStart, ctx: testCtx(t), spec: implementerSpec(t, phase1)})
	requireIs(t, rep.err, ErrCancelling)
	requireIs(t, l.resume(), ErrCancelling)
}

// The poll chain does not end while a cancellation is under way, because the cancellation can
// end refused (an execution ended Unknown) and its request stays; it ends with the Run.
func TestPollGoesOnWhileACancellationIsUnderWayAndEndsWithTheRun(t *testing.T) {
	p := newPipeline(t, nil)
	p.withoutPlanRuntime()
	l := p.loopOf(p.env.create())

	l.cancel = &cancellation{}
	l.pollFired()
	if l.poll == nil {
		t.Fatal("the poll chain ended while a cancellation was under way")
	}
	if err := p.fc.WaitForDuration(testCtx(t), time.Second); err != nil {
		t.Fatalf("no poll timer of the default interval: %v", err)
	}

	l.cancel, l.poll = nil, nil
	l.state.Run.State = domain.RunStateCancelled
	l.pollFired()
	if l.poll != nil {
		t.Error("the poll chain went on after the Run ended")
	}
}

// A request that cannot be carried out is logged once and stays: the poll keeps asking, and
// the loop does not fail.
func TestPollLogsARefusedRequestOnce(t *testing.T) {
	p, id, _ := crashedImplementer(t)
	logs := &logCapture{}
	reopened, _ := p.open(p.engine(func(o *Options) {
		o.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
		o.PollInterval = cancelPoll
	}), id, OpenParams{})
	if err := storage.RequestCancel(p.runDir(id), time.Now()); err != nil {
		t.Fatal(err)
	}

	s := execute(t, reopened) // the request is found at the start and refused: the Attempt is not reconciled
	if s.Run.State != domain.RunStateRecoveryRequired {
		t.Fatalf("the Run is %s, want RecoveryRequired: the Attempt is marked Unknown and nothing is cancelled", s.Run.State)
	}
	for range 3 {
		if err := p.fc.WaitForDuration(testCtx(t), cancelPoll); err != nil {
			t.Fatal(err)
		}
		p.fc.Advance(cancelPoll)
	}
	if err := p.fc.WaitForDuration(testCtx(t), cancelPoll); err != nil { // the poll that followed the last one
		t.Fatal(err)
	}
	// The request is refused for two reasons in turn, first while a crash has left the Attempt
	// Running and then, once Execute marked it Unknown, because its outcome is unknown. Each
	// reason is logged once, however often the poll asks.
	if n := logs.count("cannot be carried out", "a crash left it"); n != 1 {
		t.Errorf("the first refusal was logged %d times, want once", n)
	}
	if n := logs.count("cannot be carried out", "has an unknown outcome"); n != 1 {
		t.Errorf("the second refusal was logged %d times after four polls, want once", n)
	}
	if got := stateOf(t, reopened).Run.State; got != domain.RunStateRecoveryRequired {
		t.Errorf("the Run is %s", got)
	}
}

// logCapture collects what a logger writes, for a test that counts the records.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// count returns the number of lines that hold every text.
func (c *logCapture) count(texts ...string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, line := range strings.Split(c.buf.String(), "\n") {
		all := true
		for _, text := range texts {
			all = all && strings.Contains(line, text)
		}
		if all {
			n++
		}
	}
	return n
}
