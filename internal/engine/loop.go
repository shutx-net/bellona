package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/manifest"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// newFile is an artifact that a commit finalizes before it appends its event.
type newFile struct {
	Path string // Run-relative
	Data []byte
}

// reqKind is the kind of a request to the control loop.
type reqKind int

const (
	reqState reqKind = iota + 1
	reqPropose
	reqStart
	reqAwait
	reqCancel
	reqCancelRun
	reqResume
	reqExecute
	reqHold
	reqClose
)

// request is a message from a Run handle to the control loop. The reply
// channel has room for one reply, so the loop never blocks on a caller.
type request struct {
	kind    reqKind
	ctx     context.Context
	reply   chan reply
	payload domain.Payload   // reqPropose
	files   []newFile        // reqPropose; reqStart: the evidence records of the workspace setup, which the commit of the launch intent finalizes and AttemptScheduled refers to
	spec    AttemptSpec      // reqStart
	attempt domain.AttemptID // reqAwait, reqCancel
	hold    domain.RunState  // reqHold
}

// reply is the answer to a request.
type reply struct {
	state   projection.State // reqState
	event   domain.Event     // reqPropose
	id      domain.AttemptID // reqStart
	attempt projection.Attempt
	err     error
}

// waiter is a pending AwaitAttempt.
type waiter struct {
	id    domain.AttemptID
	reply chan reply
}

// exitInfo carries the result of stopping the loop to the Run handles. The
// loop sets it before it closes the done channel.
type exitInfo struct{ err error }

// loop is the control loop of one open Run. Its goroutine is the only code that
// calls Store methods or touches the projected state, the waiters, the count of
// running workers and the flags below (invariants 9 and 14).
type loop struct {
	eng      *Engine
	id       domain.RunID
	store    *storage.Store
	state    projection.State
	manifest manifest.Manifest // the frozen manifest of the Run, read only
	policy   config.Config     // the frozen policy of the Run (policy.json), read only

	requests chan request
	results  chan workerResult
	jobs     chan jobResult // the results of the job on the command lane
	force    chan struct{}  // closed to stop at once, without waiting for workers
	done     chan struct{}  // closed when the loop has stopped
	exit     *exitInfo

	workCtx    context.Context // parent of every worker context; lives as long as the loop
	cancelWork context.CancelFunc

	active  int   // workers and jobs that have not delivered their last result
	closing bool  // Close was requested: no new work, wait for the workers and the job
	failed  error // a storage failure stopped the Run handle (fail-stop)
	waiters []waiter

	// job is the job on the command lane, nil when the lane is free; it counts in
	// active. driving is set by the first Execute and stays set: from then on the
	// workflow driver follows every change of the Run (see driver.go). executing
	// holds the Execute calls that wait for the Run to settle, and driveErr is why
	// the driver stopped on a commit that was rejected.
	job       *laneJob
	driving   bool
	executing []chan reply
	driveErr  error
	// holdAt, when set, is a Run state in which the driver takes no step: it
	// stops there and Execute returns. It is set by holdDriverAt and exists for
	// the tests of this package, which pin the driver to the part of the workflow
	// that they examine; nothing in the engine sets it.
	holdAt domain.RunState
	// sched is what the scheduler keeps that the projected state does not hold: the
	// Phase that the job on the command lane prepares, the Phases whose launch a
	// limit refused, and a missing environment that stops the dispatch (driver.go).
	// None of it is needed to replay the journal.
	sched scheduling
	// cancel is the cancellation that is under way, nil when there is none; poll is
	// the timer that asks, every Options.PollInterval, whether another process
	// requested one (nil until the first Execute); cancelRefused is the last reason
	// that a request found by the poll was refused for, so that it is logged once
	// (cancel.go).
	cancel        *cancellation
	poll          <-chan time.Time
	cancelRefused string

	desc    agent.Description // what the runtime reported about itself
	hasDesc bool              // desc is set
	// plan is the Planner-only runtime of a Run with a hand-written plan. Create
	// hands it over; after Open the loop builds it at the first launch of the
	// Planner. nil until then, and for a Run without a plan.
	plan *planServing

	// workers has the data of every Attempt whose worker has not delivered its
	// last result, by Attempt ID. Only the loop reads or writes it.
	workers map[domain.AttemptID]*attemptWork
	// roleDefs caches the role definitions that were read from their frozen
	// copies and verified by their hashes, by role.
	roleDefs map[domain.Role][]byte
}

// attemptWork is what the control loop keeps for the worker of one Attempt
// until that worker's last result arrives: the channel that asks it to cancel
// and what is needed to build the Turn record from its result.
type attemptWork struct {
	cancel    chan struct{} // closed to ask the worker to cancel the execution
	cancelled bool          // cancel is closed
	runtime   string        // the name of the runtime that serves the Attempt
	session   domain.SessionID
	// request is what is known about the request before the launch. The
	// environment, the removed tools and the caps come from the Launch that the
	// runtime reports and are filled when the Turn record is built.
	request  artifact.TurnRequest
	limits   domain.Limits // the per-Turn caps that the request carried
	timeouts agent.Timeouts
}

// planServing is the Planner-only runtime of a Run with a hand-written plan, with
// what it described.
type planServing struct {
	rt   agent.Runtime
	desc agent.Description
}

// startRun starts the control loop of a Run that owns store, with state as the
// state that the journal produces, m as the manifest and policy as the
// configuration that the Run froze (policy.json). It returns the handle. desc is
// the description that Create already obtained from the runtime, so that a
// created Run describes the runtime once; it is nil for a Run that Open resumes,
// which describes the runtime at its first launch of an Attempt. A Run that Open resumes
// builds the plan runtime of a hand-written plan at the first launch of the
// Planner (runtimeFor).
func (e *Engine) startRun(id domain.RunID, store *storage.Store, state projection.State, m manifest.Manifest, policy config.Config, desc *agent.Description) *Run {
	return e.startRunWithPlan(id, store, state, m, policy, desc, nil)
}

// startRunWithPlan is startRun for a Run whose Create has built the plan runtime
// from the frozen plan already: plan is that runtime, so that the created handle
// does not build it twice. It is nil for a Run without a plan.
func (e *Engine) startRunWithPlan(id domain.RunID, store *storage.Store, state projection.State, m manifest.Manifest, policy config.Config, desc *agent.Description, plan *planServing) *Run {
	workCtx, cancel := context.WithCancel(context.Background())
	l := &loop{
		eng:        e,
		id:         id,
		store:      store,
		state:      state,
		manifest:   m,
		policy:     policy,
		workers:    make(map[domain.AttemptID]*attemptWork),
		roleDefs:   make(map[domain.Role][]byte),
		requests:   make(chan request),
		results:    make(chan workerResult),
		jobs:       make(chan jobResult),
		force:      make(chan struct{}),
		done:       make(chan struct{}),
		exit:       &exitInfo{},
		workCtx:    workCtx,
		cancelWork: cancel,
		plan:       plan,
	}
	if desc != nil {
		l.desc, l.hasDesc = *desc, true
	}
	go l.run()
	return newRun(l)
}

// run is the loop. It serves requests, worker results, job results and the poll
// timer one at a time until a Close finds no worker and no job left (or the Run
// failed), or a forced stop arrives. After each of them a cancellation that is under
// way is completed when nothing runs any more (stepCancel), and, when Execute has
// started the workflow driver, the driver takes what steps the change allows
// (advance).
func (l *loop) run() {
	for {
		select {
		case req := <-l.requests:
			l.handle(req)
		case res := <-l.results:
			l.handleResult(res)
		case res := <-l.jobs:
			l.handleJob(res)
		case <-l.poll:
			l.pollFired()
		case <-l.force:
			l.finish()
			return
		}
		l.stepCancel()
		if l.driving {
			l.advance()
		}
		if l.closing && (l.active == 0 || l.failed != nil) {
			l.finish()
			return
		}
	}
}

// finish stops the loop: it cancels the workers and the job, releases the Run
// lock, which writes nothing, and answers everyone who still waits.
func (l *loop) finish() {
	l.cancelWork()
	err := l.store.Close()
	if err != nil {
		l.eng.logger.Error("releasing the Run failed", "run", l.id, "error", err)
	}
	waitErr := ErrClosed
	if l.failed != nil {
		waitErr = l.failedErr()
	}
	for _, w := range l.waiters {
		w.reply <- reply{err: waitErr}
	}
	l.waiters = nil
	for _, w := range l.executing {
		w <- reply{err: waitErr}
	}
	l.executing = nil
	l.answerCancel(waitErr)
	l.exit.err = err
	close(l.done)
}

// failedErr is the error of every call after a storage failure.
func (l *loop) failedErr() error { return fmt.Errorf("%w: %w", ErrRunFailed, l.failed) }

// fail stops the Run handle after a storage failure (fail-stop): the files stay
// as the failure left them, every later request gets ErrRunFailed, the workers
// are cancelled and their results are dropped. It returns the error that the
// failed call reports.
func (l *loop) fail(what string, cause error) error {
	if l.failed == nil {
		l.failed = fmt.Errorf("%s: %w", what, cause)
		l.cancelWork()
		l.eng.logger.Error("the Run handle stopped after a storage failure", "run", l.id, "error", l.failed)
		for _, w := range l.waiters {
			w.reply <- reply{err: l.failedErr()}
		}
		l.waiters = nil
		for _, w := range l.executing {
			w <- reply{err: l.failedErr()}
		}
		l.executing = nil
		l.answerCancel(l.failedErr())
	}
	return l.failedErr()
}

// handle serves one request.
func (l *loop) handle(req request) {
	if req.kind == reqClose {
		l.closing = true
		// A job that is running is stopped in stages and its result commits nothing
		// (handleJob); the Attempts that run are given the time to end.
		l.cancelJob()
		return
	}
	if err := req.ctx.Err(); err != nil {
		req.reply <- reply{err: err}
		return
	}
	switch req.kind {
	case reqState:
		if l.failed != nil {
			req.reply <- reply{err: l.failedErr()}
			return
		}
		req.reply <- reply{state: l.state.Clone()}
	case reqPropose:
		if l.failed == nil && l.closing {
			req.reply <- reply{err: ErrClosed}
			return
		}
		ev, err := l.commit(req.payload, req.files)
		req.reply <- reply{event: ev, err: err}
	case reqStart:
		req.reply <- l.startAttempt(req)
	case reqAwait:
		l.await(req)
	case reqCancel:
		req.reply <- reply{err: l.cancelAttempt(req.attempt)}
	case reqCancelRun:
		l.beginCancel(req.reply)
	case reqResume:
		req.reply <- reply{err: l.resume()}
	case reqExecute:
		l.execute(req)
	case reqHold:
		l.holdAt = req.hold
		req.reply <- reply{}
	}
}

// commit is the one path by which an event enters the journal. It proposes
// payload as the next event of the Run, with the files that the payload's
// artifact references need:
//
//  1. fail if the Run handle stopped;
//  2. build the event with the next sequence number and the clock time;
//  3. encode it and decode the record again, so that what the reducer applies
//     is exactly what the journal will hold;
//  4. apply it to the state: a rejection returns the reducer's error and
//     nothing has been written;
//  5. check, before any write, that every artifact reference of the payload is
//     one of the files or an artifact that an earlier event registered;
//  6. finalize the files;
//  7. append and sync the event;
//  8. adopt the new state;
//  9. replace the snapshot;
//  10. log the event at Info level with the Run ID, the sequence number and the
//     type, and answer the waiters.
//
// A storage error in steps 6 to 9 stops the Run handle.
func (l *loop) commit(payload domain.Payload, files []newFile) (domain.Event, error) {
	if l.failed != nil {
		return domain.Event{}, l.failedErr()
	}
	if payload == nil || reflect.TypeOf(payload).Kind() == reflect.Pointer {
		return domain.Event{}, fmt.Errorf("%w: a payload is a non-nil value, not %T", projection.ErrInvalidEvent, payload)
	}
	ev := domain.Event{
		SchemaVersion: domain.EventSchemaVersion,
		Seq:           l.state.LastSeq + 1,
		Type:          payload.EventType(),
		RunID:         l.id,
		Time:          l.eng.clock().UTC().Round(0),
		Payload:       payload,
	}
	// An event that does not even encode is an invalid event like one that the
	// reducer refuses, so both classes of rejection match projection.ErrInvalidEvent.
	record, err := domain.EncodeEvent(ev)
	if err != nil {
		return domain.Event{}, fmt.Errorf("%w: %w", projection.ErrInvalidEvent, err)
	}
	applied, err := domain.DecodeEvent(record)
	if err != nil {
		return domain.Event{}, fmt.Errorf("%w: %w", projection.ErrInvalidEvent, err)
	}
	next, err := projection.Apply(l.state, applied)
	if err != nil {
		return domain.Event{}, err
	}
	planned, err := l.checkFiles(applied, files)
	if err != nil {
		return domain.Event{}, err
	}
	for i, f := range files {
		ref, err := l.store.WriteArtifact(f.Path, f.Data)
		if err != nil {
			return domain.Event{}, l.fail("finalize "+f.Path, err)
		}
		if ref != planned[i] {
			return domain.Event{}, l.fail("finalize "+f.Path, errors.New("the stored reference differs from the computed one"))
		}
	}
	if err := l.store.AppendEvent(record); err != nil {
		return domain.Event{}, l.fail(fmt.Sprintf("append %s (seq %d)", ev.Type, ev.Seq), err)
	}
	l.state = next
	l.pruneKept()
	snapshot, err := projection.EncodeSnapshot(next)
	if err != nil {
		return applied, l.fail("encode the snapshot", err)
	}
	if err := l.store.WriteSnapshot(snapshot); err != nil {
		return applied, l.fail(fmt.Sprintf("update the snapshot after %s (seq %d)", ev.Type, ev.Seq), err)
	}
	l.eng.logger.Info("event committed", "run", l.id, "seq", ev.Seq, "type", string(ev.Type))
	l.resolveWaiters()
	return applied, nil
}

// checkFiles validates the files of a commit before anything is written and
// returns their references. Every artifact reference of the applied event must
// be the reference of one of the files or of an artifact that an earlier event
// registered. A file that the payload does not refer to directly is allowed,
// because some files are referenced through another artifact: the role
// definitions through manifest.json, which Open verifies transitively.
func (l *loop) checkFiles(applied domain.Event, files []newFile) ([]domain.ArtifactRef, error) {
	registered := make(map[domain.ArtifactRef]bool, len(l.state.Artifacts))
	byPath := make(map[string]domain.ArtifactRef, len(l.state.Artifacts))
	for _, a := range l.state.Artifacts {
		registered[a] = true
		byPath[a.Path] = a
	}
	planned := make([]domain.ArtifactRef, len(files))
	provided := make(map[domain.ArtifactRef]bool, len(files))
	seen := make(map[string]bool, len(files))
	for i, f := range files {
		ref, err := domain.NewArtifactRef(f.Path, f.Data)
		switch {
		case err != nil:
			return nil, fmt.Errorf("%w: file %q: %w", projection.ErrInvalidEvent, f.Path, err)
		case domain.IsReservedPath(f.Path):
			return nil, fmt.Errorf("%w: file %q: %w", projection.ErrInvalidEvent, f.Path, storage.ErrReservedPath)
		case int64(len(f.Data)) > storage.DefaultMaxArtifactSize:
			return nil, fmt.Errorf("%w: file %q: %w", projection.ErrInvalidEvent, f.Path, storage.ErrArtifactTooLarge)
		case seen[f.Path]:
			return nil, fmt.Errorf("%w: file %q is listed twice", projection.ErrInvalidEvent, f.Path)
		}
		seen[f.Path] = true
		if known, ok := byPath[f.Path]; ok && known != ref {
			return nil, fmt.Errorf("%w: file %q differs from the artifact registered at that path", ErrArtifactRefMismatch, f.Path)
		}
		planned[i] = ref
		provided[ref] = true
	}
	for _, ref := range applied.Payload.ArtifactRefs() {
		if !provided[ref] && !registered[ref] {
			return nil, fmt.Errorf("%w: %s (size %d, sha256 %s)", ErrArtifactRefMismatch, ref.Path, ref.Size, ref.SHA256)
		}
	}
	return planned, nil
}

// resolveWaiters answers the AwaitAttempt requests whose Attempt is no longer
// Scheduled or Running.
func (l *loop) resolveWaiters() {
	kept := l.waiters[:0]
	for _, w := range l.waiters {
		a, ok := l.state.Attempt(w.id)
		if ok && pending(a) {
			kept = append(kept, w)
			continue
		}
		w.reply <- reply{attempt: a}
	}
	clear(l.waiters[len(kept):])
	l.waiters = kept
}

// pending reports whether the Attempt is Scheduled or Running, so that its
// worker still owes a result.
func pending(a projection.Attempt) bool {
	return a.State == domain.AttemptStateScheduled || a.State == domain.AttemptStateRunning
}

// await serves an AwaitAttempt request.
func (l *loop) await(req request) {
	if l.failed != nil {
		req.reply <- reply{err: l.failedErr()}
		return
	}
	a, ok := l.state.Attempt(req.attempt)
	switch {
	case !ok:
		req.reply <- reply{err: fmt.Errorf("%w: %s", ErrUnknownAttempt, req.attempt)}
	case !pending(a):
		req.reply <- reply{attempt: a}
	default:
		l.waiters = append(l.waiters, waiter{id: req.attempt, reply: req.reply})
	}
}

// turnNumber is the number of the only Turn of an Attempt in M1a. The
// continuation of a Turn, with a new process for the same session, arrives with
// M2.
const turnNumber = 1

// maxWorkspaceBytes is the longest workspace path that the Attempt binding and
// the Turn record hold.
const maxWorkspaceBytes = 4096

// startAttempt serves a request to launch an Attempt (the driver's and, in the
// tests, Run.startAttempt's), in this order:
//
//  1. the guards: the handle is open and has not failed, the role has an output
//     contract, the engine has a runtime (unless the plan runtime serves the
//     role);
//  2. the workspace is an absolute, clean path of an existing directory, the
//     input, when there is one, fits an artifact, and the base commit is a valid
//     commit ID (ErrInvalidAttemptSpec);
//  3. the runtime that serves the role is found and described, the first time (a
//     created Run already has the descriptions), and the manifest records this
//     runtime for the role (runtimeFor, ErrRuntimeMismatch);
//  4. the limits are checked (limitsFor): an exhausted Run time, Phase time or
//     retry limit refuses the launch (ErrLimitReached), and otherwise the
//     deadline of the Attempt is computed;
//  5. the frozen role definition is read and verified by its hash;
//  6. the Attempt ID and, where the runtime assigns it, the session ID are drawn;
//  7. the Attempt binding and the request are built from frozen sources only;
//  8. AttemptScheduled, the binding file, the input file, when the spec has an
//     input, and the files of the request (the driver's evidence of the workspace
//     setup that ran before the launch, which AttemptScheduled refers to in its
//     Evidence member) are committed: nothing is launched before the intent is
//     durable;
//  9. the three Turn logs are created, and a failure stops the Run handle;
//  10. the data of the worker is registered and the deadline timer is started;
//  11. the worker starts.
//
// Every refusal before step 8 leaves the Run directory, the journal and the state
// as they were, with one exception: a refusal for the Run time limit also suspends
// the Run when the Run has no Attempt left (checkRunTime).
func (l *loop) startAttempt(req request) reply {
	spec := req.spec
	switch {
	case l.failed != nil:
		return reply{err: l.failedErr()}
	case l.closing:
		return reply{err: ErrClosed}
	case l.cancel != nil:
		return reply{err: ErrCancelling}
	}
	contract, ok := contractFor(spec.Role)
	if !ok {
		return reply{err: fmt.Errorf("%w: %q", ErrNoOutputContract, string(spec.Role))}
	}
	if l.eng.runtime == nil && !l.servesPlan(spec.Role) {
		return reply{err: ErrNoRuntime}
	}
	if err := checkWorkspace(spec.Workspace); err != nil {
		return reply{err: err}
	}
	if int64(len(spec.Input)) > storage.DefaultMaxArtifactSize {
		return reply{err: fmt.Errorf("%w: the input has %d bytes, the limit is %d", ErrInvalidAttemptSpec, len(spec.Input), storage.DefaultMaxArtifactSize)}
	}
	if err := spec.BaseCommit.Validate(); err != nil {
		return reply{err: fmt.Errorf("%w: the base commit: %w", ErrInvalidAttemptSpec, err)}
	}
	// The runtime must be the one that the Run recorded for the role. Nothing is
	// drawn or committed before this agreement is checked.
	rt, desc, record, err := l.runtimeFor(req.ctx, spec.Role)
	if err != nil {
		return reply{err: err}
	}
	timeouts, err := l.policy.TimeLimits()
	if err != nil {
		return reply{err: fmt.Errorf("%w: %s: %w", ErrInconsistentRun, domain.PolicyPath, err)}
	}
	// The limits of the Run are checked before anything is drawn or committed. The
	// time is read once, so the Run, Phase and retry checks agree.
	now := l.eng.clock()
	cut, err := l.limitsFor(spec, timeouts, now)
	if err != nil {
		if r, ok := errors.AsType[*limitRefusal](err); ok && r.runTime {
			// The refusal may be the moment that the Run has to stop: it blocks the
			// Run when nothing runs any more.
			l.checkRunTime(now)
		}
		return reply{err: err}
	}
	definition, err := l.roleDefinition(spec.Role)
	if err != nil {
		return reply{err: err}
	}
	id, err := domain.NewAttemptID(l.eng.rand)
	if err != nil {
		return reply{err: fmt.Errorf("engine: draw an Attempt ID: %w", err)}
	}
	var session domain.SessionID
	if desc.Capabilities.SessionIDBeforeLaunch {
		if session, err = domain.NewSessionID(l.eng.rand); err != nil {
			return reply{err: fmt.Errorf("engine: draw a session ID: %w", err)}
		}
	}
	scheduled := domain.AttemptScheduled{AttemptID: id, Role: spec.Role, PhaseID: spec.PhaseID, SessionID: session, BaseCommit: spec.BaseCommit}
	if spec.Role.PhaseBound() {
		scheduled.Revision = l.state.Run.PlanRevision
	}

	// The request is built from the frozen policy, the manifest and the limits in
	// force. The settings of the role come from the policy; the spec overrides the
	// model and the effort.
	settings := l.policy.Agents.Role(spec.Role) // nil when the policy sets nothing for the role
	model, effort := spec.Model, spec.Effort
	var env, args []string
	if settings != nil {
		if model == "" {
			model = settings.Model
		}
		// A fixed effort has a value and an adaptive one has none (config.Validate).
		if effort == "" && settings.Effort != nil {
			effort = settings.Effort.Value
		}
		env, args = slices.Clone(settings.Env), slices.Clone(settings.Args)
	}
	caps := l.state.Limits // a policy amendment applies to the next Attempt
	areq := agent.Request{
		Role:           spec.Role,
		Model:          model,
		Effort:         effort,
		RoleDefinition: slices.Clone(definition),
		Instructions:   spec.Instructions,
		Workspace:      spec.Workspace,
		OutputSchema:   contract.schema,
		SessionID:      session,
		Limits:         agent.TurnLimits{MaxAgentSteps: caps.MaxAgentSteps, MaxTurnCostUSD: caps.MaxTurnCostUSD},
		Timeouts:       agent.Timeouts{Turn: timeouts.Turn, Startup: timeouts.Startup, Grace: timeouts.Grace},
		Customization:  record.HostCustomization,
		MayDelegate:    mayDelegate(spec.Role, settings),
		Env:            env,
		ExtraArgs:      args,
	}

	// The Attempt binding is finalized in the same commit as the launch intent,
	// before the event (SPEC §8, R-PER-09, R-REC-01). It is built from the same
	// values as the event, so the two cannot disagree. A binding that does not
	// validate is a rejected proposal like an event that does not validate: the
	// error matches projection.ErrInvalidEvent, and nothing was committed.
	binding, err := l.attemptBinding(scheduled, bindingValues{
		runtime: desc.Name, model: model, effort: effort, workspace: spec.Workspace, baseCommit: spec.BaseCommit,
	})
	if err != nil {
		return reply{err: err}
	}
	scheduled.Binding = binding.ref
	intent := append([]newFile{binding.file}, req.files...)
	for _, f := range req.files {
		// The evidence of the setup is finalized with the launch intent, and the event
		// refers to it: a file that no event refers to is no artifact (SPEC §12.2).
		scheduled.Evidence = append(scheduled.Evidence, refOfFile(f))
	}
	if len(spec.Input) > 0 {
		// The fixed input of the Attempt (R-CTX-02) is finalized in the same commit as
		// the launch intent, and AttemptScheduled refers to it.
		input := newFile{Path: domain.AttemptInputPath(id), Data: slices.Clone(spec.Input)}
		ref, err := domain.NewArtifactRef(input.Path, input.Data)
		if err != nil {
			return reply{err: fmt.Errorf("%w: the Attempt input: %w", projection.ErrInvalidEvent, err)}
		}
		scheduled.Input = ref
		intent = append(intent, input)
	}
	if _, err := l.commit(scheduled, intent); err != nil {
		return reply{err: err}
	}

	// The launch intent is durable. The logs come next, and a failure to create
	// one stops the handle: the Attempt stays Scheduled, nothing is launched, and
	// the next Open reports the Attempt as uncertain.
	logs, err := l.createLogs(id)
	if err != nil {
		return reply{err: l.fail("create the Turn logs of "+string(id), err)}
	}
	areq.Stdout, areq.Stderr = logs.stdout, logs.stderr
	cancel := make(chan struct{})
	l.workers[id] = &attemptWork{
		cancel:  cancel,
		runtime: desc.Name,
		session: session,
		request: artifact.TurnRequest{
			Model:          model,
			Effort:         effort,
			Workspace:      spec.Workspace,
			Customization:  record.HostCustomization,
			TurnTimeout:    durationText(timeouts.Turn),
			StartupTimeout: durationText(timeouts.Startup),
			GracePeriod:    durationText(timeouts.Grace),
		},
		limits:   caps,
		timeouts: areq.Timeouts,
	}
	l.active++
	params := workerParams{
		runID: l.id, attemptID: id, sessionID: session, turn: turnNumber, request: areq,
		stdout: logs.stdout, stderr: logs.stderr, events: logs.events, cancel: cancel,
	}
	// The deadline timer starts only now that the launch cannot be refused or fail
	// any more, so a refusal leaves no timer behind.
	if cut.cause != "" {
		params.deadline, params.deadlineCause = l.eng.after(cut.remaining), cut.cause
	}
	go runAttempt(l.workCtx, rt, params, l.results, l.done)
	return reply{id: id}
}

// limitRefusal is the error of a launch that a limit refuses. It matches
// ErrLimitReached and says which limit it is in its message. runTime marks the
// refusal for the Run time limit, because that refusal can block the Run.
type limitRefusal struct {
	msg     string
	runTime bool
}

func (e *limitRefusal) Error() string { return ErrLimitReached.Error() + ": " + e.msg }

func (e *limitRefusal) Unwrap() error { return ErrLimitReached }

// launchCut is the deadline of an Attempt that is about to start: the time that
// remains until the smallest time limit that applies to it is used up, and which
// limit it is. cause is empty when no time limit applies.
type launchCut struct {
	remaining time.Duration
	cause     artifact.CancelCause
}

// runTimeLimit returns the Run time limit of the projected limits, execution.timeout
// with the policy amendments applied, and 0 when the Run has none.
func runTimeLimit(limits domain.Limits) (time.Duration, error) {
	if limits.Timeout == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(limits.Timeout)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%w: the projected Run time limit %q is not a positive duration", ErrInconsistentRun, limits.Timeout)
	}
	return d, nil
}

// limitsFor checks, before a launch, the limits of the Run that bound an Attempt of
// spec, at the time now, and computes the deadline of the Attempt (R-FSM-06,
// R-BUD-01, R-PROC-02, R-PROC-03).
//
// The checks, in this order, refuse the launch with a *limitRefusal, which matches
// ErrLimitReached and names the limit; the first is marked as the Run time refusal.
// A limit is exhausted when the time used reaches it, or when the Attempts used
// reach it:
//
//  1. the Run time: State.RunActiveTime against the Run limit of the projected
//     limits, so that an amendment applies;
//  2. the Phase time, for an Attempt that works for a Phase: State.PhaseActiveTime
//     against execution.phaseTimeout of the frozen policy, which no amendment
//     changes;
//  3. for an Implementer, the retries: State.PhaseAttemptCount against 1 plus
//     maxPhaseRetries of the projected limits.
//
// Otherwise the deadline is the smaller of the remaining Run time and the
// remaining Phase time, with the Run limit named on a tie, measured at now. The
// active time is a union of intervals, so the remaining Run time shrinks at
// wall-clock rate however many Attempts run: Attempts that run in parallel get
// deadlines that fall together and do not shorten one another. An Attempt that a
// crash left Running is charged at most the Turn timeout of the policy.
//
// The deadline and the charge agree by construction: the projection charges an
// Attempt from the commit of its launch intent (AttemptScheduled), which follows
// now, and startAttempt arms the timer only after that commit. When the deadline
// cuts the Attempt, its charged interval, from ScheduledAt to the recorded end, is
// therefore at least the remaining time, so the used time is at or above the limit
// afterwards, however long the launch took.
func (l *loop) limitsFor(spec AttemptSpec, tl config.TimeLimits, now time.Time) (launchCut, error) {
	phase := spec.PhaseID
	if !spec.Role.PhaseBound() {
		phase = "" // the Run time is the only time limit of a role that works for no Phase
	}
	cut, err := l.timeCut(phase, tl, now)
	if err != nil {
		return launchCut{}, err
	}
	if phase != "" && spec.Role == domain.RoleImplementer {
		revision := l.state.Run.PlanRevision
		attempts := l.state.PhaseAttemptCount(revision, spec.PhaseID, spec.Role)
		if allowed := 1 + l.state.Limits.MaxPhaseRetries; attempts >= allowed {
			return launchCut{}, &limitRefusal{msg: fmt.Sprintf(
				"the retry limit is reached for %s: %d Implementer Attempts, maxPhaseRetries %d allows %d",
				spec.PhaseID, attempts, l.state.Limits.MaxPhaseRetries, allowed)}
		}
	}
	return cut, nil
}

// timeCut is the time part of limitsFor, for any work of the Run or of one Phase of
// the current Plan Revision, an agent's Attempt or the verification of a candidate:
// the checks 1 and 2 of limitsFor and the deadline that follows from them, measured at
// now. phase is empty for work that belongs to no Phase, which only the Run time
// bounds. It refuses with a *limitRefusal when the Run time or the Phase time is used
// up, and otherwise returns the smaller of the remaining times, with the Run limit
// named on a tie; cause is empty when no time limit applies.
func (l *loop) timeCut(phase domain.PhaseID, tl config.TimeLimits, now time.Time) (launchCut, error) {
	runLimit, err := runTimeLimit(l.state.Limits)
	if err != nil {
		return launchCut{}, err
	}
	var cut launchCut
	if runLimit > 0 {
		used := l.state.RunActiveTime(now, tl.Turn)
		if used >= runLimit {
			return launchCut{}, &limitRefusal{
				msg:     fmt.Sprintf("the Run time limit of %s is reached (%s used)", runLimit, used),
				runTime: true,
			}
		}
		cut = launchCut{remaining: runLimit - used, cause: artifact.CancelCauseRunTimeLimit}
	}
	if phase == "" || tl.Phase <= 0 {
		return cut, nil
	}
	used := l.state.PhaseActiveTime(l.state.Run.PlanRevision, phase, now, tl.Turn)
	if used >= tl.Phase {
		return launchCut{}, &limitRefusal{
			msg: fmt.Sprintf("the Phase time limit of %s is reached for %s (%s used)", tl.Phase, phase, used),
		}
	}
	if remaining := tl.Phase - used; cut.cause == "" || remaining < cut.remaining {
		cut = launchCut{remaining: remaining, cause: artifact.CancelCausePhaseTimeLimit}
	}
	return cut, nil
}

// checkRunTime blocks the Run when its time limit is used up (SPEC §6.3, row
// run-22): it commits RunSuspended to Blocked with the reason limit_reached, the
// current state as the resume state and a detail that names the limit. It does so
// only when
//
//   - the Run handle has not failed, and the Run is neither suspended nor terminal;
//   - the Run has a time limit and RunActiveTime at now has reached it;
//   - no worker of this handle is running, and the projected state has no Attempt
//     in Scheduled, Running or Unknown. A Blocked Run has no agent process, and an
//     Attempt of uncertain outcome (for example one that a crash left Running) may
//     still have one: the reconciliation of M3 decides such a Run, so the Run is
//     not blocked here.
//
// The suspension refers to the evidence of a workspace setup whose launch did not happen, as
// far as the event holds it (attachKept): the refusal of a launch for this limit can be what
// ends it. A rejected commit is logged by record. Nothing else changes the Run or a Phase:
// the Phase and retry limits only refuse launches.
func (l *loop) checkRunTime(now time.Time) {
	if l.failed != nil || l.active > 0 {
		return
	}
	from := l.state.Run.State
	if from.Suspended() || from.Terminal() {
		return
	}
	limit, err := runTimeLimit(l.state.Limits)
	if err != nil {
		l.eng.logger.Error("the Run time limit cannot be checked", "run", l.id, "error", err)
		return
	}
	if limit == 0 || len(l.state.UncertainAttempts()) > 0 {
		return
	}
	timeouts, err := l.policy.TimeLimits()
	if err != nil {
		l.eng.logger.Error("the Run time limit cannot be checked", "run", l.id, "error", err)
		return
	}
	if l.state.RunActiveTime(now, timeouts.Turn) < limit {
		return
	}
	p, files := l.attachKept(domain.RunSuspended{
		To:          domain.RunStateBlocked,
		Reason:      domain.SuspendReasonLimitReached,
		ResumeState: from,
		Detail:      fmt.Sprintf("the Run time limit of %s is reached", limit),
	}, nil)
	l.record(p, files...)
}

// mayDelegate reports whether a role may start host subagents: only the Planner
// and the Evaluator may, and only with agents.<role>.subagents set to readOnly
// (SPEC §11.1). Configuration validation rejects readOnly for the other roles;
// the check says so again. settings is nil when the policy sets nothing for the
// role.
func mayDelegate(role domain.Role, settings *config.Agent) bool {
	return settings != nil && settings.Subagents == agent.SubagentsReadOnly &&
		(role == domain.RolePlanner || role == domain.RoleEvaluator)
}

// checkWorkspace checks that ws is an absolute path in clean form of an existing
// directory. Every refusal matches ErrInvalidAttemptSpec; a directory that does
// not exist or cannot be examined also matches the operating-system error.
func checkWorkspace(ws string) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: the workspace %s", ErrInvalidAttemptSpec, fmt.Sprintf(format, args...))
	}
	switch {
	case ws == "":
		return fmt.Errorf("%w: the workspace is required", ErrInvalidAttemptSpec)
	case !utf8.ValidString(ws):
		return bad("is not valid UTF-8")
	case len(ws) > maxWorkspaceBytes:
		return bad("has %d bytes, the limit is %d", len(ws), maxWorkspaceBytes)
	case !filepath.IsAbs(ws):
		return bad("%q is not an absolute path", ws)
	case filepath.Clean(ws) != ws:
		return bad("%q is not in clean form", ws)
	}
	fi, err := os.Stat(ws)
	switch {
	case err != nil:
		return fmt.Errorf("%w: the workspace cannot be used: %w", ErrInvalidAttemptSpec, err)
	case !fi.IsDir():
		return bad("%q is not a directory", ws)
	}
	return nil
}

// roleDefinition returns the frozen definition of the role. It reads the copy
// that the manifest names through the store, which verifies its size and hash,
// the first time, and keeps the verified bytes for the life of the Run handle.
// The caller must not modify the result.
func (l *loop) roleDefinition(role domain.Role) ([]byte, error) {
	if def, ok := l.roleDefs[role]; ok {
		return def, nil
	}
	i := slices.IndexFunc(l.manifest.RoleDefinitions, func(r manifest.RoleDefinitionRef) bool { return r.Role == role })
	if i < 0 {
		return nil, fmt.Errorf("%w: the manifest freezes no definition of the %s", ErrInconsistentRun, role)
	}
	def, err := l.store.ReadArtifact(l.manifest.RoleDefinitions[i].Definition)
	if err != nil {
		return nil, fmt.Errorf("engine: read the frozen definition of the %s: %w", role, err)
	}
	l.roleDefs[role] = def
	return def, nil
}

// turnLogs are the three logs of a Turn, created by the loop and handed to the
// worker.
type turnLogs struct {
	stdout, stderr, events *storage.LogFile
}

// createLogs creates the three logs of the first Turn of the Attempt through the
// store, exclusively. When one fails, the logs that were created are closed and
// the error is returned.
func (l *loop) createLogs(id domain.AttemptID) (turnLogs, error) {
	var created []*storage.LogFile
	create := func(name domain.LogName) (*storage.LogFile, error) {
		f, err := l.createLog(domain.TurnLogPath(id, turnNumber, name))
		if err != nil {
			return nil, err
		}
		created = append(created, f)
		return f, nil
	}
	var logs turnLogs
	var err error
	if logs.stdout, err = create(domain.LogStdout); err == nil {
		if logs.stderr, err = create(domain.LogStderr); err == nil {
			logs.events, err = create(domain.LogEvents)
		}
	}
	if err != nil {
		for _, f := range created {
			_ = f.Close()
		}
		return turnLogs{}, err
	}
	return logs, nil
}

// cancelAttempt serves a reqCancel request: it asks the worker of the Attempt to
// cancel the execution. The Attempt must exist, and this handle must run it.
func (l *loop) cancelAttempt(id domain.AttemptID) error {
	if l.failed != nil {
		return l.failedErr()
	}
	if _, ok := l.state.Attempt(id); !ok {
		return fmt.Errorf("%w: %s", ErrUnknownAttempt, id)
	}
	w, ok := l.workers[id]
	if !ok {
		return fmt.Errorf("%w: %s", ErrAttemptNotRunning, id)
	}
	if !w.cancelled {
		w.cancelled = true
		close(w.cancel)
	}
	return nil
}

// describe returns the description of the runtime. It asks the runtime the first
// time and keeps the answer for the life of the Run handle; a failed answer is
// not kept. A host version that differs from the one that the Run recorded is a
// runtime update: it is logged once and never applied (R-MAN-03, T-14). The
// version that actually served each Turn is the one in its receipt, which the
// Turn record keeps.
func (l *loop) describe(ctx context.Context, rt agent.Runtime) (agent.Description, error) {
	if l.hasDesc {
		return l.desc, nil
	}
	d, err := rt.Describe(ctx)
	if err != nil {
		return agent.Description{}, fmt.Errorf("engine: describe the runtime: %w", err)
	}
	l.desc, l.hasDesc = d, true
	for _, r := range l.manifest.Runtimes {
		if r.Name == d.Name && r.Version != d.HostVersion {
			l.eng.logger.Warn("the host version differs from the one the Run recorded",
				"run", l.id, "runtime", d.Name, "recorded", r.Version, "current", d.HostVersion)
		}
	}
	return d, nil
}

// checkRuntime refuses the launch of an Attempt of the role when the manifest
// records no launch settings for the role, or records another runtime than the
// one that the engine has. The error matches ErrRuntimeMismatch. It returns the
// manifest's record of the role otherwise.
func (l *loop) checkRuntime(role domain.Role, d agent.Description) (manifest.AgentRecord, error) {
	record, ok := l.agentRecord(role)
	switch {
	case !ok:
		return manifest.AgentRecord{}, fmt.Errorf("%w: the manifest records no launch settings for the %s", ErrRuntimeMismatch, role)
	case record.Runtime != d.Name:
		return manifest.AgentRecord{}, fmt.Errorf("%w: the Run recorded the runtime %q for the %s, the engine has %q",
			ErrRuntimeMismatch, record.Runtime, role, d.Name)
	}
	return record, nil
}

// agentRecord returns the manifest's record of the launch settings of the role.
func (l *loop) agentRecord(role domain.Role) (manifest.AgentRecord, bool) {
	i := slices.IndexFunc(l.manifest.Agents, func(a manifest.AgentRecord) bool { return a.Role == role })
	if i < 0 {
		return manifest.AgentRecord{}, false
	}
	return l.manifest.Agents[i], true
}

// servesPlan reports whether the Planner-only plan runtime serves the role: the
// role is the Planner and the Run froze a hand-written plan. Create makes the
// Planner's record of such a Run name the plan runtime (agents.planner.runtime
// must be the plan runtime's name) and no other role may name it, so the plan runtime
// serves the Planner of a Run with a plan and nothing else does.
func (l *loop) servesPlan(role domain.Role) bool {
	return role == domain.RolePlanner && !l.manifest.Plan.IsZero()
}

// runtimeFor finds the runtime that serves an Attempt of the role, its
// description and the manifest's record of the role, and checks that the Run
// recorded this runtime for the role (ErrRuntimeMismatch, ErrNoRuntime). It is
// the one place where a launch chooses its runtime:
//
//   - the Planner of a Run that froze a hand-written plan is served by the plan
//     runtime: the instance that Create built, or, after Open, the result of
//     Options.PlannerRuntime for the bytes of the frozen plan, read through the
//     store and verified by their size and hash, never the user's file. It is
//     described once per handle, and its name must be the one that the record of
//     the Planner names (ErrRuntimeMismatch otherwise, and when the engine has no
//     PlannerRuntime). A Run with a plan serves its Planner with this runtime or
//     not at all: the engine's own runtime is never used for it;
//   - every other role is served by the engine's runtime, which is described the
//     first time and must be the one that the manifest records for the role.
func (l *loop) runtimeFor(ctx context.Context, role domain.Role) (agent.Runtime, agent.Description, manifest.AgentRecord, error) {
	if l.servesPlan(role) {
		record, ok := l.agentRecord(role)
		if !ok {
			return nil, agent.Description{}, manifest.AgentRecord{}, fmt.Errorf("%w: the manifest records no launch settings for the %s", ErrRuntimeMismatch, role)
		}
		serving, err := l.planRuntime(ctx)
		if err != nil {
			return nil, agent.Description{}, manifest.AgentRecord{}, err
		}
		if record.Runtime != serving.desc.Name {
			return nil, agent.Description{}, manifest.AgentRecord{}, fmt.Errorf("%w: the Run recorded the runtime %q for the %s, the plan runtime of the engine is %q",
				ErrRuntimeMismatch, record.Runtime, role, serving.desc.Name)
		}
		return serving.rt, serving.desc, record, nil
	}
	rt := l.eng.runtime
	if rt == nil {
		return nil, agent.Description{}, manifest.AgentRecord{}, ErrNoRuntime
	}
	desc, err := l.describe(ctx, rt)
	if err != nil {
		return nil, agent.Description{}, manifest.AgentRecord{}, err
	}
	record, err := l.checkRuntime(role, desc)
	if err != nil {
		return nil, agent.Description{}, manifest.AgentRecord{}, err
	}
	return rt, desc, record, nil
}

// planRuntime returns the plan runtime of the Run, building it the first time.
// Create hands the loop the instance that it built, so only a Run that Open
// resumed builds it here: Options.PlannerRuntime gets a copy of the bytes of
// definitions/plan.json that the store read and verified against the reference of
// the manifest. The choice and the reason are those of Create: a resumed Run never
// depends on the user's file still existing or still holding the same plan. A
// failed construction is not kept.
func (l *loop) planRuntime(ctx context.Context) (*planServing, error) {
	if l.plan != nil {
		return l.plan, nil
	}
	build := l.eng.plannerRuntime
	if build == nil {
		return nil, fmt.Errorf("%w: the Run froze a hand-written plan for its Planner, and the engine has no Options.PlannerRuntime to serve it", ErrRuntimeMismatch)
	}
	data, err := l.store.ReadArtifact(l.manifest.Plan)
	if err != nil {
		return nil, fmt.Errorf("engine: read the frozen plan: %w", err)
	}
	rt, err := build(slices.Clone(data))
	switch {
	case err != nil:
		return nil, fmt.Errorf("engine: build the plan runtime from the frozen plan: %w", err)
	case rt == nil:
		return nil, errors.New("engine: Options.PlannerRuntime returned no runtime")
	}
	d, err := rt.Describe(ctx)
	if err != nil {
		return nil, fmt.Errorf("engine: describe the plan runtime: %w", err)
	}
	l.plan = &planServing{rt: rt, desc: d}
	return l.plan, nil
}

// attemptBindingFile is the Attempt binding of a launch: the file to finalize
// and its reference.
type attemptBindingFile struct {
	file newFile
	ref  domain.ArtifactRef
}

// bindingValues are the members of the Attempt binding that the launch resolves:
// the runtime that serves the Attempt, the model and effort after the settings of
// the role were applied, the workspace, and the base commit that the workspace
// starts from.
type bindingValues struct {
	runtime, model, effort, workspace string
	baseCommit                        domain.CommitID
}

// attemptBinding builds the Attempt binding of the Attempt that scheduled
// describes: schema version, Attempt ID, role, Plan Revision and Phase, session
// ID, and the runtime, model, effort, workspace and base commit of v, and encodes
// it canonically. It validates the binding itself, because encoding does not, and
// wraps a failure in projection.ErrInvalidEvent.
func (l *loop) attemptBinding(scheduled domain.AttemptScheduled, v bindingValues) (attemptBindingFile, error) {
	binding := artifact.AttemptBinding{
		SchemaVersion: artifact.AttemptBindingSchemaVersion,
		AttemptID:     scheduled.AttemptID,
		Role:          scheduled.Role,
		PlanRevision:  scheduled.Revision,
		PhaseID:       scheduled.PhaseID,
		SessionID:     scheduled.SessionID,
		Runtime:       v.runtime,
		Model:         v.model,
		Effort:        v.effort,
		Workspace:     v.workspace,
		BaseCommit:    v.baseCommit,
	}
	if err := binding.Validate(); err != nil {
		return attemptBindingFile{}, fmt.Errorf("%w: the Attempt binding: %w", projection.ErrInvalidEvent, err)
	}
	data, err := strictjson.EncodeIndent(binding)
	if err != nil {
		return attemptBindingFile{}, fmt.Errorf("%w: encode the Attempt binding: %w", projection.ErrInvalidEvent, err)
	}
	path := domain.AttemptBindingPath(scheduled.AttemptID)
	ref, err := domain.NewArtifactRef(path, data)
	if err != nil {
		return attemptBindingFile{}, fmt.Errorf("%w: the Attempt binding path: %w", projection.ErrInvalidEvent, err)
	}
	return attemptBindingFile{file: newFile{Path: path, Data: data}, ref: ref}, nil
}

// handleResult turns a report of a worker into an event. A rejected event is
// logged and dropped: the worker has nothing more to say, and a Run that has
// stopped drops every result.
func (l *loop) handleResult(res workerResult) {
	work := l.workers[res.id]
	if res.final() {
		l.active--
		delete(l.workers, res.id)
	}
	if l.failed != nil {
		return
	}
	switch res.kind {
	case resultLaunched:
		// The session ID was assigned before launch where the host allows it;
		// otherwise the contract has no way to learn it before Wait.
		l.record(domain.AttemptStarted{AttemptID: res.id})
	case resultStartFailed:
		// The launch may have partly happened, so the outcome is unknown and
		// the Attempt is never retried here (invariant 11). There is no Result and
		// so no Turn record.
		l.eng.logger.Warn("starting the agent failed", "run", l.id, "attempt", res.id, "error", res.err)
		l.warnAboutLogs(res.id, res.logs)
		l.record(domain.AttemptOutcomeUnknown{AttemptID: res.id})
	case resultDone:
		l.finishAttempt(res, work)
	}
	// A final result may have used up the Run time. The Run is blocked when this
	// was its last execution, unless the driver follows this result: it settles the
	// Phases of a Run in Executing first (the event that the end of an Attempt calls
	// for) and then decides on the limit itself, after a missing environment that it
	// has to report, which outranks the limit (stepIdle). Nothing but the completion
	// events of the Attempts is committed while a cancellation is under way.
	if res.final() && l.sched.environment == nil && l.cancel == nil && !l.driverSettles() {
		l.checkRunTime(l.eng.clock())
	}
}

// warnAboutLogs logs the Turn logs that could not be written completely. Their
// sizes, with the bytes that were dropped, are in the Turn record.
func (l *loop) warnAboutLogs(id domain.AttemptID, s logStats) {
	for _, c := range []struct {
		name  domain.LogName
		stats storage.LogStats
	}{{domain.LogStdout, s.stdout}, {domain.LogStderr, s.stderr}, {domain.LogEvents, s.events}} {
		if c.stats.Err != nil {
			l.eng.logger.Warn("a Turn log was not written completely", "run", l.id, "attempt", id,
				"log", string(c.name), "bytes", c.stats.Bytes, "dropped", c.stats.Dropped, "error", c.stats.Err)
		}
	}
}

// finishAttempt commits the outcome of an execution that has ended: it
// classifies the Result (see classify), records the Turn in a Turn record, and
// commits the completion event with the record and the usage, and for a Finished
// Attempt the validated output. The Turn record and the output are finalized in
// the same commit as the event that refers to them.
func (l *loop) finishAttempt(res workerResult, work *attemptWork) {
	id := res.id
	l.warnAboutLogs(id, res.logs)
	if res.err != nil {
		l.eng.logger.Warn("waiting for the agent failed", "run", l.id, "attempt", id, "error", res.err)
		l.record(domain.AttemptOutcomeUnknown{AttemptID: id})
		return
	}
	a, ok := l.state.Attempt(id)
	if !ok || work == nil {
		l.eng.logger.Error("a result arrived for an Attempt that this handle does not run", "run", l.id, "attempt", id)
		return
	}
	contract, ok := contractFor(a.Role)
	if !ok {
		l.eng.logger.Error("a result arrived for a role without an output contract", "run", l.id, "attempt", id, "role", string(a.Role))
		l.record(domain.AttemptOutcomeUnknown{AttemptID: id})
		return
	}
	v := classify(res.result, contract, work.timeouts)
	if v.kind == verdictUnknown {
		l.eng.logger.Warn("the agent reported a result that the contract does not know", "run", l.id, "attempt", id, "reason", v.detail)
		l.record(domain.AttemptOutcomeUnknown{AttemptID: id})
		return
	}

	// What the host reported as usage is validated before anything uses it: an
	// invalid report is logged and left out, as an unreported one.
	usage := res.result.Usage
	if !usage.IsZero() {
		if err := usage.Validate(); err != nil {
			l.eng.logger.Warn("the usage that the agent reported is invalid and is left out", "run", l.id, "attempt", id, "error", err)
			usage = domain.Usage{}
		}
	}
	usage = usage.Clone()

	var files []newFile
	var turn domain.ArtifactRef
	if file, ok := l.turnRecordFile(id, work, res, v, usage); ok {
		files = append(files, file)
		turn = refOfFile(file)
	}
	switch v.kind {
	case verdictFinished:
		path := domain.AttemptOutputPath(id, turnNumber)
		ref, err := domain.NewArtifactRef(path, v.stored)
		if err != nil {
			l.eng.logger.Error("the output path is invalid", "run", l.id, "attempt", id, "error", err)
			return
		}
		l.record(domain.AttemptFinished{AttemptID: id, Output: ref, Turn: turn, Usage: usage},
			slices.Insert(files, 0, newFile{Path: path, Data: v.stored})...)
	case verdictFailed:
		l.record(domain.AttemptFailed{
			AttemptID: id, Outcome: v.outcome, ErrorClass: v.errorClass, Detail: shorten(v.detail, domain.MaxTextBytes),
			Turn: turn, Usage: usage,
		}, files...)
	case verdictTimedOut:
		l.record(domain.AttemptTimedOut{AttemptID: id, Turn: turn, Usage: usage}, files...)
	case verdictCancelled:
		l.record(domain.AttemptCancelled{AttemptID: id, Turn: turn, Usage: usage}, files...)
	}
}

// refOfFile returns the reference of a file whose path is known to be valid.
func refOfFile(f newFile) domain.ArtifactRef {
	ref, err := domain.NewArtifactRef(f.Path, f.Data)
	if err != nil {
		return domain.ArtifactRef{}
	}
	return ref
}

// verdictKind is the kind of completion that classify chooses.
type verdictKind int

const (
	// verdictUnknown: the outcome of the execution cannot be determined
	// (AttemptOutcomeUnknown). There is no Turn record.
	verdictUnknown verdictKind = iota + 1
	verdictFinished
	verdictFailed
	verdictTimedOut
	verdictCancelled
)

// verdict is the result of classify.
type verdict struct {
	kind verdictKind
	// outcome is the execution outcome that the Attempt ends with. For a failed
	// Attempt it is never completed: it is the host's outcome, or failed when the
	// host reported completed. The Turn record keeps what the host reported
	// (Result.Outcome) beside it.
	outcome domain.ExecutionOutcome
	// errorClass is the error class of a failed Attempt, if it has one.
	errorClass domain.ErrorClass
	// detail explains a failed Attempt, or says why the outcome is unknown. It is
	// not yet shortened to what an event holds.
	detail string
	// mismatches are the contradictions of the receipt with the launch.
	mismatches []domain.ReceiptMismatch
	// stored is the canonical output of a finished Attempt.
	stored []byte
}

// classify decides how an execution that ended with the Result res ends the
// Attempt. The first rule that applies decides:
//
//  1. A Wait error: AttemptOutcomeUnknown, without a Turn record. (The loop
//     decides this one before it calls classify.)
//  2. An outcome that is not an execution outcome, or a stop cause that is not a
//     stop cause: AttemptOutcomeUnknown, without a Turn record.
//  3. agent.CheckReceipt finds a mismatch between the launch receipt and the
//     launch, or the session ID that the host reported in its result differs from
//     the one that Bellona set at launch (both set), or the stop is
//     receipt_mismatch: AttemptFailed with the error class MissingEnvironment. Its
//     outcome is failed when the host reported completed and the host's outcome
//     otherwise, and the mismatches are in the detail. The session of the result
//     is compared here and not by agent.CheckReceipt, because it does not need a
//     receipt: a host that sent no init record can still report a session in its
//     result.
//  4. The stop is turn_timeout: AttemptTimedOut.
//  5. The stop is cancelled: AttemptCancelled.
//  6. The stop is startup_timeout: AttemptFailed without an error class and with
//     a detail that names the startup timeout.
//  7. The outcome is completed: the output is validated with the output contract
//     of the role. Valid output gives AttemptFinished with the stored output;
//     invalid output gives AttemptFailed with the outcome output_invalid and the
//     error class InvalidAgentOutput.
//  8. The outcome is limit_reached: AttemptFailed with TurnLimitReached.
//  9. The outcome is output_invalid: AttemptFailed with InvalidAgentOutput.
//  10. The outcome is failed or interrupted: AttemptFailed with MissingEnvironment
//     when the host reported refused calls (a list that is not empty), and
//     without an error class otherwise.
//
// Rules 3 to 6 apply to a Turn that was stopped, or whose receipt contradicts the
// launch. Whatever output the Result carries for such a Turn is never accepted,
// even when it is valid: the Turn record says so (outputDiscarded) and the raw
// bytes stay in the logs. A refused call never fails an Attempt that produced
// valid output (rule 7 comes first); refusals are recorded in the Turn record
// (SPEC §11). The function is pure: it reads only its arguments.
func classify(res agent.Result, c outputContract, t agent.Timeouts) verdict {
	switch {
	case !res.Outcome.Valid():
		return verdict{kind: verdictUnknown, detail: fmt.Sprintf("the outcome %q is not an execution outcome", string(res.Outcome))}
	case res.Stop != "" && !res.Stop.Valid():
		return verdict{kind: verdictUnknown, detail: fmt.Sprintf("the stop cause %q is not a stop cause", string(res.Stop))}
	}
	// A host that reports completed for a Turn that failed anyway is recorded as
	// failed: an Attempt that failed cannot have completed.
	failedOutcome := res.Outcome
	if failedOutcome == domain.OutcomeCompleted {
		failedOutcome = domain.OutcomeFailed
	}

	var mismatches []domain.ReceiptMismatch
	if res.Receipt != nil {
		mismatches = agent.CheckReceipt(res.Launch, *res.Receipt)
	}
	mismatches = withResultSession(mismatches, res)
	switch {
	case len(mismatches) > 0 || res.Stop == domain.StopCauseReceiptMismatch:
		return verdict{
			kind: verdictFailed, outcome: failedOutcome, errorClass: domain.ErrorClassMissingEnvironment,
			detail: mismatchDetail(mismatches), mismatches: mismatches,
		}
	case res.Stop == domain.StopCauseTurnTimeout:
		return verdict{kind: verdictTimedOut, outcome: res.Outcome}
	case res.Stop == domain.StopCauseCancelled:
		return verdict{kind: verdictCancelled, outcome: res.Outcome}
	case res.Stop == domain.StopCauseStartupTimeout:
		detail := "the host did not start in time"
		if t.Startup > 0 {
			detail = fmt.Sprintf("the host did not start within the startup timeout of %s", t.Startup)
		}
		return verdict{kind: verdictFailed, outcome: failedOutcome, detail: detail}
	}

	switch res.Outcome {
	case domain.OutcomeCompleted:
		stored, err := c.validate(res.Output)
		if err != nil {
			return verdict{
				kind: verdictFailed, outcome: domain.OutcomeOutputInvalid,
				errorClass: domain.ErrorClassInvalidAgentOutput, detail: err.Error(),
			}
		}
		return verdict{kind: verdictFinished, outcome: domain.OutcomeCompleted, stored: stored}
	case domain.OutcomeLimitReached:
		return verdict{kind: verdictFailed, outcome: res.Outcome, errorClass: domain.ErrorClassTurnLimitReached, detail: res.Detail}
	case domain.OutcomeOutputInvalid:
		return verdict{kind: verdictFailed, outcome: res.Outcome, errorClass: domain.ErrorClassInvalidAgentOutput, detail: res.Detail}
	}
	v := verdict{kind: verdictFailed, outcome: res.Outcome, detail: res.Detail}
	if len(res.PermissionDenials) > 0 {
		v.errorClass = domain.ErrorClassMissingEnvironment
	}
	return v
}

// withResultSession adds to the mismatches the contradiction between the session
// ID that Bellona set at launch (Result.Launch.SessionID) and the one that the
// result reports (Result.SessionID), when both are set and differ (R-RUN-05). The
// receipt is not needed: the check holds also when the host sent no init record.
// A session mismatch that the receipt already listed with the same reported value
// is not added twice.
func withResultSession(ms []domain.ReceiptMismatch, res agent.Result) []domain.ReceiptMismatch {
	set, reported := res.Launch.SessionID, res.SessionID
	if set == "" || reported == "" || set == reported {
		return ms
	}
	if slices.ContainsFunc(ms, func(m domain.ReceiptMismatch) bool {
		return m.Field == domain.ReceiptFieldSessionID && m.Reported == string(reported)
	}) {
		return ms
	}
	return append(ms, domain.ReceiptMismatch{
		Field: domain.ReceiptFieldSessionID, Expected: string(set), Reported: string(reported),
	})
}

// mismatchDetail describes the contradictions between the launch receipt and the
// launch in one sentence. It names the fields and shows the values that
// disagree; none of them is a credential.
func mismatchDetail(ms []domain.ReceiptMismatch) string {
	if len(ms) == 0 {
		return "the runtime stopped the Turn because the launch receipt contradicts the launch"
	}
	parts := make([]string, len(ms))
	for i, m := range ms {
		switch m.Field {
		case domain.ReceiptFieldTools:
			parts[i] = fmt.Sprintf("tools: the removed tool %q is still listed", m.Reported)
		default:
			parts[i] = fmt.Sprintf("%s: expected %q, reported %q", m.Field, m.Expected, m.Reported)
		}
	}
	return "the launch receipt contradicts the launch: " + strings.Join(parts, "; ")
}

// The limits of a Turn record that the engine keeps when it builds the record
// from what the runtime reports. They repeat the limits of artifact.TurnRecord,
// whose Validate has the last word.
const (
	maxRecordedMismatches = 64
	maxRecordedNames      = 1024
	maxRecordedNameBytes  = 256
	maxRecordedDetail     = 4096
)

// environmentName is the form of an environment variable name that the Turn
// record accepts.
var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// turnRecordFile builds the Turn record of the Turn that ended and returns the
// file to finalize with the completion event. It reports false, after logging
// why, when no valid record can be made; the completion event is then committed
// without a Turn member, because an Attempt must end whatever the runtime
// reported.
//
// The record holds what the engine knows and what the runtime reported. What the
// runtime reported is sanitized as it is copied: the exit code only when the
// process had one, the names of the environment and of the removed tools only
// when they are valid, sorted and bounded, and the cancel cause only when the
// stop is cancelled. When the record still does not validate, the optional
// members that the runtime reported (receipt, mismatches, refused calls, models,
// usage, stages, signal) are left out, the detail says so, and the record is
// checked again.
func (l *loop) turnRecordFile(id domain.AttemptID, work *attemptWork, res workerResult, v verdict, usage domain.Usage) (newFile, bool) {
	r := res.result
	rec := artifact.TurnRecord{
		SchemaVersion:     artifact.TurnRecordSchemaVersion,
		AttemptID:         id,
		Turn:              turnNumber,
		Runtime:           work.runtime,
		SessionID:         work.session,
		Request:           work.request,
		Outcome:           r.Outcome,
		Stop:              r.Stop,
		Signal:            r.Signal,
		Stages:            r.Stages,
		Detail:            shorten(firstNonEmpty(v.detail, r.Detail), maxRecordedDetail),
		ReceiptMismatches: v.mismatches,
		PermissionDenials: r.PermissionDenials,
		Models:            r.Models,
		Usage:             usage,
		SubagentsSpawned:  r.SubagentsSpawned,
		OutputDiscarded:   len(r.Output) > 0 && v.kind != verdictFinished,
		PipesHeldOpen:     r.PipesHeldOpen,
		Logs: artifact.TurnLogs{
			Stdout: logRecord(id, domain.LogStdout, res.logs.stdout),
			Stderr: logRecord(id, domain.LogStderr, res.logs.stderr),
			Events: logRecord(id, domain.LogEvents, res.logs.events),
		},
	}
	if r.SessionID.Validate() == nil {
		rec.SessionID = r.SessionID
	}
	if r.Receipt != nil {
		rec.Receipt = r.Receipt.Clone()
	}
	if len(rec.ReceiptMismatches) > maxRecordedMismatches {
		rec.ReceiptMismatches = rec.ReceiptMismatches[:maxRecordedMismatches]
	}
	if r.Signal == "" && r.ExitCode >= 0 && r.ExitCode <= 255 {
		code := r.ExitCode
		rec.ExitCode = &code
	}
	if r.Stop == domain.StopCauseCancelled && res.cancelCause.Valid() {
		rec.CancelCause = res.cancelCause
	}
	rec.Request.Environment = recordedNames(r.Launch.Environment, true)
	rec.Request.DelegationToolsRemoved = recordedNames(r.Launch.RemovedTools, false)
	if r.Launch.Customization.Valid() {
		rec.Request.Customization = r.Launch.Customization
	}
	if work.limits.MaxAgentSteps > 0 {
		rec.Request.Caps = append(rec.Request.Caps, artifact.CapRecord{
			Limit: domain.LimitMaxAgentSteps, Value: work.limits.Value(domain.LimitMaxAgentSteps), Applied: r.Launch.StepCapApplied,
		})
	}
	if work.limits.MaxTurnCostUSD > 0 {
		rec.Request.Caps = append(rec.Request.Caps, artifact.CapRecord{
			Limit: domain.LimitMaxTurnCostUSD, Value: work.limits.Value(domain.LimitMaxTurnCostUSD), Applied: r.Launch.CostCapApplied,
		})
	}

	if err := rec.Validate(); err != nil {
		l.eng.logger.Warn("the Turn record does not validate; the runtime's report is left out of it",
			"run", l.id, "attempt", id, "error", err)
		rec.Receipt, rec.ReceiptMismatches, rec.PermissionDenials, rec.Models = domain.LaunchReceipt{}, nil, nil, nil
		rec.Usage, rec.Stages, rec.Signal, rec.CancelCause = domain.Usage{}, nil, "", ""
		note := "the report of the runtime did not validate and is left out of this record"
		if rec.Detail != "" {
			note += "; " + rec.Detail
		}
		rec.Detail = shorten(note, maxRecordedDetail)
		if err := rec.Validate(); err != nil {
			l.eng.logger.Error("the Turn record does not validate; the Attempt ends without one",
				"run", l.id, "attempt", id, "error", err)
			return newFile{}, false
		}
	}
	data, err := strictjson.EncodeIndent(rec)
	if err != nil {
		l.eng.logger.Error("encoding the Turn record failed; the Attempt ends without one", "run", l.id, "attempt", id, "error", err)
		return newFile{}, false
	}
	return newFile{Path: domain.TurnRecordPath(id, turnNumber), Data: data}, true
}

// firstNonEmpty returns a unless it is empty, and b otherwise.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// logRecord describes one Turn log in the Turn record.
func logRecord(id domain.AttemptID, name domain.LogName, s storage.LogStats) artifact.LogRecord {
	return artifact.LogRecord{Path: domain.TurnLogPath(id, turnNumber, name), Bytes: s.Bytes, Dropped: s.Dropped}
}

// recordedNames returns the names that fit a Turn record: valid UTF-8 of at most
// 256 bytes, at most 1024 of them, and without empty ones. With variables, a
// name must also be the name of an environment variable, and the result is
// sorted without duplicates, as the record requires of the environment. The
// result is never nil, because the record requires the member.
func recordedNames(names []string, variables bool) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		switch {
		case n == "" || len(n) > maxRecordedNameBytes || !utf8.ValidString(n):
		case variables && !environmentName.MatchString(n):
		default:
			out = append(out, n)
		}
	}
	if variables {
		slices.Sort(out)
		out = slices.Compact(out)
	}
	if len(out) > maxRecordedNames {
		out = out[:maxRecordedNames]
	}
	if !variables && len(out) == 0 {
		return nil // an absent member
	}
	return out
}

// durationText returns d in the canonical form of the Turn record, and "" for a
// duration that is not set.
func durationText(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	return d.String()
}

// record commits an event that a worker result caused. A commit that was
// rejected without a storage failure is logged: the result is dropped.
func (l *loop) record(p domain.Payload, files ...newFile) {
	if _, err := l.commit(p, files); err != nil && l.failed == nil {
		l.eng.logger.Error("an event caused by an agent result was rejected", "run", l.id, "event", string(p.EventType()), "error", err)
	}
}

// shorten cuts s to valid UTF-8 of at most limit bytes.
func shorten(s string, limit int) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) > limit {
		s = s[:limit]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}
