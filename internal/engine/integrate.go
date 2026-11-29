package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/workspace"
)

// Integration (SPEC §10.2 steps 3 to 5, §12.1, §6 rows phase-12, phase-13 and phase-19;
// R-INT-01, R-INT-06, R-INT-09, R-INT-10, R-SCH-07). The integration ref
// refs/bellona/runs/<run-id>/integration is the Run's line of accepted work. It is moved
// by the control loop itself, one Phase at a time, never by a worker, and only forward,
// and only by fast-forwarding to a verified candidate commit. Nothing here touches a
// branch of the user or the user's working tree: the ref is a Bellona ref, and
// internal/workspace refuses every other (R-INT-01).
//
// # The queue
//
// A Phase in IntegrationPending is a verified candidate that waits. When no Phase is
// Integrating, the queue selects the first IntegrationPending Phase in plan order (ties
// are broken by plan order, which is the order of the Phases) whose candidate was made on
// the commit that the integration ref names now: the candidate's base is
// Run.IntegrationHead (selectCandidate). A candidate whose base is no longer the head is
// never selected. It stays IntegrationPending, with its candidate commit, its ref and
// its evidence preserved, and a Run in which nothing else can progress is blocked with
// no_progress and a detail that names the Phase, its base and the head (noProgress). The
// merge that SPEC §10.2 step 3 describes for such a candidate is M4 (decision OQ2).
//
// # The intent, the update and the result
//
// The integration is the one external operation that moves the ref, and Git and the
// journal are not one transaction (SPEC §10.2 step 5), so it is done in this order:
//
//  1. PhaseIntegrationStarted records the intent: the candidate, the commit that the ref
//     is expected to name (the head) and the target (the candidate commit; the
//     integration is a fast-forward, so the target is the candidate and no merge commit
//     is made). The reducer requires the expected commit to be the head.
//  2. The ref is read. At the target: the update was done already. At the expected
//     commit: the target must descend from the expected commit (workspace.IsAncestor),
//     because UpdateRef is a compare-and-swap that does not check the ancestry itself
//     (R-INT-10); then the ref is moved from the expected commit to the target with the
//     compare-and-swap of workspace.UpdateRef. Anywhere else: see below.
//  3. The ref is read again, and PhaseAccepted records the observed value, which must
//     equal the target. The candidate's evidence stands for the integrated tree, which is
//     identical to the candidate's (SPEC §10.2 step 4), so no check runs again.
//
// One handler does all of it for every Phase that is Integrating (reconcileIntegration),
// the Phase that was just moved there and one that a crash left there. A crash after the
// intent and before the update, or after the update and before PhaseAccepted, is therefore
// reconciled from the ref by the next Execute, and an integration is never repeated
// blindly: a ref at the target is accepted, a ref at the expected commit is updated, and
// a ref that is anywhere else is an unknown outcome, and so is a ref that cannot be read
// after an update was tried or done: the Phase is suspended to RecoveryRequired with the
// resume state Integrating (row phase-19), and the Run, once nothing runs, to
// RecoveryRequired with the reason unknown_outcome (row run-24, T-20). The ref is left where
// it is, and nothing is retried: the reconciliation that resumes such a Run is M3.
//
// A Git failure that leaves the ref known is no unknown outcome, and neither is one before
// any update. When the first read fails or finds no ref, when the target's ancestry cannot
// be checked, or when the update fails and the ref is read back at the expected commit,
// nothing was changed, and the Run is blocked with missing_environment (resume Executing)
// once nothing runs; a resumed Run reconciles the Phase again from the intent that stands in
// the journal.
//
// The Git calls of one reconciliation run on the loop's goroutine, one after the other, and a
// Git that does not answer cannot hold the loop for ever: each call gets a context of its own
// that ends after integrationGitTimeout, counted on the engine's clock (Options.After), so
// that a test with a fake clock controls it like every other timer. A call that used up its
// time therefore never takes the read-back that decides what the ref holds with it: that read
// starts with a fresh context, and the bound has nothing to do with the grace periods of the
// policy, which are the waits of a staged stop.

// integrationGitTimeout bounds each Git call of the integration step: the read of the ref, the
// check of the ancestry, the update and each read-back (E-N5, G-F7). It is fixed, because it is
// no property of the Run: it says how long a local Git may take to answer a question about one
// ref before the environment is judged broken.
const integrationGitTimeout = 30 * time.Second

// integrationStage names a point of the integration at which a test stops the loop
// (Options.integrationHook).
type integrationStage string

const (
	// stageIntent is after PhaseIntegrationStarted is committed and before the
	// integration ref is read or moved.
	stageIntent integrationStage = "intent"
	// stageUpdated is after the integration ref was moved and before the result is read
	// and PhaseAccepted is committed.
	stageUpdated integrationStage = "updated"
)

// integrationSeam asks the test hook, if there is one, at a stage of the integration. An
// error stands for a crash: the handle stops as after a storage failure, with the journal
// and the ref as they are, and the next Open and Execute reconcile. It reports whether the
// integration goes on.
func (l *loop) integrationSeam(stage integrationStage, id domain.PhaseID) bool {
	hook := l.eng.integrationHook
	if hook == nil {
		return true
	}
	if err := hook(stage, id); err != nil {
		_ = l.fail("the integration of phase "+string(id)+" stopped after "+string(stage), err)
		return false
	}
	return true
}

// boundedContext returns a context for a Git call on the loop's goroutine: a child of the
// loop's context that ends when d has passed on the engine's clock (Options.After), and the
// function that releases it, which must be called.
func (l *loop) boundedContext(d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(l.workCtx)
	timer, quit := l.eng.after(d), make(chan struct{})
	go func() {
		select {
		case <-timer:
			cancel()
		case <-quit:
		}
	}()
	return ctx, func() {
		close(quit)
		cancel()
	}
}

// stepIntegrate takes the integration step of a Run in Executing: it reconciles a Phase
// that is Integrating, and otherwise integrates the next candidate of the queue. It
// reports whether it committed an event. A missing environment that waits to be reported
// holds it back, because the Git call would only fail again, and so does everything that
// stops the dispatch of new work: a new integration starts only when no outcome is
// uncertain (invariant 11), while an integration that is in doubt is concluded at any
// time, because concluding it is what reconciles the doubt.
func (l *loop) stepIntegrate(rev projection.Revision) bool {
	if l.sched.environment != nil {
		return false
	}
	for _, ph := range rev.Phases {
		if ph.State == domain.PhaseStateIntegrating {
			return l.reconcileIntegration(rev.Number, ph)
		}
	}
	if l.dispatchStopped(rev) {
		return false
	}
	ph, ok := selectCandidate(rev, l.state.Run.IntegrationHead)
	if !ok {
		return false
	}
	return l.startIntegration(rev.Number, ph)
}

// selectCandidate returns the first Phase, in plan order, that is IntegrationPending with
// a candidate whose base is the integration head: the candidate that fast-forwards the
// ref.
func selectCandidate(rev projection.Revision, head domain.CommitID) (projection.Phase, bool) {
	for _, ph := range rev.Phases {
		if ph.State == domain.PhaseStateIntegrationPending && !stranded(ph, head) {
			return ph, true
		}
	}
	return projection.Phase{}, false
}

// stranded reports whether the candidate of the IntegrationPending Phase was made on
// another commit than the integration head, so that it cannot be integrated by
// fast-forward. A Phase without a candidate is stranded too: there is nothing to
// integrate.
func stranded(ph projection.Phase, head domain.CommitID) bool {
	return ph.Candidate.Commit == "" || ph.Candidate.Base != head
}

// startIntegration commits the intent of the integration of the Phase and goes on with
// the update. The target is the candidate commit: the integration is a fast-forward. It
// reports whether it committed an event.
func (l *loop) startIntegration(revision int, ph projection.Phase) bool {
	head := l.state.Run.IntegrationHead
	if !l.driverCommit(domain.PhaseIntegrationStarted{
		Revision: revision, PhaseID: ph.ID, Candidate: ph.Candidate.Commit, Expected: head, Target: ph.Candidate.Commit,
	}) {
		return false
	}
	if !l.integrationSeam(stageIntent, ph.ID) {
		return true
	}
	if integrating, ok := l.state.Phase(revision, ph.ID); ok {
		l.reconcileIntegration(revision, integrating)
	}
	return true
}

// readIntegrationRef reads the integration ref of the Run with a context of its own, bounded by
// integrationGitTimeout. It runs on the loop's goroutine.
func (l *loop) readIntegrationRef() (commit string, found bool, err error) {
	ctx, cancel := l.boundedContext(integrationGitTimeout)
	defer cancel()
	return l.eng.git.ReadRef(ctx, l.manifest.Repository.Root, l.manifest.Repository.IntegrationRef)
}

// reconcileIntegration concludes the integration of a Phase that is Integrating from the
// intent in the journal and the integration ref (see the comment of this file). It reports
// whether it committed an event: PhaseAccepted, or PhaseSuspended for an outcome that is
// not known. A Git failure that leaves the ref known commits nothing and stops the
// dispatch with a missing environment.
func (l *loop) reconcileIntegration(revision int, ph projection.Phase) bool {
	intent := ph.Integration
	if intent == (projection.IntegrationIntent{}) {
		return l.driverFailed(fmt.Errorf("%w: the phase %s is Integrating and the journal records no integration intent", ErrInconsistentRun, ph.ID))
	}
	git, repo := l.eng.git, l.manifest.Repository

	// An outcome that is not known suspends the Phase, and the Run follows when nothing
	// runs (stepIdle); the ref stays where it is.
	unknown := func(format string, args ...any) bool {
		l.eng.logger.Warn("the outcome of an integration is not known", "run", l.id, "phase", string(ph.ID),
			"ref", repo.IntegrationRef, "expected", string(intent.Expected), "target", string(intent.Target),
			"why", fmt.Sprintf(format, args...))
		return l.driverCommit(domain.PhaseSuspended{
			Revision: revision, PhaseID: ph.ID, To: domain.PhaseStateRecoveryRequired, ResumeState: domain.PhaseStateIntegrating,
		})
	}
	// A Git failure that leaves the ref as it was commits nothing: the dispatch stops, and
	// the Run is blocked once nothing runs.
	unchanged := func(format string, args ...any) bool {
		l.stopForEnvironment(fmt.Sprintf("the integration of phase %s cannot continue: ", ph.ID)+fmt.Sprintf(format, args...), nil, nil)
		return false
	}
	// Every Git call has its own bound (integrationGitTimeout), so that the read-back that
	// judges a call that ran out of time is never cut by that call's deadline.
	read := l.readIntegrationRef
	isAncestor := func(ancestor, commit string) (bool, error) {
		ctx, cancel := l.boundedContext(integrationGitTimeout)
		defer cancel()
		return git.IsAncestor(ctx, repo.Root, ancestor, commit)
	}
	updateRef := func(target, expected string) error {
		ctx, cancel := l.boundedContext(integrationGitTimeout)
		defer cancel()
		return git.UpdateRef(ctx, repo.Root, repo.IntegrationRef, target, expected)
	}

	// Nothing was updated yet, so a ref that cannot be read, or that is not there, leaves
	// the ref as it was: the Run is blocked for the environment, not for recovery, and a
	// resume concludes the integration from the intent.
	cur, found, err := read()
	switch {
	case err != nil:
		return unchanged("the integration ref cannot be read, and it was not changed: %s", oneLine(err))
	case !found:
		return unchanged("the integration ref %s does not exist, and nothing was changed; restore it at %s to continue", repo.IntegrationRef, intent.Expected)
	case cur == string(intent.Target):
		// The update was done before; the read below confirms it.
	case cur == string(intent.Expected):
		// The target must descend from the expected commit, because the update compares
		// the ref with the expected commit and does not check the ancestry (R-INT-10).
		descends, err := isAncestor(string(intent.Expected), string(intent.Target))
		switch {
		case err != nil:
			return unchanged("the ancestry of the target %s could not be checked, and the integration ref was not changed: %s", intent.Target, oneLine(err))
		case !descends:
			// The candidate descends from its base, which is the head, so this cannot
			// happen unless the repository was changed under the Run. A ref never moves
			// backward and never to a commit that does not contain the head.
			return unknown("the target %s does not descend from the expected commit %s, so the ref is not moved", intent.Target, intent.Expected)
		}
		if err := updateRef(string(intent.Target), string(intent.Expected)); err != nil {
			// The failed update is judged from the ref that is read back, with a context
			// of its own: the deadline that stopped the update must not stop the read.
			after, found, readErr := read()
			switch {
			case readErr != nil:
				return unknown("the update of the integration ref failed (%s) and the ref cannot be read: %s", oneLine(err), oneLine(readErr))
			case found && after == string(intent.Target):
				// The update happened although Git reported a failure.
			case found && after == string(intent.Expected) && !errors.Is(err, workspace.ErrRefMoved):
				return unchanged("updating the integration ref failed, and the ref is still at %s: %s", intent.Expected, oneLine(err))
			default:
				return unknown("the update of the integration ref failed (%s) and the ref is at %q", oneLine(err), after)
			}
		}
		if !l.integrationSeam(stageUpdated, ph.ID) {
			return false
		}
	default:
		return unknown("the integration ref is at %s, which is neither the expected commit %s nor the target %s", cur, intent.Expected, intent.Target)
	}

	observed, found, err := read()
	switch {
	case err != nil:
		return unknown("the integration ref cannot be read after the update: %s", oneLine(err))
	case !found || observed != string(intent.Target):
		return unknown("the integration ref is at %q after the update, not at the target %s", observed, intent.Target)
	}
	l.eng.logger.Info("a Phase was integrated by fast-forward", "run", l.id, "phase", string(ph.ID),
		"ref", repo.IntegrationRef, "from", string(intent.Expected), "to", observed)
	return l.driverCommit(domain.PhaseAccepted{
		Revision: revision, PhaseID: ph.ID, AttemptID: ph.Candidate.AttemptID, IntegrationCommit: domain.CommitID(observed),
	})
}

// strandedText says of an IntegrationPending Phase that is stranded, for the detail of the
// no_progress suspension: the Phase, the candidate, the commit that it was made on and the
// integration head, and that integration other than by fast-forward arrives in M4.
func strandedText(ph projection.Phase, head domain.CommitID) string {
	return fmt.Sprintf("%s IntegrationPending (stranded: its candidate %s was made on %s, but the integration head is %s; "+
		"non-fast-forward integration arrives in M4)", ph.ID, ph.Candidate.Commit, ph.Candidate.Base, head)
}
