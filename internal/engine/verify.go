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
// A Phase enters Verifying when its verification starts: settleFinished commits
// PhaseVerificationStarted only when the command lane is free and nothing else is being
// verified, and stepVerify starts the job in the same advance. The wait for the lane is
// therefore not charged to the Phase (SPEC §11.2).
//
// The loop starts one job on the command lane for the first Verifying Phase in plan
// order (stepVerify, startVerify). Everything that needs the store or the projected
// state is read first and travels with the job: the Phase worktree (the workspace of the
// Attempt's binding, checked against its input), the Phase of the accepted plan, the
// protected patterns, the files that the Implementer reported, the workspace setup and the
// mandatory checks with their logs, the round of the verification worktree, the time of
// the commit and the deadline. The job (runVerify) runs Git and the commands and reports
// raw results; it never touches the store, the projected state or the integration ref.
//
// The job does this, in this order:
//
//  1. It determines the change set against the Attempt's base commit with the
//     private index of internal/workspace, so that the worktree's own files and index
//     stay as they were (R-ERR-06), after it has checked that the worktree is a
//     worktree of the repository (workspace.CheckWorktree: an Implementer can rewrite
//     the .git file of its worktree). When the Phase's candidate ref exists already, an
//     earlier job snapshotted the worktree and was cut short (Close, a crash): the job
//     reuses that candidate and does not look at the Phase worktree again. Nothing is
//     trusted about the ref, which an Implementer can write too: the change set is the
//     difference between the base and the candidate, every commit reachable from the
//     candidate and not from the base is inspected like the commits of base..HEAD (step 2),
//     and a candidate that does not descend from the base, or a ref that names no commit,
//     is a violation. A ref that names a commit is verified like any other candidate.
//  2. It computes the scope report (scopeReport, commitScopes): the net change set
//     against the change scope of the Phase, against verification.protectedPaths (an
//     existing protected file that was modified, type-changed or deleted without a step
//     of the Phase that names the file with the matching action), against the gitlinks
//     (a submodule or an embedded repository: a violation in M1b) and against the files
//     that the Implementer reported, and whether HEAD descends from the base. Every
//     commit of base..HEAD is inspected on its own as well (workspace.CommitChanges), so
//     that a commit which added an out-of-scope file or changed a protected file and was
//     reverted by a later one is not hidden by the net change set: the candidate keeps the
//     Implementer's commits in the integration history. A change set or a commit list
//     that the report cannot hold (more than 65536 changes, more than 1024 commits, a
//     path that a report cannot record) is a violation too.
//  3. A violation ends the job: nothing is staged, no candidate commit or ref is
//     created, no verification worktree is added and no command runs, and the Phase
//     worktree is preserved untouched.
//  4. Otherwise it snapshots the change set as a candidate commit (parent: the HEAD of
//     the worktree; date: the engine clock's time when the job started) anchored by the
//     create-only ref refs/bellona/runs/<run-id>/candidates/<attempt-id> before any
//     command runs (R-INT-03).
//  5. It adds a fresh verification worktree, detached at the candidate commit
//     (<workspace root>/verify/rev-NNNN/<phase-id>/<round>, never reused), runs the
//     commands of workspace.setup in it, and then every mandatory check of the candidate
//     there: verification.requiredChecks followed by the Phase's verificationRefs that are
//     not listed already (mandatoryChecks), in that order, each with the Turn timeout and
//     the deadline of the Phase and Run time. The checks never run in the Phase worktree,
//     which the agent, an earlier round or a check may have changed after the snapshot: a
//     candidate that was found on its ref is verified the same way, in a new worktree. A
//     failed check does not stop the later ones, but a check after which a tracked file of
//     the verification worktree differs from the candidate (or HEAD moved) does: the later
//     checks are not started and say why. Untracked byproducts of a check are tolerated,
//     and the later checks of the round see them (a worktree for each check would multiply
//     the setup runs). The setup is not cut by the deadline, like the setup of a Phase
//     worktree; its time is charged, because the Phase is Verifying while the job runs. A
//     limit that is used up before the job begins leaves no check to start: no verification
//     worktree is added and no setup runs, and every setup command and every check is
//     reported as not started, with the reason (limited); a Phase that has no check is not
//     judged by the limit, and its setup runs.
//
// The loop then writes the scope report, the evidence of the setup and the evidence of
// the checks, and commits one event with them, in that order (finishVerify):
// PhaseRecovering{scope_violation} for a violation, PhaseIntegrationQueued when every
// setup command and every mandatory check has evidence that passed and targets this
// candidate (gateCandidate), and otherwise PhaseRecovering{checks_failed}, with the
// candidate preserved on its ref. A failed, timed-out, cut or unstarted check is a failed
// check. A Git failure, a setup command that did not pass in the verification worktree
// and a setup that changed a tracked file leave the Phase in Verifying and stop dispatch
// with missing_environment, like a failed setup of a Phase worktree, with the evidence of
// what ran; a job that Close cancelled commits nothing. A Phase left in Verifying that way
// is not charged from the end of the job on: the loop remembers when the job ended
// (noteVerificationStopped), and the suspension, which has to wait for the Attempts that
// run, names the Phase and that time (RunSuspended.VerificationStopped), so that the
// projection closes the interval of the Phase there.
//
// Files that workspace setup created in the Phase worktree and that Git does not ignore
// are part of the change set like any other untracked file (R-VER-05, which excludes the
// byproducts of the baseline checks, is M2). The checks run after the snapshot, in another
// worktree, so the files that they create are never part of the candidate.

// maxEventEvidence is the longest list of evidence references that an event holds. It
// repeats the limit of the payloads of internal/domain, whose validation has the last
// word.
const maxEventEvidence = 256

// maxNamedPaths is the number of paths that the detail of a scope violation names.
const maxNamedPaths = 10

// maxScopeCommits is the largest number of commits of base..HEAD that the scope
// inspection looks at one by one (artifact.MaxScopeReportCommits). A range with more
// commits is a violation: it was not inspected in full. Each commit costs a few Git
// processes, which bounds the work of the job.
const maxScopeCommits = artifact.MaxScopeReportCommits

// verifying is the Phase that the verification job works for, and what the loop
// needs to turn the job's result into events. It lives in loop.sched; a replay of
// the journal never depends on it.
type verifying struct {
	revision int
	phase    domain.PhaseID
	attempt  domain.AttemptID
	// worktree is the verification worktree of the round, the workspace of the
	// evidence of the setup and of the checks.
	worktree string
	// setup are the workspace setup commands that the round runs in the verification
	// worktree, names the mandatory checks, both in order, and run is the run number of
	// the evidence of this verification, which the scope report, the setup and the checks
	// share.
	setup, names []string
	run          int
	// cutBy is the limit that cuts a check; empty when no limit applies.
	cutBy artifact.CancelCause
}

// verifyJob is everything that the verification job needs. The loop builds it and never
// changes it after the job started.
type verifyJob struct {
	git *workspace.Git
	// repo is the top level of the user's repository, worktree the Phase worktree, ref the
	// candidate ref of the Attempt and verifyDir the absolute path of the verification
	// worktree of this round, which the loop chose (freshWorktree) and which does not exist
	// yet.
	repo, worktree, ref, verifyDir string
	phase                          artifact.PlanPhase
	ids                            reportIDs
	base                           domain.CommitID
	protected                      []domain.ScopePattern
	reported                       []string
	message                        string
	when                           time.Time
	// setup run in the verification worktree before the checks.
	setup  []jobCommand
	checks []jobCommand
	// timer is the timer that the loop armed for the smaller of the remaining Phase and
	// Run time, nil when no limit applies. exhausted says that the limit was reached
	// before the job started: no check can start then.
	timer     <-chan time.Time
	exhausted bool
	// sizeLimit is the largest scope report that is stored.
	sizeLimit int
}

// trackedChange says that the verification worktree no longer holds the candidate: a
// tracked path differs from it (modified, deleted or type-changed), or HEAD moved. check
// is the check after which it was seen, empty when it was seen after the workspace setup.
// paths are the first maxNamedPaths changed paths, sorted, and total the number of changed
// paths; moved is the commit that HEAD names when it is not the candidate.
type trackedChange struct {
	check string
	paths []string
	total int
	moved string
}

// verifyOutcome is what the verification job reports. gitErr is the Git failure that
// ended the job; the setup and checks that ran before it are reported too. candidate is
// the candidate commit, absent when the scope report is a violation, and reused says that
// it was found on its ref instead of being snapshotted. report is the scope report and
// reportData its canonical encoding, unrecorded the changed paths that no report can
// hold, and notes say what else the inspection could not cover (more than maxScopeCommits
// commits, violations that no report can hold). setup holds the workspace setup commands
// that ran in the verification worktree, in order; it stops at the first that did not pass,
// and no check runs then. checks hold the commands that ran, in order, one for every
// mandatory check when the job went as far as the checks (a check that was not started says
// why in its detail). changed is set when the verification worktree stopped holding the
// candidate, and limited when the time limit was used up before the job began.
type verifyOutcome struct {
	gitErr     error
	candidate  *workspace.Candidate
	reused     bool
	report     artifact.ScopeReport
	reportData []byte
	unrecorded []string
	notes      []string
	setup      []commandRun
	checks     []commandRun
	changed    *trackedChange
	// limited says that the time limit was used up before the job began: the candidate was
	// snapshotted, no verification worktree was added, and setup and checks are all reported as
	// not started.
	limited bool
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
// neither the scope report, nor the directory of the checks, nor the directory of the
// setup exists (verifyRunTaken), so that it is free for every file that the round writes,
// also after a round that crashed or was cut short; the logs of the setup and of the checks
// are created at that number before the job starts, also when the job ends with a scope
// violation and never runs a command. The verification worktree of the round is the
// smallest round of verify/rev-NNNN/<phase-id> that does not exist (freshWorktree).
func (l *loop) startVerify(rev projection.Revision, ph projection.Phase) {
	stop := func(format string, args ...any) {
		// The Phase is Verifying, and no job runs for it: it is not charged from here on, even if
		// the suspension has to wait for other Attempts (noteVerificationStopped).
		l.noteVerificationStopped(rev.Number, ph.ID)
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
	setup, err := l.commandsFor(l.policy.Workspace.Setup)
	if err != nil {
		stop("the commands of the workspace setup cannot be run: %s", oneLine(err))
		return
	}
	// PlanValidation has checked this bound already (checkPlan). It is checked again, before
	// anything is created, so that a plan that another engine accepted never reaches an event
	// that the commit refuses: the driver would stop with an error and the Phase would stay
	// Verifying, where a missing environment can be reported and resumed.
	if err := l.checkCandidateEvidenceFits(rev.Number, ph.ID, l.policy.Workspace.Setup, names); err != nil {
		stop("%s", oneLine(err))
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

	// The checks run in a worktree of their own at the candidate, never in the Phase
	// worktree (see the comment of this file). Its round is chosen here, before the job
	// and before anything is created, and travels with the job and its result.
	verifyDir, _, err := l.freshWorktree(domain.VerifyWorktree(rev.Number, ph.ID))
	if err != nil {
		stop("choosing the verification worktree failed: %s", oneLine(err))
		return
	}

	dirs := make([]func(run int) string, 0, len(setup)+len(cmds))
	for _, c := range setup {
		dirs = append(dirs, func(run int) string { return domain.CandidateSetupDir(a.ID, run, c.name) })
	}
	for _, c := range cmds {
		dirs = append(dirs, func(run int) string { return domain.CandidateCheckDir(a.ID, run, c.name) })
	}
	run, logs, err := l.createRoundLogs(dirs, func(run int) (bool, error) { return l.verifyRunTaken(a.ID, run) })
	if err != nil {
		// The loop creates the logs; a failure stops the handle, like a Turn log, and
		// fail answers the Execute calls that wait.
		_ = l.fail("create the logs of the checks of phase "+string(ph.ID), err)
		return
	}
	job := verifyJob{
		git: l.eng.git, repo: l.manifest.Repository.Root, worktree: worktree, ref: domain.CandidateRef(l.id, a.ID), verifyDir: verifyDir,
		phase: phase, ids: reportIDs{attempt: a.ID, revision: rev.Number}, base: a.BaseCommit,
		protected: protected, reported: reported, when: now, exhausted: exhausted, sizeLimit: storage.DefaultMaxArtifactSize,
		message: candidateMessage(l.id, rev.Number, ph.ID, a.ID),
	}
	setupNames := make([]string, len(setup))
	for i, c := range setup {
		setupNames[i] = c.name
		job.setup = append(job.setup, l.newJobCommand(tl, c, verifyDir, logs[i]))
	}
	for i, c := range cmds {
		job.checks = append(job.checks, l.newJobCommand(tl, c, verifyDir, logs[len(setup)+i]))
	}
	v := &verifying{revision: rev.Number, phase: ph.ID, attempt: a.ID, worktree: verifyDir, setup: setupNames, names: names, run: run}
	if !exhausted && cut.cause != "" {
		job.timer, v.cutBy = l.eng.after(cut.remaining), cut.cause
	}
	l.sched.verify = v
	l.eng.logger.Info("verifying a candidate", "run", l.id, "phase", string(ph.ID), "attempt", string(a.ID), "worktree", worktree, "verification worktree", verifyDir)
	l.startJob(jobVerify, func(ctx context.Context) jobResult {
		return jobResult{verify: runVerify(ctx, job)}
	})
}

// verifyRunTaken reports whether the run number of a verification round of the Attempt
// is taken: the scope report of the round, the directory of its checks or the directory
// of its setup exists. A round that was cut short or that crashed leaves any of them behind
// (a scope report that was finalized and whose event was never committed, logs of commands),
// and artifacts are immutable, so the next round takes the next number and leaves everything
// of the earlier one as it was. The probe goes through the store, which follows no link.
func (l *loop) verifyRunTaken(attempt domain.AttemptID, run int) (bool, error) {
	// path.Dir of a check or setup directory is the directory that holds every check or
	// every setup command of the round, whatever the names of the commands.
	checks := path.Dir(domain.CandidateCheckDir(attempt, run, "check"))
	setup := path.Dir(domain.CandidateSetupDir(attempt, run, "command"))
	for _, rel := range []string{domain.ScopeReportPath(attempt, run), checks, setup} {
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

// worstAttempt is the Attempt of the probes of checkCandidateEvidenceFits: the longest ID.
const worstAttempt = domain.AttemptID("attempt-ffffffffffffffff")

// worstObject is the longest object name of a commit or a tree (a SHA-256 repository).
var worstObject = strings.Repeat("f", 64)

// checkCandidateEvidenceFits says why the evidence of the verification of a candidate of the
// Phase cannot be recorded, or nil: the workspace setup commands, the mandatory checks and the
// scope report are referred to by one event, which holds at most maxEventEvidence references and
// at most domain.MaxEventSize bytes. The size is probed with the three events that can carry the
// references (PhaseIntegrationQueued, PhaseRecovering with the longest detail, and the RunSuspended
// of a verification that ended without a verdict, with the end of the verification stopped),
// the longest names that the paths allow and the highest run number (checkEvidenceFits). startVerify
// calls it before it creates a worktree or a log, and PlanValidation calls it for every Phase of a
// plan (checkPlan), so that a plan whose candidate could never be verified is refused before an
// Implementer runs. setup and names are the commands of the policy and the mandatory checks of the
// Phase (mandatoryChecks).
func (l *loop) checkCandidateEvidenceFits(revision int, phase domain.PhaseID, setup, names []string) error {
	if len(setup)+len(names)+1 > maxEventEvidence {
		return fmt.Errorf("it has %d mandatory checks and %d workspace setup commands, and an event holds at most %d references to evidence, the scope report included",
			len(names), len(setup), maxEventEvidence)
	}
	dirs := make([]string, 0, len(setup)+len(names))
	for _, name := range setup {
		dirs = append(dirs, domain.CandidateSetupDir(worstAttempt, maxCheckRun, name))
	}
	for _, name := range names {
		dirs = append(dirs, domain.CandidateCheckDir(worstAttempt, maxCheckRun, name))
	}
	withScope := func(refs []domain.ArtifactRef) []domain.ArtifactRef {
		return slices.Concat([]domain.ArtifactRef{worstRef(domain.ScopeReportPath(worstAttempt, maxCheckRun))}, refs)
	}
	return l.checkEvidenceFits(dirs,
		func(refs []domain.ArtifactRef) domain.Payload {
			return domain.PhaseIntegrationQueued{
				Revision: revision, PhaseID: phase, AttemptID: worstAttempt,
				Candidate: domain.CommitID(worstObject), Tree: domain.TreeID(worstObject), Evidence: withScope(refs),
			}
		},
		func(refs []domain.ArtifactRef) domain.Payload {
			return domain.PhaseRecovering{
				Revision: revision, PhaseID: phase, Cause: domain.PhaseRecoveryCauseChecksFailed,
				Detail: strings.Repeat("x", domain.MaxTextBytes), Evidence: withScope(refs),
			}
		},
		func(refs []domain.ArtifactRef) domain.Payload {
			return domain.RunSuspended{
				To: domain.RunStateBlocked, Reason: domain.SuspendReasonMissingEnvironment, ResumeState: domain.RunStateExecuting,
				Detail: strings.Repeat("x", domain.MaxTextBytes), Evidence: refs,
				VerificationStopped: []domain.VerificationStop{{Revision: revision, PhaseID: phase, At: worstTime}},
			}
		},
	)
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
//   - A change that involves a gitlink (a submodule, or a repository that the Implementer
//     created inside the worktree) is listed in Gitlinks and is a violation in M1b.
//   - Whether HEAD descends from the base is the change set's Descends.
//
// The report holds the net change set only; commitScopes adds the commits that violated
// the scope on their own. A report holds at most artifact.MaxScopeReportChanges changes, and only paths in the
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
	named := namedSteps(phase)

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
		if c.Gitlink {
			rep.Gitlinks = append(rep.Gitlinks, c.Path)
		}
		if action, existed := actionToChange(c.Status); existed && domain.MatchAny(protected, c.Path) && !named[stepKey{c.Path, action}] {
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

// stepKey is a file and the action that a step of the Phase applies to it.
type stepKey struct {
	file   string
	action artifact.StepAction
}

// namedSteps returns the files that the steps of the Phase name, with their actions.
func namedSteps(phase artifact.PlanPhase) map[stepKey]bool {
	named := make(map[stepKey]bool, len(phase.Steps))
	for _, s := range phase.Steps {
		named[stepKey{s.File, s.Action}] = true
	}
	return named
}

// commitScopes inspects every commit of base..HEAD on its own (SPEC §10.2 step 2; R-INT-03,
// R-VER-07). The net change set hides a commit that added an out-of-scope file, changed a
// protected file or involved a gitlink and that a later commit reverted, and the candidate
// keeps the Implementer's commits in the integration history, so each commit has an entry
// when a path that it changed is outside the change scope, is a protected file, or is a
// gitlink, with the same rules as the net change set. A protected file is a file that
// matches a protected pattern, that the commit modified, type-changed or deleted without a
// step of the Phase that names it with the matching action, and that existed in the base
// commit: existed says whether the path of the change existed there, and is asked only when
// the other conditions hold. A file that an earlier commit of the Implementer added is not
// protected, like an added file in the net change set.
//
// It returns the entries in history order, the changed paths that no report can record
// (sorted, unique: they make the report truncated, like those of the net change set), and
// whether the entries had to stop at the bound of artifact.MaxScopeReportChanges paths in
// all. The lists of an entry are sorted and unique. It is pure but for existed.
func commitScopes(commits []workspace.CommitChange, phase artifact.PlanPhase, protected []domain.ScopePattern,
	existed func(commit string, c workspace.Change) (bool, error)) (scopes []artifact.CommitScope, unrecorded []string, capped bool, err error) {
	scope, perr := domain.ParseScopePatterns(phase.ChangeScope)
	if perr != nil {
		scope = nil
	}
	named := namedSteps(phase)
	total := 0
	lost := make(map[string]struct{})
	for _, cc := range commits {
		var out, prot, links []string
		for _, c := range cc.Changes {
			if !recordablePath(c.Path) {
				lost[c.Path] = struct{}{}
				continue
			}
			if !domain.MatchAny(scope, c.Path) {
				out = append(out, c.Path)
			}
			if c.Gitlink {
				links = append(links, c.Path)
			}
			if action, was := actionToChange(c.Status); was && domain.MatchAny(protected, c.Path) && !named[stepKey{c.Path, action}] {
				there, err := existed(cc.Commit, c)
				if err != nil {
					return nil, nil, false, err
				}
				if there {
					prot = append(prot, c.Path)
				}
			}
		}
		if len(out)+len(prot)+len(links) == 0 {
			continue
		}
		entry := artifact.CommitScope{Commit: domain.CommitID(cc.Commit)}
		entry.OutOfScope, entry.Protected, entry.Gitlinks = sortedUnique(out), sortedUnique(prot), sortedUnique(links)
		n := len(entry.OutOfScope) + len(entry.Protected) + len(entry.Gitlinks)
		if total+n > artifact.MaxScopeReportChanges {
			capped = true
			break
		}
		total += n
		scopes = append(scopes, entry)
	}
	return scopes, slices.Sorted(maps.Keys(lost)), capped, nil
}

// sortedUnique returns the paths sorted and without repeats, or nil for none.
func sortedUnique(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := slices.Clone(paths)
	slices.Sort(out)
	return slices.Compact(out)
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
// Truncated, which makes it a violation. When no change is left, it halves the commits the
// same way. It returns the report that was encoded.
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
		switch {
		case len(rep.Changes) > 0:
			rep = halveReport(rep)
		case len(rep.Commits) > 0:
			rep.Commits, rep.Truncated = slices.Clone(rep.Commits[:len(rep.Commits)/2]), true
		default:
			return rep, nil, fmt.Errorf("the scope report has %d bytes without any change or commit, and an artifact holds at most %d", len(data), limit)
		}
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
	if rep.Gitlinks = within(rep.Gitlinks); len(rep.Gitlinks) == 0 {
		rep.Gitlinks = nil // an absent member, not an empty one
	}
	rep.Truncated = true
	return rep
}

// maxNamedCommits is the number of commits that the detail of a scope violation names.
const maxNamedCommits = 5

// scopeDetail says what the scope violation is, for the detail of PhaseRecovering: the
// head that left the base's lineage, the paths outside the scope, the protected files
// that changed without a step, the gitlinks, the commits that violated the scope on their
// own, and the paths that no report holds. It names at most maxNamedPaths paths in all,
// quoted, and counts the rest, and at most maxNamedCommits commits. notes say what else was
// not inspected (the job's own findings, such as a range of too many commits).
func scopeDetail(rep artifact.ScopeReport, unrecorded []string, notes ...string) string {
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
	if n := len(rep.Gitlinks); n > 0 {
		parts = append(parts, fmt.Sprintf("changed paths that are a submodule or a repository inside the worktree (%d): %s", n, names(rep.Gitlinks)))
	}
	if n := len(rep.Commits); n > 0 {
		var each []string
		for _, c := range rep.Commits[:min(n, maxNamedCommits)] {
			var what []string
			if len(c.OutOfScope) > 0 {
				what = append(what, "outside the change scope: "+names(c.OutOfScope))
			}
			if len(c.Protected) > 0 {
				what = append(what, "protected without a step: "+names(c.Protected))
			}
			if len(c.Gitlinks) > 0 {
				what = append(what, "a submodule or a repository inside the worktree: "+names(c.Gitlinks))
			}
			each = append(each, fmt.Sprintf("%.12s (%s)", c.Commit, strings.Join(what, "; ")))
		}
		text := strings.Join(each, ", ")
		if more := n - len(each); more > 0 {
			text += fmt.Sprintf(" and %d more commits", more)
		}
		parts = append(parts, fmt.Sprintf("commits that violated the scope on their own, whether or not a later commit undid it (%d): %s", n, text))
	}
	if n := len(unrecorded); n > 0 {
		parts = append(parts, fmt.Sprintf("changed paths that no scope report can record, because they hold a backslash or bytes that are not UTF-8 (%d): %s", n, names(unrecorded)))
	}
	parts = append(parts, notes...)
	if rep.Truncated && len(unrecorded) == 0 && len(notes) == 0 {
		parts = append(parts, fmt.Sprintf("the change set is too large for a scope report, which holds the first %d changes, so it was not inspected in full", len(rep.Changes)))
	}
	return "scope violation: " + strings.Join(parts, "; ")
}

// ---------------------------------------------------------------------------
// The job
// ---------------------------------------------------------------------------

// runVerify is the body of the verification job (see the comment of this file). It runs
// on its own goroutine and touches nothing of the loop. It closes every log it was given
// before it returns, also those of commands that never ran.
func runVerify(ctx context.Context, j verifyJob) verifyOutcome {
	var out verifyOutcome
	defer func() {
		for _, c := range slices.Concat(j.setup, j.checks) {
			c.logs.close()
		}
	}()

	in, err := j.inspect(ctx)
	if err != nil {
		out.gitErr = err
		return out
	}
	out.reused = in.candidate != nil
	out.notes = append(out.notes, in.notes...)
	rep, unrecorded := scopeReport(in.cs, j.phase, j.protected, j.reported, j.ids)
	scopes, lost, capped, err := commitScopes(in.commits, j.phase, j.protected, in.existed)
	if err != nil {
		out.gitErr = fmt.Errorf("inspect the commits of %s: %w", j.worktree, err)
		return out
	}
	rep.Commits = scopes
	if in.tooMany {
		rep.Truncated = true
		out.notes = append(out.notes, fmt.Sprintf("more than %d commits lie between the base commit and %s, which are too many to inspect one by one", maxScopeCommits, in.rangeHead))
	}
	if capped {
		rep.Truncated = true
		out.notes = append(out.notes, fmt.Sprintf("the commits that violated the scope on their own changed more than %d paths, which a scope report cannot hold", artifact.MaxScopeReportChanges))
	}
	if len(lost) > 0 {
		rep.Truncated = true
		unrecorded = sortedUnique(slices.Concat(unrecorded, lost))
	}
	rep, data, err := encodeScopeReport(rep, j.sizeLimit)
	if err != nil {
		out.gitErr = err
		return out
	}
	out.report, out.reportData, out.unrecorded = rep, data, unrecorded
	if rep.Violation() || len(unrecorded) > 0 {
		return out // nothing is staged: no candidate, no ref, no worktree, no command (R-ERR-06)
	}
	cand := in.candidate
	if cand == nil {
		snap, err := j.git.Snapshot(ctx, j.worktree, in.cs, j.ref, j.message, j.when)
		if errors.Is(err, workspace.ErrRefExists) {
			// The ref of the candidate exists, although it names no commit that could be reused
			// (a tree or a blob: ReadRef found nothing on it), or another commit appeared on it
			// since. Bellona never creates such a ref, so it is not Bellona's: the change set is
			// not snapshotted, and the report says that the inspection is not complete.
			rep.Truncated = true
			out.notes = append(out.notes, fmt.Sprintf("the candidate ref %s of the Attempt exists and was not made by the snapshot of the change set, so the change set cannot be snapshotted on it (%s)", j.ref, oneLine(err)))
			if out.report, out.reportData, err = encodeScopeReport(rep, j.sizeLimit); err != nil {
				out.gitErr = err
			}
			return out
		}
		if err != nil {
			out.gitErr = fmt.Errorf("snapshot the change set of %s: %w", j.worktree, err)
			return out
		}
		cand = &snap
	}
	out.candidate = cand

	if j.exhausted && len(j.checks) > 0 {
		// The time that the Phase or the Run may still use was used up before the job began, so no
		// check can start: no verification worktree is added, no setup runs (it would run in a
		// worktree that nothing needs, for as long as it takes, and it is not cut), and every command
		// is reported as not started, with the reason. The candidate is preserved on its ref. A Phase
		// with no check to start is not judged by the limit: its setup runs, as it always did, and
		// the candidate passes when the setup does.
		const reason = "the deadline was reached before the command started (the time left was used up before the verification worktree was added, so nothing was started)"
		for _, c := range j.setup {
			out.setup = append(out.setup, unstarted(c, reason))
		}
		for _, c := range j.checks {
			out.checks = append(out.checks, unstarted(c, reason))
		}
		out.limited = true
		return out
	}
	deadline, stop := armDeadline(j.timer, false)
	defer stop()
	if err := j.git.AddWorktree(ctx, j.repo, j.verifyDir, cand.Commit); err != nil {
		out.gitErr = fmt.Errorf("add the verification worktree %s: %w", j.verifyDir, err)
		return out
	}
	for _, c := range j.setup {
		r := runCommand(ctx, c)
		out.setup = append(out.setup, r)
		if !r.result.Passed() {
			return out
		}
	}
	if len(j.setup) > 0 {
		// A setup that changed a tracked file leaves a tree that is not the candidate's.
		if out.changed, err = j.drift(ctx, cand.Commit, ""); err != nil {
			out.gitErr = err
			return out
		}
		if out.changed != nil {
			return out
		}
	}
	for i, c := range j.checks {
		c.spec.Deadline = deadline
		out.checks = append(out.checks, runCommand(ctx, c))
		if out.changed, err = j.drift(ctx, cand.Commit, c.name); err != nil {
			out.gitErr = err
			return out
		}
		if out.changed != nil {
			for _, rest := range j.checks[i+1:] {
				out.checks = append(out.checks, unstarted(rest, fmt.Sprintf("the check %q changed the verification worktree, so the round stopped", c.name)))
			}
			return out
		}
	}
	return out
}

// inspection is what the job learns before it decides anything: the net change set, the
// commits behind it one by one, and the candidate when its ref exists already.
type inspection struct {
	cs workspace.ChangeSet
	// rangeHead is the commit whose range from the base is inspected commit by commit: the
	// HEAD of the Phase worktree, or the candidate itself when it is reused. commits is empty
	// when it is the base or does not descend from it, and tooMany says that base..rangeHead
	// holds more than maxScopeCommits commits, which are not listed.
	rangeHead string
	commits   []workspace.CommitChange
	tooMany   bool
	// candidate is the candidate that the ref names, nil when the worktree is to be
	// snapshotted.
	candidate *workspace.Candidate
	// notes say what else the detail of a violation should name.
	notes []string
	// existed says whether the path of a change of a commit existed in the base commit.
	existed func(commit string, c workspace.Change) (bool, error)
}

// inspect determines the change set of the job, the commits behind it and, when the
// candidate ref exists already, the candidate that it names.
//
// Without a candidate it checks that the Phase worktree is a worktree of the repository (the
// Implementer can rewrite its .git file, and Git would then work on another repository), takes
// the change set of the worktree and inspects the commits of base..HEAD.
//
// With one, the Phase worktree is not looked at again and nothing is trusted about the ref
// (a ref below refs/bellona/ is not out of an Implementer's reach): everything is computed
// from the candidate itself, exactly as on the other path. The net change set is the difference
// between the base and the candidate, and every commit reachable from the candidate and not
// from the base is inspected on its own (the candidate's own snapshot, its parent chain, and
// the other parents of a merge), so a commit that an Implementer made and reverted is found
// here too. The report's Head is the candidate's first parent, the HEAD that a snapshot is
// taken from. A candidate that does not descend from the base commit is a violation, and the
// detail names it.
func (j verifyJob) inspect(ctx context.Context) (inspection, error) {
	in := inspection{existed: j.existedAtBase(ctx)}
	commit, exists, err := j.git.ReadRef(ctx, j.repo, j.ref)
	if err != nil {
		return in, fmt.Errorf("read the candidate ref %s: %w", j.ref, err)
	}
	if !exists {
		if err := j.git.CheckWorktree(ctx, j.repo, j.worktree); err != nil {
			return in, fmt.Errorf("check the worktree %s: %w", j.worktree, err)
		}
		in.cs, err = j.git.ChangeSet(ctx, j.worktree, string(j.base))
		if err != nil {
			return in, fmt.Errorf("determine the change set of %s: %w", j.worktree, err)
		}
		in.rangeHead = in.cs.Head
	} else {
		tree, err := j.git.TreeOf(ctx, j.repo, commit)
		if err != nil {
			return in, fmt.Errorf("read the tree of the candidate %s: %w", commit, err)
		}
		head := commit
		switch parent, err := j.git.FirstParent(ctx, j.repo, commit); {
		case err == nil:
			head = parent
		case !errors.Is(err, workspace.ErrNoCommit):
			return in, fmt.Errorf("read the parent of the candidate %s: %w", commit, err)
		}
		descends, err := j.git.IsAncestor(ctx, j.repo, string(j.base), commit)
		if err != nil {
			return in, fmt.Errorf("compare the candidate %s with the base commit: %w", commit, err)
		}
		changes, err := j.git.Diff(ctx, j.repo, string(j.base), commit)
		if err != nil {
			return in, fmt.Errorf("list the changes of the candidate %s: %w", commit, err)
		}
		in.candidate = &workspace.Candidate{Commit: commit, Tree: tree, Parent: head}
		if !descends {
			head = commit // the commit that does not descend, which the report names
			in.notes = append(in.notes, fmt.Sprintf("the candidate ref %s of the Attempt names %s, which does not descend from the base commit %s", j.ref, commit, j.base))
		}
		in.cs = workspace.ChangeSet{Base: string(j.base), Head: head, Descends: descends, Changes: changes, Tree: tree}
		in.rangeHead = commit
	}
	// Every commit is inspected on its own, unless there is none or the range has no base
	// (the report is a violation then).
	if in.cs.Descends && in.rangeHead != string(j.base) {
		commits, err := j.git.CommitChanges(ctx, j.repo, string(j.base), in.rangeHead, maxScopeCommits)
		switch {
		case errors.Is(err, workspace.ErrTooManyCommits):
			in.tooMany = true
		case err != nil:
			return in, fmt.Errorf("list the commits of %s..%s: %w", j.base, in.rangeHead, err)
		default:
			in.commits = commits
		}
	}
	return in, nil
}

// existedAtBase returns the function that says whether the path of a change of a commit
// existed in the base commit, which decides whether the file is protected (an added file
// never is). The net difference between the base and the commit settles it for a path that
// differs: it existed unless it was added. For a path that does not differ, the commit
// leaves what the base had, so it existed unless the commit's own change deleted it. The
// differences are read once for each commit, when a change of it needs one.
func (j verifyJob) existedAtBase(ctx context.Context) func(commit string, c workspace.Change) (bool, error) {
	nets := make(map[string]map[string]workspace.Status)
	return func(commit string, c workspace.Change) (bool, error) {
		net, ok := nets[commit]
		if !ok {
			changes, err := j.git.Diff(ctx, j.repo, string(j.base), commit)
			if err != nil {
				return false, fmt.Errorf("compare the base commit with %s: %w", commit, err)
			}
			net = make(map[string]workspace.Status, len(changes))
			for _, ch := range changes {
				net[ch.Path] = ch.Status
			}
			nets[commit] = net
		}
		if status, differs := net[c.Path]; differs {
			return status != workspace.Added, nil
		}
		return c.Status != workspace.Deleted, nil
	}
}

// drift says how the verification worktree differs from the candidate, nil when it holds
// it: HEAD is the candidate and no tracked path is modified, deleted or type-changed.
// Untracked paths, the byproducts of a command, are no difference. check is the check
// after which it looks, empty after the workspace setup. It reads the worktree without
// changing it.
func (j verifyJob) drift(ctx context.Context, candidate, check string) (*trackedChange, error) {
	st, err := j.git.Status(ctx, j.verifyDir)
	if err != nil {
		return nil, fmt.Errorf("inspect the verification worktree %s: %w", j.verifyDir, err)
	}
	var paths []string
	for _, c := range st.Changes {
		if c.Status != workspace.Added {
			paths = append(paths, c.Path)
		}
	}
	if len(paths) == 0 && st.Head == candidate {
		return nil, nil
	}
	ch := &trackedChange{check: check, total: len(paths), paths: slices.Clone(paths[:min(len(paths), maxNamedPaths)])}
	if st.Head != candidate {
		ch.moved = st.Head
	}
	return ch, nil
}

// unstarted is the run of a command that the round did not start, with the reason; its logs
// are closed and empty.
func unstarted(c jobCommand, detail string) commandRun {
	stdout, stderr := c.logs.close()
	return commandRun{
		name: c.name, argv: c.argv, dir: c.logs.dir, timeout: c.timeout, stdout: stdout, stderr: stderr,
		result: verification.Result{Outcome: verification.OutcomeNotStarted, ExitCode: -1, Detail: detail},
	}
}

// describe says what changed, for the detail of the Phase's recovery or of the suspension.
func (t trackedChange) describe() string {
	var what []string
	if t.total > 0 {
		quoted := make([]string, len(t.paths))
		for i, p := range t.paths {
			quoted[i] = strconv.Quote(p)
		}
		text := strings.Join(quoted, ", ")
		if more := t.total - len(t.paths); more > 0 {
			text += fmt.Sprintf(" and %d more", more)
		}
		what = append(what, fmt.Sprintf("changed tracked files (%d): %s", t.total, text))
	}
	if t.moved != "" {
		what = append(what, "moved HEAD to "+t.moved)
	}
	if t.check == "" {
		return "the workspace setup " + strings.Join(what, " and ")
	}
	return fmt.Sprintf("the check %q ", t.check) + strings.Join(what, " and ")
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
// cover the workspace setup of the verification worktree and the mandatory checks exactly,
// one record for each name, in order. Every setup record must be the evidence of a setup
// command that passed and that targets this candidate's commit, Plan Revision and Phase, and
// every check record the evidence of a check of a candidate that passed and that targets
// this candidate's commit, tree, Plan Revision, Phase and Attempt. A command that failed,
// timed out, was cut or did not start, evidence that is missing, extra or bound to another
// candidate is an error that names every disagreement. It reads only the records that it is
// given; the caller decodes them from the files that the commit will write.
func gateCandidate(setupNames []string, setup []artifact.CheckEvidence, names []string, evidence []artifact.CheckEvidence, want candidateTarget) error {
	var bad []string
	if len(setup) != len(setupNames) {
		bad = append(bad, fmt.Sprintf("%d evidence records for %d setup commands", len(setup), len(setupNames)))
	}
	setupTarget := artifact.CheckTarget{Commit: want.commit, Revision: want.revision, PhaseID: want.phase}
	for i, name := range setupNames {
		if i >= len(setup) {
			bad = append(bad, fmt.Sprintf("the setup command %q has no evidence", name))
			continue
		}
		ev := setup[i]
		switch {
		case ev.Command != name:
			bad = append(bad, fmt.Sprintf("the setup evidence at position %d is for %q, want %q", i, ev.Command, name))
		case ev.Kind != artifact.CheckKindSetup:
			bad = append(bad, fmt.Sprintf("the evidence of the setup command %q is of kind %s, not setup", name, ev.Kind))
		case !ev.Passed():
			bad = append(bad, fmt.Sprintf("the setup command %q did not pass (%s)", name, ev.Outcome))
		case ev.Target != setupTarget:
			bad = append(bad, fmt.Sprintf("the evidence of the setup command %q targets %+v, not this candidate %+v", name, ev.Target, setupTarget))
		}
	}
	for i := len(setupNames); i < len(setup); i++ {
		bad = append(bad, fmt.Sprintf("the evidence of %q is not for a setup command", setup[i].Command))
	}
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
// report, the evidence of the setup of the verification worktree and the evidence of the
// checks, in that order. A result for a Phase that is no longer Verifying for the same
// Attempt is dropped. A Git failure, a setup command that did not pass and a setup that
// changed a tracked file stop the dispatch with a missing environment, with the evidence
// of what ran, and leave the Phase in Verifying.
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
	stopWith := func(what string, refs []domain.ArtifactRef, files []newFile) {
		// The job ended without a verdict: the Phase is not charged from now on, whenever the
		// suspension comes (noteVerificationStopped).
		l.noteVerificationStopped(v.revision, v.phase)
		l.stopForEnvironment(fmt.Sprintf("verifying the candidate of phase %s failed: %s", v.phase, what), refs, files)
	}
	scope := newFile{Path: domain.ScopeReportPath(v.attempt, v.run), Data: out.reportData}
	scopeRef := refOfFile(scope)

	if out.gitErr == nil && (out.report.Violation() || len(out.unrecorded) > 0) {
		l.driverCommit(domain.PhaseRecovering{
			Revision: v.revision, PhaseID: v.phase, Cause: domain.PhaseRecoveryCauseScopeViolation,
			Detail:   shorten(scopeDetail(out.report, out.unrecorded, out.notes...), domain.MaxTextBytes),
			Evidence: []domain.ArtifactRef{scopeRef},
		}, scope)
		return
	}

	// The evidence of the commands that ran. Without a candidate none ran.
	var target candidateTarget
	if out.candidate != nil {
		target = candidateTarget{
			commit: domain.CommitID(out.candidate.Commit), tree: domain.TreeID(out.candidate.Tree),
			revision: v.revision, phase: v.phase, attempt: v.attempt,
		}
	}
	var setupFiles, checkFiles []newFile
	var setupRefs, checkRefs []domain.ArtifactRef
	var setupEvidence, evidence []artifact.CheckEvidence
	var failedSetup, failed, unrecorded []string
	record := func(in evidenceInput) (artifact.CheckEvidence, newFile, bool) {
		f, err := evidenceFile(in)
		if err != nil {
			unrecorded = append(unrecorded, err.Error())
			return artifact.CheckEvidence{}, newFile{}, false
		}
		// The gate reads the record that the commit will write, not the run that made it.
		ev, err := artifact.DecodeCheckEvidence(f.Data)
		if err != nil {
			unrecorded = append(unrecorded, fmt.Sprintf("the evidence of the command %q does not decode: %v", in.run.name, err))
			return artifact.CheckEvidence{}, newFile{}, false
		}
		return ev, f, true
	}
	describe := func(r commandRun) string {
		text := r.name + " " + describeRun(r)
		if r.result.Outcome == verification.OutcomeCut && v.cutBy != "" {
			text += " (" + string(v.cutBy) + ")"
		}
		return text
	}
	setupTarget := artifact.CheckTarget{Commit: target.commit, Revision: v.revision, PhaseID: v.phase}
	for _, r := range out.setup {
		ev, f, ok := record(evidenceInput{kind: artifact.CheckKindSetup, workspace: v.worktree, target: setupTarget, run: r, cutBy: v.cutBy})
		if !ok {
			continue
		}
		setupFiles, setupRefs, setupEvidence = append(setupFiles, f), append(setupRefs, refOfFile(f)), append(setupEvidence, ev)
		if !r.result.Passed() {
			failedSetup = append(failedSetup, describe(r))
		}
	}
	for _, r := range out.checks {
		ev, f, ok := record(evidenceInput{kind: artifact.CheckKindCandidate, workspace: v.worktree, target: target.checkTarget(), run: r, cutBy: v.cutBy})
		if !ok {
			continue
		}
		checkFiles, checkRefs, evidence = append(checkFiles, f), append(checkRefs, refOfFile(f)), append(evidence, ev)
		if !r.result.Passed() {
			failed = append(failed, describe(r))
		}
	}
	// The evidence that the suspension of a failed round refers to: what ran, no report.
	ranFiles, ranRefs := slices.Concat(setupFiles, checkFiles), slices.Concat(setupRefs, checkRefs)

	switch {
	case out.gitErr != nil:
		stopWith(oneLine(out.gitErr), ranRefs, ranFiles)
		return
	case out.candidate == nil || len(out.setup) > len(v.setup) || len(out.checks) > len(v.names):
		stopWith("the job reported no candidate or more runs than the round has commands", nil, nil)
		return
	case len(failedSetup) > 0 && !out.limited:
		stopWith("workspace setup failed in the verification worktree "+v.worktree+": "+strings.Join(failedSetup, "; "), ranRefs, ranFiles)
		return
	case out.changed != nil && out.changed.check == "":
		stopWith(out.changed.describe()+" in the verification worktree "+v.worktree+", so the candidate cannot be checked there", ranRefs, ranFiles)
		return
	case len(out.setup) != len(v.setup) || len(out.checks) != len(v.names):
		stopWith("the job reported no run of every setup command and mandatory check", ranRefs, ranFiles)
		return
	}
	if out.reused {
		l.eng.logger.Info("the candidate that an interrupted verification left is reused", "run", l.id,
			"phase", string(v.phase), "attempt", string(v.attempt), "candidate", out.candidate.Commit)
	}

	files := slices.Concat([]newFile{scope}, setupFiles, checkFiles)
	refs := slices.Concat([]domain.ArtifactRef{scopeRef}, setupRefs, checkRefs)
	gateErr := gateCandidate(v.setup, setupEvidence, v.names, evidence, target)
	if len(failed) == 0 && len(unrecorded) == 0 && out.changed == nil && gateErr == nil {
		l.driverCommit(domain.PhaseIntegrationQueued{
			Revision: v.revision, PhaseID: v.phase, AttemptID: v.attempt,
			Candidate: target.commit, Tree: target.tree, Evidence: refs,
		}, files...)
		return
	}
	var detail []string
	if out.limited {
		detail = append(detail, "the time limit was used up before the verification started: no worktree was added and no setup command or check was started")
	}
	if len(failed) > 0 {
		detail = append(detail, "checks failed on the candidate "+string(target.commit)+": "+strings.Join(failed, "; "))
	}
	if out.changed != nil {
		detail = append(detail, out.changed.describe()+" in the verification worktree, which ended the round")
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
