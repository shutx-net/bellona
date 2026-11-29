package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/fsm"
	"github.com/shutx-net/bellona/internal/manifest"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/verification"
	"github.com/shutx-net/bellona/internal/workspace"
)

// The workflow driver (SPEC §6, §10; R-FSM-03). It is part of the control loop:
// it runs on the loop's goroutine and nowhere else, and it is the only code that
// decides which event comes next. Run.Execute starts it. From then on the loop
// calls advance after every request, worker result and job result, so the driver
// follows every change of the Run until the handle is closed.
//
// advance takes steps while step reports progress, and then answers the Execute
// calls that wait, when the Run is settled: terminal, suspended, or idle, which
// means that no worker and no job runs and step has nothing to do. step looks at
// the state of the Run and takes the one step that the state calls for:
//
//   - Created: prepare the Run (below);
//   - StrategySelection: commit StrategySelected, because M1b delegates no
//     decision to a Coordinator (SPEC §6);
//   - Planning: run the Planner Attempt and commit its plan candidate (below);
//   - PlanValidation: validate the plan candidate and commit PlanAccepted, or
//     block the Run (below);
//   - Executing: schedule the Phases of the accepted plan, verify their candidates and
//     integrate them (below, verify.go and integrate.go), and start the final
//     verification when every Phase is Accepted (final.go);
//   - FinalVerification: verify the final integration commit and complete the Run, or
//     block it (final.go);
//   - every other state (the suspended states and the terminal ones): nothing. A
//     Blocked Run goes on when the user resumes it (Run.Resume, run.go), and a Run in
//     RecoveryRequired waits for the reconciliation of M3.
//
// Two things come before every one of these steps (cancel.go). A cancellation that is
// under way has precedence over every step: while it lasts, nothing is committed but the
// completion events of the Attempts that it cancels, and the results of the jobs are
// dropped, until RunCancelled is committed. And an Attempt that a crash left Scheduled or
// Running, with no worker in this handle, is first marked Unknown (stepLeft), so that the
// steps below treat it like any other Attempt of unknown outcome and never launch it again.
//
// A step never calls advance, and it commits events only through the one commit
// path of the loop. A commit that the reducer or the contract refuses is a bug of
// the driver, not a storage failure: the driver stops and takes no step, and the
// error goes to the Execute calls that wait once no worker and no job is active
// (advance); the Attempts that run meanwhile are not interrupted, and their results are
// committed. Then driving is cleared, and a later Execute starts the driver again.
//
// # The command lane
//
// External commands (workspace setup, checks) and the Git work around them run in
// jobs. A job is a goroutine with a context of its own, a child of the context of
// the loop, and with everything that the loop prepared for it: paths, commands,
// log writers, the deadline channel. It reports one jobResult on the jobs channel
// and never touches the store, the projected state or the Run's files: the loop
// creates the logs and the job only fills them, the loop builds the evidence and
// the loop commits. M1b has one lane, so at most one job runs at a time across the
// Run: setup and checks of different Phases never run concurrently, because
// resource coordination arrives in M4 and SPEC §10 says to fall back to serial
// execution when safety cannot be established. The job counts in active like a
// worker, so Close waits for it; Close cancels the job, which stops its command in
// stages, and the result of a job that was cancelled, or that ends while the
// handle closes or has failed, commits nothing.
//
// # Run preparation
//
// A Run in Created is prepared by one job (SPEC §9, §10.2 step 1, §13): create the
// integration ref refs/bellona/runs/<run-id>/integration at the frozen base commit,
// add a fresh integration worktree <workspace root>/integration/<round> detached at
// that commit, run the commands of workspace.setup in order in it, and then, only
// when they all passed, every command of verification.requiredChecks, all of them
// even when one fails. Each command runs through internal/verification with the
// Turn timeout and the grace period of the frozen policy and no deadline: the
// preparation is not charged to the active time, and a command is bounded by its
// own timeout. The loop creates the two logs of every command first, at one run
// number for the whole preparation (the smallest that is free), and writes one
// evidence record for every command that ran, which names the worktree of the round
// as its workspace. The job creates the ref and the worktree, which no other process
// of the Run uses yet, so it is the only code that touches the integration ref
// before the first integration.
//
// One event refers to the evidence of every command of the preparation, so a policy whose
// workspace.setup and verification.requiredChecks name more commands than an event can
// refer to (256), or whose references do not fit in the record of the event (the longest
// run number and names are assumed: checkEvidenceFits), is refused before any ref, worktree
// or log exists: RunSuspended to Blocked with missing_environment, resume Created. Only the
// user can change the policy, and a resume without a change is refused again; without the
// bound RunPrepared would be refused by its own validation, and the driver would prepare
// again in a new round at every Execute.
//
// The integration worktree must be what a fresh worktree is after the setup (SPEC §13):
// the base commit with ignored byproducts only. When the commands of workspace.setup have all
// passed, and before the first baseline check, the job reads the status of the worktree. A
// tracked file that the setup changed, a HEAD that it moved, or a file that it left and that Git
// does not ignore (the job's Status reports it as added) ends the preparation: the Run is
// blocked with missing_environment, which names the first paths, before any check runs and
// before any agent exists. Such a setup would otherwise put its files into the change set of
// every Phase worktree (where they count as the Implementer's own change and fail the scope
// check, after an agent has run), or leave a tracked file other than the commit's, or, when it
// is not idempotent, fail the verification worktree of every candidate in turn.
//
// It ends in exactly one event, and in none of the three suspensions has an Attempt
// been scheduled: RunPrepared with the evidence of the setup and of the baseline;
// RunSuspended to Blocked with the reason missing_environment for a Git failure, a
// setup command that did not pass or a setup that left the worktree other than as a
// fresh one, whose resume state is Created; or
// RunSuspended to Blocked with the reason baseline_failed, with the evidence of
// every check. A Run that resumes to Created is prepared again, in a new round: the
// ref is the same (creating it is idempotent), the worktree is the smallest round
// whose path does not exist (see worktrees.go: integration/0002 when the first
// round created its directory, integration/0001 again when it did not), and the
// logs and the evidence of the new round go to the smallest free run number. The worktrees are created per round and never reused across
// rounds, never cleaned or reset and never deleted (R-WS-07): a byproduct that a
// setup command or a check left in the worktree of an earlier round can neither
// block a later round nor reach its baseline checks, and the files of the earlier
// round, its worktree, its evidence and its logs, stay as they were.

// # Planning
//
// No transition is added for the plan (SPEC §18): the Run passes through Planning
// and PlanValidation by the rows run-03 to run-07 and run-22.
//
// In Planning the driver launches one Planner Attempt in the integration worktree
// of the prepared Run (preparedWorktree), at the base commit, with the fixed input of
// the role (artifact.PlannerInput, R-CTX-02: the request of the task, the workspace,
// the base commit and the names of the configured commands, which the plan's
// verificationRefs may use) as attempts/<id>/input.json and its rendering as the
// instructions. The runtime that serves the Attempt is chosen by runtimeFor, from the
// manifest: the Planner-only plan runtime of a Run with a hand-written plan, built
// from the plan that the Run froze, or the engine's runtime. The driver decides what
// comes next from the projected state only, never from the workers it started, so an
// Attempt that a crash left Scheduled or Running is not launched again (invariant
// 11):
//
//   - Scheduled or Running: nothing. A worker of this handle will report it; one
//     that a crash left has no worker, and what to do about it is reconciliation, not
//     the driver's step;
//   - Finished: commit PlanGenerated with the Attempt's output (row run-04), after the
//     Attempt binding has been checked (checkPlannerResult, as the Implementer's is): it
//     must name the Planner Attempt as the latest one, no Phase and no plan revision, the
//     integration worktree of the prepared Run and the base commit of the Run (R-ART-02,
//     invariant 4). A binding that does not match, or that does not decode, blocks the Run
//     like an output that the contract refuses (limit_reached, resume Planning), a worktree
//     that cannot be found blocks it with missing_environment, and a binding that the store
//     cannot read fails the handle (SPEC §12.2);
//   - Failed, TimedOut or Cancelled: commit RunSuspended to Blocked, reason
//     limit_reached, resume Planning (row run-22). The Run-wide retry limit of the
//     Planner is zero in M1b, so a resumed Run that has no Planner Attempt to wait for
//     is blocked again at once (SPEC §6.3): the Planner is not launched a second
//     time;
//   - Unknown: once no worker and no job runs, commit RunSuspended to
//     RecoveryRequired, reason unknown_outcome, resume Planning (row run-24);
//   - no Attempt yet: launch one. A launch that cannot happen ends in a suspension
//     too, so that Execute never returns without saying why nothing runs: a missing
//     or unusable integration worktree, a runtime that the Run did not record for the
//     Planner, an engine without that runtime and the like block the Run with
//     missing_environment, resume Planning, and a limit that refuses the launch with
//     limit_reached.
//
// M1b never returns to Planning after PlanGenerated (no retry, no replanning, no
// change request), so the latest Planner Attempt of a Run in Planning is always one
// that has not produced the plan under validation. The milestones that add those
// returns must tell a Finished Attempt that was used already from one that was not.
//
// In PlanValidation the driver reads the plan candidate that PlanGenerated named,
// through the store, decodes and validates it with the contract of the Planner, and
// checks that every verificationRef names a command of the frozen policy
// (resolveVerificationRefs) and that the evidence of its verifications can be recorded
// under that policy (checkEvidenceBounds): one event refers to the evidence of every
// command of a verification, so a Phase whose candidate needs more than 256 references
// (workspace.setup, the mandatory checks of the Phase and the scope report), or a final
// verification that does (workspace.setup and the final checks of the whole plan), or
// whose references do not fit in an event, is refused here, before an Implementer runs
// and finds out. A valid plan is written, in its canonical form, at
// plans/rev-0001/plan.json and committed with PlanAccepted, with the Phases in plan
// order (row run-07; the row that asks for approval, run-06, is never taken because
// M1b requires requirePlanApproval to be false, checkAvailable). An invalid plan, or
// one that no longer decodes, ends in RunSuspended to Blocked, reason needs_user,
// resume PlanValidation (row run-22): only the user can change a plan, and M1b has
// no Planner retry (run-05 is never taken). A Run that is resumed without a change is
// blocked again with the same detail. The Planner contract already refuses a plan
// that does not decode or validate, so a plan that the engine's Planner returned
// reaches this step only with a verificationRef that the policy does not define.
//
// # Scheduling
//
// In Executing the driver dispatches the Phases of the accepted plan (SPEC §6, §10;
// R-SCH-03, R-SCH-06, R-INT-02, R-WS-03, R-CTX-02). Each step does the first of these
// that applies and starts again, so every event is one decision on the state that the
// events before it produced:
//
//  1. An Implementer Attempt of a Running Phase has ended (it is no longer Scheduled or
//     Running): a Finished one whose status is implemented and whose Attempt binding
//     describes the Attempt (checkBinding) moves the Phase to Verifying
//     (PhaseVerificationStarted, row phase-03) when its verification can start (the
//     command lane is free, dispatch is not stopped and no other Phase is Verifying),
//     and otherwise leaves it Running with its finished Attempt; another status moves it to Recovering
//     with the cause status_reported, a binding that does not match or an output that
//     cannot be read or decoded with output_invalid, a Failed Attempt with the error
//     class InvalidAgentOutput with output_invalid, any other Failed, TimedOut or
//     Cancelled Attempt with attempt_failed (rows phase-04); an Unknown one moves the
//     Phase to RecoveryRequired (phase-19). No retry is ever authorized: a Phase in
//     Recovering waits.
//  2. A Pending Phase whose dependencies are all Accepted becomes Ready (phase-01), one
//     Phase for each step, in plan order.
//  3. The first Ready Phase in plan order that no limit refuses is dispatched, when the
//     command lane is free, a slot is free and dispatch is not stopped. The slot is
//     reserved when the Phase is dispatched: the agent workers that run plus the Phase
//     being prepared never exceed execution.maxConcurrency, so a worker never waits for a
//     slot, and a slot is free again when the worker's final result has been committed
//     after Wait (the process reaped). With a maxConcurrency of 1 the Scheduler also keeps
//     one Phase in flight (SPEC §10, R-SCH-04, pulled forward from M4): no Phase of the
//     revision is Running, Verifying, Evaluating, IntegrationPending or Integrating, nor
//     waits in Recovering, RecoveryRequired or WaitingForUser (the next Phase only after
//     the current one is Accepted, Failed or Superseded, holdsThePhaseSlot), so that every
//     sequential plan integrates by fast-forward. A dispatch picks a fresh
//     round worktree <workspace root>/rev-0001/<phase-id>/<round> at Run.IntegrationHead
//     (freshWorktree), and one job on the command lane adds the worktree and runs the
//     workspace.setup commands in it. The loop chose the path, the commit, the fixed
//     input (artifact.ImplementerInput, R-CTX-02) and the logs before the job started, and
//     they travel with it; the job's result never decides them again. The evidence records
//     of the setup must fit in the events that refer to them, which the loop checks before the
//     worktree exists (checkEvidenceFits): more than 256 setup commands, or records that do not
//     fit in AttemptScheduled, stop the dispatch with missing_environment.
//  4. When the job has ended, and the Run is still Executing, the Phase still Ready, the
//     integration head still the commit of the worktree, dispatch not stopped and the driver
//     not failed, the Implementer Attempt is launched in the worktree through
//     loop.startAttempt, with the evidence of the setup finalized in the commit of
//     AttemptScheduled, which refers to it (its Evidence member: a file that no event refers to
//     is no artifact, SPEC §12.2). A Git failure or a setup command that did not pass stops
//     dispatch (below), and a launch that a limit refuses leaves the Phase Ready. The
//     evidence of a setup whose launch did not happen after it ran (a limit or another
//     reason refuses the launch, the Run changed, dispatch or the driver stopped) is kept
//     in memory and not written (keepEvidence); the next RunSuspended that the driver commits
//     refers to it, as many records as the event holds (attachKept), and otherwise only the
//     logs of the commands remain.
//  5. When nothing runs, the driver takes the first of these that applies: unknown outcome,
//     missing environment, the Run time limit, no progress (below).
//
// A Phase whose Implementer finished is verified before the next Phase is dispatched, as soon
// as the command lane is free and dispatch is not stopped (stepVerify, which comes between the
// readiness of the Phases and their dispatch; the loop commits PhaseVerificationStarted when the
// job starts): the job inspects every commit of the Phase's worktree against the base and its
// change set, snapshots it as a candidate commit, and runs the workspace setup and the
// mandatory checks in a fresh verification worktree at the candidate, and the loop commits
// PhaseIntegrationQueued, or PhaseRecovering with the cause scope_violation or checks_failed
// (rows phase-06 and phase-07). verify.go describes it.
// A Phase in Recovering waits there: no retry is ever authorized.
//
// A verified candidate is integrated by the loop itself, one at a time (stepIntegrate, which
// follows the verification and precedes the dispatch): a Phase that is Integrating is
// concluded first, and otherwise the first IntegrationPending Phase in plan order whose
// candidate was made on the integration head is integrated by fast-forward (rows phase-12
// and phase-13); a candidate that was made on another commit stays IntegrationPending.
// integrate.go describes it. When every Phase is Accepted and nothing runs, the driver
// commits FinalVerificationStarted (row run-11, stepFinalStart), and the Run is in
// FinalVerification, where final.go takes over.
//
// Dispatch stops, for the Phases that are not dispatched yet and for as long as the cause
// lasts, when an Attempt or a Phase is in an unknown state or a crash left an Attempt
// without a worker (the state says so, so a replay agrees) and when a setup command in a
// Phase worktree did not pass or the Phase's launch cannot happen (the loop remembers
// that in memory only: a resumed Run tries again in a new round). The Phases that run are not interrupted, and a suspension is committed
// only when no worker and no job runs (a suspended Run has no agent process, SPEC §6.3).
// A Phase whose verification job ended without a verdict stays Verifying until then, and
// is not charged for the wait: the suspension names it and the time at which the job ended
// (noteVerificationStopped, withVerificationStops).
// The precedence when the driver goes idle is: unknown_outcome (RecoveryRequired),
// missing_environment (Blocked, resume Executing, with the evidence of the setup), the
// Run time limit (limit_reached, the existing checkRunTime), and no_progress (Blocked, row
// run-13) when nothing runs, no Phase can be made Ready, dispatched, verified or
// integrated, and not every Phase is Accepted; a Phase that is Recovering after an
// Attempt, a scope or a check failure counts as waiting, and so does an IntegrationPending
// Phase whose candidate was made on another commit than the integration head (stranded:
// M1b merges nothing, decision OQ2). A Phase that is Evaluating or Integrating, and a
// Running Phase that has no worker (a crash left it, or its finished Attempt waits for the
// verification to start), keep the driver idle instead: a crash is reconciled by Open and
// Execute, not decided here. A Verifying Phase keeps it
// idle only while an Attempt that a crash left without a worker holds dispatch back;
// otherwise it is verified. A launch that the Phase time limit or the retry limit refuses
// leaves the Phase Ready and counts as no progress.
//
// The bookkeeping that the projected state does not hold (the Phase being prepared, the
// Phases that a limit refused until the next event, and a pending missing environment)
// lives in loop.sched, and a replay never depends on it.

// jobKind says what a job on the command lane does.
type jobKind int

const (
	// jobPrepare prepares the Run (prepareJob).
	jobPrepare jobKind = iota + 1
	// jobDispatch prepares the worktree of a Phase for its Implementer (dispatchJob).
	jobDispatch
	// jobVerify verifies the candidate of a Phase in Verifying (runVerify).
	jobVerify
	// jobFinal verifies the final integration commit in a fresh worktree (runFinal).
	jobFinal
)

// laneJob is the job on the command lane, as the loop knows it.
type laneJob struct {
	kind   jobKind
	cancel context.CancelFunc
}

// jobResult is what a job sends to the control loop. A job reports facts; the
// loop decides which events they become.
type jobResult struct {
	kind     jobKind
	prepare  prepareOutcome  // jobPrepare
	dispatch dispatchOutcome // jobDispatch
	verify   verifyOutcome   // jobVerify
	final    finalOutcome    // jobFinal
}

// startJob starts fn as the job of the command lane. The lane must be free. fn
// runs in a goroutine of its own with a context that Close, a failure of the
// handle and the end of the loop cancel; it may touch only what the loop handed
// it. Its result reaches the loop on the jobs channel, and the goroutine never
// blocks after the loop has stopped.
func (l *loop) startJob(kind jobKind, fn func(ctx context.Context) jobResult) {
	ctx, cancel := context.WithCancel(l.workCtx)
	l.job = &laneJob{kind: kind, cancel: cancel}
	l.active++
	out, done := l.jobs, l.done
	go func() {
		res := fn(ctx)
		res.kind = kind
		select {
		case out <- res:
		case <-done:
		}
	}()
}

// cancelJob asks the job on the command lane, if there is one, to stop. Its
// command is stopped in stages, and the result still arrives.
func (l *loop) cancelJob() {
	if l.job != nil {
		l.job.cancel()
	}
}

// handleJob turns the result of the job into events. The result of a job that
// ends while the handle is closing or has failed, or while the Run is being cancelled,
// commits nothing: Close or the cancellation stopped the job, or the Run stops, and a
// later Open and Execute do the work again.
func (l *loop) handleJob(res jobResult) {
	l.active--
	if l.job != nil {
		l.job.cancel() // releases the context
		l.job = nil
	}
	prep, ver, fin := l.sched.prep, l.sched.verify, l.sched.final
	switch res.kind {
	case jobDispatch:
		l.sched.prep = nil // the slot of the Phase is free again, whatever the result says
	case jobVerify:
		l.sched.verify = nil
	case jobFinal:
		l.sched.final = nil
	}
	switch {
	case l.failed != nil:
		return
	case l.closing:
		l.eng.logger.Info("a job on the command lane ended while the Run was closing; its result is dropped",
			"run", l.id)
		return
	case l.cancel != nil:
		l.eng.logger.Info("a job on the command lane ended while the Run was being cancelled; its result is dropped",
			"run", l.id)
		return
	}
	switch res.kind {
	case jobPrepare:
		l.finishPrepare(res.prepare)
	case jobDispatch:
		l.finishDispatch(prep, res.dispatch)
	case jobVerify:
		l.finishVerify(ver, res.verify)
	case jobFinal:
		l.finishFinal(fin, res.final)
	}
}

// execute serves an Execute request: it refuses a Run that M1b cannot drive, and
// otherwise starts the driver and queues the caller until the Run is settled.
func (l *loop) execute(req request) {
	if err := l.refuseExecute(); err != nil {
		req.reply <- reply{err: err}
		return
	}
	l.driving = true
	l.executing = append(l.executing, req.reply)
	// A request that another process left while no engine drove the Run, or while a
	// handle of it was closed, cancels the Run before anything else happens, and from
	// here on the poll looks for one every Options.PollInterval (cancel.go).
	if !l.state.Run.State.Terminal() {
		l.checkCancelRequest()
		l.armPoll()
	}
}

// refuseExecute says why the Run cannot be driven: the handle has failed or is
// closing, the Run has no repository or the engine has no Git (ErrNoRepository),
// or the frozen policy asks for something that M1b cannot honour
// (checkAvailable, which Create applied to the configuration of a Run with a
// repository already; the frozen policy is checked again, so that a Run that
// another engine created cannot start what this one cannot do). It reads nothing
// but the loop's own fields.
func (l *loop) refuseExecute() error {
	switch {
	case l.failed != nil:
		return l.failedErr()
	case l.closing:
		return ErrClosed
	case l.manifest.Repository == (manifest.RepositoryRecord{}):
		return fmt.Errorf("%w: the Run froze no repository, so there is nothing to execute", ErrNoRepository)
	case l.eng.git == nil:
		return fmt.Errorf("%w: the engine has no Git (Options.GitPath is empty)", ErrNoRepository)
	}
	return checkAvailable(l.policy, !l.manifest.Plan.IsZero())
}

// advance takes steps while the driver makes progress, and then answers the
// Execute calls that wait when the Run is settled. A handle that has failed or is
// closing is answered by fail and finish.
//
// A driver that has failed (driveErr) takes no step, and its error is delivered like
// the settled Run: the Execute calls that wait are answered with it only when no worker
// and no job is active, so that a caller who sees the error sees a Run that nothing
// writes to any more. The Attempts that run are not interrupted meanwhile, and their
// results are committed as they arrive (handleResult); driving stays set until the
// error is delivered, and then Execute starts the driver again.
func (l *loop) advance() {
	if l.failed != nil || l.closing {
		return
	}
	if l.cancel != nil {
		return // the cancellation goes first; the Execute calls wait for its end (stepCancel)
	}
	// An error of the driver that a job result caused is dealt with before anything
	// else starts: the driver stops, and no step restarts what failed.
	for progress := l.driveErr == nil; progress; {
		progress = l.step() && l.driveErr == nil
	}
	if l.driveErr != nil {
		if l.active > 0 {
			return // the workers and the job that run are still served; the error is delivered when none is left
		}
		err := l.driveErr
		l.driveErr, l.driving = nil, false
		l.answerExecuting(reply{state: l.state.Clone(), err: err})
		return
	}
	if len(l.executing) == 0 {
		return
	}
	if s := l.state.Run.State; s.Terminal() || s.Suspended() || l.active == 0 {
		l.answerExecuting(reply{state: l.state.Clone()})
	}
}

// answerExecuting answers every Execute call that waits with r.
func (l *loop) answerExecuting(r reply) {
	for _, w := range l.executing {
		w <- r
	}
	l.executing = nil
}

// step takes the step that the state of the Run calls for and reports whether it
// committed an event. Starting a job is no progress by itself: the job counts in
// active, so the Run is not idle while it runs. step does nothing for a handle
// that has failed or is closing, and for a Run that is terminal or suspended.
func (l *loop) step() bool {
	if l.failed != nil || l.closing || l.cancel != nil {
		return false // a cancellation that is under way has precedence over every step
	}
	switch s := l.state.Run.State; {
	case s.Terminal(), s.Suspended():
		return false
	case l.holdAt != "" && s == l.holdAt:
		return false // a test pinned the driver to this state (holdDriverAt)
	case l.stepLeft():
		return true
	case l.failed != nil || l.driveErr != nil:
		return false // the commit of AttemptOutcomeUnknown stopped the handle or the driver
	case s == domain.RunStateCreated:
		return l.prepare()
	case s == domain.RunStateStrategySelection:
		return l.driverCommit(domain.StrategySelected{})
	case s == domain.RunStatePlanning:
		return l.stepPlanning()
	case s == domain.RunStatePlanValidation:
		return l.stepPlanValidation()
	case s == domain.RunStateExecuting:
		return l.stepExecuting()
	case s == domain.RunStateFinalVerification:
		return l.stepFinalVerification()
	}
	return false
}

// driverCommit commits an event of the driver. A commit that was refused for
// another reason than a storage failure stops the driver (see advance).
func (l *loop) driverCommit(p domain.Payload, files ...newFile) bool {
	if _, err := l.commit(p, files); err != nil {
		l.driverFailed(fmt.Errorf("engine: the workflow driver could not commit %s: %w", p.EventType(), err))
		return false
	}
	return true
}

// driverFailed records why the driver stopped; the first error is kept, and advance
// delivers it once nothing runs. A storage failure has stopped the handle already, and
// fail answered the waiters.
func (l *loop) driverFailed(err error) bool {
	if l.failed == nil && l.driveErr == nil {
		l.eng.logger.Error("the workflow driver stopped", "run", l.id, "error", err)
		l.driveErr = err
	}
	return false
}

// ---------------------------------------------------------------------------
// Run preparation
// ---------------------------------------------------------------------------

// jobCommand is one command that the preparation job runs: the spec that the
// loop built, the logs it created, and what the evidence of the run needs.
type jobCommand struct {
	name    string
	argv    []string
	timeout time.Duration
	spec    verification.Spec
	logs    checkLogs
}

// prepareJob is everything that the preparation job needs. The loop builds it
// and never changes it after the job started.
type prepareJob struct {
	git *workspace.Git
	// repo is the top level of the user's repository, ref the integration ref, base
	// the base commit and worktree the absolute path of the integration worktree of
	// this round, which the loop chose (freshWorktree) and which does not exist yet.
	repo, ref, base, worktree string
	setup, checks             []jobCommand
}

// prepareOutcome is what the preparation job reports. worktree is the integration
// worktree of the round, the path that the loop chose and the job was given: the
// evidence of the round names it as its workspace. gitErr is the Git failure that
// ended the job before any command ran, if there was one. setup and checks hold the
// commands that ran, in order: the setup stops at the first command that does not
// pass, and no check runs unless every setup command passed. residue is set when the
// setup, which passed, left the worktree other than as a fresh one (setupResidue); no check
// runs then either.
type prepareOutcome struct {
	worktree      string
	gitErr        error
	tree          string
	setup, checks []commandRun
	residue       *setupResidue
}

// setupResidue says what the workspace setup left in the integration worktree that a fresh
// worktree does not have: tracked paths that differ from the base commit (modified, deleted
// or type-changed), new paths that Git does not ignore (untracked, or added to the index),
// and a HEAD that is not the base commit. tracked and added are the first paths of each kind,
// sorted, within the budget of maxNamedPaths for both; the totals count every path; moved is
// the commit that HEAD names when it is not the base commit.
type setupResidue struct {
	tracked, added           []string
	trackedTotal, addedTotal int
	moved                    string
}

// prepare starts the preparation of a Run in Created, unless the lane is busy.
// It picks the next round of the integration worktree (freshWorktree), creates the
// logs of the setup commands and of the required checks under one run number and
// starts the job. A command of the policy that cannot be run, or a worktree path
// that cannot be chosen, ends the preparation at once: the Run is blocked with
// missing_environment, with the resume state Created, like a Git failure. It
// reports whether it committed an event.
func (l *loop) prepare() bool {
	if l.job != nil {
		return false
	}
	tl, err := l.policy.TimeLimits()
	if err != nil {
		return l.driverFailed(fmt.Errorf("%w: %s: %w", ErrInconsistentRun, domain.PolicyPath, err))
	}
	setup, setupErr := l.commandsFor(l.policy.Workspace.Setup)
	checks, checksErr := l.commandsFor(l.policy.Verification.RequiredChecks)
	if err := errors.Join(setupErr, checksErr); err != nil {
		return l.driverCommit(domain.RunSuspended{
			To:          domain.RunStateBlocked,
			Reason:      domain.SuspendReasonMissingEnvironment,
			ResumeState: domain.RunStateCreated,
			Detail:      shorten("the commands of the preparation cannot be run: "+oneLine(err), domain.MaxTextBytes),
		})
	}

	// One event refers to the evidence of every command of the preparation, so a policy
	// with more commands than an event can refer to, or with so many that the references
	// do not fit in one record, is refused here, before any ref, worktree or log exists:
	// RunPrepared, or the suspension that ends the preparation, would be refused and the
	// driver would prepare again in a new round, forever (it is a bound of the policy,
	// which only the user can change).
	evidence := make([]string, 0, len(setup)+len(checks))
	for _, c := range setup {
		evidence = append(evidence, domain.SetupDir(domain.IntegrationWorktree, maxCheckRun, c.name))
	}
	for _, c := range checks {
		evidence = append(evidence, domain.BaselineCheckDir(maxCheckRun, c.name))
	}
	base := l.manifest.Repository.BaseCommit
	if err := l.checkEvidenceFits(evidence,
		func(refs []domain.ArtifactRef) domain.Payload {
			return domain.RunPrepared{BaseCommit: base, Evidence: refs}
		},
		func(refs []domain.ArtifactRef) domain.Payload {
			return domain.RunSuspended{
				To: domain.RunStateBlocked, Reason: domain.SuspendReasonBaselineFailed, ResumeState: domain.RunStateCreated,
				Detail: strings.Repeat("x", domain.MaxTextBytes), Evidence: refs,
			}
		},
	); err != nil {
		return l.driverCommit(domain.RunSuspended{
			To:          domain.RunStateBlocked,
			Reason:      domain.SuspendReasonMissingEnvironment,
			ResumeState: domain.RunStateCreated,
			Detail: shorten("the preparation cannot record its evidence: workspace.setup and verification.requiredChecks together: "+
				oneLine(err), domain.MaxTextBytes),
		})
	}

	// The worktree of this round is chosen here, before the logs and the job, and it
	// travels with the job and its result: finishPrepare must not choose again. The
	// round of the worktree and the run number of the logs are two counters, so the
	// one cannot be derived from the other.
	worktree, _, err := l.freshWorktree(domain.IntegrationWorktree)
	if err != nil {
		return l.driverCommit(domain.RunSuspended{
			To:          domain.RunStateBlocked,
			Reason:      domain.SuspendReasonMissingEnvironment,
			ResumeState: domain.RunStateCreated,
			Detail:      shorten("choosing the integration worktree failed: "+oneLine(err), domain.MaxTextBytes),
		})
	}

	repo := l.manifest.Repository
	dirs := make([]func(run int) string, 0, len(setup)+len(checks))
	for _, c := range setup {
		dirs = append(dirs, func(run int) string { return domain.SetupDir(domain.IntegrationWorktree, run, c.name) })
	}
	for _, c := range checks {
		dirs = append(dirs, func(run int) string { return domain.BaselineCheckDir(run, c.name) })
	}
	_, logs, err := l.createCheckLogs(dirs)
	if err != nil {
		// The loop creates the logs; a failure stops the handle, like a Turn log, and
		// fail answers the Execute calls that wait.
		_ = l.fail("create the logs of the preparation", err)
		return false
	}
	job := prepareJob{
		git: l.eng.git, repo: repo.Root, ref: repo.IntegrationRef, base: string(repo.BaseCommit), worktree: worktree,
	}
	for i, c := range setup {
		job.setup = append(job.setup, l.newJobCommand(tl, c, worktree, logs[i]))
	}
	for i, c := range checks {
		job.checks = append(job.checks, l.newJobCommand(tl, c, worktree, logs[len(setup)+i]))
	}
	l.startJob(jobPrepare, func(ctx context.Context) jobResult {
		return jobResult{prepare: runPrepare(ctx, job)}
	})
	return false
}

// runPrepare is the body of the preparation job. It runs on its own goroutine and
// touches nothing of the loop: it creates the integration ref (idempotent, so a
// second preparation uses the same one) and the worktree of the round, which the
// loop chose because no entry exists at its path, reads the tree of the base
// commit, runs the setup commands in order and stops at the first that does not
// pass, and otherwise runs every required check. It closes every log it was given
// before it returns, also those of commands that never ran.
func runPrepare(ctx context.Context, p prepareJob) prepareOutcome {
	out := prepareOutcome{worktree: p.worktree}
	defer func() {
		for _, c := range slices.Concat(p.setup, p.checks) {
			c.logs.close()
		}
	}()
	if err := p.git.CreateRef(ctx, p.repo, p.ref, p.base); err != nil {
		out.gitErr = fmt.Errorf("create the integration ref %s: %w", p.ref, err)
		return out
	}
	if err := p.git.AddWorktree(ctx, p.repo, p.worktree, p.base); err != nil {
		out.gitErr = fmt.Errorf("add the integration worktree %s: %w", p.worktree, err)
		return out
	}
	tree, err := p.git.TreeOf(ctx, p.repo, p.base)
	if err != nil {
		out.gitErr = fmt.Errorf("read the tree of the base commit: %w", err)
		return out
	}
	out.tree = tree
	for _, c := range p.setup {
		r := runCommand(ctx, c)
		out.setup = append(out.setup, r)
		if !r.result.Passed() {
			return out
		}
	}
	if len(p.setup) > 0 {
		// A setup must leave the worktree as a fresh one: nothing but ignored byproducts.
		if out.residue, out.gitErr = p.residue(ctx); out.gitErr != nil || out.residue != nil {
			return out
		}
	}
	for _, c := range p.checks {
		out.checks = append(out.checks, runCommand(ctx, c))
	}
	return out
}

// residue says what the setup left in the integration worktree that a fresh worktree does not
// have, nil when it holds the base commit with nothing but ignored files. It reads the status
// of the worktree without changing it. A status that cannot be read is an error: the job
// cannot say that the worktree is fresh.
func (p prepareJob) residue(ctx context.Context) (*setupResidue, error) {
	st, err := p.git.Status(ctx, p.worktree)
	if err != nil {
		return nil, fmt.Errorf("inspect the integration worktree %s after the workspace setup: %w", p.worktree, err)
	}
	var tracked, added []string
	for _, c := range st.Changes {
		if c.Status == workspace.Added {
			added = append(added, c.Path)
		} else {
			tracked = append(tracked, c.Path)
		}
	}
	if len(tracked) == 0 && len(added) == 0 && st.Head == p.base {
		return nil, nil
	}
	r := &setupResidue{
		trackedTotal: len(tracked), tracked: slices.Clone(tracked[:min(len(tracked), maxNamedPaths)]),
		addedTotal: len(added),
	}
	r.added = slices.Clone(added[:min(len(added), maxNamedPaths-len(r.tracked))])
	if st.Head != p.base {
		r.moved = st.Head
	}
	return r, nil
}

// describe says what the setup left, for the detail of the suspension: what a fresh worktree
// is, then the paths. The paths come last, so that a detail that is cut short loses paths and
// not the rule.
func (r setupResidue) describe(worktree string) string {
	quote := func(paths []string, total int) string {
		if len(paths) == 0 {
			return "none named"
		}
		quoted := make([]string, len(paths))
		for i, p := range paths {
			quoted[i] = fmt.Sprintf("%q", p)
		}
		text := strings.Join(quoted, ", ")
		if more := total - len(paths); more > 0 {
			text += fmt.Sprintf(" and %d more", more)
		}
		return text
	}
	var what []string
	if r.trackedTotal > 0 {
		what = append(what, fmt.Sprintf("changed tracked files (%d): %s", r.trackedTotal, quote(r.tracked, r.trackedTotal)))
	}
	if r.addedTotal > 0 {
		what = append(what, fmt.Sprintf("left new files that Git does not ignore (%d): %s", r.addedTotal, quote(r.added, r.addedTotal)))
	}
	if r.moved != "" {
		what = append(what, "moved HEAD to "+r.moved)
	}
	return "the workspace setup must leave the integration worktree " + worktree + " as it found it, the base commit with ignored files only " +
		"(the base commit and the setup are frozen: ignore what it writes in .git/info/exclude or the global ignore file and resume, " +
		"or cancel the Run, fix the setup or .gitignore and start a new one); it " +
		strings.Join(what, "; ")
}

// newJobCommand builds the command that a job runs: the spec for the command with
// no deadline (the commands of a preparation and of a workspace setup are not
// charged to the active time and are bounded by the Turn timeout only), the logs the
// loop created for it and the timeout that applies.
func (l *loop) newJobCommand(tl config.TimeLimits, c namedCommand, workspace string, logs checkLogs) jobCommand {
	return jobCommand{name: c.name, argv: c.argv, timeout: tl.Turn, spec: l.checkSpec(tl, c, workspace, logs, nil), logs: logs}
}

// runCommand runs one command of a job through internal/verification and closes its
// logs, and reports how it ended and what the logs hold. It runs on the goroutine of
// the job.
func runCommand(ctx context.Context, c jobCommand) commandRun {
	res := verification.Run(ctx, c.spec)
	stdout, stderr := c.logs.close()
	return commandRun{name: c.name, argv: c.argv, dir: c.logs.dir, timeout: c.timeout, result: res, stdout: stdout, stderr: stderr}
}

// finishPrepare commits the end of the preparation: exactly one of RunPrepared,
// RunSuspended with missing_environment, or RunSuspended with baseline_failed. The
// evidence of every command that ran is written in the same commit as the event
// that refers to it. A record that does not validate, which only a command that
// cannot be recorded can cause, blocks the Run with missing_environment and says
// so, with the evidence that could be built: no run is dropped silently.
func (l *loop) finishPrepare(out prepareOutcome) {
	base := l.manifest.Repository.BaseCommit
	worktree := out.worktree // the round that the job ran in, not chosen again

	var files []newFile
	var refs []domain.ArtifactRef
	var unrecorded []string
	record := func(in evidenceInput) {
		f, err := evidenceFile(in)
		if err != nil {
			unrecorded = append(unrecorded, err.Error())
			return
		}
		files = append(files, f)
		refs = append(refs, refOfFile(f))
	}
	for _, r := range out.setup {
		record(evidenceInput{kind: artifact.CheckKindSetup, workspace: worktree, target: artifact.CheckTarget{Commit: base}, run: r})
	}
	baseline := artifact.CheckTarget{Commit: base, Tree: domain.TreeID(out.tree)}
	for _, r := range out.checks {
		record(evidenceInput{kind: artifact.CheckKindBaseline, workspace: worktree, target: baseline, run: r})
	}

	suspend := func(reason domain.SuspendReason, detail string) {
		l.driverCommit(domain.RunSuspended{
			To:          domain.RunStateBlocked,
			Reason:      reason,
			ResumeState: domain.RunStateCreated,
			Detail:      shorten(detail, domain.MaxTextBytes),
			Evidence:    refs,
		}, files...)
	}
	var failedSetup, failedChecks []string
	for _, r := range out.setup {
		if !r.result.Passed() {
			failedSetup = append(failedSetup, fmt.Sprintf("%s %s", r.name, describeRun(r)))
		}
	}
	for _, r := range out.checks {
		if !r.result.Passed() {
			failedChecks = append(failedChecks, fmt.Sprintf("%s %s", r.name, describeRun(r)))
		}
	}
	switch {
	case out.gitErr != nil:
		suspend(domain.SuspendReasonMissingEnvironment, "preparing the integration worktree failed: "+oneLine(out.gitErr))
	case len(unrecorded) > 0:
		suspend(domain.SuspendReasonMissingEnvironment, "the evidence of the preparation cannot be recorded: "+strings.Join(unrecorded, "; "))
	case len(failedSetup) > 0:
		suspend(domain.SuspendReasonMissingEnvironment, "workspace setup failed in the integration worktree: "+strings.Join(failedSetup, "; "))
	case out.residue != nil:
		suspend(domain.SuspendReasonMissingEnvironment, out.residue.describe(worktree))
	case len(failedChecks) > 0:
		suspend(domain.SuspendReasonBaselineFailed, "the baseline checks failed on the base commit: "+strings.Join(failedChecks, "; "))
	default:
		l.driverCommit(domain.RunPrepared{BaseCommit: base, Evidence: slices.Clone(refs)}, files...)
	}
}

// oneLine returns the message of err on one line.
func oneLine(err error) string { return oneLineText(err.Error()) }

// oneLineText returns s with every run of white space, line breaks included,
// replaced by one space, and no white space at either end.
func oneLineText(s string) string { return strings.Join(strings.Fields(s), " ") }

// checkEvidenceFits says why the evidence of a set of commands cannot be recorded, or
// nil: one event refers to at most maxEventEvidence records, and the references must fit
// in the record of every event that may carry them. dirs are the directories of the runs
// of the commands (domain.SetupDir, domain.BaselineCheckDir, ...), spelled at the highest
// run number, and each probe builds one such event from the references: the check encodes
// it, with the longest references that the directories allow (the largest size and a
// digest of the full length), so that an event that the loop would commit later is never
// refused for its size. The loop calls it before it creates a ref, a worktree or a log.
func (l *loop) checkEvidenceFits(dirs []string, probes ...func(refs []domain.ArtifactRef) domain.Payload) error {
	if len(dirs) > maxEventEvidence {
		return fmt.Errorf("%d commands to record, and an event refers to at most %d evidence records", len(dirs), maxEventEvidence)
	}
	refs := make([]domain.ArtifactRef, len(dirs))
	for i, dir := range dirs {
		refs[i] = worstRef(domain.CheckEvidencePath(dir))
	}
	for _, probe := range probes {
		if err := l.encodes(probe(refs)); err != nil {
			return fmt.Errorf("the evidence records of %d commands do not fit in one event of at most %d bytes: %w", len(dirs), domain.MaxEventSize, err)
		}
	}
	return nil
}

// worstRef returns a reference to the artifact at path with the largest size and a
// digest of the full length, which is the longest that a reference to it can be.
func worstRef(path string) domain.ArtifactRef {
	return domain.ArtifactRef{Path: path, Size: storage.DefaultMaxArtifactSize, SHA256: strings.Repeat("f", 64)}
}

// worstTime is the commit time of the longest record: RFC 3339 writes the nanoseconds that
// a time has, so a time with all nine digits (and no trailing zero, which would be left
// out) is the longest.
var worstTime = time.Date(2026, 12, 31, 23, 59, 59, 123456789, time.UTC)

// encodes returns the error that encoding the payload as an event of this Run would
// give: an invalid payload, or a record above domain.MaxEventSize. The sequence number
// and the time are the longest ones, so that the record is as long as it can get and an
// event that passes here is never refused for its size when it is committed.
func (l *loop) encodes(p domain.Payload) error {
	_, err := domain.EncodeEvent(domain.Event{
		SchemaVersion: domain.EventSchemaVersion,
		Seq:           math.MaxInt64,
		Type:          p.EventType(),
		RunID:         l.id,
		Time:          worstTime,
		Payload:       p,
	})
	return err
}

// ---------------------------------------------------------------------------
// Planning
// ---------------------------------------------------------------------------

// suspendRun commits RunSuspended from the current state of the Run to the
// suspended state that the reason leads to, resuming at the state that the Run
// leaves. It commits only when no worker and no job runs (a suspended Run has no
// agent process, SPEC §6.3) and reports whether it committed. The detail is cut to
// what an event holds.
func (l *loop) suspendRun(reason domain.SuspendReason, detail string) bool {
	return l.suspendRunWith(reason, detail, nil, nil)
}

// suspendRunWith is suspendRun for a suspension that has evidence: the references go
// into the event and the files, which hold the records they name, are finalized in the
// same commit.
func (l *loop) suspendRunWith(reason domain.SuspendReason, detail string, evidence []domain.ArtifactRef, files []newFile) bool {
	if l.active > 0 {
		return false
	}
	p, files := l.attachKept(domain.RunSuspended{
		To:          reason.Target(),
		Reason:      reason,
		ResumeState: l.state.Run.State,
		Detail:      shorten(detail, domain.MaxTextBytes),
		Evidence:    evidence,
	}, files)
	return l.driverCommit(p, files...)
}

// keepEvidence remembers evidence records that no event refers to, until a commit
// registers them or the handle ends: the records of a setup that ran in a Phase worktree
// and whose launch did not happen. At most maxEventEvidence are kept, the newest, and a
// record that is kept already is not kept twice. The logs of the commands stay on disk
// either way.
func (l *loop) keepEvidence(files []newFile) {
	for _, f := range files {
		if !slices.ContainsFunc(l.sched.kept, func(k newFile) bool { return k.Path == f.Path }) {
			l.sched.kept = append(l.sched.kept, f)
		}
	}
	if over := len(l.sched.kept) - maxEventEvidence; over > 0 {
		l.sched.kept = slices.Clone(l.sched.kept[over:])
	}
}

// noteVerificationStopped remembers that the verification job of the Phase ended now
// without a verdict: its setup failed or drifted, Git failed, or the job could not start.
// The Phase stays Verifying, and the suspension that stops the dispatch waits for the
// Attempts that run. The suspension names the Phase and this time (withVerificationStops),
// so that the Phase is not charged for the wait. The first time of a Phase is kept. The
// clock is read before anything else is logged or decided, so that nothing a test or
// the loop does after the end of the job moves it.
func (l *loop) noteVerificationStopped(revision int, id domain.PhaseID) {
	at := l.eng.clock().UTC().Round(0)
	if slices.ContainsFunc(l.sched.stopped, func(s stoppedVerification) bool { return s.revision == revision && s.phase == id }) {
		return
	}
	l.sched.stopped = append(l.sched.stopped, stoppedVerification{revision: revision, phase: id, at: at})
}

// openVerificationStart returns the start of the open verification interval of the Phase,
// and false when the Phase is not Verifying or has no open interval (the Run is suspended
// or cancelled).
func (l *loop) openVerificationStart(revision int, id domain.PhaseID) (time.Time, bool) {
	if ph, ok := l.state.Phase(revision, id); !ok || ph.State != domain.PhaseStateVerifying {
		return time.Time{}, false
	}
	for i := len(l.state.Verifications) - 1; i >= 0; i-- {
		if v := l.state.Verifications[i]; v.Revision == revision && v.PhaseID == id && v.End.IsZero() {
			return v.Start, true
		}
	}
	return time.Time{}, false
}

// withVerificationStops returns the suspension p with the verificationStopped member set
// for the Phases whose verification job ended without a verdict and that are still
// Verifying with an open interval. The time of an entry is the end of the job, moved into
// the range that the reducer accepts: not before the start of the interval and not after
// now, which the event time (read later by the commit) does not precede. A clock that
// stepped back must never make the reducer refuse the suspension, so an entry whose range
// is empty is left out, and so is the whole member if it does not fit in the event, with
// a warning: the interval is then closed at the time of the event, as before.
func (l *loop) withVerificationStops(p domain.RunSuspended) domain.RunSuspended {
	if len(l.sched.stopped) == 0 {
		return p
	}
	now := l.eng.clock().UTC().Round(0)
	var stops []domain.VerificationStop
	for _, s := range l.sched.stopped {
		start, open := l.openVerificationStart(s.revision, s.phase)
		if !open || now.Before(start) {
			continue
		}
		at := s.at
		if at.Before(start) {
			at = start
		}
		if at.After(now) {
			at = now
		}
		stops = append(stops, domain.VerificationStop{Revision: s.revision, PhaseID: s.phase, At: at})
	}
	if len(stops) == 0 {
		return p
	}
	trial := p
	trial.VerificationStopped = stops
	if err := l.encodes(trial); err != nil {
		l.eng.logger.Warn("the end of the verification of a Phase is not recorded in the suspension", "run", l.id, "error", oneLine(err))
		return p
	}
	return trial
}

// pruneKept forgets what the state makes obsolete after a commit: the kept records that it
// registers now (an event that refers to them was committed), and the Phases whose
// verification job ended without a verdict and that have no open verification interval any
// more (the suspension closed it, or the Phase moved on). The loop calls it after every
// commit that adopts a state.
func (l *loop) pruneKept() {
	if len(l.sched.stopped) > 0 {
		l.sched.stopped = slices.DeleteFunc(l.sched.stopped, func(s stoppedVerification) bool {
			_, open := l.openVerificationStart(s.revision, s.phase)
			return !open
		})
	}
	if len(l.sched.kept) == 0 {
		return
	}
	registered := make(map[string]bool, len(l.state.Artifacts))
	for _, a := range l.state.Artifacts {
		registered[a.Path] = true
	}
	l.sched.kept = slices.DeleteFunc(l.sched.kept, func(f newFile) bool { return registered[f.Path] })
}

// attachKept returns the suspension p and its files with what the driver kept for the
// suspension added: the Phases whose verification job ended without a verdict
// (withVerificationStops), and the kept evidence records, oldest first, as many as the event
// holds: at most maxEventEvidence references in all, and a record that stays within
// domain.MaxEventSize, so that the evidence that was kept never makes the commit of the
// suspension fail. What does not fit stays kept (and is dropped when newer records push it
// out); its logs remain on disk. The commit of the suspension removes what it registered
// (pruneKept).
func (l *loop) attachKept(p domain.RunSuspended, files []newFile) (domain.RunSuspended, []newFile) {
	p = l.withVerificationStops(p) // first, so that the size of the kept evidence is fitted around it
	if len(l.sched.kept) == 0 {
		return p, files
	}
	listed := make(map[string]bool, len(p.Evidence))
	for _, ref := range p.Evidence {
		listed[ref.Path] = true
	}
	var extra []newFile
	for _, f := range l.sched.kept {
		if !listed[f.Path] {
			extra = append(extra, f)
		}
	}
	extra = extra[:max(0, min(len(extra), maxEventEvidence-len(p.Evidence)))]
	for ; len(extra) > 0; extra = extra[:len(extra)-1] {
		refs := slices.Clone(p.Evidence)
		for _, f := range extra {
			refs = append(refs, refOfFile(f))
		}
		trial := p
		trial.Evidence = refs
		if err := l.encodes(trial); err == nil {
			return trial, slices.Concat(files, extra)
		}
	}
	l.eng.logger.Warn("the evidence of a workspace setup whose launch did not happen is not referred to by the suspension",
		"run", l.id, "records", len(l.sched.kept))
	return p, files
}

// latestPlanner returns the latest Planner Attempt of the Run, in commit order.
func (l *loop) latestPlanner() (projection.Attempt, bool) {
	for i := len(l.state.Attempts) - 1; i >= 0; i-- {
		if a := l.state.Attempts[i]; a.Role == domain.RolePlanner {
			return a, true
		}
	}
	return projection.Attempt{}, false
}

// stepPlanning takes the step of a Run in Planning, decided by the latest Planner
// Attempt in the projected state (see the comment on the driver). It reports
// whether it committed an event.
func (l *loop) stepPlanning() bool {
	a, ok := l.latestPlanner()
	if !ok {
		return l.launchPlanner()
	}
	switch a.State {
	case domain.AttemptStateFinished:
		if why, ok := l.checkPlannerResult(a); !ok {
			if l.failed != nil {
				return false // a storage failure stopped the handle, and fail answered the waiters
			}
			return l.suspendRun(why.reason, why.detail)
		}
		return l.driverCommit(domain.PlanGenerated{AttemptID: a.ID, Artifact: a.Output})
	case domain.AttemptStateFailed, domain.AttemptStateTimedOut, domain.AttemptStateCancelled:
		// The fixed words come first: the detail is cut to what an event holds.
		return l.suspendRun(domain.SuspendReasonLimitReached, "M1b does not retry the Planner: "+describePlanner(a))
	case domain.AttemptStateUnknown:
		return l.suspendRun(domain.SuspendReasonUnknownOutcome,
			fmt.Sprintf("the outcome of the Planner Attempt %s is not known, and the Planner is not run again before the Attempt is reconciled", a.ID))
	}
	// Scheduled and Running: a worker reports them, or a crash left them, which is
	// not for this step to decide. WaitingForUser and Abandoned cannot arise in M1b.
	return false
}

// plannerRefusal is why the result of a Planner Attempt cannot be used: the reason of the
// suspension that follows and its detail.
type plannerRefusal struct {
	reason domain.SuspendReason
	detail string
}

// checkPlannerResult checks that the Planner Attempt a, which Finished, may supply the plan
// (accept only artifacts that correspond to the current Attempt, invariant 4, R-ART-02),
// as settleFinished checks an Implementer Attempt: the Attempt binding that the engine
// finalized with the launch must describe it (checkPlannerBinding), with the workspace that
// the integration worktree of the prepared Run gives (preparedWorktree), the base commit of
// the Run and the Attempt as the latest Planner Attempt. A binding that cannot be read from
// the store, which verifies its hash, is a storage failure that stops the handle
// (SPEC §12.2) and is no verdict on the Planner. A binding that does not decode or does not
// describe the Attempt ends the Planner like a result that its contract refuses
// (limit_reached, which resumes at Planning), and a worktree that cannot be found is a
// missing environment, as it is when the Planner is launched.
func (l *loop) checkPlannerResult(a projection.Attempt) (plannerRefusal, bool) {
	mismatch := func(why string) (plannerRefusal, bool) {
		// The fixed words come first: the detail is cut to what an event holds. Like a plan
		// that the contract of the Planner refuses, a result that cannot be accepted ends the
		// Planner, which is not run again.
		return plannerRefusal{domain.SuspendReasonLimitReached,
			fmt.Sprintf("M1b does not retry the Planner: the result of the Planner Attempt %s cannot be accepted: %s", a.ID, why)}, false
	}
	if a.Binding.IsZero() {
		return mismatch(fmt.Sprintf("%v: the Attempt has no binding", errBindingMismatch))
	}
	raw, err := l.store.ReadArtifact(a.Binding)
	if err != nil {
		_ = l.fail(fmt.Sprintf("read the binding of the Planner Attempt %s", a.ID), err)
		return plannerRefusal{}, false
	}
	binding, err := artifact.DecodeAttemptBinding(raw)
	if err != nil {
		return mismatch("its binding does not decode: " + oneLine(err))
	}
	worktree, err := l.preparedWorktree()
	if err != nil {
		return plannerRefusal{domain.SuspendReasonMissingEnvironment,
			fmt.Sprintf("the binding of the Planner Attempt %s cannot be checked, because the integration worktree is not found: %s", a.ID, oneLine(err))}, false
	}
	latest, _ := l.latestPlanner()
	if err := checkPlannerBinding(binding, a, worktree, l.state.Run.BaseCommit, latest.ID); err != nil {
		return mismatch(oneLine(err))
	}
	return plannerRefusal{}, true
}

// describePlanner says in one sentence how the Planner Attempt ended, for the
// detail of a suspension.
func describePlanner(a projection.Attempt) string { return describeAttempt("Planner", a) }

// describeAttempt says in one sentence how the Attempt of the role (its name as it
// reads in a sentence, "Planner" or "Implementer") ended, for the detail of a
// suspension or of the recovery of a Phase.
func describeAttempt(role string, a projection.Attempt) string {
	switch a.State {
	case domain.AttemptStateTimedOut:
		return fmt.Sprintf("the %s Attempt %s timed out", role, a.ID)
	case domain.AttemptStateCancelled:
		return fmt.Sprintf("the %s Attempt %s was cancelled", role, a.ID)
	}
	var how []string
	if a.Outcome != "" {
		how = append(how, "outcome "+string(a.Outcome))
	}
	if a.ErrorClass != "" {
		how = append(how, "error class "+string(a.ErrorClass))
	}
	text := fmt.Sprintf("the %s Attempt %s failed", role, a.ID)
	if len(how) > 0 {
		text += " (" + strings.Join(how, ", ") + ")"
	}
	if detail := oneLineText(a.Detail); detail != "" {
		text += ": " + detail
	}
	return text
}

// launchPlanner launches the Planner Attempt of a Run in Planning that has none:
// in the integration worktree of the prepared Run, with its fixed input and the
// instructions that are rendered from it. A launch that cannot happen ends in a
// suspension of the Run, never in silence. It reports whether it committed an event.
func (l *loop) launchPlanner() bool {
	worktree, err := l.preparedWorktree()
	if err != nil {
		return l.suspendRun(domain.SuspendReasonMissingEnvironment, "the Planner has no integration worktree to run in: "+oneLine(err))
	}
	in, data, err := l.plannerInput(worktree)
	if err != nil {
		return l.suspendRun(domain.SuspendReasonMissingEnvironment, "the input of the Planner cannot be built: "+oneLine(err))
	}
	rep := l.startAttempt(request{kind: reqStart, ctx: l.workCtx, spec: AttemptSpec{
		Role:         domain.RolePlanner,
		Instructions: in.Instructions(),
		Workspace:    worktree,
		BaseCommit:   in.BaseCommit,
		Input:        data,
	}})
	switch {
	case rep.err == nil:
		return true // AttemptScheduled is committed, and the Attempt runs
	case l.failed != nil:
		return false // a storage failure stopped the handle, and fail answered the waiters
	case l.state.Run.State != domain.RunStatePlanning:
		return true // the launch was refused for the Run time and the Run was blocked (checkRunTime)
	case errors.Is(rep.err, projection.ErrInvalidEvent), errors.Is(rep.err, fsm.ErrIllegalTransition):
		// The driver proposed something that the reducer refuses: a bug of the driver,
		// not a state of the Run that a user could change.
		return l.driverFailed(fmt.Errorf("engine: the workflow driver could not launch the Planner: %w", rep.err))
	case errors.Is(rep.err, ErrLimitReached):
		return l.suspendRun(domain.SuspendReasonLimitReached, "the Planner cannot be launched: "+oneLine(rep.err))
	}
	return l.suspendRun(domain.SuspendReasonMissingEnvironment, "the Planner cannot be launched: "+oneLine(rep.err))
}

// plannerInput builds the fixed input of the Planner (R-CTX-02) for the worktree:
// the request of the task, which it reads through the store, the worktree and the
// base commit of the Run, and the sorted names of every command of the frozen
// policy. It validates the input, because the rendering of the instructions does
// not, and encodes it canonically, which is what the engine stores.
func (l *loop) plannerInput(worktree string) (artifact.PlannerInput, []byte, error) {
	raw, err := l.store.ReadArtifact(l.state.Run.Task)
	if err != nil {
		return artifact.PlannerInput{}, nil, fmt.Errorf("read the task: %w", err)
	}
	task, err := artifact.DecodeTask(raw)
	if err != nil {
		return artifact.PlannerInput{}, nil, fmt.Errorf("decode the task: %w", err)
	}
	checks := slices.Sorted(maps.Keys(l.policy.Commands))
	if checks == nil {
		checks = []string{} // the member is required: an empty list, never null
	}
	in := artifact.PlannerInput{
		SchemaVersion: artifact.RoleInputSchemaVersion,
		Request:       task.Request,
		Workspace:     worktree,
		BaseCommit:    l.state.Run.BaseCommit,
		Checks:        checks,
	}
	if err := in.Validate(); err != nil {
		return artifact.PlannerInput{}, nil, err
	}
	data, err := strictjson.EncodeIndent(in)
	if err != nil {
		return artifact.PlannerInput{}, nil, fmt.Errorf("encode the input: %w", err)
	}
	return in, data, nil
}

// stepPlanValidation takes the step of a Run in PlanValidation (see the comment on
// the driver): the plan candidate is valid and accepted as the next Plan Revision,
// or the Run is blocked for the user. It reports whether it committed an event.
func (l *loop) stepPlanValidation() bool {
	pending := l.state.Run.PendingPlan
	data, err := l.store.ReadArtifact(pending)
	if err != nil {
		return l.suspendRun(domain.SuspendReasonMissingEnvironment, "the plan under validation cannot be read: "+oneLine(err))
	}
	plan, canonical, err := l.checkPlan(data)
	if err != nil {
		return l.suspendRun(domain.SuspendReasonNeedsUser, "the plan is invalid: "+oneLine(err))
	}
	revision := l.state.Run.PlanRevision + 1
	file := newFile{Path: domain.PlanPath(revision), Data: canonical}
	return l.driverCommit(domain.PlanAccepted{
		Revision: revision,
		Plan:     refOfFile(file),
		Phases:   plan.PhaseDefinitions(),
	}, file)
}

// checkPlan validates a plan candidate: it decodes and validates it with the
// contract of the Planner (the size bound, artifact.DecodePlan) and checks that
// every verificationRef names a command of the frozen policy. It returns the plan
// and its canonical encoding, which is what the Run stores as the plan revision.
func (l *loop) checkPlan(data []byte) (artifact.Plan, []byte, error) {
	canonical, err := validatePlan(data)
	if err != nil {
		return artifact.Plan{}, nil, err
	}
	plan, err := artifact.DecodePlan(canonical)
	if err != nil {
		return artifact.Plan{}, nil, err
	}
	if err := resolveVerificationRefs(plan, l.policy.Commands); err != nil {
		return artifact.Plan{}, nil, err
	}
	if err := l.checkEvidenceBounds(plan); err != nil {
		return artifact.Plan{}, nil, err
	}
	return plan, canonical, nil
}

// checkEvidenceBounds refuses a plan whose verification could never record its evidence under
// the frozen policy: one event refers to the evidence of every command of a verification, and
// holds at most maxEventEvidence references and domain.MaxEventSize bytes. A Phase whose candidate
// verification needs more (workspace.setup, the mandatory checks of the Phase and the scope
// report: checkCandidateEvidenceFits), or a final verification that does (workspace.setup and
// the final checks of the whole plan: checkFinalEvidenceFits), would otherwise run its Implementer
// and then stay in Verifying, blocked on every resume. The error names the Phase, or the final
// verification, and the counts; the first that does not fit is reported. The policy and the plan
// are the only inputs, so a resume without a change is refused again: only the user can change
// either (resume state PlanValidation).
func (l *loop) checkEvidenceBounds(plan artifact.Plan) error {
	revision := l.state.Run.PlanRevision + 1
	setup := l.policy.Workspace.Setup
	for _, ph := range plan.Phases {
		if err := l.checkCandidateEvidenceFits(revision, ph.ID, setup, mandatoryChecks(l.policy, ph)); err != nil {
			return fmt.Errorf("the candidate verification of phase %s could not record its evidence: %w", ph.ID, err)
		}
	}
	if err := l.checkFinalEvidenceFits(setup, finalChecks(l.policy, plan)); err != nil {
		return fmt.Errorf("the final verification could not record its evidence: %w", err)
	}
	return nil
}

// checkFinalEvidenceFits says why the evidence of the final verification cannot be recorded,
// or nil: the workspace setup commands and the final checks are referred to by RunCompleted or
// by the RunSuspended that ends a failed verification, each of which holds at most
// maxEventEvidence references and domain.MaxEventSize bytes (checkEvidenceFits, with the longest
// names, the highest run number and the longest detail). startFinal keeps the count bound that
// it has always had; this check adds the size and runs before the Run is Executing.
func (l *loop) checkFinalEvidenceFits(setup, names []string) error {
	if len(setup)+len(names) > maxEventEvidence {
		return fmt.Errorf("it has %d final checks and %d workspace setup commands, and an event holds at most %d references to evidence",
			len(names), len(setup), maxEventEvidence)
	}
	dirs := make([]string, 0, len(setup)+len(names))
	for _, name := range setup {
		dirs = append(dirs, domain.SetupDir(domain.FinalWorktree, maxCheckRun, name))
	}
	for _, name := range names {
		dirs = append(dirs, domain.FinalCheckDir(maxCheckRun, name))
	}
	return l.checkEvidenceFits(dirs,
		func(refs []domain.ArtifactRef) domain.Payload {
			return domain.RunCompleted{IntegrationCommit: domain.CommitID(worstObject), Evidence: refs}
		},
		func(refs []domain.ArtifactRef) domain.Payload {
			return domain.RunSuspended{
				To: domain.RunStateBlocked, Reason: domain.SuspendReasonNeedsUser, ResumeState: domain.RunStateFinalVerification,
				Detail: strings.Repeat("x", domain.MaxTextBytes), Evidence: refs,
			}
		},
	)
}

// ---------------------------------------------------------------------------
// Scheduling
// ---------------------------------------------------------------------------

// scheduling is what the scheduler keeps in memory besides the projected state. A
// replay of the journal never depends on it, and none of it survives Close: a Run that
// is opened again decides from its state, and tries what failed again.
type scheduling struct {
	// prep is the Phase that the job on the command lane prepares, which holds a
	// slot; nil when the lane runs no dispatch.
	prep *dispatching
	// refused holds the Phases whose launch a limit refused, with the reason, as long
	// as no event has been committed since: it is valid while refusedAt is the
	// sequence number of the last event, and discarded when the state moved on.
	refused   map[domain.PhaseID]string
	refusedAt uint64
	// environment is the missing environment that stops the dispatch, until the Run
	// is suspended for it.
	environment *environmentStop
	// verify is the Phase whose candidate the job on the command lane verifies; nil
	// when the lane runs no verification (verify.go).
	verify *verifying
	// final is the final verification that the job on the command lane works for; nil
	// when the lane runs none (final.go).
	final *finalizing
	// kept holds the evidence records of a workspace setup that ran in a Phase worktree
	// and that no event refers to (keepEvidence): the launch that the setup was for did
	// not happen. The next RunSuspended that the driver commits refers to them, and until
	// then they are not written: a file that no event refers to is no artifact (SPEC
	// §12.2). A commit that registers one removes it (pruneKept).
	kept []newFile
	// stopped holds the Phases whose verification job ended without a verdict, in the order
	// in which they ended, with the time of the end (noteVerificationStopped). The Phase stays
	// Verifying and the Run is suspended only when no Attempt runs, which can be long after
	// the job ended; the next RunSuspended that the driver commits names these Phases in its
	// verificationStopped member, so that the projection ends their verification intervals at
	// the end of the job (withVerificationStops). A commit that leaves a Phase without an open
	// interval removes its entry (pruneKept). A crash or a Close loses them: the interval of
	// the Phase stays open and is charged at most the Turn timeout (SPEC §11.2).
	stopped []stoppedVerification
	// judged holds the Implementer Attempts whose finished result settleFinished has read
	// and found acceptable for verification (the output decodes, the binding describes the
	// Attempt, the status is implemented). A Phase whose verification cannot start yet waits
	// in Running with such an Attempt, and the step that finds it there again does not read
	// the output, the binding and the input again. An entry lives as long as the handle: a
	// Run that is opened again judges the Attempt anew.
	judged map[domain.AttemptID]bool
}

// stoppedVerification is a verification job that ended without a verdict: the Phase it
// worked for and the time at which it ended.
type stoppedVerification struct {
	revision int
	phase    domain.PhaseID
	at       time.Time
}

// dispatching is the Phase that the dispatch job prepares and everything that the
// loop decided before the job started: the worktree of the round, the commit that it
// is created at, the fixed input of the Implementer and the instructions rendered
// from it. They travel with the job; its result never decides them again.
type dispatching struct {
	revision     int
	phase        domain.PhaseID
	worktree     string
	base         domain.CommitID
	input        []byte
	instructions string
}

// environmentStop is a missing environment that was found while dispatching: what
// happened, and the evidence of the setup commands that ran, with the files that
// hold the records. The Run is suspended with it (missing_environment) once nothing
// runs.
type environmentStop struct {
	detail   string
	evidence []domain.ArtifactRef
	files    []newFile
}

// dispatchJob is everything that the dispatch job needs. The loop builds it and
// never changes it after the job started.
type dispatchJob struct {
	git *workspace.Git
	// repo is the top level of the user's repository, base the commit that the
	// worktree is created at and worktree the absolute path of the round, which the
	// loop chose (freshWorktree) and which does not exist yet.
	repo, base, worktree string
	setup                []jobCommand
}

// dispatchOutcome is what the dispatch job reports: the Git failure that ended it
// before any command ran, if there was one, and the setup commands that ran, in
// order. The setup stops at the first command that does not pass.
type dispatchOutcome struct {
	gitErr error
	setup  []commandRun
}

// maxConcurrency returns execution.maxConcurrency of the frozen policy. A policy
// that does not set it, or sets it below 1, is not one that a Run can have been
// created with (ErrInconsistentRun).
func (l *loop) maxConcurrency() (int, error) {
	v := l.policy.Execution.MaxConcurrency
	if v == nil || *v < 1 {
		return 0, fmt.Errorf("%w: %s sets no execution.maxConcurrency of 1 or more", ErrInconsistentRun, domain.PolicyPath)
	}
	return *v, nil
}

// slotsUsed returns the number of slots in use: the agent workers that have not
// delivered their final result, and the Phase that the command lane prepares. A slot
// is reserved when the Phase is dispatched and released when the final result of the
// worker has been committed (SPEC §10, R-SCH-06).
func (l *loop) slotsUsed() int {
	n := len(l.workers)
	if l.sched.prep != nil {
		n++
	}
	return n
}

// phaseInFlight reports whether a Phase of the revision holds the Run's one slot of
// Phases, or is being prepared. With a maxConcurrency of 1 no other Phase is dispatched
// then: SPEC §10 dispatches the next Phase only after the current one is Accepted, Failed
// or Superseded (R-SCH-04), so a Phase that waits in Recovering, RecoveryRequired or
// WaitingForUser holds the slot as much as one that runs (holdsThePhaseSlot).
func (l *loop) phaseInFlight(rev projection.Revision) bool {
	if l.sched.prep != nil {
		return true
	}
	return slices.ContainsFunc(rev.Phases, func(ph projection.Phase) bool { return holdsThePhaseSlot(ph.State) })
}

// holdsThePhaseSlot reports whether a Phase in the state is not over and not waiting for
// its turn: it has been dispatched and is neither Accepted, Failed nor Superseded. It is
// inFlight and the states in which a dispatched Phase waits for a decision that a later
// milestone makes (a retry, a reconciliation, an answer of the user).
func holdsThePhaseSlot(s domain.PhaseState) bool {
	switch s {
	case domain.PhaseStateRecovering, domain.PhaseStateRecoveryRequired, domain.PhaseStateWaitingForUser:
		return true
	}
	return inFlight(s)
}

// inFlight reports whether a Phase in the state is being worked on or concluded by the
// driver: Running, Verifying, Evaluating, IntegrationPending or Integrating. Such a Phase
// keeps the driver idle when nothing runs (noProgress), which a Phase in Recovering does
// not: it is stuck.
func inFlight(s domain.PhaseState) bool {
	switch s {
	case domain.PhaseStateRunning, domain.PhaseStateVerifying, domain.PhaseStateEvaluating,
		domain.PhaseStateIntegrationPending, domain.PhaseStateIntegrating:
		return true
	}
	return false
}

// uncertainOutcome reports whether the projected state holds an Attempt whose outcome
// is Unknown or a Phase of the current revision that is RecoveryRequired. Nothing is
// launched while one exists, and when nothing runs the Run is suspended as
// RecoveryRequired (invariant 11).
func (l *loop) uncertainOutcome(rev projection.Revision) bool {
	return slices.ContainsFunc(l.state.Attempts, func(a projection.Attempt) bool { return a.State == domain.AttemptStateUnknown }) ||
		slices.ContainsFunc(rev.Phases, func(ph projection.Phase) bool { return ph.State == domain.PhaseStateRecoveryRequired })
}

// driverSettles reports whether the driver takes a step after the event that is being
// handled for a Run in Executing, so that it settles the Phases first and checks the Run
// time limit when it is idle (stepIdle), instead of the handler of a worker result
// blocking the Run before the Phase of the Attempt that ended has its event. It is false
// for a handle that is not driven, that closes or has failed, and while a test holds the
// driver in Executing: nothing steps then, so the handler keeps the check of the limit.
func (l *loop) driverSettles() bool {
	return l.driving && !l.closing && l.failed == nil &&
		l.state.Run.State == domain.RunStateExecuting && l.holdAt != domain.RunStateExecuting
}

// leftWithoutWorker reports whether the projected state holds an Attempt that is
// Scheduled or Running and that no worker of this handle runs: a crash left it. Its
// process may still be alive, so nothing new is dispatched, but the driver neither
// launches it again nor decides its outcome (invariant 11): Open and Execute reconcile
// it, which is not a step of the driver.
func (l *loop) leftWithoutWorker() bool {
	return slices.ContainsFunc(l.state.Attempts, func(a projection.Attempt) bool {
		_, running := l.workers[a.ID]
		return pending(a) && !running
	})
}

// stepLeft commits AttemptOutcomeUnknown (row attempt-10) for the first Attempt that is
// Scheduled or Running in the projected state and that no worker of this handle runs: a
// crash, or a handle that stopped without waiting for its workers, left it, so its process
// may still be alive and its outcome is not known (SPEC §12.1: "Running / outcome unknown").
// It never launches the Attempt again and never decides how it ended (invariant 11): the
// steps that follow move its Phase to RecoveryRequired (phase-19) and, once nothing runs,
// the Run (run-24, unknown_outcome); what resolves them is the reconciliation of M3.
//
// It is the one step that reads the workers of this handle, and it is safe to take at any
// time: startAttempt registers the worker of an Attempt in the same turn of the loop that
// commits AttemptScheduled, so no step sees an Attempt without a worker unless a crash left
// it (or a failed handle, which takes no step). It runs only for a Run that Execute drives,
// so Open, Cancel and the readers never commit it, and it comes first in every step of a
// driven Run.
func (l *loop) stepLeft() bool {
	for _, a := range l.state.Attempts {
		if _, running := l.workers[a.ID]; pending(a) && !running {
			l.eng.logger.Warn("an Attempt was left running without a worker of this handle; its outcome is unknown",
				"run", l.id, "attempt", a.ID, "role", string(a.Role), "state", string(a.State))
			return l.driverCommit(domain.AttemptOutcomeUnknown{AttemptID: a.ID})
		}
	}
	return false
}

// dispatchStopped reports whether no new Phase is dispatched: an outcome is
// uncertain, an Attempt was left without a worker by a crash, a missing
// environment is waiting to be reported, or the Run is being cancelled.
func (l *loop) dispatchStopped(rev projection.Revision) bool {
	return l.cancel != nil || l.sched.environment != nil || l.uncertainOutcome(rev) || l.leftWithoutWorker()
}

// refusePhase remembers that a limit refuses the launch of the Phase until the next
// event is committed.
func (l *loop) refusePhase(id domain.PhaseID, why error) {
	if l.sched.refused == nil || l.sched.refusedAt != l.state.LastSeq {
		l.sched.refused, l.sched.refusedAt = make(map[domain.PhaseID]string), l.state.LastSeq
	}
	l.sched.refused[id] = oneLine(why)
}

// refusal returns why a limit refuses the launch of the Phase, or "" when none does
// as far as the loop knows since the last event.
func (l *loop) refusal(id domain.PhaseID) string {
	if l.sched.refusedAt != l.state.LastSeq {
		return ""
	}
	return l.sched.refused[id]
}

// stopForEnvironment stops the dispatch: the Run is suspended with
// missing_environment, with the detail and the evidence, once nothing runs. The first
// cause is kept.
func (l *loop) stopForEnvironment(detail string, evidence []domain.ArtifactRef, files []newFile) {
	if l.sched.environment != nil {
		l.keepEvidence(files) // the first cause is reported; the evidence of this one is referred to by the same suspension, if it fits
		return
	}
	l.eng.logger.Warn("dispatch stopped by a missing environment", "run", l.id, "detail", detail)
	l.sched.environment = &environmentStop{detail: detail, evidence: slices.Clone(evidence), files: slices.Clone(files)}
}

// stepExecuting takes the step of a Run in Executing (see Scheduling in the comment
// on the driver). It reports whether it committed an event; starting the job of a
// dispatch is no progress by itself.
func (l *loop) stepExecuting() bool {
	rev, ok := l.state.CurrentRevision()
	if !ok {
		return l.driverFailed(fmt.Errorf("%w: the Run is Executing and has no Plan Revision", ErrInconsistentRun))
	}
	if l.stepEnded(rev) || l.stepReady(rev) || l.stepVerify(rev) || l.stepIntegrate(rev) {
		return true
	}
	if l.failed != nil || l.driveErr != nil {
		return false // the integration stopped the handle or the driver: nothing starts after it
	}
	if l.stepFinalStart(rev) || l.stepDispatch(rev) {
		return true
	}
	return l.stepIdle(rev)
}

// latestImplementer returns the latest Implementer Attempt of the Phase, in commit
// order.
func (l *loop) latestImplementer(ph projection.Phase) (projection.Attempt, bool) {
	for i := len(ph.Attempts) - 1; i >= 0; i-- {
		if a, ok := l.state.Attempt(ph.Attempts[i]); ok && a.Role == domain.RoleImplementer {
			return a, true
		}
	}
	return projection.Attempt{}, false
}

// stepEnded settles the Running Phases, in plan order, whose latest Implementer Attempt
// has ended, and stops at the first that it settles. A Phase whose Attempt Finished with the
// status implemented stays Running, with its Attempt, until its verification can start
// (settleFinished), and the Phases after it are still settled. It reports whether it
// committed an event, or stopped the handle: the loop then takes no other step in this turn
// (step stops at its next call), so that nothing starts after a failure.
func (l *loop) stepEnded(rev projection.Revision) bool {
	for _, ph := range rev.Phases {
		if ph.State != domain.PhaseStateRunning {
			continue
		}
		if a, ok := l.latestImplementer(ph); ok && l.settleImplementer(rev.Number, ph, a) {
			return true
		}
		if l.failed != nil {
			return true
		}
	}
	return false
}

// settleImplementer commits the event that the end of the Implementer Attempt a calls
// for, and reports whether it committed one. An Attempt that is still Scheduled or
// Running, or one that no row of the Phase table takes in M1b (a reconciled
// Abandoned one), changes nothing.
func (l *loop) settleImplementer(revision int, ph projection.Phase, a projection.Attempt) bool {
	recovering := func(cause domain.PhaseRecoveryCause, detail string) bool {
		return l.driverCommit(domain.PhaseRecovering{
			Revision: revision, PhaseID: ph.ID, Cause: cause, Detail: shorten(detail, domain.MaxTextBytes),
		})
	}
	switch a.State {
	case domain.AttemptStateFinished:
		return l.settleFinished(revision, ph, a)
	case domain.AttemptStateFailed:
		cause := domain.PhaseRecoveryCauseAttemptFailed
		if a.ErrorClass == domain.ErrorClassInvalidAgentOutput {
			cause = domain.PhaseRecoveryCauseOutputInvalid
		}
		return recovering(cause, describeAttempt("Implementer", a))
	case domain.AttemptStateTimedOut, domain.AttemptStateCancelled:
		return recovering(domain.PhaseRecoveryCauseAttemptFailed, describeAttempt("Implementer", a))
	case domain.AttemptStateUnknown:
		return l.driverCommit(domain.PhaseSuspended{
			Revision: revision, PhaseID: ph.ID, To: domain.PhaseStateRecoveryRequired, ResumeState: domain.PhaseStateRunning,
		})
	}
	return false
}

// settleFinished judges the Implementer Attempt that Finished. The engine's own artifacts
// are read first, through the store: the output, the binding and the input. A failure to
// read one of them (missing, modified, unreadable) is a storage failure, which stops the
// handle (SPEC §12.2: a lost or modified artifact is detected and the Run stops), and not a
// verdict on the Implementer. What was read is then judged: an output that does not decode,
// or a binding that does not describe the Attempt (checkAttemptBinding), moves the Phase to
// Recovering with the cause output_invalid; a status other than implemented is Recovering
// with status_reported; implemented moves the Phase to Verifying when its verification can
// start, and otherwise changes nothing, so that the Phase waits in Running with its finished
// Attempt (in flight, and not charged: SPEC §11.2 charges the time in which verification
// runs, not the wait for the command lane). The agent's report decides nothing about
// acceptance: the verification that follows looks at the worktree (invariant 3).
//
// A Phase that waits is looked at again at every step, so the verdict "implemented, binding
// matches" is remembered for the Attempt (scheduling.judged) and the files are not read again
// until the handle is closed; the verification that starts reads them once more, through the
// store (startVerify), so a file that changed meanwhile is found before it is used.
//
// The verification can start when the command lane is free, dispatch is not stopped, and
// no other Phase of the revision is Verifying. The loop starts the job in the same advance
// (stepVerify), so PhaseVerificationStarted, which opens the Phase's verification interval,
// is committed when the job starts.
func (l *loop) settleFinished(revision int, ph projection.Phase, a projection.Attempt) bool {
	invalid := func(why string) bool {
		return l.driverCommit(domain.PhaseRecovering{
			Revision: revision, PhaseID: ph.ID, Cause: domain.PhaseRecoveryCauseOutputInvalid,
			Detail: shorten(fmt.Sprintf("the result of the Implementer Attempt %s cannot be accepted: %s", a.ID, why), domain.MaxTextBytes),
		})
	}
	if !l.sched.judged[a.ID] {
		raw, err := l.store.ReadArtifact(a.Output)
		if err != nil {
			_ = l.fail(fmt.Sprintf("read the output of the Implementer Attempt %s", a.ID), err)
			return false
		}
		for _, ref := range []domain.ArtifactRef{a.Binding, a.Input} {
			if ref.IsZero() {
				continue // checkAttemptBinding says what a missing reference means
			}
			if _, err := l.store.ReadArtifact(ref); err != nil {
				_ = l.fail(fmt.Sprintf("read %s of the Implementer Attempt %s", ref.Path, a.ID), err)
				return false
			}
		}
		result, err := artifact.DecodeImplementationResult(raw)
		if err != nil {
			return invalid("its output does not decode: " + oneLine(err))
		}
		if _, err := l.checkAttemptBinding(revision, ph, a); err != nil {
			return invalid(oneLine(err))
		}
		if result.Status != artifact.StatusImplemented {
			text := fmt.Sprintf("the Implementer Attempt %s reported %s: %s", a.ID, result.Status, oneLineText(result.Summary))
			if len(result.Issues) > 0 {
				text += " (issues: " + oneLineText(strings.Join(result.Issues, "; ")) + ")"
			}
			return l.driverCommit(domain.PhaseRecovering{
				Revision: revision, PhaseID: ph.ID, Cause: domain.PhaseRecoveryCauseStatusReported, Detail: shorten(text, domain.MaxTextBytes),
			})
		}
		// The verdict is implemented, with a binding that matches. A Phase that cannot start its
		// verification yet waits in Running and is looked at again at every step: it is not read
		// again until the handle is closed.
		if l.sched.judged == nil {
			l.sched.judged = make(map[domain.AttemptID]bool)
		}
		l.sched.judged[a.ID] = true
	}
	rev, ok := l.state.CurrentRevision()
	if !ok || l.job != nil || l.dispatchStopped(rev) ||
		slices.ContainsFunc(rev.Phases, func(other projection.Phase) bool { return other.State == domain.PhaseStateVerifying }) {
		return false // the verification starts when the lane is free and nothing else is verified
	}
	return l.driverCommit(domain.PhaseVerificationStarted{Revision: revision, PhaseID: ph.ID, AttemptID: a.ID})
}

// checkAttemptBinding reads the Attempt binding and the fixed input of the Attempt
// through the store and checks that they describe the Attempt. The workspace that
// the binding must name is the one in the input, which the engine finalized in the
// same commit but from another value than the binding, and which must be a round of
// the worktree of this Phase below the workspace root; the base commit is the one
// that the projected Attempt has. It returns that workspace, the worktree that the
// Attempt worked in and that the verification of its candidate inspects.
func (l *loop) checkAttemptBinding(revision int, ph projection.Phase, a projection.Attempt) (string, error) {
	raw, err := l.store.ReadArtifact(a.Binding)
	if err != nil {
		return "", fmt.Errorf("its binding cannot be read: %w", err)
	}
	binding, err := artifact.DecodeAttemptBinding(raw)
	if err != nil {
		return "", fmt.Errorf("its binding does not decode: %w", err)
	}
	if a.Input.IsZero() {
		return "", fmt.Errorf("%w: the Attempt has no input, so the worktree that it was launched in is not known", errBindingMismatch)
	}
	if raw, err = l.store.ReadArtifact(a.Input); err != nil {
		return "", fmt.Errorf("its input cannot be read: %w", err)
	}
	in, err := artifact.DecodeImplementerInput(raw)
	if err != nil {
		return "", fmt.Errorf("its input does not decode: %w", err)
	}
	if in.Revision != revision || in.Phase.ID != ph.ID {
		return "", fmt.Errorf("%w: its input is for the phase %s of revision %d, not for %s of revision %d",
			errBindingMismatch, in.Phase.ID, in.Revision, ph.ID, revision)
	}
	root, err := l.workspaceRoot()
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(root, in.Workspace); err != nil || !isRound(domain.PhaseWorktree(revision, ph.ID), filepath.ToSlash(rel)) {
		return "", fmt.Errorf("%w: its input names the workspace %s, which is not a round of the worktree of %s below %s",
			errBindingMismatch, in.Workspace, ph.ID, root)
	}
	if err := checkBinding(binding, a, ph, in.Workspace, in.BaseCommit, revision); err != nil {
		return "", err
	}
	return in.Workspace, nil
}

// stepReady commits PhaseReady for the first Pending Phase, in plan order, whose
// dependencies are all Accepted (row phase-01, invariant 2). It reports whether it
// committed an event.
func (l *loop) stepReady(rev projection.Revision) bool {
	states := make(map[domain.PhaseID]domain.PhaseState, len(rev.Phases))
	for _, ph := range rev.Phases {
		states[ph.ID] = ph.State
	}
	for _, ph := range rev.Phases {
		if ph.State != domain.PhaseStatePending {
			continue
		}
		if !slices.ContainsFunc(ph.DependsOn, func(dep domain.PhaseID) bool { return states[dep] != domain.PhaseStateAccepted }) {
			return l.driverCommit(domain.PhaseReady{Revision: rev.Number, PhaseID: ph.ID})
		}
	}
	return false
}

// stepDispatch starts the dispatch of the first Ready Phase, in plan order, that no
// limit refuses, when the command lane is free, a slot is free, dispatch is not
// stopped and, with a maxConcurrency of 1, no Phase is in flight. A Phase whose launch
// the Phase time limit or the retry limit refuses is remembered as refused until the
// next event (it stays Ready), and the refusal for the Run time may block the Run
// (checkRunTime). It reports whether it committed an event.
func (l *loop) stepDispatch(rev projection.Revision) bool {
	if l.job != nil || l.dispatchStopped(rev) {
		return false
	}
	limit, err := l.maxConcurrency()
	if err != nil {
		return l.driverFailed(err)
	}
	if l.slotsUsed() >= limit || (limit == 1 && l.phaseInFlight(rev)) {
		return false
	}
	tl, err := l.policy.TimeLimits()
	if err != nil {
		return l.driverFailed(fmt.Errorf("%w: %s: %w", ErrInconsistentRun, domain.PolicyPath, err))
	}
	now := l.eng.clock()
	for _, ph := range rev.Phases {
		if ph.State != domain.PhaseStateReady || l.refusal(ph.ID) != "" {
			continue
		}
		_, err := l.limitsFor(AttemptSpec{Role: domain.RoleImplementer, PhaseID: ph.ID}, tl, now)
		switch {
		case err == nil:
			return l.startDispatch(rev, ph, tl)
		case !errors.Is(err, ErrLimitReached):
			return l.driverFailed(err)
		}
		l.refusePhase(ph.ID, err)
		if r, ok := errors.AsType[*limitRefusal](err); ok && r.runTime {
			before := l.state.LastSeq
			l.checkRunTime(now)
			if l.state.LastSeq != before {
				return true
			}
		}
	}
	return false
}

// startDispatch starts the job that prepares the worktree of the Phase and reserves
// its slot. The loop decides everything first: the commands of the workspace setup,
// the round of the worktree (freshWorktree), the commit that it is created at (the
// integration head), the fixed input of the Implementer and the logs of the setup
// commands, under one run number. What cannot be done ends in a missing environment:
// the Phase stays Ready, nothing is created and the Run is suspended once nothing
// runs. It reports false, because starting a job commits nothing.
func (l *loop) startDispatch(rev projection.Revision, ph projection.Phase, tl config.TimeLimits) bool {
	setup, err := l.commandsFor(l.policy.Workspace.Setup)
	if err != nil {
		l.stopForEnvironment("the commands of the workspace setup cannot be run: "+oneLine(err), nil, nil)
		return false
	}
	name := domain.PhaseWorktree(rev.Number, ph.ID)
	base := l.state.Run.IntegrationHead
	// AttemptScheduled refers to the evidence of the setup, and so does the suspension that
	// reports a setup that failed: both must be able to hold it, which is checked before
	// the worktree, the logs and the job exist (see prepare). The probe of the launch uses
	// the longest values that its other members can take.
	evidence := make([]string, len(setup))
	for i, c := range setup {
		evidence[i] = domain.SetupDir(name, maxCheckRun, c.name)
	}
	const probeAttempt = domain.AttemptID("attempt-ffffffffffffffff")
	if err := l.checkEvidenceFits(evidence,
		func(refs []domain.ArtifactRef) domain.Payload {
			return domain.AttemptScheduled{
				AttemptID: probeAttempt, Role: domain.RoleImplementer, Revision: rev.Number, PhaseID: ph.ID,
				SessionID: "ffffffff-ffff-4fff-8fff-ffffffffffff", BaseCommit: base,
				Binding: worstRef(domain.AttemptBindingPath(probeAttempt)), Input: worstRef(domain.AttemptInputPath(probeAttempt)),
				Evidence: refs,
			}
		},
		func(refs []domain.ArtifactRef) domain.Payload {
			return domain.RunSuspended{
				To: domain.RunStateBlocked, Reason: domain.SuspendReasonMissingEnvironment, ResumeState: domain.RunStateExecuting,
				Detail: strings.Repeat("x", domain.MaxTextBytes), Evidence: refs,
			}
		},
	); err != nil {
		l.stopForEnvironment(fmt.Sprintf("the workspace setup of phase %s cannot be recorded: %s", ph.ID, oneLine(err)), nil, nil)
		return false
	}
	worktree, _, err := l.freshWorktree(name)
	if err != nil {
		l.stopForEnvironment(fmt.Sprintf("choosing the worktree of phase %s failed: %s", ph.ID, oneLine(err)), nil, nil)
		return false
	}
	in, data, err := l.implementerInput(rev, ph, worktree, base)
	if err != nil {
		l.stopForEnvironment(fmt.Sprintf("the input of the Implementer of phase %s cannot be built: %s", ph.ID, oneLine(err)), nil, nil)
		return false
	}
	dirs := make([]func(run int) string, len(setup))
	for i, c := range setup {
		dirs[i] = func(run int) string { return domain.SetupDir(name, run, c.name) }
	}
	_, logs, err := l.createCheckLogs(dirs)
	if err != nil {
		// The loop creates the logs; a failure stops the handle, like a Turn log, and
		// fail answers the Execute calls that wait.
		_ = l.fail("create the logs of the workspace setup of phase "+string(ph.ID), err)
		return false
	}
	job := dispatchJob{git: l.eng.git, repo: l.manifest.Repository.Root, base: string(base), worktree: worktree}
	for i, c := range setup {
		job.setup = append(job.setup, l.newJobCommand(tl, c, worktree, logs[i]))
	}
	l.sched.prep = &dispatching{
		revision: rev.Number, phase: ph.ID, worktree: worktree, base: base, input: data, instructions: in.Instructions(),
	}
	l.eng.logger.Info("dispatching a Phase", "run", l.id, "phase", string(ph.ID), "worktree", worktree, "base", string(base))
	l.startJob(jobDispatch, func(ctx context.Context) jobResult {
		return jobResult{dispatch: runDispatch(ctx, job)}
	})
	return false
}

// implementerInput builds the fixed input of the Implementer of the Phase (R-CTX-02):
// the Phase from the accepted plan of the revision, which it reads through the store,
// the results of the Phases that it depends on (the summary that the earlier
// Implementer reported, and the commit that integrated the Phase), the worktree and
// the commit that the worktree starts from. It validates the input, because the
// rendering of the instructions does not, and encodes it canonically, which is what
// the engine stores.
func (l *loop) implementerInput(rev projection.Revision, ph projection.Phase, worktree string, base domain.CommitID) (artifact.ImplementerInput, []byte, error) {
	planned, err := l.planPhase(rev, ph.ID)
	if err != nil {
		return artifact.ImplementerInput{}, nil, err
	}
	deps := make([]artifact.DependencyResult, 0, len(planned.DependsOn))
	for _, id := range planned.DependsOn {
		dep, err := l.dependencyResult(rev.Number, id)
		if err != nil {
			return artifact.ImplementerInput{}, nil, err
		}
		deps = append(deps, dep)
	}
	in := artifact.ImplementerInput{
		SchemaVersion: artifact.RoleInputSchemaVersion,
		Revision:      rev.Number,
		Phase:         planned,
		Dependencies:  deps,
		Workspace:     worktree,
		BaseCommit:    base,
	}
	if err := in.Validate(); err != nil {
		return artifact.ImplementerInput{}, nil, err
	}
	data, err := strictjson.EncodeIndent(in)
	if err != nil {
		return artifact.ImplementerInput{}, nil, fmt.Errorf("encode the input: %w", err)
	}
	return in, data, nil
}

// dependencyResult returns what an Implementer receives about the Accepted Phase id:
// the summary of the result of the Implementer Attempt whose candidate was
// integrated, and the integration commit.
func (l *loop) dependencyResult(revision int, id domain.PhaseID) (artifact.DependencyResult, error) {
	dep, ok := l.state.Phase(revision, id)
	if !ok || dep.State != domain.PhaseStateAccepted {
		return artifact.DependencyResult{}, fmt.Errorf("the dependency %s is not Accepted", id)
	}
	a, ok := l.state.Attempt(dep.Candidate.AttemptID)
	if !ok || a.Output.IsZero() {
		return artifact.DependencyResult{}, fmt.Errorf("the dependency %s has no Implementer result to hand on", id)
	}
	raw, err := l.store.ReadArtifact(a.Output)
	if err != nil {
		return artifact.DependencyResult{}, fmt.Errorf("read the result of the dependency %s: %w", id, err)
	}
	result, err := artifact.DecodeImplementationResult(raw)
	if err != nil {
		return artifact.DependencyResult{}, fmt.Errorf("decode the result of the dependency %s: %w", id, err)
	}
	return artifact.DependencyResult{PhaseID: id, Summary: result.Summary, IntegrationCommit: dep.IntegrationCommit}, nil
}

// runDispatch is the body of the dispatch job. It runs on its own goroutine and
// touches nothing of the loop: it adds the worktree of the round, which the loop
// chose because no entry exists at its path, at the commit, and runs the setup
// commands in it in order, stopping at the first that does not pass. It closes every
// log it was given before it returns, also those of commands that never ran.
func runDispatch(ctx context.Context, p dispatchJob) dispatchOutcome {
	var out dispatchOutcome
	defer func() {
		for _, c := range p.setup {
			c.logs.close()
		}
	}()
	if err := p.git.AddWorktree(ctx, p.repo, p.worktree, p.base); err != nil {
		out.gitErr = fmt.Errorf("add the worktree %s: %w", p.worktree, err)
		return out
	}
	for _, c := range p.setup {
		r := runCommand(ctx, c)
		out.setup = append(out.setup, r)
		if !r.result.Passed() {
			return out
		}
	}
	return out
}

// finishDispatch turns the result of the dispatch job into the launch of the
// Implementer Attempt or into a missing environment. The evidence of the setup that ran
// is built first, whatever happens next, because every record needs a home: AttemptScheduled
// refers to it when the Attempt is launched, the suspension of a setup that did not pass
// refers to it, and in every other case, where the worktree is not used, it is kept
// (keepEvidence) for the next suspension. The Phase must still be Ready, the Run still
// Executing and the integration head still the commit that the worktree was created at:
// otherwise the worktree stays behind, as a round that was never used, and the driver
// dispatches again from the state as it is now. A setup command that did not pass, or a Git
// failure, stops the dispatch with the evidence of what ran; it is reported once nothing
// runs. A driver that has stopped (driveErr) launches nothing.
func (l *loop) finishDispatch(prep *dispatching, out dispatchOutcome) {
	if prep == nil {
		l.eng.logger.Error("a dispatch job ended without a Phase to prepare", "run", l.id)
		return
	}
	var files []newFile
	var refs []domain.ArtifactRef
	var unrecorded, failed []string
	for _, r := range out.setup {
		f, err := evidenceFile(evidenceInput{
			kind: artifact.CheckKindSetup, workspace: prep.worktree, run: r,
			target: artifact.CheckTarget{Commit: prep.base, Revision: prep.revision, PhaseID: prep.phase},
		})
		if err != nil {
			unrecorded = append(unrecorded, err.Error())
			continue
		}
		files = append(files, f)
		refs = append(refs, refOfFile(f))
		if !r.result.Passed() {
			failed = append(failed, fmt.Sprintf("%s %s", r.name, describeRun(r)))
		}
	}

	rev, _ := l.state.CurrentRevision()
	ph, ok := l.state.Phase(prep.revision, prep.phase)
	if !ok || ph.State != domain.PhaseStateReady || l.state.Run.State != domain.RunStateExecuting ||
		l.state.Run.IntegrationHead != prep.base {
		l.eng.logger.Info("the Run changed while a Phase was prepared; the worktree is not used", "run", l.id,
			"phase", string(prep.phase), "worktree", prep.worktree)
		l.keepEvidence(files)
		return
	}
	switch {
	case out.gitErr != nil:
		l.stopForEnvironment(fmt.Sprintf("preparing the worktree of phase %s failed: %s", prep.phase, oneLine(out.gitErr)), refs, files)
	case len(unrecorded) > 0:
		l.stopForEnvironment(fmt.Sprintf("the evidence of the workspace setup of phase %s cannot be recorded: %s",
			prep.phase, strings.Join(unrecorded, "; ")), refs, files)
	case len(failed) > 0:
		l.stopForEnvironment(fmt.Sprintf("workspace setup failed in the worktree of phase %s: %s",
			prep.phase, strings.Join(failed, "; ")), refs, files)
	case l.driveErr != nil:
		l.eng.logger.Info("the driver has stopped while a Phase was prepared; the worktree is not used", "run", l.id,
			"phase", string(prep.phase), "worktree", prep.worktree)
		l.keepEvidence(files)
	case l.dispatchStopped(rev):
		l.eng.logger.Info("dispatch stopped while a Phase was prepared; the worktree is not used", "run", l.id,
			"phase", string(prep.phase), "worktree", prep.worktree)
		l.keepEvidence(files)
	default:
		l.launchImplementer(prep, files)
	}
}

// launchImplementer launches the Implementer Attempt of the Phase in its prepared
// worktree, through the one path that launches Attempts (loop.startAttempt). The
// evidence of the setup is finalized in the commit of AttemptScheduled, which refers to
// it. Until that commit it is kept, so that a launch that is refused, which can suspend
// the Run itself (the Run time limit, checkRunTime) before this function sees the error,
// does not lose it: the suspension that follows refers to it (attachKept), and the commit
// of AttemptScheduled removes it from the kept records (pruneKept). A limit that refuses
// the launch leaves the Phase Ready, and the Phase is not dispatched again until an event
// has been committed. Anything else that refuses it is a missing environment, except a
// proposal that the reducer rejects, which is a bug of the driver.
func (l *loop) launchImplementer(prep *dispatching, evidence []newFile) {
	l.keepEvidence(evidence)
	rep := l.startAttempt(request{kind: reqStart, ctx: l.workCtx, files: evidence, spec: AttemptSpec{
		Role:         domain.RoleImplementer,
		PhaseID:      prep.phase,
		Instructions: prep.instructions,
		Workspace:    prep.worktree,
		BaseCommit:   prep.base,
		Input:        prep.input,
	}})
	switch {
	case rep.err == nil, l.failed != nil:
		// AttemptScheduled is committed and the Attempt runs, or a storage failure
		// stopped the handle and fail answered the waiters.
	case errors.Is(rep.err, ErrLimitReached):
		l.refusePhase(prep.phase, rep.err)
	case errors.Is(rep.err, projection.ErrInvalidEvent), errors.Is(rep.err, fsm.ErrIllegalTransition):
		l.driverFailed(fmt.Errorf("engine: the workflow driver could not launch the Implementer of phase %s: %w", prep.phase, rep.err))
	default:
		l.stopForEnvironment(fmt.Sprintf("the Implementer of phase %s cannot be launched: %s", prep.phase, oneLine(rep.err)), nil, nil)
	}
}

// stepIdle takes the step of a Run in Executing or FinalVerification when nothing was
// done: when no worker and no job runs, the first of these that applies, in this order (see
// Scheduling in the comment on the driver): an unknown outcome suspends the Run as
// RecoveryRequired, a missing environment suspends it as Blocked with the evidence, the Run
// time limit blocks it (checkRunTime), and a Run in Executing in which nothing can progress
// is blocked with no_progress. It reports whether it committed an event.
func (l *loop) stepIdle(rev projection.Revision) bool {
	if l.active > 0 {
		return false
	}
	if l.uncertainOutcome(rev) {
		return l.suspendRun(domain.SuspendReasonUnknownOutcome, l.describeUncertain(rev))
	}
	if stop := l.sched.environment; stop != nil {
		if !l.suspendRunWith(domain.SuspendReasonMissingEnvironment, stop.detail, stop.evidence, stop.files) {
			return false
		}
		l.sched.environment = nil // a resumed Run tries again, in a new round
		return true
	}
	before := l.state.LastSeq
	l.checkRunTime(l.eng.clock())
	if l.state.LastSeq != before {
		return true
	}
	if detail, stuck := l.noProgress(rev); stuck {
		return l.suspendRun(domain.SuspendReasonNoProgress, detail)
	}
	return false
}

// describeUncertain says in one sentence which Attempts and Phases have an unknown
// outcome, for the detail of the suspension. A Phase whose integration is not concluded
// (the journal records its intent) names the intent: the integration ref and the commits
// that it was to move between.
func (l *loop) describeUncertain(rev projection.Revision) string {
	var parts []string
	for _, a := range l.state.Attempts {
		if a.State == domain.AttemptStateUnknown {
			parts = append(parts, fmt.Sprintf("the %s Attempt %s", a.Role, a.ID))
		}
	}
	for _, ph := range rev.Phases {
		if ph.State != domain.PhaseStateRecoveryRequired {
			continue
		}
		if in := ph.Integration; in != (projection.IntegrationIntent{}) {
			parts = append(parts, fmt.Sprintf("the integration of the phase %s, which was to move %s from %s to %s",
				ph.ID, l.manifest.Repository.IntegrationRef, in.Expected, in.Target))
			continue
		}
		parts = append(parts, "the phase "+string(ph.ID))
	}
	return "the outcome of an external execution is not known (" + strings.Join(parts, ", ") +
		"), and nothing is launched again before it is reconciled"
}

// noProgress reports whether nothing can make progress in a Run in Executing in which
// no worker and no job runs, and why. A Phase that is in flight (Running, Evaluating or
// Integrating, see inFlight; a Phase that waits in Recovering is not) keeps the driver idle: a
// Running Phase here has no worker, which only a crash leaves (or a finished Attempt whose
// verification dispatch being stopped holds back), and an Integrating Phase is concluded by the
// integration step, not decided here. A
// Verifying Phase keeps it idle only while an Attempt that a crash left without a worker holds
// the verification back (stepVerify); in any other case nothing runs for a Verifying Phase,
// which is stuck. An IntegrationPending Phase whose candidate was made on the integration head
// keeps it idle too, because the integration takes it next; one whose candidate was made on
// another commit is stranded: it can never be integrated by fast-forward, and M1b does not
// merge (decision OQ2), so it is stuck, with its candidate, ref and evidence preserved. A Run
// whose Phases are all Accepted is not stuck either: it is ready for the final verification.
// Otherwise no Phase can be made Ready, dispatched, verified or integrated, and the detail names
// every Phase that is not Accepted with its state, for a Recovering Phase the cause, for a
// Ready Phase the limit that refused its launch, or, with a maxConcurrency of 1, that a Phase that
// is not over holds the slot (holdsThePhaseSlot), and for a stranded Phase its candidate, the
// commit that it was made on and the head.
func (l *loop) noProgress(rev projection.Revision) (string, bool) {
	var waiting []string
	head := l.state.Run.IntegrationHead
	for _, ph := range rev.Phases {
		var text string
		switch {
		case ph.State == domain.PhaseStateAccepted:
			continue
		case ph.State == domain.PhaseStateVerifying:
			if l.leftWithoutWorker() {
				return "", false
			}
		case ph.State == domain.PhaseStateIntegrationPending:
			if !stranded(ph, head) {
				return "", false
			}
			text = strandedText(ph, head)
		case inFlight(ph.State):
			return "", false
		}
		if text == "" {
			text = fmt.Sprintf("%s %s", ph.ID, ph.State)
			switch ph.State {
			case domain.PhaseStateRecovering:
				if ph.RecoveryCause != "" {
					text += " (" + string(ph.RecoveryCause) + ")"
				}
			case domain.PhaseStateReady:
				if why := l.refusal(ph.ID); why != "" {
					text += " (not dispatched: " + why + ")"
				} else if limit, err := l.maxConcurrency(); err == nil && limit == 1 && l.phaseInFlight(rev) {
					text += " (not dispatched: with a maxConcurrency of 1 the Phase that is not over comes first)"
				}
			}
		}
		waiting = append(waiting, text)
	}
	if len(waiting) == 0 {
		return "", false
	}
	return "no Phase can make progress and M1b neither retries nor replans: " + strings.Join(waiting, "; "), true
}
