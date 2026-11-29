package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/verification"
	"github.com/shutx-net/bellona/internal/workspace"
)

// Candidate verification (SPEC §9, §10.2 steps 2 and 4, §14.1; R-INT-03, R-ART-06,
// R-ART-07, R-VER-01, R-VER-03, R-VER-07, R-ERR-06, R-ROLE-02). It judges a Phase in
// Verifying from its worktree and from nothing that the Implementer said: the
// Implementer's report only goes into the comparison of the scope report.
//
// The loop starts one job on the command lane for the first Verifying Phase in plan
// order (stepVerify, startVerify). Everything that needs the store or the projected
// state is read first and travels with the job: the worktree (the workspace of the
// Attempt's binding, checked against its input), the Phase of the accepted plan, the
// protected patterns, the files that the Implementer reported, the mandatory checks
// with their logs, the time of the commit and the deadline. The job (runVerify) runs
// Git and the commands and reports raw results; it never touches the store, the
// projected state or the integration ref.
//
// The job does this, in this order:
//
//  1. It determines the change set against the Attempt's base commit with the
//     private index of internal/workspace, so that the worktree's own files and index
//     stay as they were (R-ERR-06). When the Phase's candidate ref exists already, an
//     earlier job snapshotted the worktree and was cut short (Close, a crash): the job
//     reuses that candidate and rebuilds the change set from the difference between
//     the base and the candidate, and it does not snapshot the worktree again.
//  2. It computes the scope report (scopeReport): the change set against the change
//     scope of the Phase, against verification.protectedPaths (an existing protected
//     file that was modified, type-changed or deleted without a step of the Phase that
//     names the file with the matching action) and against the files that the
//     Implementer reported, and whether HEAD descends from the base. A change set that
//     the report cannot hold is a violation too (more than 65536 changes, a path that a
//     report cannot record).
//  3. A violation ends the job: nothing is staged, no candidate commit or ref is
//     created and no check runs, and the worktree is preserved untouched.
//  4. Otherwise it snapshots the change set as a candidate commit (parent: the HEAD of
//     the worktree; date: the engine clock's time when the job started) anchored by the
//     create-only ref refs/bellona/runs/<run-id>/candidates/<attempt-id> before any
//     check runs (R-INT-03), and runs every mandatory check of the candidate in the
//     Phase worktree: verification.requiredChecks followed by the Phase's
//     verificationRefs that are not listed already (mandatoryChecks), in that order,
//     each with the Turn timeout and the deadline of the Phase and Run time. A failed
//     check does not stop the later ones.
//
// The loop then writes the scope report and the evidence of the checks, and commits one
// event with them (finishVerify): PhaseRecovering{scope_violation} for a violation,
// PhaseIntegrationQueued when every mandatory check has evidence that passed and
// targets this candidate (gateCandidate), and otherwise PhaseRecovering{checks_failed},
// with the candidate preserved on its ref. A failed, timed-out, cut or unstarted check
// is a failed check. A Git failure leaves the Phase in Verifying and stops dispatch with
// missing_environment, like a failed setup; a job that Close cancelled commits nothing.
//
// Files that workspace setup created in the worktree and that Git does not ignore are
// part of the change set like any other untracked file (R-VER-05, which excludes the
// byproducts of the baseline checks, is M2). The checks run after the snapshot, so
// the files that they create are never part of the candidate.

// maxEventEvidence is the longest list of evidence references that an event holds. It
// repeats the limit of the payloads of internal/domain, whose validation has the last
// word.
const maxEventEvidence = 256

// maxNamedPaths is the number of paths that the detail of a scope violation names.
const maxNamedPaths = 10

// verifying is the Phase that the verification job works for, and what the loop
// needs to turn the job's result into events. It lives in loop.sched; a replay of the
// journal never depends on it.
type verifying struct {
	revision int
	phase    domain.PhaseID
	attempt  domain.AttemptID
	worktree string
	// names are the mandatory checks, in order, and run is the run number of the
	// evidence of this verification, which the scope report and the checks share.
	names []string
	run   int
	// cutBy is the limit that cuts a check; empty when no limit applies.
	cutBy artifact.CancelCause
}

// verifyJob is everything that the verification job needs. The loop builds it and never
// changes it after the job started.
type verifyJob struct {
	git *workspace.Git
	// repo is the top level of the user's repository, worktree the Phase worktree and
	// ref the candidate ref of the Attempt.
	repo, worktree, ref string
	phase               artifact.PlanPhase
	ids                 reportIDs
	base                domain.CommitID
	protected           []domain.ScopePattern
	reported            []string
	message             string
	when                time.Time
	checks              []jobCommand
	// timer is the timer that the loop armed for the smaller of the remaining Phase and
	// Run time, nil when no limit applies. exhausted says that the limit was reached
	// before the job started: no check can start then.
	timer     <-chan time.Time
	exhausted bool
	// sizeLimit is the largest scope report that is stored.
	sizeLimit int
}

// verifyOutcome is what the verification job reports. gitErr is the Git failure that
// ended the job before any check ran. candidate is the candidate commit, absent when the
// scope report is a violation, and reused says that it was found on its ref instead of
// being snapshotted. report is the scope report and reportData its canonical encoding,
// unrecorded the changed paths that no report can hold. checks hold the commands that
// ran, in order, one for every mandatory check when the job went as far as the checks.
type verifyOutcome struct {
	gitErr     error
	candidate  *workspace.Candidate
	reused     bool
	report     artifact.ScopeReport
	reportData []byte
	unrecorded []string
	checks     []commandRun
}

// stepVerify starts the verification of the first Verifying Phase, in plan order, when
// the command lane is free and dispatch is not stopped: a missing environment that is
// waiting to be reported, an unknown outcome and an Attempt that a crash left without a
// worker keep it from starting anything (otherwise a Git failure would start the same
// job again and again). Starting the job commits nothing, so it reports false.
func (l *loop) stepVerify(rev projection.Revision) bool {
	if l.job != nil || l.dispatchStopped(rev) {
		return false
	}
	for _, ph := range rev.Phases {
		if ph.State == domain.PhaseStateVerifying {
			l.startVerify(rev, ph)
			return false
		}
	}
	return false
}

// startVerify starts the verification job of the Phase. The loop decides everything
// first, and anything that cannot be decided (the worktree, the plan, a command that
// cannot be run) stops the dispatch with a missing environment and leaves the Phase in
// Verifying: nothing is created. The run number of the round is the smallest for which
// neither the scope report nor the directory of the checks exists (verifyRunTaken), so
// that it is free for every file that the round writes, also after a round that crashed
// or was cut short; the check logs are created at that number before the job starts,
// also when the job ends with a scope violation and never runs a check.
func (l *loop) startVerify(rev projection.Revision, ph projection.Phase) {
	stop := func(format string, args ...any) {
		l.stopForEnvironment(fmt.Sprintf("the candidate of phase %s cannot be verified: ", ph.ID)+fmt.Sprintf(format, args...), nil, nil)
	}
	a, ok := l.latestImplementer(ph)
	if !ok {
		stop("the Phase has no Implementer Attempt")
		return
	}
	worktree, err := l.checkAttemptBinding(rev.Number, ph, a)
	if err != nil {
		stop("%s", oneLine(err))
		return
	}
	phase, err := l.planPhase(rev, ph.ID)
	if err != nil {
		stop("%s", oneLine(err))
		return
	}
	protected, err := domain.ParseScopePatterns(l.policy.Verification.ProtectedPaths)
	if err != nil {
		stop("verification.protectedPaths: %s", oneLine(err))
		return
	}
	if _, err := domain.ParseScopePatterns(phase.ChangeScope); err != nil {
		stop("the change scope: %s", oneLine(err))
		return
	}
	reported, err := l.reportedFiles(a)
	if err != nil {
		stop("%s", oneLine(err))
		return
	}
	names := mandatoryChecks(l.policy, phase)
	if len(names)+1 > maxEventEvidence {
		stop("it has %d mandatory checks, and an event holds at most %d references to evidence, the scope report included", len(names), maxEventEvidence)
		return
	}
	cmds, err := l.commandsFor(names)
	if err != nil {
		stop("the mandatory checks cannot be run: %s", oneLine(err))
		return
	}
	tl, err := l.policy.TimeLimits()
	if err != nil {
		l.driverFailed(fmt.Errorf("%w: %s: %w", ErrInconsistentRun, domain.PolicyPath, err))
		return
	}

	// The deadline of the checks is the smaller of the remaining Phase and Run time,
	// measured now; the timer is armed before the job starts, so a test of the timer
	// can rely on it. A limit that is used up already leaves no check to start.
	now := l.eng.clock()
	cut, err := l.timeCut(ph.ID, tl, now)
	exhausted := false
	switch {
	case err == nil:
	case errors.Is(err, ErrLimitReached):
		exhausted = true
	default:
		l.driverFailed(err)
		return
	}

	dirs := make([]func(run int) string, len(cmds))
	for i, c := range cmds {
		dirs[i] = func(run int) string { return domain.CandidateCheckDir(a.ID, run, c.name) }
	}
	run, logs, err := l.createRoundLogs(dirs, func(run int) (bool, error) { return l.verifyRunTaken(a.ID, run) })
	if err != nil {
		// The loop creates the logs; a failure stops the handle, like a Turn log, and
		// fail answers the Execute calls that wait.
		_ = l.fail("create the logs of the checks of phase "+string(ph.ID), err)
		return
	}
	job := verifyJob{
		git: l.eng.git, repo: l.manifest.Repository.Root, worktree: worktree, ref: domain.CandidateRef(l.id, a.ID),
		phase: phase, ids: reportIDs{attempt: a.ID, revision: rev.Number}, base: a.BaseCommit,
		protected: protected, reported: reported, when: now, exhausted: exhausted, sizeLimit: storage.DefaultMaxArtifactSize,
		message: candidateMessage(l.id, rev.Number, ph.ID, a.ID),
	}
	for i, c := range cmds {
		job.checks = append(job.checks, l.newJobCommand(tl, c, worktree, logs[i]))
	}
	v := &verifying{revision: rev.Number, phase: ph.ID, attempt: a.ID, worktree: worktree, names: names, run: run}
	if !exhausted && cut.cause != "" {
		job.timer, v.cutBy = l.eng.after(cut.remaining), cut.cause
	}
	l.sched.verify = v
	l.eng.logger.Info("verifying a candidate", "run", l.id, "phase", string(ph.ID), "attempt", string(a.ID), "worktree", worktree)
	l.startJob(jobVerify, func(ctx context.Context) jobResult {
		return jobResult{verify: runVerify(ctx, job)}
	})
}

// verifyRunTaken reports whether the run number of a verification round of the Attempt
// is taken: the scope report of the round, or the directory of its checks, exists. A
// round that was cut short or that crashed leaves either behind (a scope report that was
// finalized and whose event was never committed, logs of checks), and artifacts are
// immutable, so the next round takes the next number and leaves everything of the earlier
// one as it was. The probe goes through the store, which follows no link.
func (l *loop) verifyRunTaken(attempt domain.AttemptID, run int) (bool, error) {
	// path.Dir of a check directory is the directory that holds every check of the round,
	// whatever the names of the checks.
	checks := path.Dir(domain.CandidateCheckDir(attempt, run, "check"))
	for _, rel := range []string{domain.ScopeReportPath(attempt, run), checks} {
		taken, err := l.store.Exists(rel)
		if err != nil || taken {
			return taken, err
		}
	}
	return false, nil
}

// planPhase returns the Phase of the accepted plan of the revision, read through the
// store.
func (l *loop) planPhase(rev projection.Revision, id domain.PhaseID) (artifact.PlanPhase, error) {
	raw, err := l.store.ReadArtifact(rev.Plan)
	if err != nil {
		return artifact.PlanPhase{}, fmt.Errorf("read the plan: %w", err)
	}
	plan, err := artifact.DecodePlan(raw)
	if err != nil {
		return artifact.PlanPhase{}, fmt.Errorf("decode the plan: %w", err)
	}
	phase, ok := plan.Phase(id)
	if !ok {
		return artifact.PlanPhase{}, fmt.Errorf("the plan of revision %d has no phase %s", rev.Number, id)
	}
	return phase, nil
}

// reportedFiles returns the files that the Implementer Attempt reported as changed,
// read from its output through the store.
func (l *loop) reportedFiles(a projection.Attempt) ([]string, error) {
	raw, err := l.store.ReadArtifact(a.Output)
	if err != nil {
		return nil, fmt.Errorf("the output of the Attempt %s cannot be read: %w", a.ID, err)
	}
	result, err := artifact.DecodeImplementationResult(raw)
	if err != nil {
		return nil, fmt.Errorf("the output of the Attempt %s does not decode: %w", a.ID, err)
	}
	return slices.Clone(result.ReportedChangedFiles), nil
}

// candidateMessage is the message of a candidate commit: it says whose candidate it is.
func candidateMessage(run domain.RunID, revision int, phase domain.PhaseID, attempt domain.AttemptID) string {
	return fmt.Sprintf("Bellona candidate\n\nRun: %s\nPlan revision: %d\nPhase: %s\nAttempt: %s\n", run, revision, phase, attempt)
}

// mandatoryChecks returns the names of the checks that a candidate of the Phase must
// pass (SPEC §9, decision OQ7c): verification.requiredChecks of the frozen policy,
// followed by the Phase's verificationRefs that are not listed already. A name is
// listed once, at its first place, so that no check runs twice and no evidence
// directory is used twice.
func mandatoryChecks(policy config.Config, phase artifact.PlanPhase) []string {
	names := []string{}
	seen := make(map[string]bool)
	for _, name := range slices.Concat(policy.Verification.RequiredChecks, phase.VerificationRefs) {
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

// ---------------------------------------------------------------------------
// The scope report
// ---------------------------------------------------------------------------

// reportIDs are the identifiers that the scope report of an Attempt carries.
type reportIDs struct {
	attempt  domain.AttemptID
	revision int
}

// scopeReport compares the change set of a worktree with what the Phase allows
// (SPEC §10.2 step 2, §9, §14.1; R-INT-03, R-ART-06, R-ART-07, R-VER-07) and returns the
// report, and the changed paths that no report can hold. It is pure: no I/O and no clock.
//
//   - A change is out of scope when no pattern of the Phase's change scope matches its
//     path, whatever its status.
//   - A change is protected when its path matches one of the protected patterns, its
//     status is modified, type_changed or deleted (the file existed in the base commit),
//     and no step of the Phase names that exact file with the action modify (for a
//     modified or type-changed file) or delete (for a deleted file). An added file is
//     never protected.
//   - A changed path that the Implementer did not report is unreported, and a reported
//     path that is not changed is reported-but-unchanged; both are only recorded, they are
//     no violation (R-ART-07).
//   - Whether HEAD descends from the base is the change set's Descends.
//
// A report holds at most artifact.MaxScopeReportChanges changes, and only paths in the
// form of validateRepoPath (no backslash, valid UTF-8, clean). A change set that exceeds
// the first bound, or has a path that fails the second, is recorded without the paths that
// it cannot hold and with Truncated set, which makes the report a violation: the
// inspection was incomplete, and the check must never pass on what was not inspected.
// The unrecordable paths are returned, so that the detail of the violation can name them.
// The lists of the report are subsets of the recorded changes.
//
// A change scope that does not parse matches nothing, so that every path is out of
// scope; the loop has parsed it before it starts the job.
func scopeReport(cs workspace.ChangeSet, phase artifact.PlanPhase, protected []domain.ScopePattern, reported []string, ids reportIDs) (artifact.ScopeReport, []string) {
	scope, err := domain.ParseScopePatterns(phase.ChangeScope)
	if err != nil {
		scope = nil
	}
	type step struct {
		file   string
		action artifact.StepAction
	}
	named := make(map[step]bool, len(phase.Steps))
	for _, s := range phase.Steps {
		named[step{s.File, s.Action}] = true
	}

	changed := make(map[string]struct{}, len(cs.Changes))
	var recordable []workspace.Change
	unrecorded := []string{}
	for _, c := range cs.Changes {
		changed[c.Path] = struct{}{}
		if recordablePath(c.Path) {
			recordable = append(recordable, c)
		} else {
			unrecorded = append(unrecorded, c.Path)
		}
	}
	truncated := len(unrecorded) > 0
	if len(recordable) > artifact.MaxScopeReportChanges {
		recordable, truncated = recordable[:artifact.MaxScopeReportChanges], true
	}
	said := make(map[string]struct{}, len(reported))
	for _, f := range reported {
		said[f] = struct{}{}
	}

	rep := artifact.ScopeReport{
		SchemaVersion:        artifact.ScopeReportSchemaVersion,
		AttemptID:            ids.attempt,
		Revision:             ids.revision,
		PhaseID:              phase.ID,
		Base:                 domain.CommitID(cs.Base),
		Head:                 domain.CommitID(cs.Head),
		HeadDescendsFromBase: cs.Descends,
		Changes:              make([]artifact.FileChange, 0, len(recordable)),
		OutOfScope:           []string{},
		Protected:            []string{},
		Unreported:           []string{},
		ReportedUnchanged:    []string{},
		Truncated:            truncated,
	}
	for _, c := range recordable {
		rep.Changes = append(rep.Changes, artifact.FileChange{Path: c.Path, Status: artifact.ChangeStatus(c.Status)})
		if !domain.MatchAny(scope, c.Path) {
			rep.OutOfScope = append(rep.OutOfScope, c.Path)
		}
		if action, existed := actionToChange(c.Status); existed && domain.MatchAny(protected, c.Path) && !named[step{c.Path, action}] {
			rep.Protected = append(rep.Protected, c.Path)
		}
		if _, ok := said[c.Path]; !ok {
			rep.Unreported = append(rep.Unreported, c.Path)
		}
	}
	for _, f := range slices.Sorted(maps.Keys(said)) {
		if _, ok := changed[f]; !ok {
			rep.ReportedUnchanged = append(rep.ReportedUnchanged, f)
		}
	}
	return rep, unrecorded
}

// actionToChange returns the step action that a Phase must name to change an existing
// file the way status says, and false for an added file, which is never protected.
func actionToChange(status workspace.Status) (artifact.StepAction, bool) {
	switch status {
	case workspace.Modified, workspace.TypeChanged:
		return artifact.StepModify, true
	case workspace.Deleted:
		return artifact.StepDelete, true
	}
	return "", false
}

// recordablePath reports whether a scope report can hold the path. It is the rule of the
// scope report contract (artifact.ScopeReport.Validate), which Git's paths meet but for a
// backslash and bytes that are not UTF-8, both of which a file name may hold.
func recordablePath(p string) bool {
	if p == "" || !utf8.ValidString(p) || strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') || strings.HasPrefix(p, "/") {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return path.Clean(p) == p
}

// encodeScopeReport validates the report and encodes it canonically. A report that is
// larger than limit bytes, which an artifact cannot be, is cut by halves: it keeps the
// first half of the changes and the entries of the lists that belong to them, and sets
// Truncated, which makes it a violation. It returns the report that was encoded.
func encodeScopeReport(rep artifact.ScopeReport, limit int) (artifact.ScopeReport, []byte, error) {
	for {
		if err := rep.Validate(); err != nil {
			return rep, nil, fmt.Errorf("the scope report does not validate: %w", err)
		}
		data, err := strictjson.EncodeIndent(rep)
		if err != nil {
			return rep, nil, fmt.Errorf("encode the scope report: %w", err)
		}
		if len(data) <= limit {
			return rep, data, nil
		}
		if len(rep.Changes) == 0 {
			return rep, nil, fmt.Errorf("the scope report has %d bytes without any change, and an artifact holds at most %d", len(data), limit)
		}
		rep = halveReport(rep)
	}
}

// halveReport keeps the first half of the changes of the report, the entries of its lists
// that belong to them, and sets Truncated.
func halveReport(rep artifact.ScopeReport) artifact.ScopeReport {
	keep := len(rep.Changes) / 2
	rep.Changes = slices.Clone(rep.Changes[:keep])
	last := ""
	if keep > 0 {
		last = rep.Changes[keep-1].Path
	}
	within := func(paths []string) []string {
		out := []string{}
		for _, p := range paths {
			if keep > 0 && p <= last {
				out = append(out, p)
			}
		}
		return out
	}
	rep.OutOfScope, rep.Protected, rep.Unreported = within(rep.OutOfScope), within(rep.Protected), within(rep.Unreported)
	rep.Truncated = true
	return rep
}

// scopeDetail says what the scope violation is, for the detail of PhaseRecovering: the
// head that left the base's lineage, the paths outside the scope, the protected files
// that changed without a step, and the paths that no report holds. It names at most
// maxNamedPaths paths in all, quoted, and counts the rest.
func scopeDetail(rep artifact.ScopeReport, unrecorded []string) string {
	budget := maxNamedPaths
	names := func(paths []string) string {
		shown := paths[:min(len(paths), budget)]
		budget -= len(shown)
		quoted := make([]string, len(shown))
		for i, p := range shown {
			quoted[i] = strconv.Quote(p)
		}
		text := strings.Join(quoted, ", ")
		if more := len(paths) - len(shown); more > 0 {
			text += fmt.Sprintf(" and %d more", more)
		}
		return text
	}
	var parts []string
	if !rep.HeadDescendsFromBase {
		parts = append(parts, fmt.Sprintf("HEAD of the worktree (%s) does not descend from the base commit %s", rep.Head, rep.Base))
	}
	if n := len(rep.OutOfScope); n > 0 {
		parts = append(parts, fmt.Sprintf("changed paths outside the change scope (%d): %s", n, names(rep.OutOfScope)))
	}
	if n := len(rep.Protected); n > 0 {
		parts = append(parts, fmt.Sprintf("protected files changed without a step that names them (%d): %s", n, names(rep.Protected)))
	}
	if n := len(unrecorded); n > 0 {
		parts = append(parts, fmt.Sprintf("changed paths that no scope report can record, because they hold a backslash or bytes that are not UTF-8 (%d): %s", n, names(unrecorded)))
	} else if rep.Truncated {
		parts = append(parts, fmt.Sprintf("the change set is too large for a scope report, which holds the first %d changes, so it was not inspected in full", len(rep.Changes)))
	}
	return "scope violation: " + strings.Join(parts, "; ")
}

// ---------------------------------------------------------------------------
// The job
// ---------------------------------------------------------------------------

// runVerify is the body of the verification job (see the comment of this file). It runs
// on its own goroutine and touches nothing of the loop. It closes every log it was given
// before it returns, also those of checks that never ran.
func runVerify(ctx context.Context, j verifyJob) verifyOutcome {
	var out verifyOutcome
	defer func() {
		for _, c := range j.checks {
			c.logs.close()
		}
	}()

	cs, cand, err := j.changeSet(ctx)
	if err != nil {
		out.gitErr = err
		return out
	}
	out.reused = cand != nil
	rep, unrecorded := scopeReport(cs, j.phase, j.protected, j.reported, j.ids)
	rep, data, err := encodeScopeReport(rep, j.sizeLimit)
	if err != nil {
		out.gitErr = err
		return out
	}
	out.report, out.reportData, out.unrecorded = rep, data, unrecorded
	if rep.Violation() || len(unrecorded) > 0 {
		return out // nothing is staged: no candidate, no ref, no check (R-ERR-06)
	}
	if cand == nil {
		snap, err := j.git.Snapshot(ctx, j.worktree, cs, j.ref, j.message, j.when)
		if err != nil {
			out.gitErr = fmt.Errorf("snapshot the change set of %s: %w", j.worktree, err)
			return out
		}
		cand = &snap
	}
	out.candidate = cand

	deadline, stop := armDeadline(j.timer, j.exhausted)
	defer stop()
	for _, c := range j.checks {
		c.spec.Deadline = deadline
		out.checks = append(out.checks, runCommand(ctx, c))
	}
	return out
}

// changeSet returns the change set of the job and, when the candidate ref exists
// already, the candidate that it names. Without a candidate it is the change set of the
// worktree. With one, the worktree is not looked at again: the change set is the
// difference between the base and the candidate, and its HEAD is the candidate's
// parent, which is the HEAD that the snapshot was taken from.
func (j verifyJob) changeSet(ctx context.Context) (workspace.ChangeSet, *workspace.Candidate, error) {
	commit, exists, err := j.git.ReadRef(ctx, j.repo, j.ref)
	if err != nil {
		return workspace.ChangeSet{}, nil, fmt.Errorf("read the candidate ref %s: %w", j.ref, err)
	}
	if !exists {
		cs, err := j.git.ChangeSet(ctx, j.worktree, string(j.base))
		if err != nil {
			return workspace.ChangeSet{}, nil, fmt.Errorf("determine the change set of %s: %w", j.worktree, err)
		}
		return cs, nil, nil
	}
	tree, err := j.git.TreeOf(ctx, j.repo, commit)
	if err != nil {
		return workspace.ChangeSet{}, nil, fmt.Errorf("read the tree of the candidate %s: %w", commit, err)
	}
	head, err := j.git.FirstParent(ctx, j.repo, commit)
	if err != nil {
		return workspace.ChangeSet{}, nil, fmt.Errorf("read the parent of the candidate %s: %w", commit, err)
	}
	descends, err := j.git.IsAncestor(ctx, j.repo, string(j.base), head)
	if err != nil {
		return workspace.ChangeSet{}, nil, fmt.Errorf("compare the candidate %s with the base commit: %w", commit, err)
	}
	changes, err := j.git.Diff(ctx, j.repo, string(j.base), commit)
	if err != nil {
		return workspace.ChangeSet{}, nil, fmt.Errorf("list the changes of the candidate %s: %w", commit, err)
	}
	cs := workspace.ChangeSet{Base: string(j.base), Head: head, Descends: descends, Changes: changes, Tree: tree}
	return cs, &workspace.Candidate{Commit: commit, Tree: tree, Parent: head}, nil
}

// armDeadline turns the timer that the loop armed into the deadline channel of
// internal/verification, which consumes one value from a channel for each command. The
// channel that it returns is closed when the timer fires, so that it serves the
// command that runs and every later one at once; a limit that is used up already gives
// a closed channel, and no limit a nil one. stop ends the goroutine that waits for the
// timer.
func armDeadline(timer <-chan time.Time, exhausted bool) (deadline <-chan time.Time, stop func()) {
	switch {
	case exhausted:
		reached := make(chan time.Time)
		close(reached)
		return reached, func() {}
	case timer == nil:
		return nil, func() {}
	}
	reached, quit := make(chan time.Time), make(chan struct{})
	go func() {
		select {
		case <-timer:
			close(reached)
		case <-quit:
		}
	}()
	return reached, func() { close(quit) }
}

// ---------------------------------------------------------------------------
// The result
// ---------------------------------------------------------------------------

// candidateTarget names the candidate that the evidence of a check must be bound to
// (invariant 5): the commit and the tree, the Plan Revision, the Phase and the
// Attempt.
type candidateTarget struct {
	commit   domain.CommitID
	tree     domain.TreeID
	revision int
	phase    domain.PhaseID
	attempt  domain.AttemptID
}

// checkTarget is the target of the evidence of a check of the candidate.
func (c candidateTarget) checkTarget() artifact.CheckTarget {
	return artifact.CheckTarget{Commit: c.commit, Tree: c.tree, Revision: c.revision, PhaseID: c.phase, AttemptID: c.attempt}
}

// gateCandidate is the gate before PhaseIntegrationQueued (R-VER-01): the evidence must
// cover the mandatory checks exactly, one record for each name, in order, and every
// record must be the evidence of a check of a candidate that passed and that targets
// this candidate's commit, tree, Plan Revision, Phase and Attempt. A check that failed,
// timed out, was cut or did not start, evidence that is missing, extra or bound to
// another candidate is an error that names every disagreement. It reads only the records
// that it is given; the caller decodes them from the files that the commit will write.
func gateCandidate(names []string, evidence []artifact.CheckEvidence, want candidateTarget) error {
	var bad []string
	if len(evidence) != len(names) {
		bad = append(bad, fmt.Sprintf("%d evidence records for %d mandatory checks", len(evidence), len(names)))
	}
	for i, name := range names {
		if i >= len(evidence) {
			bad = append(bad, fmt.Sprintf("the check %q has no evidence", name))
			continue
		}
		ev := evidence[i]
		switch {
		case ev.Command != name:
			bad = append(bad, fmt.Sprintf("the evidence at position %d is for %q, want %q", i, ev.Command, name))
		case ev.Kind != artifact.CheckKindCandidate:
			bad = append(bad, fmt.Sprintf("the evidence of %q is of kind %s, not candidate", name, ev.Kind))
		case !ev.Passed():
			bad = append(bad, fmt.Sprintf("the check %q did not pass (%s)", name, ev.Outcome))
		case ev.Target != want.checkTarget():
			bad = append(bad, fmt.Sprintf("the evidence of %q targets %+v, not this candidate %+v", name, ev.Target, want.checkTarget()))
		}
	}
	for i := len(names); i < len(evidence); i++ {
		bad = append(bad, fmt.Sprintf("the evidence of %q is not for a mandatory check", evidence[i].Command))
	}
	if len(bad) > 0 {
		return fmt.Errorf("the evidence does not allow the candidate: %s", strings.Join(bad, "; "))
	}
	return nil
}

// finishVerify turns the result of the verification job into the event that the
// Phase's verification ends in, committed with the files that it refers to: the scope
// report, and the evidence of the checks. A result for a Phase that is no longer
// Verifying for the same Attempt is dropped. A Git failure stops the dispatch with a
// missing environment and leaves the Phase in Verifying.
func (l *loop) finishVerify(v *verifying, out verifyOutcome) {
	if v == nil {
		l.eng.logger.Error("a verification job ended without a Phase to verify", "run", l.id)
		return
	}
	ph, ok := l.state.Phase(v.revision, v.phase)
	a, latest := l.latestImplementer(ph)
	if !ok || ph.State != domain.PhaseStateVerifying || !latest || a.ID != v.attempt {
		l.eng.logger.Info("the Phase changed while its candidate was verified; the result is dropped", "run", l.id,
			"phase", string(v.phase), "attempt", string(v.attempt))
		return
	}
	stop := func(what string) {
		l.stopForEnvironment(fmt.Sprintf("verifying the candidate of phase %s failed: %s", v.phase, what), nil, nil)
	}
	if out.gitErr != nil {
		stop(oneLine(out.gitErr))
		return
	}
	scope := newFile{Path: domain.ScopeReportPath(v.attempt, v.run), Data: out.reportData}
	scopeRef := refOfFile(scope)

	if out.report.Violation() || len(out.unrecorded) > 0 {
		l.driverCommit(domain.PhaseRecovering{
			Revision: v.revision, PhaseID: v.phase, Cause: domain.PhaseRecoveryCauseScopeViolation,
			Detail:   shorten(scopeDetail(out.report, out.unrecorded), domain.MaxTextBytes),
			Evidence: []domain.ArtifactRef{scopeRef},
		}, scope)
		return
	}
	if out.candidate == nil || len(out.checks) != len(v.names) {
		stop("the job reported no candidate or no run of every mandatory check")
		return
	}
	if out.reused {
		l.eng.logger.Info("the candidate that an interrupted verification left is reused", "run", l.id,
			"phase", string(v.phase), "attempt", string(v.attempt), "candidate", out.candidate.Commit)
	}

	target := candidateTarget{
		commit: domain.CommitID(out.candidate.Commit), tree: domain.TreeID(out.candidate.Tree),
		revision: v.revision, phase: v.phase, attempt: v.attempt,
	}
	files, refs := []newFile{scope}, []domain.ArtifactRef{scopeRef}
	var evidence []artifact.CheckEvidence
	var failed, unrecorded []string
	for _, r := range out.checks {
		f, err := evidenceFile(evidenceInput{
			kind: artifact.CheckKindCandidate, workspace: v.worktree, target: target.checkTarget(), run: r, cutBy: v.cutBy,
		})
		if err != nil {
			unrecorded = append(unrecorded, err.Error())
			continue
		}
		// The gate reads the record that the commit will write, not the run that made it.
		ev, err := artifact.DecodeCheckEvidence(f.Data)
		if err != nil {
			unrecorded = append(unrecorded, fmt.Sprintf("the evidence of the command %q does not decode: %v", r.name, err))
			continue
		}
		files, refs, evidence = append(files, f), append(refs, refOfFile(f)), append(evidence, ev)
		if !r.result.Passed() {
			text := r.name + " " + describeRun(r)
			if r.result.Outcome == verification.OutcomeCut && v.cutBy != "" {
				text += " (" + string(v.cutBy) + ")"
			}
			failed = append(failed, text)
		}
	}

	gateErr := gateCandidate(v.names, evidence, target)
	if len(failed) == 0 && len(unrecorded) == 0 && gateErr == nil {
		l.driverCommit(domain.PhaseIntegrationQueued{
			Revision: v.revision, PhaseID: v.phase, AttemptID: v.attempt,
			Candidate: target.commit, Tree: target.tree, Evidence: refs,
		}, files...)
		return
	}
	var detail []string
	if len(failed) > 0 {
		detail = append(detail, "checks failed on the candidate "+string(target.commit)+": "+strings.Join(failed, "; "))
	}
	if len(unrecorded) > 0 {
		detail = append(detail, "evidence that cannot be recorded: "+strings.Join(unrecorded, "; "))
	}
	if len(detail) == 0 {
		detail = append(detail, oneLine(gateErr)) // the gate refuses what the checks above did not
	}
	l.driverCommit(domain.PhaseRecovering{
		Revision: v.revision, PhaseID: v.phase, Cause: domain.PhaseRecoveryCauseChecksFailed,
		Detail: shorten(strings.Join(detail, "; "), domain.MaxTextBytes), Evidence: refs,
	}, files...)
}
