package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/verification"
	"github.com/shutx-net/bellona/internal/workspace"
)

// Final verification and completion (SPEC §10.2 step 6, §9, §6 rows run-11, run-15, run-16
// and run-22; R-FSM-05, R-INT-12, R-VER-01, R-WS-07). When every Phase of the current Plan
// Revision is Accepted and nothing runs, the driver commits FinalVerificationStarted at the
// integration head (stepFinalStart), and the Run is complete only when the mandatory
// checks pass on the final integration commit. Subsequent integrations may invalidate what
// an earlier Phase assumed, so the candidates' own evidence does not stand for the whole:
// the checks run again, on the integrated result, in a worktree of their own.
//
// The job. The loop starts one job on the command lane (stepFinalVerification, startFinal).
// It takes a fresh round worktree <workspace root>/final/<round> (freshWorktree), so that
// no check runs over a byproduct of an earlier round, adds it at the final integration
// commit, runs the commands of workspace.setup in it and, only when they all passed, the
// final checks (finalChecks), each with the Turn timeout and the remaining Run time as its
// deadline (R-PROC-02). The logs are created by the loop first, at one run number for the
// setup commands (domain.SetupDir of the final worktree) and the checks
// (domain.FinalCheckDir). The job never touches the store, the projected state or the
// integration ref (runFinal).
//
// The result. The loop writes one evidence record for every command that ran, bound to the
// final commit (a setup command: the commit; a check: the commit and its tree), and commits
// exactly one event with them (finishFinal):
//
//   - RunCompleted with the integration head and the evidence, when every command passed
//     (row run-15; independentReview is none in M1b, and checkAvailable refuses the other
//     values). The Run's final commit is Run.IntegrationHead and the manifest names the
//     integration ref, which is what R-INT-12 reports;
//   - RunSuspended to Blocked, resume FinalVerification, with the evidence, otherwise (row
//     run-22): needs_user for a final check that did not pass, since only the user can
//     decide what a failing check of the integrated result means (the repair replanning of
//     row run-16 is M3); missing_environment for a setup command that did not pass or a Git
//     failure; limit_reached for a command that the Run time limit cut. A timed-out, cut or
//     unstarted check is a failed check (decision OQ7d).
//
// A Run that resumes in FinalVerification, and one that Close or a crash interrupted during
// the job, verifies again in the next round: a new worktree and a new run number. The
// worktree of every earlier round, its evidence and its logs stay as they were, and no
// worktree is removed when the Run completes (R-WS-07).

// finalizing is the final verification that the job on the command lane works for, and what
// the loop needs to turn the job's result into an event. It lives in loop.sched; a replay of
// the journal never depends on it.
type finalizing struct {
	// commit is the final integration commit, the integration head that the verification
	// started at, and worktree the round that the job checks it out in.
	commit   domain.CommitID
	worktree string
	// cutBy is the limit that cuts a command; empty when no limit applies.
	cutBy artifact.CancelCause
}

// finalJob is everything that the final job needs. The loop builds it and never changes it
// after the job started.
type finalJob struct {
	git *workspace.Git
	// repo is the top level of the user's repository, worktree the absolute path of the
	// round, which the loop chose (freshWorktree) and which does not exist yet, and commit
	// the final integration commit.
	repo, worktree, commit string
	setup, checks          []jobCommand
	// timer is the timer that the loop armed for the remaining Run time, nil when the Run
	// has no time limit.
	timer <-chan time.Time
}

// finalOutcome is what the final job reports. gitErr is the Git failure that ended the job
// before any command ran; tree is the tree of the final commit. setup and checks hold the
// commands that ran, in order: the setup stops at the first command that does not pass, and
// no check runs unless every setup command passed. limited says that the Run time limit was
// reached while the job ran.
type finalOutcome struct {
	gitErr        error
	tree          string
	setup, checks []commandRun
	limited       bool
}

// finalChecks returns the names of the final checks (SPEC §9, decision OQ7c): the
// required checks of the frozen policy, followed by every verificationRef of the Phases of
// the accepted plan, in plan order, that is not listed already. A name is listed once, at
// its first place, so that no check runs twice and no evidence directory is used twice.
func finalChecks(policy config.Config, plan artifact.Plan) []string {
	names := []string{}
	seen := make(map[string]bool)
	add := func(list []string) {
		for _, name := range list {
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	add(policy.Verification.RequiredChecks)
	for _, ph := range plan.Phases {
		add(ph.VerificationRefs)
	}
	return names
}

// acceptedPlan returns the plan of the revision, read through the store.
func (l *loop) acceptedPlan(rev projection.Revision) (artifact.Plan, error) {
	raw, err := l.store.ReadArtifact(rev.Plan)
	if err != nil {
		return artifact.Plan{}, fmt.Errorf("read the plan: %w", err)
	}
	plan, err := artifact.DecodePlan(raw)
	if err != nil {
		return artifact.Plan{}, fmt.Errorf("decode the plan: %w", err)
	}
	return plan, nil
}

// stepFinalStart commits FinalVerificationStarted at the integration head when every Phase
// of the revision is Accepted and nothing runs (row run-11: no active Attempt, no pending
// integration, and nothing uncertain or waiting to be reported). A Run whose time is used
// up does not start it: the Run is blocked for the limit instead (stepIdle), and starts it
// after the limit is amended. It reports whether it committed an event.
func (l *loop) stepFinalStart(rev projection.Revision) bool {
	if l.active > 0 || l.dispatchStopped(rev) || len(rev.Phases) == 0 ||
		slices.ContainsFunc(rev.Phases, func(ph projection.Phase) bool { return ph.State != domain.PhaseStateAccepted }) {
		return false
	}
	tl, err := l.policy.TimeLimits()
	if err != nil {
		return l.driverFailed(fmt.Errorf("%w: %s: %w", ErrInconsistentRun, domain.PolicyPath, err))
	}
	if _, err := l.timeCut("", tl, l.eng.clock()); err != nil {
		if !errors.Is(err, ErrLimitReached) {
			return l.driverFailed(err)
		}
		return false // the Run time is used up: stepIdle blocks the Run for the limit
	}
	return l.driverCommit(domain.FinalVerificationStarted{Commit: l.state.Run.IntegrationHead})
}

// stepFinalVerification takes the step of a Run in FinalVerification: it starts the final
// job when the lane is free and nothing stops the work, and otherwise settles an idle Run
// like Executing does (an unknown outcome, a missing environment, the Run time limit).
// Starting the job commits nothing. It reports whether it committed an event.
func (l *loop) stepFinalVerification() bool {
	rev, ok := l.state.CurrentRevision()
	if !ok {
		return l.driverFailed(fmt.Errorf("%w: the Run is in FinalVerification and has no Plan Revision", ErrInconsistentRun))
	}
	if l.job == nil && !l.dispatchStopped(rev) {
		l.startFinal(rev)
	}
	return l.stepIdle(rev)
}

// startFinal starts the final job. The loop decides everything first: the final checks of
// the accepted plan, the commands, the deadline, the round of the worktree and the logs
// under one run number. What cannot be decided stops the work with a missing environment,
// and nothing is created. A Run whose time is used up starts nothing: stepIdle blocks it.
func (l *loop) startFinal(rev projection.Revision) {
	stop := func(format string, args ...any) {
		l.stopForEnvironment("final verification cannot start: "+fmt.Sprintf(format, args...), nil, nil)
	}
	plan, err := l.acceptedPlan(rev)
	if err != nil {
		stop("%s", oneLine(err))
		return
	}
	names := finalChecks(l.policy, plan)
	setup, err := l.commandsFor(l.policy.Workspace.Setup)
	if err != nil {
		stop("the commands of the workspace setup cannot be run: %s", oneLine(err))
		return
	}
	checks, err := l.commandsFor(names)
	if err != nil {
		stop("the final checks cannot be run: %s", oneLine(err))
		return
	}
	if len(setup)+len(checks) > maxEventEvidence {
		stop("it has %d commands to record, and an event holds at most %d references to evidence", len(setup)+len(checks), maxEventEvidence)
		return
	}
	tl, err := l.policy.TimeLimits()
	if err != nil {
		l.driverFailed(fmt.Errorf("%w: %s: %w", ErrInconsistentRun, domain.PolicyPath, err))
		return
	}
	now := l.eng.clock()
	cut, err := l.timeCut("", tl, now)
	if err != nil {
		if !errors.Is(err, ErrLimitReached) {
			l.driverFailed(err)
		}
		return // the Run time is used up (or the limits are inconsistent): stepIdle or the driver's error says so
	}
	worktree, _, err := l.freshWorktree(domain.FinalWorktree)
	if err != nil {
		stop("choosing the final worktree failed: %s", oneLine(err))
		return
	}

	dirs := make([]func(run int) string, 0, len(setup)+len(checks))
	for _, c := range setup {
		dirs = append(dirs, func(run int) string { return domain.SetupDir(domain.FinalWorktree, run, c.name) })
	}
	for _, c := range checks {
		dirs = append(dirs, func(run int) string { return domain.FinalCheckDir(run, c.name) })
	}
	// The run number is the smallest for which the first stdout.log can be created, and every
	// directory of the round shares it. That is enough without a probe of the evidence of the
	// round (createRoundLogs): the loop creates the logs of every command first, and writes the
	// evidence of only those that ran, each beside its logs, so a number whose evidence exists
	// has a log that exists, and a round with no command writes nothing at all. Verification
	// of a candidate needs a probe, because its scope report is written even when no check
	// has a log (verifyRunTaken).
	_, logs, err := l.createCheckLogs(dirs)
	if err != nil {
		// The loop creates the logs; a failure stops the handle, like a Turn log, and
		// fail answers the Execute calls that wait.
		_ = l.fail("create the logs of the final verification", err)
		return
	}
	commit := l.state.Run.IntegrationHead
	job := finalJob{git: l.eng.git, repo: l.manifest.Repository.Root, worktree: worktree, commit: string(commit)}
	for i, c := range setup {
		job.setup = append(job.setup, l.newJobCommand(tl, c, worktree, logs[i]))
	}
	for i, c := range checks {
		job.checks = append(job.checks, l.newJobCommand(tl, c, worktree, logs[len(setup)+i]))
	}
	f := &finalizing{commit: commit, worktree: worktree}
	if cut.cause != "" {
		job.timer, f.cutBy = l.eng.after(cut.remaining), cut.cause
	}
	l.sched.final = f
	l.eng.logger.Info("verifying the final integration commit", "run", l.id, "commit", string(commit), "worktree", worktree)
	l.startJob(jobFinal, func(ctx context.Context) jobResult {
		return jobResult{final: runFinal(ctx, job)}
	})
}

// runFinal is the body of the final job. It runs on its own goroutine and touches nothing of
// the loop: it adds the worktree of the round, which the loop chose because no entry exists at
// its path, at the final commit, reads the tree of the commit, runs the setup commands in order
// and stops at the first that does not pass, and otherwise runs every final check. A command
// that the Run time limit reaches is cut, and the commands after it are not started. It closes
// every log it was given before it returns, also those of commands that never ran.
func runFinal(ctx context.Context, j finalJob) finalOutcome {
	var out finalOutcome
	defer func() {
		for _, c := range slices.Concat(j.setup, j.checks) {
			c.logs.close()
		}
	}()
	if err := j.git.AddWorktree(ctx, j.repo, j.worktree, j.commit); err != nil {
		out.gitErr = fmt.Errorf("add the final worktree %s: %w", j.worktree, err)
		return out
	}
	tree, err := j.git.TreeOf(ctx, j.repo, j.commit)
	if err != nil {
		out.gitErr = fmt.Errorf("read the tree of the final commit: %w", err)
		return out
	}
	out.tree = tree

	deadline, stop := armDeadline(j.timer, false)
	defer stop()
	for _, c := range j.setup {
		c.spec.Deadline = deadline
		r := runCommand(ctx, c)
		out.setup = append(out.setup, r)
		if !r.result.Passed() {
			out.limited = reached(deadline)
			return out
		}
	}
	for _, c := range j.checks {
		c.spec.Deadline = deadline
		out.checks = append(out.checks, runCommand(ctx, c))
	}
	out.limited = reached(deadline)
	return out
}

// reached reports whether the deadline channel has fired: armDeadline closes it when the
// timer fires. A nil channel never fires.
func reached(deadline <-chan time.Time) bool {
	if deadline == nil {
		return false
	}
	select {
	case <-deadline:
		return true
	default:
		return false
	}
}

// finishFinal turns the result of the final job into the event that the verification ends
// in (see the comment of this file), committed with the evidence of every command that ran.
// A result for a Run that is no longer in FinalVerification at the same commit is dropped. A
// record that does not validate, which only a command that cannot be recorded can cause,
// blocks the Run with missing_environment and says so: no run is dropped silently.
func (l *loop) finishFinal(fin *finalizing, out finalOutcome) {
	if fin == nil {
		l.eng.logger.Error("a final verification job ended without a verification to finish", "run", l.id)
		return
	}
	if l.state.Run.State != domain.RunStateFinalVerification || l.state.Run.IntegrationHead != fin.commit {
		l.eng.logger.Info("the Run changed while the final commit was verified; the result is dropped", "run", l.id,
			"commit", string(fin.commit))
		return
	}

	var files []newFile
	var refs []domain.ArtifactRef
	var unrecorded, failedSetup, failedChecks []string
	record := func(in evidenceInput) {
		f, err := evidenceFile(in)
		if err != nil {
			unrecorded = append(unrecorded, err.Error())
			return
		}
		files, refs = append(files, f), append(refs, refOfFile(f))
	}
	describe := func(r commandRun) string {
		text := r.name + " " + describeRun(r)
		if r.result.Outcome == verification.OutcomeCut && fin.cutBy != "" {
			text += " (" + string(fin.cutBy) + ")"
		}
		return text
	}
	for _, r := range out.setup {
		record(evidenceInput{kind: artifact.CheckKindSetup, workspace: fin.worktree, target: artifact.CheckTarget{Commit: fin.commit}, run: r, cutBy: fin.cutBy})
		if !r.result.Passed() {
			failedSetup = append(failedSetup, describe(r))
		}
	}
	target := artifact.CheckTarget{Commit: fin.commit, Tree: domain.TreeID(out.tree)}
	for _, r := range out.checks {
		record(evidenceInput{kind: artifact.CheckKindFinal, workspace: fin.worktree, target: target, run: r, cutBy: fin.cutBy})
		if !r.result.Passed() {
			failedChecks = append(failedChecks, describe(r))
		}
	}

	suspend := func(reason domain.SuspendReason, detail string) {
		l.suspendRunWith(reason, detail, refs, files)
	}
	switch {
	case out.gitErr != nil:
		suspend(domain.SuspendReasonMissingEnvironment, "preparing the final worktree failed: "+oneLine(out.gitErr))
	case len(unrecorded) > 0:
		suspend(domain.SuspendReasonMissingEnvironment, "the evidence of the final verification cannot be recorded: "+strings.Join(unrecorded, "; "))
	case len(failedSetup) > 0 && out.limited:
		suspend(domain.SuspendReasonLimitReached, "the Run time limit was reached during the workspace setup of the final worktree: "+strings.Join(failedSetup, "; "))
	case len(failedSetup) > 0:
		suspend(domain.SuspendReasonMissingEnvironment, "workspace setup failed in the final worktree: "+strings.Join(failedSetup, "; "))
	case len(failedChecks) > 0 && out.limited:
		suspend(domain.SuspendReasonLimitReached, "the Run time limit was reached during the final checks of "+string(fin.commit)+": "+strings.Join(failedChecks, "; "))
	case len(failedChecks) > 0:
		suspend(domain.SuspendReasonNeedsUser, "the final checks failed on the integration commit "+string(fin.commit)+": "+strings.Join(failedChecks, "; "))
	default:
		l.driverCommit(domain.RunCompleted{IntegrationCommit: fin.commit, Evidence: refs}, files...)
	}
}
