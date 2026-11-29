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
// The final worktree must hold the final commit while the checks run, or their evidence,
// which names that commit and its tree, would be for something else. So the job reads its
// status after the workspace setup and after each check (finalDrift): a tracked path that
// differs from the commit (modified, deleted, type-changed) or a HEAD that moved ends the
// round, as in a verification worktree of a candidate. Untracked byproducts are tolerated,
// and the later checks see them.
//
// The result. The loop writes one evidence record for every command that ran, bound to the
// final commit (a setup command: the commit; a check: the commit and its tree), and commits
// exactly one event with them (finishFinal):
//
//   - RunCompleted with the integration head and the evidence, when every command passed, the
//     evidence passes the gate (gateFinal) and the integration ref still names the final
//     commit (row run-15; independentReview is none in M1b, and checkAvailable refuses the
//     other values). The Run's final commit is Run.IntegrationHead and the manifest names the
//     integration ref, which is what R-INT-12 reports, so the loop reads the ref once more,
//     after the checks and just before it completes the Run: a check, or anything else that
//     shares the repository, can have moved it;
//   - RunSuspended to Blocked, resume FinalVerification, with the evidence, otherwise (row
//     run-22): needs_user for a final check that did not pass, since only the user can
//     decide what a failing check of the integrated result means (the repair replanning of
//     row run-16 is M3), for a check that changed a tracked file or moved HEAD of the final
//     worktree (the checks after it are not started, and their evidence says why), and for
//     evidence that fails the gate although every command passed, which is a bug of Bellona
//     that the user must see; missing_environment for a setup command that did not pass, a
//     setup that changed a tracked file or moved HEAD, a Git failure, and an integration ref
//     that cannot be read or is not there (nothing says it moved, and a resume verifies
//     again); limit_reached for a command that the Run time limit cut. A timed-out, cut or
//     unstarted check is a failed check (decision OQ7d);
//   - RunSuspended to RecoveryRequired with the reason unknown_outcome and the resume state
//     FinalVerification (row run-24), with the evidence, when the integration ref names
//     another commit than the one that was verified: the ref moved after the last Phase was
//     accepted, so what the Run would report is not what was checked, and the reconciliation
//     of such a Run is M3 (the detail names both commits). The ref is left where it is.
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
	// setup and checks are the names of the commands of the round, in order: what the
	// evidence must cover exactly (gateFinal).
	setup, checks []string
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
// (before any command ran, or when the status of the worktree could not be read); tree is
// the tree of the final commit. setup and checks hold the commands that ran, in order: the
// setup stops at the first command that does not pass, and no check runs unless every setup
// command passed and left the worktree at the final commit. changed is set when the final
// worktree stopped holding the final commit (after the setup, or after the check that it
// names): a check that did that ends the round, and every later check is in checks as not
// started, with the reason. limited says that the Run time limit was reached while the job
// ran.
type finalOutcome struct {
	gitErr        error
	tree          string
	setup, checks []commandRun
	changed       *trackedChange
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
	f := &finalizing{commit: commit, worktree: worktree, setup: slices.Clone(l.policy.Workspace.Setup), checks: names}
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
// and stops at the first that does not pass or that leaves the worktree other than at the final
// commit (finalJob.drift), and otherwise runs every final check, looking at the worktree after
// each: a check that changed it ends the round, and the checks after it are reported as not
// started. A command that the Run time limit reaches is cut, and the commands after it are not
// started. It closes every log it was given before it returns, also those of commands that
// never ran.
func runFinal(ctx context.Context, j finalJob) (out finalOutcome) {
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
	defer func() { out.limited = reached(deadline) }()
	for _, c := range j.setup {
		c.spec.Deadline = deadline
		r := runCommand(ctx, c)
		out.setup = append(out.setup, r)
		if !r.result.Passed() {
			return out
		}
	}
	if len(j.setup) > 0 {
		// A setup that changed a tracked file leaves a tree that is not the final commit's.
		if out.changed, out.gitErr = j.drift(ctx, ""); out.gitErr != nil || out.changed != nil {
			return out
		}
	}
	for i, c := range j.checks {
		c.spec.Deadline = deadline
		out.checks = append(out.checks, runCommand(ctx, c))
		if out.changed, out.gitErr = j.drift(ctx, c.name); out.gitErr != nil {
			return out
		}
		if out.changed != nil {
			for _, rest := range j.checks[i+1:] {
				out.checks = append(out.checks, unstarted(rest, fmt.Sprintf("the check %q changed the final worktree, so the round stopped", c.name)))
			}
			return out
		}
	}
	return out
}

// drift says how the final worktree differs from the final commit, nil when it holds it: HEAD
// is the commit and no tracked path is modified, deleted or type-changed. Untracked paths, the
// byproducts of a command, are no difference. check is the check after which it looks, empty
// after the workspace setup. It reads the worktree without changing it. (The counterpart of
// verifyJob.drift for the verification worktree of a candidate.)
func (j finalJob) drift(ctx context.Context, check string) (*trackedChange, error) {
	st, err := j.git.Status(ctx, j.worktree)
	if err != nil {
		return nil, fmt.Errorf("inspect the final worktree %s: %w", j.worktree, err)
	}
	var paths []string
	for _, c := range st.Changes {
		if c.Status != workspace.Added {
			paths = append(paths, c.Path)
		}
	}
	if len(paths) == 0 && st.Head == j.commit {
		return nil, nil
	}
	ch := &trackedChange{check: check, total: len(paths), paths: slices.Clone(paths[:min(len(paths), maxNamedPaths)])}
	if st.Head != j.commit {
		ch.moved = st.Head
	}
	return ch, nil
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

// gateFinal is the gate before RunCompleted (R-VER-01), the counterpart of gateCandidate for
// the final verification: the evidence must cover the workspace setup of the final worktree and
// the final checks exactly, one record for each name, in order. Every setup record must be the
// evidence of a setup command that passed and that targets the final commit, and every check
// record the evidence of a final check that passed and that targets the final commit and its
// tree. A command that failed, timed out, was cut or did not start, evidence that is missing,
// extra or bound to another commit or tree is an error that names every disagreement. It reads
// only the records that it is given; the caller decodes them from the files that the commit
// will write.
func gateFinal(setupNames []string, setup []artifact.CheckEvidence, names []string, evidence []artifact.CheckEvidence, commit domain.CommitID, tree domain.TreeID) error {
	var bad []string
	// gate compares the records of one kind with the commands that they must cover: what is
	// the singular name of such a command, and plural the plural.
	gate := func(what, plural string, kind artifact.CheckKind, names []string, records []artifact.CheckEvidence, want artifact.CheckTarget) {
		if len(records) != len(names) {
			bad = append(bad, fmt.Sprintf("%d evidence records for %d %s", len(records), len(names), plural))
		}
		for i, name := range names {
			if i >= len(records) {
				bad = append(bad, fmt.Sprintf("the %s %q has no evidence", what, name))
				continue
			}
			ev := records[i]
			switch {
			case ev.Command != name:
				bad = append(bad, fmt.Sprintf("the %s evidence at position %d is for %q, want %q", what, i, ev.Command, name))
			case ev.Kind != kind:
				bad = append(bad, fmt.Sprintf("the evidence of the %s %q is of kind %s, not %s", what, name, ev.Kind, kind))
			case !ev.Passed():
				bad = append(bad, fmt.Sprintf("the %s %q did not pass (%s)", what, name, ev.Outcome))
			case ev.Target != want:
				bad = append(bad, fmt.Sprintf("the evidence of the %s %q targets %+v, not the final commit %+v", what, name, ev.Target, want))
			}
		}
		for i := len(names); i < len(records); i++ {
			bad = append(bad, fmt.Sprintf("the evidence of %q is not for a %s", records[i].Command, what))
		}
	}
	gate("setup command", "setup commands", artifact.CheckKindSetup, setupNames, setup, artifact.CheckTarget{Commit: commit})
	gate("final check", "final checks", artifact.CheckKindFinal, names, evidence, artifact.CheckTarget{Commit: commit, Tree: tree})
	if len(bad) > 0 {
		return fmt.Errorf("the evidence does not allow the Run to complete: %s", strings.Join(bad, "; "))
	}
	return nil
}

// finishFinal turns the result of the final job into the event that the verification ends
// in (see the comment of this file), committed with the evidence of every command that ran.
// A result for a Run that is no longer in FinalVerification at the same commit is dropped. A
// record that does not validate, which only a command that cannot be recorded can cause,
// blocks the Run with missing_environment and says so: no run is dropped silently. When every
// command passed, the evidence is gated (gateFinal) and the integration ref is read, and only
// a ref at the final commit completes the Run.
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
	var setupEvidence, evidence []artifact.CheckEvidence
	var unrecorded, failedSetup, failedChecks []string
	record := func(in evidenceInput) (artifact.CheckEvidence, bool) {
		f, err := evidenceFile(in)
		if err != nil {
			unrecorded = append(unrecorded, err.Error())
			return artifact.CheckEvidence{}, false
		}
		// The gate reads the record that the commit will write, not the run that made it.
		ev, err := artifact.DecodeCheckEvidence(f.Data)
		if err != nil {
			unrecorded = append(unrecorded, fmt.Sprintf("the evidence of the command %q does not decode: %v", in.run.name, err))
			return artifact.CheckEvidence{}, false
		}
		files, refs = append(files, f), append(refs, refOfFile(f))
		return ev, true
	}
	describe := func(r commandRun) string {
		text := r.name + " " + describeRun(r)
		if r.result.Outcome == verification.OutcomeCut && fin.cutBy != "" {
			text += " (" + string(fin.cutBy) + ")"
		}
		return text
	}
	for _, r := range out.setup {
		if ev, ok := record(evidenceInput{kind: artifact.CheckKindSetup, workspace: fin.worktree, target: artifact.CheckTarget{Commit: fin.commit}, run: r, cutBy: fin.cutBy}); ok {
			setupEvidence = append(setupEvidence, ev)
		}
		if !r.result.Passed() {
			failedSetup = append(failedSetup, describe(r))
		}
	}
	tree := domain.TreeID(out.tree)
	target := artifact.CheckTarget{Commit: fin.commit, Tree: tree}
	for _, r := range out.checks {
		if ev, ok := record(evidenceInput{kind: artifact.CheckKindFinal, workspace: fin.worktree, target: target, run: r, cutBy: fin.cutBy}); ok {
			evidence = append(evidence, ev)
		}
		if !r.result.Passed() {
			failedChecks = append(failedChecks, describe(r))
		}
		// A check that left the worktree other than at the final commit failed the round,
		// whatever its exit status was: what the later checks would see is not the commit.
		if ch := out.changed; ch != nil && ch.check == r.name {
			failedChecks = append(failedChecks, ch.describe()+" in the final worktree, which ended the round")
		}
	}

	suspend := func(reason domain.SuspendReason, detail string) {
		l.suspendRunWith(reason, detail, refs, files)
	}
	switch {
	case out.gitErr != nil:
		suspend(domain.SuspendReasonMissingEnvironment, "Git failed in the final verification: "+oneLine(out.gitErr))
	case len(unrecorded) > 0:
		suspend(domain.SuspendReasonMissingEnvironment, "the evidence of the final verification cannot be recorded: "+strings.Join(unrecorded, "; "))
	case len(failedSetup) > 0 && out.limited:
		suspend(domain.SuspendReasonLimitReached, "the Run time limit was reached during the workspace setup of the final worktree: "+strings.Join(failedSetup, "; "))
	case len(failedSetup) > 0:
		suspend(domain.SuspendReasonMissingEnvironment, "workspace setup failed in the final worktree: "+strings.Join(failedSetup, "; "))
	case out.changed != nil && out.changed.check == "":
		suspend(domain.SuspendReasonMissingEnvironment, out.changed.describe()+" in the final worktree "+fin.worktree+", so the final commit cannot be checked there")
	case len(failedChecks) > 0 && out.limited:
		suspend(domain.SuspendReasonLimitReached, "the Run time limit was reached during the final checks of "+string(fin.commit)+": "+strings.Join(failedChecks, "; "))
	case len(failedChecks) > 0:
		suspend(domain.SuspendReasonNeedsUser, "the final checks failed on the integration commit "+string(fin.commit)+": "+strings.Join(failedChecks, "; "))
	default:
		// Every command passed. The gate refuses what the checks above did not (a command
		// that did not run, a record for another target): that is a bug, and the Run is
		// blocked for the user to see it, never completed.
		if err := gateFinal(fin.setup, setupEvidence, fin.checks, evidence, fin.commit, tree); err != nil {
			suspend(domain.SuspendReasonNeedsUser, oneLine(err))
			return
		}
		l.completeFinal(fin, refs, files)
	}
}

// completeFinal ends a final verification whose commands all passed and whose evidence passed
// the gate: it reads the integration ref and commits RunCompleted only when the ref still
// names the final commit (R-INT-12). A ref that cannot be read, or that is not there, says
// nothing about where the ref is (missing_environment, resume FinalVerification, which verifies
// again); a ref at another commit is an outcome that is not known, and the Run is suspended to
// RecoveryRequired with the detail naming both commits.
func (l *loop) completeFinal(fin *finalizing, refs []domain.ArtifactRef, files []newFile) {
	suspend := func(reason domain.SuspendReason, detail string) { l.suspendRunWith(reason, detail, refs, files) }
	ref := l.manifest.Repository.IntegrationRef
	cur, found, err := l.readIntegrationRef()
	switch {
	case err != nil:
		suspend(domain.SuspendReasonMissingEnvironment,
			fmt.Sprintf("the final checks passed on %s, but the integration ref %s cannot be read, so the Run is not completed: %s", fin.commit, ref, oneLine(err)))
	case !found:
		suspend(domain.SuspendReasonMissingEnvironment,
			fmt.Sprintf("the final checks passed on %s, but the integration ref %s does not exist, so the Run is not completed; restore it at that commit and resume", fin.commit, ref))
	case cur != string(fin.commit):
		l.eng.logger.Warn("the integration ref moved while the final commit was verified", "run", l.id,
			"ref", ref, "verified", string(fin.commit), "ref_at", cur)
		suspend(domain.SuspendReasonUnknownOutcome,
			fmt.Sprintf("the final checks passed on %s, but the integration ref %s is at %s, so the Run is not completed", fin.commit, ref, cur))
	default:
		l.driverCommit(domain.RunCompleted{IntegrationCommit: fin.commit, Evidence: refs}, files...)
	}
}
