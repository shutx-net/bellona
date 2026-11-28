// Package agent is the AgentRuntime contract of SPEC §11: the port through
// which the engine starts, resumes and cancels one agent execution on a host,
// without knowing which host it is.
//
// The contract is frozen in M1a. A change to it updates the fake runtime
// (internal/runtime/fake) and every adapter in the same change, and SPEC §11.
//
// # What the contract settles
//
// The role definition reaches the runtime in Request.RoleDefinition, separate
// from Request.Instructions. The definition is the frozen text of the role. It
// is passed where the host keeps a system prompt, and it is identical across
// the Attempts of a role in a Run, so that a host that caches prompts can
// reuse it (SPEC §11, Prompt layout). Instructions is the user message of the
// Turn and carries everything that varies: the Phase, the inputs and the
// working directory. It is never mixed into the arguments.
//
// The context that Execution.Cancel receives bounds only the caller's wait.
// The staged stop that Cancel starts continues when the context is done, and
// it begins even when the context is already done. The context passed to
// Start or Resume bounds the execution itself: cancelling it stops the
// execution as Cancel does.
//
// The stop is staged (SPEC §11.2): a graceful interrupt where the host has
// one (Capabilities.GracefulInterrupt), so that the host can end the Turn and
// record its state; then the termination of the process group; then a forced
// kill. Request.Timeouts.Grace is the wait at each of the two waiting stages,
// between the interrupt and the termination and between the termination and
// the kill, so the stages take at most about twice the grace period. That is
// not the whole bound of a stop. After the forced kill the runtime waits, for a
// bounded time, for the process group to die; and when a descendant that left
// the group holds the output pipes open, it waits one more grace period for them
// before it gives up on the output and reports Result.PipesHeldOpen. An
// execution therefore ends within about twice the grace period plus those two
// bounded waits, and a caller that needs a number must add them. A stop leaves
// a record of its stages in Result.Stages.
//
// The runtime enforces the Turn and startup timeouts of the Request. The engine
// enforces the Phase and Run limits, and does so by calling Cancel. Whoever
// stops an execution first decides the cause: the first stop cause wins, and a
// later one is ignored. A process that ends on its own before any stop begins
// has no stop cause, even when a timer fires afterwards. Output that a host
// produced while the execution was being stopped is reported in Result.Output
// and is never accepted by the engine; Result.Stop marks it.
//
// # Scope
//
// Host-specific names never appear in this package. Command-line options,
// output formats, event formats and tool names belong to the adapter, which
// maps them to the types here. Adapters live in packages of their own, and
// Process Supervision (SPEC §3) belongs to the adapter. This package imports
// only internal/domain and starts no process.
//
// Scope enforcement and read-only subagents are post-MVP (SPEC §11.1, §14), so
// Request has no field for them. Their capability flags exist so that a role
// setting that needs them fails validation at Run start (ValidateRole).
package agent

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
)

// ErrNotSupported is returned by an operation that the host cannot do, for
// example Resume when Capabilities.Resume is false.
var ErrNotSupported = errors.New("agent: the runtime does not support this operation")

// ErrInvalidRoleSettings is matched by every error of ValidateRole. The
// specific sentinels below are matched together with it.
var ErrInvalidRoleSettings = errors.New("invalid agent role settings")

// The specific kinds of an invalid role setting.
var (
	// ErrRuntimeUnavailable: the role names a runtime other than the one that
	// the engine has.
	ErrRuntimeUnavailable = errors.New("the runtime is not available")
	// ErrOwnedArgument: args holds an option that the adapter owns (R-RUN-09).
	ErrOwnedArgument = errors.New("an argument is owned by the runtime")
	// ErrOwnedEnvironment: env names a variable that the adapter sets itself.
	ErrOwnedEnvironment = errors.New("an environment variable is set by the runtime")
	// ErrCapabilityMissing: the setting needs a capability that the runtime
	// does not have (R-RUN-04).
	ErrCapabilityMissing = errors.New("the runtime lacks a capability that the setting needs")
	// ErrRoleDefinitionTooLarge: the role definition is longer than the host
	// accepts.
	ErrRoleDefinitionTooLarge = errors.New("the role definition is too large for the runtime")
)

// Runtime starts and resumes agent executions on one host. Whether a process
// is launched per Turn or kept across Turns is the adapter's business (SPEC
// §11.1); the contract sees only executions. An implementation must be safe
// for concurrent use.
type Runtime interface {
	// Describe reports the identity, the version, the capabilities and the
	// owned names of the runtime. It may run the host to learn its version,
	// never an agent. It may cache. The core must work when a capability is
	// absent (SPEC §11).
	Describe(ctx context.Context) (Description, error)

	// Start begins a new Session and returns once the process exists, not
	// when it ends. The caller must call Wait on the returned Execution to
	// learn the result and to release the execution. A non-nil error means
	// that the runtime did not start the process; the engine still treats the
	// outcome of the launch as uncertain, because a launch can partly happen.
	// The context bounds the execution (see the package documentation).
	Start(ctx context.Context, req Request) (Execution, error)

	// Resume begins a new Turn in an existing Session. It returns
	// ErrNotSupported when Capabilities.Resume is false. Resume only by an
	// explicit session ID, never through the host's choice of the most recent
	// session, and pass the instructions of the Turn in req.Instructions,
	// because a host may keep the system prompt it recorded when the Session
	// started (SPEC §11.1).
	Resume(ctx context.Context, sessionID domain.SessionID, req Request) (Execution, error)
}

// Execution is one running agent process.
type Execution interface {
	// Events delivers best-effort observations while the execution runs. The
	// channel is closed before Wait returns. A full channel drops an
	// observation and never blocks the runtime, so a consumer may ignore the
	// channel and a slow consumer may miss observations. Everything that the
	// engine needs is in the Result.
	Events() <-chan Event

	// Wait blocks until the process has been reaped and its output has been
	// consumed, or until the bound on draining the output has passed (see
	// Result.PipesHeldOpen). Call it once. A non-nil error means that the end
	// of the execution could not be determined; the Result then holds only
	// what is known. An agent that ran and failed is not an error: it is a
	// Result whose Outcome is domain.OutcomeFailed.
	Wait() (Result, error)

	// Cancel starts the staged stop of the package documentation and returns
	// when the process has been reaped or ctx is done, whichever is first;
	// when ctx is done first it returns ctx.Err() and the stop goes on. The
	// stop begins even when ctx is already done, so a caller that must not
	// wait passes a cancelled context. Cancel is idempotent, and it has no
	// effect after the execution has ended.
	Cancel(ctx context.Context) error
}

// Description is what a runtime reports about itself.
type Description struct {
	// Name is the adapter name that agents.<role>.runtime uses. It matches
	// ^[a-z][a-z0-9-]*$.
	Name string
	// HostVersion is the version of the host, or empty when it is unknown.
	HostVersion string
	// Capabilities states which optional features the host supports.
	Capabilities Capabilities
	// OwnedArgs lists every spelling of every option that the adapter owns
	// and sets itself. A role's args must not contain one (R-RUN-09).
	OwnedArgs []string
	// OwnedEnv lists the variables that the adapter sets itself. A role's env
	// must not name one.
	OwnedEnv []string
	// BaselineEnv lists the variables that the adapter passes from Bellona's
	// environment when they are set (SPEC §11, Environment).
	BaselineEnv []string
	// MaxRoleDefinitionBytes is the longest role definition that the host
	// accepts. 0 means no limit.
	MaxRoleDefinitionBytes int
	// UsageForm says whether the usage that the host reports covers one Turn
	// or is cumulative for the session (SPEC §14.2).
	UsageForm domain.UsageForm
}

// Capabilities states which optional features the host supports. The engine
// fails configuration validation at Run start when a role setting needs a
// feature that is absent (SPEC §11).
type Capabilities struct {
	// SessionIDBeforeLaunch: the engine can choose the session ID before the
	// launch by setting Request.SessionID.
	SessionIDBeforeLaunch bool
	// Resume: Runtime.Resume works.
	Resume bool
	// StructuredOutput: the host validates the final message against
	// Request.OutputSchema itself.
	StructuredOutput bool
	// GracefulInterrupt: the first stage of a stop can ask the host to end
	// the Turn and record its state.
	GracefulInterrupt bool
	// StartupDetection: the adapter can tell whether the host has started
	// and given its initial response, so Timeouts.Startup applies.
	StartupDetection bool
	// LaunchReceipt: the host reports the configuration it applied at session
	// start.
	LaunchReceipt bool
	// RefusedCalls: the host reports the calls it refused.
	RefusedCalls bool
	// UsageReport: the host reports tokens and cost.
	UsageReport bool
	// StepCap: the host can apply TurnLimits.MaxAgentSteps.
	StepCap bool
	// CostCap: the host can apply TurnLimits.MaxTurnCostUSD.
	CostCap bool
	// Isolation: the host can run with hostCustomization isolated.
	Isolation bool
	// DelegationRemoval: the adapter can remove the tools that start other
	// agents.
	DelegationRemoval bool
	// ReadOnlySubagents: the host can restrict subagents to read-only
	// investigation. Post-MVP.
	ReadOnlySubagents bool
	// ScopeRules: the host supports path-scoped permission rules, which scope
	// enforcement needs. Post-MVP.
	ScopeRules bool
}

// TurnLimits are the per-Turn caps of a Request. 0 means no cap. The runtime
// applies the caps that it can and reports in Launch which it applied.
type TurnLimits struct {
	// MaxAgentSteps caps the steps of the agent in one Turn.
	MaxAgentSteps int
	// MaxTurnCostUSD caps the cost of one Turn in US dollars.
	MaxTurnCostUSD float64
}

// Timeouts are the time limits that the runtime enforces for one execution.
type Timeouts struct {
	// Turn is the limit of the whole execution. 0 means none.
	Turn time.Duration
	// Startup is the limit for the host to start and give its initial
	// response. It is used where Capabilities.StartupDetection holds.
	Startup time.Duration
	// Grace is the wait at each waiting stage of a staged stop. It must be
	// positive.
	Grace time.Duration
}

// Request describes one Turn.
type Request struct {
	// Role is the logical role of the agent.
	Role domain.Role
	// Model is the host's model name. Empty means the host's default.
	Model string
	// Effort is the requested effort level. Empty means the host's default.
	Effort string
	// RoleDefinition is the frozen definition of the role. The runtime passes
	// it where the host keeps a system prompt. It is identical across the
	// Attempts of a role in a Run (SPEC §11, Prompt layout).
	RoleDefinition []byte
	// Instructions is the user message of this Turn. It is never mixed into
	// the arguments.
	Instructions string
	// Workspace is the absolute working directory of the process.
	Workspace string
	// Inputs are the finalized artifacts that the Turn reads.
	Inputs []domain.ArtifactRef
	// OutputSchema is the JSON Schema, as text, that the final message must
	// satisfy. It is empty when the role has no structured output.
	OutputSchema string
	// SessionID is chosen by the engine before launch, and only when
	// Capabilities.SessionIDBeforeLaunch holds; otherwise it is empty and the
	// host reports the session ID in the Result.
	SessionID domain.SessionID
	// Limits are the per-Turn caps. The runtime applies what it can and
	// reports it in Launch.
	Limits TurnLimits
	// Timeouts are the limits that the runtime enforces.
	Timeouts Timeouts
	// Customization is the host customization scope of the role, already
	// resolved (ResolveCustomization).
	Customization domain.Customization
	// MayDelegate is false for a role that must not start other agents. The
	// runtime then removes the tools that do so, where it can.
	MayDelegate bool
	// Env names the additional variables to pass to the process. Values come
	// from Bellona's environment.
	Env []string
	// ExtraArgs are the role's configured host arguments, already validated
	// (ValidateRole).
	ExtraArgs []string
	// Stdout and Stderr receive the raw output of the process. The runtime
	// writes them from its own goroutines and never after Wait has returned. A
	// sink must not block for long. A nil sink discards.
	Stdout io.Writer
	Stderr io.Writer
}

// Result is what the runtime knows when the execution has ended.
type Result struct {
	// SessionID is the Session the Turn ran in, as far as the runtime knows it:
	// the one that the host reported, or else the one that Bellona set. When the
	// host reports a session ID that differs from Launch.SessionID (both set),
	// this field carries the reported one, and the engine treats the difference
	// like a launch receipt that contradicts the launch, with or without a
	// receipt (R-RUN-05).
	SessionID domain.SessionID
	// Outcome comes from the host's own result, never from the exit code
	// alone, because a host can exit successfully after refusing the calls
	// that the task needed (SPEC §11). It is domain.OutcomeInterrupted
	// whenever Stop is set.
	Outcome domain.ExecutionOutcome
	// Output is the final structured output that the host produced. It is
	// present even when Stop is set, for inspection; the engine never accepts
	// it then.
	Output []byte
	// ExitCode is the exit status of the process, or -1 when a signal killed
	// it or the status is unknown.
	ExitCode int
	// Signal names the signal that killed the process, if one did.
	Signal string
	// Stop says why the execution was stopped. It is empty for a process that
	// ended on its own.
	Stop domain.StopCause
	// Stages records the stages of the stop, in order.
	Stages []domain.StopStage
	// Detail is a short, host-neutral explanation of an outcome other than
	// completed.
	Detail string
	// Launch is what the runtime applied.
	Launch Launch
	// Receipt is the configuration that the host reported as applied. It is
	// nil when the host reported none.
	Receipt *domain.LaunchReceipt
	// PermissionDenials are the calls that the host refused. It is nil when
	// the host did not report refusals, and empty when it reported none.
	PermissionDenials []domain.PermissionDenial
	// Models are the models that served the Turn, when reported.
	Models []string
	// Usage is the tokens and cost that the host reported. It is the zero
	// value when nothing was reported.
	Usage domain.Usage
	// SubagentsSpawned is the number of subagents that the host reports it
	// started. It is nil when the host does not report it.
	SubagentsSpawned *int
	// PipesHeldOpen is true when a descendant of the process kept the output
	// pipes open after the process ended and the runtime stopped waiting for
	// them.
	PipesHeldOpen bool
}

// Launch is what the runtime applied to the process. The engine compares it
// with the launch receipt (CheckReceipt) and with the session ID of the result,
// and records it with the Turn.
type Launch struct {
	// Workspace is the resolved working directory.
	Workspace string
	// SessionID is the session ID that Bellona set. It is empty when the host
	// chooses the session ID.
	SessionID domain.SessionID
	// Environment lists the names, never the values, of the variables passed
	// to the process, sorted.
	Environment []string
	// RemovedTools lists the tools that the runtime removed so that the role
	// cannot delegate.
	RemovedTools []string
	// Customization is the scope that the runtime applied.
	Customization domain.Customization
	// StepCapApplied: the runtime applied TurnLimits.MaxAgentSteps.
	StepCapApplied bool
	// CostCapApplied: the runtime applied TurnLimits.MaxTurnCostUSD.
	CostCapApplied bool
}

// EventKind names a normalized host observation in a host-neutral vocabulary.
type EventKind string

// The event kinds.
const (
	// EventLaunched: the process exists.
	EventLaunched EventKind = "launched"
	// EventSessionStarted: the host started its session.
	EventSessionStarted EventKind = "session_started"
	// EventAPIRetry: the host retried a request to its model service.
	EventAPIRetry EventKind = "api_retry"
	// EventRateLimit: the host reported the state of a rate limit.
	EventRateLimit EventKind = "rate_limit"
	// EventToolUse: the agent used a tool.
	EventToolUse EventKind = "tool_use"
	// EventResult: the host reported the result of the Turn.
	EventResult EventKind = "result"
	// EventStopStage: the runtime entered a stage of a stop.
	EventStopStage EventKind = "stop_stage"
	// EventExited: the process was reaped.
	EventExited EventKind = "exited"
	// EventRecordDiscarded: the runtime discarded a host output record that
	// was too long.
	EventRecordDiscarded EventKind = "record_discarded"
	// EventHostRecord: a host record that has no kind of its own.
	EventHostRecord EventKind = "host_record"
)

// Event is a best-effort host observation. It is distinct from a domain event
// and is not part of the journal.
type Event struct {
	// Kind names the observation.
	Kind EventKind
	// Time is when the runtime observed it.
	Time time.Time
	// Data is a JSON object, or empty.
	Data []byte
}
