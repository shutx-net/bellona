// Package planfile is a production agent.Runtime that serves a hand-written
// plan as the final output of a Planner Attempt. It starts no process and writes
// no file.
//
// SPEC §18 has the plan of milestone M1b enter the Run as the output of the
// Planner, so that the Run passes through Planning and PlanValidation like any
// other and no transition is added. A real Planner is an LLM agent; for the
// command line, which runs a plan that the user wrote, this runtime stands in
// for it. internal/runtime/fake serves tests only and stays test-only: this
// package is the one that the command line may use.
//
// The runtime is built from the bytes of the plan and returns them unchanged. It
// does not decode or validate the plan: the engine validates the plan when it
// freezes it in the Run at Create, and again as the output of the Planner
// Attempt. The engine also rebuilds this runtime from the frozen copy at Create
// and after Open, so a resumed Run never rereads the user's file and the Run's
// record of the Planner's input cannot drift from what the Run froze.
//
// # Behavior
//
// The runtime serves the Planner role only: a request for another role is
// refused with ErrNotPlanner, and Resume is refused with ErrResumeUnsupported,
// which also matches agent.ErrNotSupported. There is no host, no session and no
// receipt, so Describe reports no host version and no capability, and the result
// has an empty session ID unless the request carried one, no receipt, no usage
// and no report of refusals.
//
// An execution has ended by the time Start returns, and it has no process to
// stop. Cancel therefore has no effect, and a context that is cancelled after
// Start does not change the result: Wait returns the completed result with no
// stop cause, as the agent contract says for an execution that ends on its own
// before any stop begins. A context that is already done when Start is called is
// refused.
//
// A Runtime is immutable after New and safe for concurrent use.
package planfile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
)

// Name is the name of the runtime, the value of agents.<role>.runtime that
// selects it. It matches the runtime-name pattern of the configuration and of
// the manifest.
const Name = "plan-file"

// ErrNotPlanner is returned by Start for a request whose role is not the
// Planner. The runtime has a plan to give to the Planner and nothing for another
// role.
var ErrNotPlanner = errors.New("plan-file runtime: it serves the Planner role only")

// ErrResumeUnsupported is returned by Resume. A plan has no session to resume.
// It also matches agent.ErrNotSupported, which is what the agent contract
// returns for a runtime without the Resume capability.
var ErrResumeUnsupported = fmt.Errorf("plan-file runtime: a plan has no session to resume: %w", agent.ErrNotSupported)

// ErrEmptyPlan is returned by New for a plan of no bytes.
var ErrEmptyPlan = errors.New("plan-file runtime: the plan is empty")

// errWaitCalledTwice is returned by the second call of Wait on an execution.
// The agent contract allows one call, so a second one is a bug in the caller.
var errWaitCalledTwice = errors.New("plan-file runtime: Wait was called more than once")

// Runtime serves one plan. Create it with New.
type Runtime struct {
	// plan is the runtime's own copy of the plan. It is never written after New
	// and never handed out: every result gets a copy of it.
	plan []byte
}

var _ agent.Runtime = (*Runtime)(nil)

// New returns a Runtime that serves plan as the output of the Planner. It keeps
// a copy of the bytes, so the caller may reuse the slice. It refuses an empty
// plan with ErrEmptyPlan and looks at nothing else: the engine validates the
// plan.
func New(plan []byte) (*Runtime, error) {
	if len(plan) == 0 {
		return nil, ErrEmptyPlan
	}
	return &Runtime{plan: slices.Clone(plan)}, nil
}

// Describe reports the runtime: its Name, no host version, no capability, no
// owned argument or variable, no baseline variable, no limit on the role
// definition and per-Turn usage. It starts nothing and takes no notice of ctx.
func (r *Runtime) Describe(context.Context) (agent.Description, error) {
	return agent.Description{Name: Name, UsageForm: domain.UsageFormTurn}, nil
}

// Start returns an execution that has already ended and whose result carries the
// plan. It refuses a request whose role is not the Planner with ErrNotPlanner
// and a context that is already done with the error of the context. The request
// is otherwise not looked at, apart from the session ID and the workspace that
// the result reports back, and nothing is written to Request.Stdout or
// Request.Stderr.
func (r *Runtime) Start(ctx context.Context, req agent.Request) (agent.Execution, error) {
	if req.Role != domain.RolePlanner {
		return nil, fmt.Errorf("%w: the request is for the role %q", ErrNotPlanner, string(req.Role))
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("plan-file runtime: the context is done: %w", err)
	}
	events := make(chan agent.Event)
	close(events)
	return &execution{
		plan:      r.plan,
		session:   req.SessionID,
		workspace: req.Workspace,
		events:    events,
	}, nil
}

// Resume returns ErrResumeUnsupported: a plan has no session.
func (r *Runtime) Resume(context.Context, domain.SessionID, agent.Request) (agent.Execution, error) {
	return nil, ErrResumeUnsupported
}

var _ agent.Execution = (*execution)(nil)

// execution is a Planner execution that has ended: it holds what Wait returns.
type execution struct {
	plan      []byte // the runtime's copy, read only
	session   domain.SessionID
	workspace string
	events    chan agent.Event // closed when the execution is created
	waited    atomic.Bool
}

// Events returns a channel that is closed and holds nothing: the execution
// observes nothing.
func (e *execution) Events() <-chan agent.Event { return e.events }

// Wait returns the result of the Planner Attempt: the outcome completed, a copy
// of the plan as the output and exit code 0. The session ID is the one of the
// request, empty when it had none; the launch is the workspace of the request,
// no environment, no removed tools and no cap applied. The second call returns an
// error.
func (e *execution) Wait() (agent.Result, error) {
	if !e.waited.CompareAndSwap(false, true) {
		return agent.Result{}, errWaitCalledTwice
	}
	return agent.Result{
		SessionID: e.session,
		Outcome:   domain.OutcomeCompleted,
		Output:    slices.Clone(e.plan),
		ExitCode:  0,
		Launch:    agent.Launch{Workspace: e.workspace},
	}, nil
}

// Cancel returns nil and does nothing: the execution has no process and has
// ended already. It is idempotent and takes no notice of ctx.
func (e *execution) Cancel(context.Context) error { return nil }
