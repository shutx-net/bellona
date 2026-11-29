package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/storage"
)

// Cancellation (SPEC §6 row run-26, invariants 11 and 16, §11.2, §15; R-CLI-08). A Run is
// cancelled in one of three ways, and all of them end in the same event, RunCancelled with
// the reason user_request, committed only when every Attempt of the Run is terminated and
// reconciled:
//
//   - Run.Cancel asks the control loop of the handle that holds the Run. The loop stops
//     the Run's work, waits for it, and commits the event.
//   - A request file. Another process cannot talk to the loop that holds the Run, so it
//     writes cancel-request.json into the Run directory (storage.RequestCancel, which takes
//     no lock), and the loop looks for it when Execute starts and then every
//     Options.PollInterval, on the engine's clock (Options.After), and cancels as Run.Cancel
//     does. The file is never removed, by anyone: a request that cannot be carried out stays
//     where it is, and a Run that is cancelled needs it no more.
//   - Engine.Cancel, for the command line. When another process holds the Run (the lock is
//     taken) it writes the request file, tries to open the Run once more in case the holder
//     released it meanwhile, and reports CancelRequested if the lock is still taken; when no
//     process holds it, it opens the Run, which takes the lock, commits RunCancelled itself,
//     closes it, and reports Cancelled. A suspended Run has no control loop, so this is the
//     only way to cancel one.
//
// # What the loop does
//
// A request starts the cancellation (beginCancel): from this moment the driver takes no
// step, no new Attempt is launched, and the results of the jobs on the command lane are
// dropped, so that nothing is committed but the completion events of the Attempts that
// were running. Every running Attempt is asked to cancel, which starts its staged stop
// (R-PROC-04) with the cancel cause requested, and so is the job on the command lane. The
// loop then waits until every worker and the job of this handle have delivered their last
// result and their completion events are committed (stepCancel), and commits RunCancelled.
// Only then are the callers of Run.Cancel answered, and the Execute calls that wait return
// with the Cancelled state.
//
// The order is what invariant 16 asks for: dispatch stops first, the active Attempts are
// terminated and recorded, and only then does the Run terminate. The Phases that the
// cancelled Attempts worked for stay in the state that they had (a Running Phase whose
// Attempt is Cancelled, for example): the cancellation is a decision about the Run, and
// nothing about a Phase is decided after it. The worktrees, the candidates, their refs, the
// evidence and the logs stay as they were; Bellona deletes nothing.
//
// # What is refused
//
// run-26 requires that every active Attempt is terminated and reconciled. An Attempt whose
// outcome is Unknown is not reconciled, and an Attempt that is Scheduled or Running without
// a worker of this handle, which a crash left (its process may be alive), cannot be
// terminated by this handle: both refuse the cancellation with ErrNeedsReconciliation,
// committing nothing. The reconciliation is M3, so a Run in this state cannot be cancelled
// in M1b. The check is made when the cancellation is requested and again when the last
// execution has ended, because a cancelled execution can end with an unknown outcome too;
// then no RunCancelled is committed, the driver goes on and suspends the Run as
// RecoveryRequired.
//
// A Phase that is Integrating when the Run is cancelled stays Integrating: the cancellation
// is no unknown-outcome event for it, and the integration ref is never rewound. A Run that is
// terminal returns ErrTerminal.
//
// # A handle that is closing
//
// Close waits for the Attempts that run and for the job on the command lane, up to their time
// limits, and a caller that wants out has only Run.Cancel to ask with. A handle that is closing
// therefore serves Run.Cancel like any other, as long as it has an Attempt or a job to wait for:
// dispatch has stopped already, the Attempts and the job are asked to stop, their completion
// events are committed, RunCancelled is committed (the handle can still commit), and Close then
// returns at once. When the Run cannot be cancelled (an Attempt that no worker of this handle
// runs, or an unknown outcome, ErrNeedsReconciliation), the answer is the refusal as always, but a
// closing handle still stops its workers and its job: nobody can use their results any more,
// and Close need not wait for them. Cancel returns ErrClosed only after Close has returned. The
// request file is not looked for while the handle closes.

// ErrTerminal: the Run is Completed or Cancelled, so it can be neither cancelled nor
// resumed.
var ErrTerminal = errors.New("engine: the Run is Completed or Cancelled")

// ErrNeedsReconciliation: the Run has an Attempt whose outcome is not known (Unknown), or
// one that is Scheduled or Running and that no execution of this handle runs, because a
// crash left it. run-26 cancels a Run only when every active Attempt is terminated and
// reconciled, and reconciling is M3, so the cancellation is refused and nothing is committed.
var ErrNeedsReconciliation = errors.New("engine: an Attempt of the Run is not reconciled")

// ErrCancelling: the Run is being cancelled, so the call that was refused would act on a
// Run that is about to terminate. A launch (the tests' startAttempt) and Resume return it.
var ErrCancelling = errors.New("engine: the Run is being cancelled")

// CancelOutcome says what Engine.Cancel did.
type CancelOutcome string

const (
	// CancelRequested: another process holds the Run, so the request file was written
	// (or was there already). The control loop of that process cancels the Run when it
	// finds the file, and the Run is cancelled when that process says so.
	CancelRequested CancelOutcome = "requested"
	// Cancelled: no process held the Run, and RunCancelled was committed.
	Cancelled CancelOutcome = "cancelled"
)

// String returns the name of the outcome.
func (o CancelOutcome) String() string { return string(o) }

// cancellation is a cancellation that the loop carries out: the callers of Run.Cancel that
// wait for it.
type cancellation struct {
	waiters []chan reply
}

// Cancel cancels the Run (SPEC §6 row run-26, §15): it stops dispatch, asks every running
// Attempt to cancel and stops the job on the command lane, waits until every execution of
// this handle has ended and its completion event is committed, and then commits
// RunCancelled with the reason user_request. Only then does it return, and the Execute
// calls that wait return the Cancelled state. The Attempts end Cancelled with the cancel
// cause requested in their Turn records, unless they ended by themselves first; a Phase
// that one of them worked for keeps its state. Calling it again while the cancellation is
// under way waits for the same end.
//
// It refuses, committing no RunCancelled, with ErrNeedsReconciliation when an Attempt is Unknown or
// is Scheduled or Running without an execution of this handle, because run-26 requires
// every active Attempt to be terminated and reconciled (see the comment on cancellation in
// this file); a handle that is closing still stops its workers then, and the completion events
// of their Attempts are committed as they end, with ErrTerminal for a Run that is Completed or Cancelled, with ErrClosed once
// Close has returned and with an error wrapping ErrRunFailed after a storage failure. A
// suspended Run, or a Run that nothing runs, is cancelled at once. A handle whose Close is
// waiting for an Attempt or for a job is cancelled like any other, so that Close returns
// promptly (see "A handle that is closing" in this file). When ctx ends after the request was
// accepted, the loop still carries the cancellation out: the caller learns only the context
// error, and State shows what happened.
func (r *Run) Cancel(ctx context.Context) error {
	_, err := r.call(ctx, request{kind: reqCancelRun})
	return err
}

// beginCancel serves a cancellation: a request of Run.Cancel (waiter is its reply
// channel) or a request file that the poll found (waiter is nil). It refuses what cannot be
// cancelled, answering the waiter with the reason, and otherwise starts the cancellation: it
// asks every worker and the job to stop, and the cancellation is completed by stepCancel
// when nothing runs any more.
func (l *loop) beginCancel(waiter chan reply) {
	answer := func(err error) {
		if waiter != nil {
			waiter <- reply{err: err}
			return
		}
		// A request found in the file has no caller. A refusal is logged once, not at
		// every poll, because the file stays where it is.
		if msg := err.Error(); msg != l.cancelRefused {
			l.cancelRefused = msg
			l.eng.logger.Warn("a cancellation request was found and cannot be carried out", "run", l.id, "error", err)
		}
	}
	switch {
	case l.failed != nil:
		answer(l.failedErr())
	case l.cancel != nil:
		if waiter != nil {
			l.cancel.waiters = append(l.cancel.waiters, waiter)
		}
	case l.state.Run.State.Terminal():
		answer(ErrTerminal)
	default:
		// A handle that is closing is served like any other, and not refused with ErrClosed: the
		// loop of a closing handle serves requests only while a worker or the job on the command
		// lane is still active (run stops it at the first moment that none is), and a Close that
		// waits for an Attempt is what a caller who wants out cancels the Run for.
		if why := l.unreconciled(); why != "" {
			if l.closing {
				// The Run cannot be cancelled, but this handle is going away, and Close
				// should not wait for Attempts that nobody can use any more: they are
				// stopped, their completion events are committed, and Close returns.
				l.stopWork()
			}
			answer(fmt.Errorf("%w: %s", ErrNeedsReconciliation, why))
			return
		}
		l.cancel = &cancellation{}
		l.cancelRefused = ""
		if waiter != nil {
			l.cancel.waiters = append(l.cancel.waiters, waiter)
		}
		l.eng.logger.Info("cancelling the Run", "run", l.id, "state", string(l.state.Run.State), "workers", len(l.workers), "closing", l.closing)
		l.stopWork()
	}
}

// stopWork asks every worker that runs an Attempt, and the job on the command lane, to stop:
// each starts its staged stop (R-PROC-04), the Attempts with the cause requested, and their
// last results arrive as usual.
func (l *loop) stopWork() {
	for _, w := range l.workers {
		if !w.cancelled {
			w.cancelled = true
			close(w.cancel) // the worker starts the staged stop with the cause requested
		}
	}
	l.cancelJob()
}

// unreconciled says which Attempts keep the Run from being cancelled (run-26): an Attempt
// whose outcome is Unknown, and an Attempt that is Scheduled or Running without a worker of
// this handle. It is empty when there is none. The Attempts that a worker of this handle
// runs are not listed: the cancellation terminates them.
func (l *loop) unreconciled() string {
	var parts []string
	for _, a := range l.state.Attempts {
		_, running := l.workers[a.ID]
		switch {
		case a.State == domain.AttemptStateUnknown:
			parts = append(parts, fmt.Sprintf("the %s Attempt %s has an unknown outcome", a.Role, a.ID))
		case pending(a) && !running:
			parts = append(parts, fmt.Sprintf("the %s Attempt %s is %s and no execution of this handle runs it (a crash left it)", a.Role, a.ID, a.State))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "; ") + "; the reconciliation of the Run is M3"
}

// stepCancel completes the cancellation when nothing runs any more: every worker and the job
// have delivered their last result, so every completion event is committed. It commits
// RunCancelled, or, when a cancelled execution ended with an unknown outcome, commits nothing
// and answers ErrNeedsReconciliation, and the driver goes on (and suspends the Run). The
// callers of Run.Cancel are answered with the result. It works for a handle that is closing,
// so that a cancellation that was asked for is not left half done by a Close that follows it,
// and for a handle that the driver does not drive.
func (l *loop) stepCancel() {
	c := l.cancel
	if c == nil || l.failed != nil || l.active > 0 {
		return
	}
	// The cancellation is over, whatever its result: it is cleared first, so that a storage
	// failure of the commit, which answers l.cancel's waiters in fail, does not answer the
	// same callers twice.
	l.cancel = nil
	var err error
	if why := l.unreconciled(); why != "" {
		err = fmt.Errorf("%w: %s", ErrNeedsReconciliation, why)
	} else {
		_, err = l.commit(domain.RunCancelled{Reason: domain.CancelReasonUserRequest}, nil)
	}
	if err == nil {
		l.poll = nil // the Run is terminal: nobody asks for a cancellation any more
	}
	for _, w := range c.waiters {
		w <- reply{err: err}
	}
}

// answerCancel answers the callers that wait for the cancellation with err and ends it. The
// handle has failed or is finishing.
func (l *loop) answerCancel(err error) {
	if l.cancel == nil {
		return
	}
	for _, w := range l.cancel.waiters {
		w <- reply{err: err}
	}
	l.cancel = nil
}

// checkCancelRequest asks the store whether another process requested the cancellation and
// starts it when one did. An error of the store is logged and changes nothing.
func (l *loop) checkCancelRequest() {
	if l.cancel != nil || l.failed != nil || l.closing {
		return
	}
	requested, err := l.store.CancelRequested()
	switch {
	case err != nil:
		l.eng.logger.Warn("the cancellation request could not be looked up", "run", l.id, "error", err)
	case requested:
		l.eng.logger.Info("a cancellation request was found", "run", l.id)
		l.beginCancel(nil)
	}
}

// armPoll starts the poll timer unless it is running: one timer chain per loop, from the first
// Execute on (Options.After, so a test with a fake clock controls it).
func (l *loop) armPoll() {
	if l.poll == nil {
		l.poll = l.eng.after(l.eng.pollInterval)
	}
}

// pollFired serves the poll timer: it looks for a cancellation request (nothing happens while a
// cancellation is under way already) and starts the poll again, unless the Run has ended or the
// handle is closing or has failed. The poll goes on while a cancellation is under way, because
// the cancellation can end refused (an execution ended Unknown) and the request stays; stepCancel
// ends the chain when RunCancelled is committed.
func (l *loop) pollFired() {
	l.poll = nil
	if l.closing || l.failed != nil || l.state.Run.State.Terminal() {
		return
	}
	l.checkCancelRequest()
	l.armPoll()
}

// Cancel asks for the cancellation of the Run id (SPEC §15, R-CLI-08) and reports what was
// done.
//
// When another process holds the Run (storage.ErrLocked: the engine that executes it, or a
// Cancel or Open that is under way), it cannot be reached through a handle: Cancel writes the
// request file into the Run directory (storage.RequestCancel, without taking the lock) and
// returns CancelRequested. The control loop of the process that holds the Run finds the
// file when it starts to drive the Run and then every Options.PollInterval, and cancels the
// Run as Run.Cancel does; the file is never removed. A request for a Run that nobody
// holds any more by the time it is found stays in the Run directory and is carried out by
// the next process that executes the Run.
//
// The holder may release the Run while the request is written: it may have ended, or it may
// have been closed, after the first attempt to open the Run failed. Then nobody would look at
// the file, and the caller would be told that a cancellation was requested for a Run that no
// process drives (the file would cancel it only at the next Execute, right after a resume).
// Cancel therefore opens the Run once more after it has written the request. If the lock is
// free by then it goes on as for a Run that nobody holds, with the same rules, and reports
// Cancelled; the request file stays where it is, as it always does. If the Run is still
// held, the holder's loop can find the file at its next poll, and Cancel reports
// CancelRequested. A holder that releases the Run after that second attempt leaves the file
// for the next Execute, which is the best that can be done without a lock.
//
// When nobody holds the Run, Cancel opens it (the Run lock, the journal and the manifest are
// checked and the snapshot is repaired, as Open does, and the runtime is never called),
// applies the rules of Run.Cancel, commits RunCancelled for a suspended or idle Run (no
// execution of the Run is running in a handle that was just opened, so there is nothing to
// wait for), closes the handle and returns Cancelled. It refuses with ErrNeedsReconciliation
// a Run that a crash left with an Attempt that is Scheduled, Running or Unknown, committing
// nothing (run-26), and with ErrTerminal a Run that is Completed or Cancelled, also when the
// holder finished it after the request was written. The errors of Open (storage.ErrRunNotFound,
// ErrIncompatible, ErrIncompleteRun and the others) are returned as they are. If the Run was
// cancelled and releasing it failed, Cancel returns Cancelled with the error of the release.
func (e *Engine) Cancel(ctx context.Context, id domain.RunID) (CancelOutcome, error) {
	return e.cancel(ctx, id, nil)
}

// cancel is Cancel with a seam for the tests. afterRequest, when it is not nil, is called once
// the request file has been written because another process held the Run, and before the Run is
// opened again: a test releases the holder there, which is the race that the second attempt
// closes.
func (e *Engine) cancel(ctx context.Context, id domain.RunID, afterRequest func()) (CancelOutcome, error) {
	run, _, err := e.Open(ctx, id, OpenParams{})
	if errors.Is(err, storage.ErrLocked) {
		if rerr := storage.RequestCancel(storage.RunDir(e.stateRoot, id), e.clock()); rerr != nil {
			return "", fmt.Errorf("the Run is held by another process and the cancellation request could not be written: %w", rerr)
		}
		if afterRequest != nil {
			afterRequest()
		}
		run, _, err = e.Open(ctx, id, OpenParams{})
		if errors.Is(err, storage.ErrLocked) {
			return CancelRequested, nil
		}
		if err != nil {
			return "", fmt.Errorf("the cancellation request was written, but the Run could not be opened again: %w", err)
		}
	}
	if err != nil {
		return "", err
	}
	cancelErr := run.Cancel(ctx)
	// Close even when ctx has ended: a handle that was opened must release the lock.
	closeCtx := context.WithoutCancel(ctx)
	closeErr := run.Close(closeCtx)
	switch {
	case cancelErr != nil:
		return "", errors.Join(cancelErr, closeErr)
	case closeErr != nil:
		return Cancelled, fmt.Errorf("the Run was cancelled, but releasing it failed: %w", closeErr)
	}
	return Cancelled, nil
}

// defaultPollInterval is the poll interval when Options.PollInterval is zero.
const defaultPollInterval = time.Second
