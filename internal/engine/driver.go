package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
// the driver, not a storage failure: the driver stops (driving is cleared), the
// error goes to the Execute calls that wait, and a later Execute starts it again.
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
// It ends in exactly one event, and in none of the three suspensions has an Attempt
// been scheduled: RunPrepared with the evidence of the setup and of the baseline;
// RunSuspended to Blocked with the reason missing_environment for a Git failure or
// a setup command that did not pass, whose resume state is Created; or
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
//   - Finished: commit PlanGenerated with the Attempt's output (row run-04);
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
// (resolveVerificationRefs). A valid plan is written, in its canonical form, at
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
//     (PhaseVerificationStarted, row phase-03); another status moves it to Recovering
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
//     revision is Running, Verifying, Evaluating, IntegrationPending or Integrating, so
//     that every sequential plan integrates by fast-forward. A dispatch picks a fresh
//     round worktree <workspace root>/rev-0001/<phase-id>/<round> at Run.IntegrationHead
//     (freshWorktree), and one job on the command lane adds the worktree and runs the
//     workspace.setup commands in it. The loop chose the path, the commit, the fixed
//     input (artifact.ImplementerInput, R-CTX-02) and the logs before the job started, and
//     they travel with it; the job's result never decides them again.
//  4. When the job has ended, and the Run is still Executing, the Phase still Ready, the
//     integration head still the commit of the worktree and dispatch not stopped, the
//     Implementer Attempt is launched in the worktree through loop.startAttempt, with the
//     evidence of the setup finalized in the commit of AttemptScheduled. A Git failure or a
//     setup command that did not pass stops dispatch (below), and a launch that a limit
//     refuses leaves the Phase Ready.
//  5. When nothing runs, the driver takes the first of these that applies: unknown outcome,
//     missing environment, the Run time limit, no progress (below).
//
// A Phase in Verifying has its candidate verified before the next Phase is dispatched, as
// soon as the command lane is free and dispatch is not stopped (stepVerify, which comes
// between the readiness of the Phases and their dispatch): the job inspects the change set
// of the Phase's worktree, snapshots it as a candidate commit and runs the mandatory checks
// on it, and the loop commits PhaseIntegrationQueued, or PhaseRecovering with the cause
// scope_violation or checks_failed (rows phase-06 and phase-07). verify.go describes it.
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
// The precedence when the driver goes idle is: unknown_outcome (RecoveryRequired),
// missing_environment (Blocked, resume Executing, with the evidence of the setup), the
// Run time limit (limit_reached, the existing checkRunTime), and no_progress (Blocked, row
// run-13) when nothing runs, no Phase can be made Ready, dispatched, verified or
// integrated, and not every Phase is Accepted; a Phase that is Recovering after an
// Attempt, a scope or a check failure counts as waiting, and so does an IntegrationPending
// Phase whose candidate was made on another commit than the integration head (stranded:
// M1b merges nothing, decision OQ2). A Phase that is Evaluating or Integrating, and a
// Running Phase that has no worker (a crash left it), keep the driver idle instead: a crash
// is reconciled by Open and Execute, not decided here. A Verifying Phase keeps it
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

// driverFailed records why the driver stopped. A storage failure has stopped the
// handle already, and fail answered the waiters.
func (l *loop) driverFailed(err error) bool {
	if l.failed == nil {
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
// pass, and no check runs unless every setup command passed.
type prepareOutcome struct {
	worktree      string
	gitErr        error
	tree          string
	setup, checks []commandRun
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
	for _, c := range p.checks {
		out.checks = append(out.checks, runCommand(ctx, c))
	}
	return out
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
	return l.driverCommit(domain.RunSuspended{
		To:          reason.Target(),
		Reason:      reason,
		ResumeState: l.state.Run.State,
		Detail:      shorten(detail, domain.MaxTextBytes),
		Evidence:    evidence,
	}, files...)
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
	return plan, canonical, nil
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

// phaseInFlight reports whether a Phase of the revision is being worked on beyond
// the agent that runs it: Running, Verifying, Evaluating, IntegrationPending or
// Integrating, or being prepared. With a maxConcurrency of 1 no other Phase is
// dispatched then (R-SCH-04).
func (l *loop) phaseInFlight(rev projection.Revision) bool {
	if l.sched.prep != nil {
		return true
	}
	return slices.ContainsFunc(rev.Phases, func(ph projection.Phase) bool { return inFlight(ph.State) })
}

// inFlight reports whether a Phase in the state is in flight (see phaseInFlight).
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
	worktree, _, err := l.freshWorktree(name)
	if err != nil {
		l.stopForEnvironment(fmt.Sprintf("choosing the worktree of phase %s failed: %s", ph.ID, oneLine(err)), nil, nil)
		return false
	}
	base := l.state.Run.IntegrationHead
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
// Implementer Attempt or into a missing environment. The Phase must still be Ready,
// the Run still Executing and the integration head still the commit that the
// worktree was created at: otherwise the worktree stays behind, as a round that was
// never used, and the driver dispatches again from the state as it is now. A setup
// command that did not pass, or a Git failure, stops the dispatch with the evidence of
// what ran; it is reported once nothing runs.
func (l *loop) finishDispatch(prep *dispatching, out dispatchOutcome) {
	if prep == nil {
		l.eng.logger.Error("a dispatch job ended without a Phase to prepare", "run", l.id)
		return
	}
	rev, _ := l.state.CurrentRevision()
	ph, ok := l.state.Phase(prep.revision, prep.phase)
	if !ok || ph.State != domain.PhaseStateReady || l.state.Run.State != domain.RunStateExecuting ||
		l.state.Run.IntegrationHead != prep.base {
		l.eng.logger.Info("the Run changed while a Phase was prepared; the worktree is not used", "run", l.id,
			"phase", string(prep.phase), "worktree", prep.worktree)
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
	switch {
	case out.gitErr != nil:
		l.stopForEnvironment(fmt.Sprintf("preparing the worktree of phase %s failed: %s", prep.phase, oneLine(out.gitErr)), refs, files)
	case len(unrecorded) > 0:
		l.stopForEnvironment(fmt.Sprintf("the evidence of the workspace setup of phase %s cannot be recorded: %s",
			prep.phase, strings.Join(unrecorded, "; ")), refs, files)
	case len(failed) > 0:
		l.stopForEnvironment(fmt.Sprintf("workspace setup failed in the worktree of phase %s: %s",
			prep.phase, strings.Join(failed, "; ")), refs, files)
	case l.dispatchStopped(rev):
		l.eng.logger.Info("dispatch stopped while a Phase was prepared; the worktree is not used", "run", l.id,
			"phase", string(prep.phase), "worktree", prep.worktree)
	default:
		l.launchImplementer(prep, files)
	}
}

// launchImplementer launches the Implementer Attempt of the Phase in its prepared
// worktree, through the one path that launches Attempts (loop.startAttempt). The
// evidence of the setup is finalized in the commit of AttemptScheduled. A limit that
// refuses the launch leaves the Phase Ready, and the Phase is not dispatched again
// until an event has been committed. Anything else that refuses it is a missing
// environment, except a proposal that the reducer rejects, which is a bug of the
// driver.
func (l *loop) launchImplementer(prep *dispatching, evidence []newFile) {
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
// Integrating) keeps the driver idle: a Running Phase here has no worker, which only a crash
// leaves, and an Integrating Phase is concluded by the integration step, not decided here. A
// Verifying Phase keeps it idle only while an Attempt that a crash left without a worker holds
// the verification back (stepVerify); in any other case nothing runs for a Verifying Phase,
// which is stuck. An IntegrationPending Phase whose candidate was made on the integration head
// keeps it idle too, because the integration takes it next; one whose candidate was made on
// another commit is stranded: it can never be integrated by fast-forward, and M1b does not
// merge (decision OQ2), so it is stuck, with its candidate, ref and evidence preserved. A Run
// whose Phases are all Accepted is not stuck either: it is ready for the final verification.
// Otherwise no Phase can be made Ready, dispatched, verified or integrated, and the detail names
// every Phase that is not Accepted with its state, for a Recovering Phase the cause, for a
// Ready Phase the limit that refused its launch, and for a stranded Phase its candidate, the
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
