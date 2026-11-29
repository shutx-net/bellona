package engine

import (
	"context"
	"fmt"
	"sync"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
)

// AttemptSpec describes an Attempt for startAttempt. The workflow driver builds
// one for every Attempt it launches; no exported method takes one (R-WS-02).
type AttemptSpec struct {
	// Role is the role of the agent. The Planner and the Implementer have an output
	// contract; a spec for another role is refused (ErrNoOutputContract).
	Role domain.Role
	// PhaseID is the Phase of the current Plan Revision that the Attempt works
	// for. An Implementer Attempt moves the Phase from Ready to Running.
	PhaseID domain.PhaseID
	// Instructions is the text the agent receives for the Turn.
	Instructions string
	// Model and Effort are passed to the runtime. Empty means the setting of
	// agents.<role> in the frozen policy (for the effort, a fixed effort's
	// value), and when that sets none either, the host's default.
	Model  string
	Effort string
	// Workspace is the absolute directory that the agent works in: an absolute
	// path in clean form of an existing directory. It is required. The workflow
	// driver gives every role a Bellona-managed worktree (SPEC §13); the tests of
	// this package give a directory of their own.
	Workspace string
	// BaseCommit is the commit that the workspace of the Attempt starts from
	// (SPEC §8, §10.2 step 1). It is required: a valid domain.CommitID. The
	// engine records it in AttemptScheduled and in the Attempt binding. The
	// workflow driver fills it with the commit of the worktree that it created or
	// found for the Attempt.
	BaseCommit domain.CommitID
	// Input is the fixed input of the Attempt (R-CTX-02): the canonical bytes of
	// its input artifact, which the caller has validated and encoded
	// (artifact.PlannerInput, artifact.ImplementerInput). It is optional. When it
	// is set, the engine finalizes it at domain.AttemptInputPath in the same commit
	// as the launch intent, and AttemptScheduled refers to it in its Input member.
	// The engine stores the bytes as they are and reads them back from nowhere.
	Input []byte
}

// Run is the handle of an open Run. It holds the Run lock from Create or Open
// until Close, so at most one handle per Run exists across all processes. A
// Run holds no store and no state: every method sends a request to the control
// loop of the Run (see the package documentation) and waits for the answer, so
// the methods are safe for concurrent use and the loop stays the only writer.
type Run struct {
	id       domain.RunID
	requests chan<- request
	done     <-chan struct{}
	exit     *exitInfo
	stop     func() // makes the loop stop without waiting for workers
}

func newRun(l *loop) *Run {
	var once sync.Once
	return &Run{
		id:       l.id,
		requests: l.requests,
		done:     l.done,
		exit:     l.exit,
		stop:     func() { once.Do(func() { close(l.force) }) },
	}
}

// ID returns the Run ID.
func (r *Run) ID() domain.RunID { return r.id }

// call sends a request to the control loop and waits for its reply. When ctx
// ends after the request was accepted, the loop still carries it out: the
// caller learns only the context error, and State shows what happened.
func (r *Run) call(ctx context.Context, req request) (reply, error) {
	req.ctx = ctx
	req.reply = make(chan reply, 1)
	select {
	case r.requests <- req:
	case <-r.done:
		return reply{}, ErrClosed
	case <-ctx.Done():
		return reply{}, ctx.Err()
	}
	select {
	case rep := <-req.reply:
		return rep, rep.err
	case <-ctx.Done():
		return reply{}, ctx.Err()
	}
}

// State returns a copy of the projected state of the Run; changing the copy
// changes nothing. It fails with ErrClosed after Close and with an error
// wrapping ErrRunFailed after a storage failure.
func (r *Run) State(ctx context.Context) (projection.State, error) {
	rep, err := r.call(ctx, request{kind: reqState})
	if err != nil {
		return projection.State{}, err
	}
	return rep.state, nil
}

// startAttempt schedules and starts one Attempt and returns its ID. The workflow
// driver launches every Attempt through the control loop (loop.startAttempt), and
// the tests of this package use this method with a directory that they give. No
// exported method launches an Attempt, so that no caller can start an agent in a
// directory that Bellona did not create (R-WS-02, invariant 9).
//
// It builds the request for the runtime from frozen sources only: the model and
// effort of the spec, else of agents.<role> in the frozen policy; the role
// definition from its frozen copy, verified by its hash; the output schema of the
// role; the session ID, drawn before the launch where the runtime supports it, and
// fresh for every Attempt; the per-Turn caps from the limits in force, so that a
// policy amendment applies; the Turn and startup timeouts and the grace period
// from the policy; the customization scope from the manifest; whether the role may
// delegate, the variables and the arguments from agents.<role>.
//
// It then commits AttemptScheduled, which for an Implementer moves its Phase
// from Ready to Running, together with the Attempt binding, attempts/<id>/
// attempt.json, which names the runtime, the workspace, the base commit and the
// resolved model and effort, and with the input of the spec, attempts/<id>/
// input.json, when it has one. Only after that commit succeeded does it create the
// three logs of the Turn (stdout.log, stderr.log and events.jsonl in
// attempts/<id>/turns/0001) and start the execution in a worker goroutine. The
// execution's launch and result are committed later by the control loop:
// AttemptStarted, then one of AttemptFinished, AttemptFailed, AttemptTimedOut,
// AttemptCancelled or AttemptOutcomeUnknown, each with the Turn record (turn.json)
// and the usage that the host reported; AwaitAttempt waits for them. An execution
// whose start or wait failed is never retried. The classification of the result is
// described in the package documentation.
//
// The call is refused, and nothing is committed or launched, with ErrClosed
// after Close, with an error wrapping ErrRunFailed after a storage failure, with
// ErrNoOutputContract for a role that has no output contract, with ErrNoRuntime
// when the engine has no runtime, with ErrInvalidAttemptSpec for a workspace
// that is missing, relative, not in clean form or not a directory, for an input
// that is too large for an artifact and for a base commit that is missing or not a
// valid commit ID, with ErrRuntimeMismatch unless the manifest records the
// runtime that serves the role for it, with ErrLimitReached when the launch would
// exceed the Run time limit, the Phase time limit or the retry limit of the Phase
// (a Run whose time is used up may be moved to Blocked first), with an error from
// reading the frozen role definition, with an error that matches
// projection.ErrInvalidEvent when the binding or the event does not validate (for
// a model or effort that the binding cannot hold, or a Phase that does not exist),
// and with fsm.ErrIllegalTransition when AttemptScheduled is not allowed, for
// example for a Phase that is not Ready. The runtime is described the first time
// that an Attempt of the Run handle starts, unless Create already did.
//
// When a Turn log cannot be created after AttemptScheduled was committed, the
// call returns an error wrapping ErrRunFailed: the Run handle stops, the Attempt
// stays Scheduled, and nothing is launched. The Turn and startup timeouts bound
// a Turn in the runtime. A launched Attempt also gets a deadline from the
// remaining Phase and Run time, and is cancelled in stages when that time is
// used up (see the package documentation).
func (r *Run) startAttempt(ctx context.Context, spec AttemptSpec) (domain.AttemptID, error) {
	rep, err := r.call(ctx, request{kind: reqStart, spec: spec})
	if err != nil {
		return "", err
	}
	return rep.id, nil
}

// AwaitAttempt blocks until the Attempt is no longer Scheduled or Running and
// returns a copy of it. An Attempt in Unknown or WaitingForUser counts as no
// longer running: the caller sees its state. It returns ErrUnknownAttempt for
// an Attempt that the Run does not have, ErrClosed if the Run handle stops
// first, and an error wrapping ErrRunFailed if a storage failure stops it.
func (r *Run) AwaitAttempt(ctx context.Context, id domain.AttemptID) (projection.Attempt, error) {
	rep, err := r.call(ctx, request{kind: reqAwait, attempt: id})
	if err != nil {
		return projection.Attempt{}, err
	}
	return rep.attempt, nil
}

// Execute starts the workflow driver of the Run, or continues it, and waits until
// the Run is settled: terminal, suspended, or idle, which means that no Attempt
// and no job runs and the driver has nothing to do. It then returns a copy of the
// projected state (SPEC §6, §10; see driver.go). For a Run with a repository in
// Created, it prepares the Run (the integration ref and worktree, workspace setup
// and the baseline checks), runs the Planner Attempt in the integration worktree
// and validates its plan, and returns with the Run in Executing, every Phase
// Pending. It returns with the Run Blocked or RecoveryRequired, and the reason in
// its last suspension, when the preparation failed (no Attempt is scheduled), when
// the Planner Attempt failed, timed out or was cancelled, when the plan is invalid
// (no Implementer Attempt is ever scheduled), or when the outcome of the Planner is
// not known. A Run that is resumed without a change is blocked again (SPEC §6.3).
//
// The driver is part of the control loop and goes on after Execute returns: it
// follows every change of the Run until the handle is closed, so a Run that
// resumes to Created is prepared again without a second call. ctx bounds only the
// caller's wait: when it ends, Execute returns ctx.Err() and the loop goes on
// driving until Close. Cancelling the Run is a separate operation.
//
// It refuses a Run without a repository, or an engine without Git, with
// ErrNoRepository; a frozen policy that M1b cannot honour with ErrNotAvailable
// (checkAvailable); a closed handle with ErrClosed and a failed one with an error
// that wraps ErrRunFailed. An error of the driver itself, a commit that the
// reducer refused, is returned with the state, and a later call tries again.
func (r *Run) Execute(ctx context.Context) (projection.State, error) {
	rep, err := r.call(ctx, request{kind: reqExecute})
	return rep.state, err
}

// cancelAttempt asks the worker of a running Attempt to cancel its execution
// and returns once the loop has passed the request on; the cancellation itself
// goes on in the worker, so a caller waits with AwaitAttempt. The worker calls
// Execution.Cancel, which starts the staged stop without waiting for it, and the
// Attempt ends AttemptCancelled with the cancel cause requested in its Turn
// record, unless the process ended on its own first. It returns
// ErrUnknownAttempt for an Attempt that the Run does not have and
// ErrAttemptNotRunning for one whose execution this Run handle does not run: one
// that has ended, or one that a crash left uncertain. Cancelling twice is
// harmless. It is a hook of the tests of this package until the workflow driver
// needs it (no exported method lets a caller change a Run, invariant 9).
func (r *Run) cancelAttempt(ctx context.Context, id domain.AttemptID) error {
	_, err := r.call(ctx, request{kind: reqCancel, attempt: id})
	return err
}

// holdDriverAt makes the workflow driver take no step while the Run is in state,
// and an empty state lifts the hold. The driver stops there: Execute returns when
// nothing runs, the Run stays in state, and a later call with another state, or an
// empty one, lets the driver go on. It is a hook of the tests of this package, which
// pin the driver to the part of the workflow that they examine and stay valid when
// a later part of the driver is added; no exported method exposes it. The hold is a
// field of the control loop, not of the Run, so it ends with the handle. It returns
// an error for a state that is not a Run state.
func (r *Run) holdDriverAt(ctx context.Context, state domain.RunState) error {
	if state != "" && !state.Valid() {
		return fmt.Errorf("engine: %q is not a Run state", string(state))
	}
	_, err := r.call(ctx, request{kind: reqHold, hold: state})
	return err
}

// propose commits payload as the next event, with the artifacts that it needs,
// and returns the event as it was encoded and decoded. It is the commit path
// of the engine's own use and of the tests of this package; no exported
// method lets a caller commit an arbitrary event (invariant 9). A rejection
// returns the reducer's error and leaves the journal, the snapshot, the files
// and the state unchanged.
func (r *Run) propose(ctx context.Context, payload domain.Payload, files ...newFile) (domain.Event, error) {
	rep, err := r.call(ctx, request{kind: reqPropose, payload: payload, files: files})
	if err != nil {
		return domain.Event{}, err
	}
	return rep.event, nil
}

// Close stops the Run handle and releases the Run lock. It is idempotent. It
// stops accepting Execute and propose (ErrClosed), keeps committing
// the results of running Attempts until none is left or ctx is done, then stops
// the control loop, cancels the workers, and releases the lock. It writes nothing
// else, not even after a storage failure.
//
// A job that runs a command (Run preparation) is cancelled at once: its command is
// stopped in stages, Close waits for the job to report, and the result commits
// nothing, so the next Open and Execute do the work again. The Execute calls that
// wait return ErrClosed.
//
// When ctx ends first, Close stops the loop at once and returns ctx.Err(); the
// Attempts that had not finished stay Scheduled or Running in the journal and
// the next Open reports them as uncertain.
func (r *Run) Close(ctx context.Context) error {
	select {
	case r.requests <- request{kind: reqClose}:
	case <-r.done:
		return r.exit.err
	}
	select {
	case <-r.done:
		return r.exit.err
	case <-ctx.Done():
		r.stop()
		<-r.done
		return ctx.Err()
	}
}
