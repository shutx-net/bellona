// Package fake is a deterministic, goroutine-safe implementation of
// agent.Runtime for tests (R-TECH-02). It starts no process: a script chooses,
// for every call, what the execution does, and the Runtime counts and records
// the calls so that a test can assert on them.
//
// Only _test.go files may import this package. It implements the frozen agent
// contract (see package agent), and a change to that contract updates it in
// the same change.
package fake

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
)

// interruptedExitCode is the exit code of an interrupted execution: 128 plus
// the number of SIGINT.
const interruptedExitCode = 130

// delegateTool is the tool that the default Launch reports as removed. The
// fake has no host, so the name is its own.
const delegateTool = "fake-delegate"

// ErrWaitCalledTwice is returned by the second call of Wait on an execution.
// The agent contract allows one call, so a second one is a bug in the caller.
var ErrWaitCalledTwice = errors.New("fake runtime: Wait was called more than once")

// Behavior says what one call of Start or Resume does.
type Behavior struct {
	// StartErr, when set, makes the call fail with this error. No execution
	// exists then, and Started is not signalled.
	StartErr error
	// Gate holds the execution: Wait blocks until the channel is closed,
	// Cancel is called or the context of the call is cancelled. Without a
	// Gate, Wait does not block.
	Gate <-chan struct{}
	// Started, when not nil, receives the Call once the execution exists and
	// is counted by Active. The send does not outlive the context of the
	// call.
	Started chan<- Call
	// Outcome is the outcome of the result. The zero value means completed;
	// any other value, valid or not, is passed through unchanged.
	Outcome domain.ExecutionOutcome
	// Output is the output of the result.
	Output []byte
	// ExitCode is the exit code of the result.
	ExitCode int
	// WaitErr is returned by Wait together with the result.
	WaitErr error
	// Events are delivered on the Events channel of the execution.
	Events []agent.Event

	// Stop, Stages, Signal and Detail are the members of the result of the same
	// names. A scripted Stop is returned as scripted when nobody cancels the
	// execution; it does not make the fake stop anything by itself.
	Stop   domain.StopCause
	Stages []domain.StopStage
	Signal string
	Detail string
	// Receipt, PermissionDenials, Models, Usage, SubagentsSpawned and
	// PipesHeldOpen are the members of the result of the same names. A nil
	// PermissionDenials means that refusals were not reported, an empty one
	// that there were none.
	Receipt           *domain.LaunchReceipt
	PermissionDenials []domain.PermissionDenial
	Models            []string
	Usage             domain.Usage
	SubagentsSpawned  *int
	PipesHeldOpen     bool
	// Stdout and Stderr are written to the sinks of the request, Request.Stdout
	// and Request.Stderr, before Wait returns. A nil sink discards them.
	Stdout []byte
	Stderr []byte
	// CancelOutput is the Output of the result after a cancellation. It models
	// the output that a host produces while it is interrupted gracefully.
	CancelOutput []byte
	// Launch, when not nil, replaces the Launch that the fake computes from the
	// request (see the package function defaultLaunch for the rules).
	Launch *agent.Launch
}

// Call records one call of Start or Resume.
type Call struct {
	// Seq numbers the calls from 1, Start and Resume together.
	Seq int
	// Resume is true for a call of Resume.
	Resume bool
	// SessionID is the session ID that the execution reports in its result:
	// the given one for Resume, the one in the request for Start when the
	// description advertises SessionIDBeforeLaunch and the request has one,
	// and "fake-<Seq>" otherwise.
	SessionID domain.SessionID
	// Request is the request as the caller passed it. The slices are copies;
	// the writers are the caller's.
	Request agent.Request
}

// Runtime is a fake agent.Runtime. Create it with New.
type Runtime struct {
	desc   agent.Description
	script func(Call) Behavior

	mu        sync.Mutex
	calls     []Call
	starts    int
	resumes   int
	active    int
	describes int
}

var _ agent.Runtime = (*Runtime)(nil)

// New returns a Runtime that describes itself as desc and asks script for the
// Behavior of every call. A nil script gives the zero Behavior: a completed
// execution with no output.
//
// The Runtime calls script with its lock held, so the calls are made one at a
// time in the order of Call.Seq and the script needs no locking of its own;
// for the same reason it must not call a method of the Runtime. It receives a
// copy of the Call.
//
// The description is reported, but its capabilities are not enforced, except
// that SessionIDBeforeLaunch decides the session ID of a started execution and
// that DelegationRemoval, StepCap and CostCap decide the default Launch. To
// simulate a host that cannot resume, make the script return StartErr for a
// call whose Resume field is true.
func New(desc agent.Description, script func(Call) Behavior) *Runtime {
	return &Runtime{desc: cloneDescription(desc), script: script}
}

// Describe returns a copy of the description given to New and counts the call.
func (r *Runtime) Describe(context.Context) (agent.Description, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.describes++
	return cloneDescription(r.desc), nil
}

// Start records the call, consults the script and, unless the Behavior has a
// StartErr, returns a new execution. It signals Behavior.Started if there is
// one, and gives up that send, not the execution, when ctx is cancelled first.
func (r *Runtime) Start(ctx context.Context, req agent.Request) (agent.Execution, error) {
	return r.launch(ctx, false, "", req)
}

// Resume is like Start for an existing session: the execution reports
// sessionID as its session ID.
func (r *Runtime) Resume(ctx context.Context, sessionID domain.SessionID, req agent.Request) (agent.Execution, error) {
	return r.launch(ctx, true, sessionID, req)
}

// Describes returns the number of calls of Describe.
func (r *Runtime) Describes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.describes
}

// Starts returns the number of calls of Start, including failed ones.
func (r *Runtime) Starts() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.starts
}

// Resumes returns the number of calls of Resume, including failed ones.
func (r *Runtime) Resumes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.resumes
}

// Calls returns a copy of the recorded calls in the order of Seq.
func (r *Runtime) Calls() []Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Call, len(r.calls))
	for i, c := range r.calls {
		out[i] = cloneCall(c)
	}
	return out
}

// Active returns the number of executions whose Wait has not returned. A
// call that failed with StartErr never counts.
func (r *Runtime) Active() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active
}

// record numbers and stores the call, asks the script for its Behavior and
// counts the new execution as active, all under the lock, so that a test that
// has received the Call from Started finds it counted. assigned is true when
// the session ID was chosen by the caller rather than by the fake.
func (r *Runtime) record(resume bool, given domain.SessionID, req agent.Request) (call Call, b Behavior, assigned bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	seq := len(r.calls) + 1
	call = Call{Seq: seq, Resume: resume, Request: cloneRequest(req)}
	switch {
	case resume:
		call.SessionID = given
		assigned = true
		r.resumes++
	case r.desc.Capabilities.SessionIDBeforeLaunch && req.SessionID != "":
		call.SessionID = req.SessionID
		assigned = true
		r.starts++
	default:
		call.SessionID = domain.SessionID(fmt.Sprintf("fake-%d", seq))
		r.starts++
	}
	r.calls = append(r.calls, call)
	if r.script != nil {
		b = r.script(cloneCall(call))
	}
	if b.StartErr == nil {
		r.active++
	}
	return call, b, assigned
}

func (r *Runtime) launch(ctx context.Context, resume bool, given domain.SessionID, req agent.Request) (agent.Execution, error) {
	call, b, assigned := r.record(resume, given, req)
	if b.StartErr != nil {
		return nil, b.StartErr
	}
	outcome := b.Outcome
	if outcome == "" {
		outcome = domain.OutcomeCompleted
	}
	events := make(chan agent.Event, len(b.Events))
	for _, ev := range b.Events {
		ev.Data = slices.Clone(ev.Data)
		events <- ev
	}
	close(events)
	launch := defaultLaunch(r.desc, req, call.SessionID, assigned)
	if b.Launch != nil {
		launch = cloneLaunch(*b.Launch)
	}
	e := &execution{
		rt:           r,
		ctx:          ctx,
		gate:         b.Gate,
		events:       events,
		cancelCh:     make(chan struct{}),
		stdout:       req.Stdout,
		stderr:       req.Stderr,
		stdoutBytes:  slices.Clone(b.Stdout),
		stderrBytes:  slices.Clone(b.Stderr),
		cancelOutput: slices.Clone(b.CancelOutput),
		result: agent.Result{
			SessionID:         call.SessionID,
			Outcome:           outcome,
			Output:            slices.Clone(b.Output),
			ExitCode:          b.ExitCode,
			Signal:            b.Signal,
			Stop:              b.Stop,
			Stages:            slices.Clone(b.Stages),
			Detail:            b.Detail,
			Launch:            launch,
			Receipt:           cloneReceipt(b.Receipt),
			PermissionDenials: slices.Clone(b.PermissionDenials),
			Models:            slices.Clone(b.Models),
			Usage:             b.Usage.Clone(),
			SubagentsSpawned:  clonePointer(b.SubagentsSpawned),
			PipesHeldOpen:     b.PipesHeldOpen,
		},
		waitErr: b.WaitErr,
	}
	if b.Started != nil {
		signal(ctx, b.Started, cloneCall(call))
	}
	return e, nil
}

// defaultLaunch computes the Launch of a request, the way an adapter that
// applied everything would report it:
//
//   - Workspace is the workspace of the request;
//   - SessionID is the session ID of the call when the caller assigned it, and
//     empty when the fake chose "fake-<Seq>", as a host that picks the ID would;
//   - Environment is the names of the request, sorted;
//   - RemovedTools is the one tool "fake-delegate" when the request does not
//     let the role delegate and the description has DelegationRemoval;
//   - Customization is the one of the request, or inherit when it is empty;
//   - StepCapApplied and CostCapApplied say that the request sets the cap and
//     the description has the StepCap or CostCap capability.
func defaultLaunch(desc agent.Description, req agent.Request, session domain.SessionID, assigned bool) agent.Launch {
	l := agent.Launch{
		Workspace:      req.Workspace,
		Environment:    slices.Sorted(slices.Values(req.Env)),
		Customization:  req.Customization,
		StepCapApplied: req.Limits.MaxAgentSteps > 0 && desc.Capabilities.StepCap,
		CostCapApplied: req.Limits.MaxTurnCostUSD > 0 && desc.Capabilities.CostCap,
	}
	if assigned {
		l.SessionID = session
	}
	if !req.MayDelegate && desc.Capabilities.DelegationRemoval {
		l.RemovedTools = []string{delegateTool}
	}
	if l.Customization == "" {
		l.Customization = domain.CustomizationInherit
	}
	return l
}

// signal sends call on ch. It sends at once when it can, and otherwise waits
// for a receiver or for ctx, whichever comes first. It holds no lock.
func signal(ctx context.Context, ch chan<- Call, call Call) {
	select {
	case ch <- call:
		return
	default:
	}
	select {
	case ch <- call:
	case <-ctx.Done():
	}
}

var _ agent.Execution = (*execution)(nil)

// execution is one fake process. It is decided when Wait runs: a Cancel or a
// cancelled context seen by then makes the result cancelled, otherwise the
// scripted result is returned once the gate, if any, is open.
type execution struct {
	rt       *Runtime
	ctx      context.Context
	gate     <-chan struct{}
	events   chan agent.Event // filled and closed when the execution is created
	cancelCh chan struct{}    // closed by the first Cancel

	stdout, stderr           io.Writer // the sinks of the request, may be nil
	stdoutBytes, stderrBytes []byte    // what flush writes to them
	cancelOutput             []byte

	cancelOnce sync.Once
	waited     atomic.Bool

	result  agent.Result
	waitErr error
}

// Events returns the channel of scripted events. It is already filled and
// closed, so a consumer can drain it before, during or instead of Wait.
func (e *execution) Events() <-chan agent.Event { return e.events }

// Wait blocks until the gate is closed, Cancel is called or the context of the
// call is cancelled. A cancellation, also one that happened before Wait, wins
// over an open gate and gives the scripted result with Stop cancelled, the
// outcome interrupted, exit code 130, the CancelOutput as output and no error.
// Otherwise Wait returns the scripted result and error. Either way the scripted
// stdout and stderr are written to the sinks of the request first. The second
// call returns ErrWaitCalledTwice.
func (e *execution) Wait() (agent.Result, error) {
	if !e.waited.CompareAndSwap(false, true) {
		return agent.Result{}, ErrWaitCalledTwice
	}
	defer e.rt.release()
	if e.gate != nil && !e.cancelled() {
		select {
		case <-e.gate:
		case <-e.cancelCh:
		case <-e.ctx.Done():
		}
	}
	e.flush()
	if e.cancelled() {
		res := e.result
		res.Outcome = domain.OutcomeInterrupted
		res.ExitCode = interruptedExitCode
		res.Stop = domain.StopCauseCancelled
		res.Output = e.cancelOutput
		return res, nil
	}
	return e.result, e.waitErr
}

// Cancel marks the execution as cancelled. It is idempotent, takes no notice
// of ctx and always returns nil. After Wait has returned it has no effect.
func (e *execution) Cancel(context.Context) error {
	e.cancelOnce.Do(func() { close(e.cancelCh) })
	return nil
}

// cancelled reports whether Cancel was called or the context of the call is
// done.
func (e *execution) cancelled() bool {
	select {
	case <-e.cancelCh:
		return true
	default:
	}
	return e.ctx.Err() != nil
}

// release uncounts an execution whose Wait is returning.
func (r *Runtime) release() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active--
}

// flush writes the scripted process output to the sinks of the request. It
// runs once, from Wait, so nothing is written after Wait has returned. A write
// error is ignored: the fake has no way to react to it.
func (e *execution) flush() {
	if e.stdout != nil && len(e.stdoutBytes) > 0 {
		_, _ = e.stdout.Write(e.stdoutBytes)
	}
	if e.stderr != nil && len(e.stderrBytes) > 0 {
		_, _ = e.stderr.Write(e.stderrBytes)
	}
}

func clonePointer[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneReceipt(r *domain.LaunchReceipt) *domain.LaunchReceipt {
	if r == nil {
		return nil
	}
	c := r.Clone()
	return &c
}

func cloneDescription(d agent.Description) agent.Description {
	d.OwnedArgs = slices.Clone(d.OwnedArgs)
	d.OwnedEnv = slices.Clone(d.OwnedEnv)
	d.BaselineEnv = slices.Clone(d.BaselineEnv)
	return d
}

func cloneLaunch(l agent.Launch) agent.Launch {
	l.Environment = slices.Clone(l.Environment)
	l.RemovedTools = slices.Clone(l.RemovedTools)
	return l
}

func cloneRequest(req agent.Request) agent.Request {
	req.RoleDefinition = slices.Clone(req.RoleDefinition)
	req.Inputs = slices.Clone(req.Inputs)
	req.Env = slices.Clone(req.Env)
	req.ExtraArgs = slices.Clone(req.ExtraArgs)
	return req
}

func cloneCall(c Call) Call {
	c.Request = cloneRequest(c.Request)
	return c
}
