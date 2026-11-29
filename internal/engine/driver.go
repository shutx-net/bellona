package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/manifest"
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
//   - every other state: nothing yet; the Planner, the Phases and the
//     verification arrive in the next phases of M1b.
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

// jobKind says what a job on the command lane does.
type jobKind int

const (
	// jobPrepare prepares the Run (prepareJob).
	jobPrepare jobKind = iota + 1
)

// laneJob is the job on the command lane, as the loop knows it.
type laneJob struct {
	kind   jobKind
	cancel context.CancelFunc
}

// jobResult is what a job sends to the control loop. A job reports facts; the
// loop decides which events they become.
type jobResult struct {
	kind    jobKind
	prepare prepareOutcome // jobPrepare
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
// ends while the handle is closing or has failed commits nothing: Close cancelled
// the job, or the Run stops, and the next Open and Execute do the work again.
func (l *loop) handleJob(res jobResult) {
	l.active--
	if l.job != nil {
		l.job.cancel() // releases the context
		l.job = nil
	}
	switch {
	case l.failed != nil:
		return
	case l.closing:
		l.eng.logger.Info("a job on the command lane ended while the Run was closing; its result is dropped",
			"run", l.id)
		return
	}
	if res.kind == jobPrepare {
		l.finishPrepare(res.prepare)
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
	if l.failed != nil || l.closing {
		return false
	}
	switch s := l.state.Run.State; {
	case s.Terminal(), s.Suspended():
		return false
	case s == domain.RunStateCreated:
		return l.prepare()
	case s == domain.RunStateStrategySelection:
		return l.driverCommit(domain.StrategySelected{})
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
	command := func(c namedCommand, logs checkLogs) jobCommand {
		return jobCommand{name: c.name, argv: c.argv, timeout: tl.Turn, spec: l.checkSpec(tl, c, worktree, logs, nil), logs: logs}
	}
	for i, c := range setup {
		job.setup = append(job.setup, command(c, logs[i]))
	}
	for i, c := range checks {
		job.checks = append(job.checks, command(c, logs[len(setup)+i]))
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
	run := func(c jobCommand) commandRun {
		res := verification.Run(ctx, c.spec)
		stdout, stderr := c.logs.close()
		return commandRun{name: c.name, argv: c.argv, dir: c.logs.dir, timeout: c.timeout, result: res, stdout: stdout, stderr: stderr}
	}
	for _, c := range p.setup {
		r := run(c)
		out.setup = append(out.setup, r)
		if !r.result.Passed() {
			return out
		}
	}
	for _, c := range p.checks {
		out.checks = append(out.checks, run(c))
	}
	return out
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
func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}
