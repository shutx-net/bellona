// Package claudecode is the Claude Code adapter (SPEC §11, §11.3): the first
// implementation of agent.Runtime. It starts one non-interactive claude -p
// process for every Turn, with stream-json output, through
// internal/runtime/process, which supervises the process group and stops it in
// stages.
//
// # What the adapter does
//
// The adapter builds the argument vector and the environment explicitly. The
// vector holds only options that the adapter owns, plus the role's own
// arguments, and the prompt goes to standard input; the environment holds the
// baseline variables and the variables that the role names, never what Bellona's
// process happens to have (R-RUN-07, R-RUN-09). It assumes a subscription login,
// so --bare is never used, and the customization scope isolated maps to
// --safe-mode. It adds no permission-granting and no sandbox argument, edits no
// harness configuration and writes no file.
//
// It reads the host's output leniently. The first record, system/init, becomes
// the launch receipt, which the adapter checks against the values it set
// itself; a contradiction stops the process in stages with the stop cause
// receipt_mismatch. The result record decides the outcome, never the exit code
// alone (R-RUN-03), and it carries the refused calls, the models, the usage and
// the subagent count. A Turn that was stopped is reported as interrupted, with
// the stop cause and the stages, and whatever output the host produced meanwhile
// is reported but marked by the stop, so the engine never accepts it (R-PROC-05).
//
// # Timeouts and stopping
//
// The Turn timeout and the startup timeout are armed on the injected clock when
// the process has started. The startup timeout is ignored once the init record
// has arrived: a host that is silent while the model works is not stopped before
// the Turn timeout. An expiry, Execution.Cancel and the cancellation of the
// context of Start begin the staged stop of internal/runtime/process: SIGINT to
// the leader, SIGTERM to the process group after the grace period, SIGKILL to
// the group after another one. The first cause wins. A process that has already
// ended when a timer fires has no stop cause, and a stop that sent no signal
// before the process ended on its own is not reported.
//
// A host may stay alive after its final answer to wait for background work. The
// Turn timeout bounds that wait in two ways: the adapter sets the host's own
// ceiling to the Turn timeout (CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS), and its own
// timer stops the process with the cause turn_timeout if the host is still there
// when the timeout expires. The Turn then ends as interrupted, and its answer is
// kept for inspection and never accepted (SPEC §11.2).
//
// # The tests
//
// Every test of this package runs a stub host (internal/testutil/claudestub)
// through the absolute path that its Install returns. The adapter has no
// default executable and never searches PATH, so nothing in a test can reach the
// real CLI.
package claudecode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/runtime/process"
)

// Name is the name of the adapter, which agents.<role>.runtime uses.
const Name = "claude-code"

const (
	// DefaultMaxRecordBytes is the longest record of the host's standard output
	// that the adapter reads. A longer one is discarded and reported.
	DefaultMaxRecordBytes = 16 << 20

	// maxRoleDefinitionBytes is the longest role definition that --append-system-prompt
	// takes. One argument of a process may have at most MAX_ARG_STRLEN bytes on
	// Linux, 131072, including its terminating NUL.
	maxRoleDefinitionBytes = 131071

	// isolationSupported says that the host has a customization scope that the
	// adapter can map hostCustomization: isolated to: --safe-mode. Whether it is
	// complete is an open question (SPEC §11.3); the decision of 2026-11-28 adopts it.
	isolationSupported = true

	// defaultVersionTimeout bounds the version check of Describe.
	defaultVersionTimeout = 30 * time.Second
	// versionGrace is the grace period of the version check. The check ends with
	// SIGKILL at once, so the period only bounds the wait for pipes.
	versionGrace = 2 * time.Second
	// maxVersionOutput bounds what Describe reads of the version output.
	maxVersionOutput = 4096
)

// Options configure a Runtime.
type Options struct {
	// Executable is the path of the Claude Code executable. It is required and
	// must be absolute. The adapter has no default and never searches PATH, so
	// that a caller that forgot to name an executable cannot reach whatever
	// claude is on the search path. A caller that wants the CLI from PATH
	// resolves it with exec.LookPath first.
	Executable string
	// Clock times the timeouts and the grace periods and stamps the events. Nil
	// means the real clock.
	Clock process.Clock
	// LookupEnv reads Bellona's environment for the variables that the adapter
	// passes on. Nil means os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// MaxRecordBytes is the longest record of standard output that the adapter
	// reads. 0 means DefaultMaxRecordBytes; a negative value is refused.
	MaxRecordBytes int
	// VersionTimeout bounds the version check of Describe. 0 means 30 seconds; a
	// negative value is refused.
	VersionTimeout time.Duration
}

// Runtime is the Claude Code adapter. It is safe for concurrent use.
type Runtime struct {
	exe            string
	clock          process.Clock
	lookup         func(string) (string, bool)
	maxRecord      int
	versionTimeout time.Duration

	mu      sync.Mutex // serialises Describe, and guards version
	version string     // the host version once Describe has succeeded
}

var _ agent.Runtime = (*Runtime)(nil)

// New returns a Runtime. It fails unless Options.Executable is an absolute path.
func New(o Options) (*Runtime, error) {
	switch {
	case o.Executable == "":
		return nil, errors.New("claudecode: no executable: Options.Executable is required and the adapter does not search PATH")
	case !filepath.IsAbs(o.Executable):
		return nil, fmt.Errorf("claudecode: the executable %q is not an absolute path; the adapter does not search PATH", o.Executable)
	case o.MaxRecordBytes < 0:
		return nil, fmt.Errorf("claudecode: negative record limit %d", o.MaxRecordBytes)
	case o.VersionTimeout < 0:
		return nil, fmt.Errorf("claudecode: negative version timeout %s", o.VersionTimeout)
	}
	r := &Runtime{
		exe:            o.Executable,
		clock:          o.Clock,
		lookup:         o.LookupEnv,
		maxRecord:      o.MaxRecordBytes,
		versionTimeout: o.VersionTimeout,
	}
	if r.clock == nil {
		r.clock = realClock{}
	}
	if r.lookup == nil {
		r.lookup = os.LookupEnv
	}
	if r.maxRecord == 0 {
		r.maxRecord = DefaultMaxRecordBytes
	}
	if r.versionTimeout == 0 {
		r.versionTimeout = defaultVersionTimeout
	}
	return r, nil
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Describe runs the executable with --version, with the baseline environment and
// a bounded wait, and parses the leading version token. A success is cached; a
// failure is not. A run that fails, ends with a status other than 0, or prints
// something that is not a version is an error. It runs no agent.
func (r *Runtime) Describe(ctx context.Context) (agent.Description, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.version == "" {
		v, err := r.readVersion(ctx)
		if err != nil {
			return agent.Description{}, err
		}
		r.version = v
	}
	return agent.Description{
		Name:        Name,
		HostVersion: r.version,
		Capabilities: agent.Capabilities{
			SessionIDBeforeLaunch: true,
			StructuredOutput:      true,
			GracefulInterrupt:     true,
			StartupDetection:      true,
			LaunchReceipt:         true,
			RefusedCalls:          true,
			UsageReport:           true,
			StepCap:               true,
			CostCap:               true,
			Isolation:             isolationSupported,
			DelegationRemoval:     true,
			// Resume waits for M2. The host has neither read-only subagents nor
			// path-scoped rules that the adapter generates; both are post-MVP.
			Resume:            false,
			ReadOnlySubagents: false,
			ScopeRules:        false,
		},
		OwnedArgs:              slices.Clone(ownedArgs),
		OwnedEnv:               slices.Clone(ownedEnv),
		BaselineEnv:            slices.Clone(baselineEnv),
		MaxRoleDefinitionBytes: maxRoleDefinitionBytes,
		UsageForm:              domain.UsageFormSessionCumulative,
	}, nil
}

// cappedBuffer keeps the first limit bytes that are written to it.
type cappedBuffer struct {
	buf   []byte
	limit int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := c.limit - len(c.buf); room > 0 {
		c.buf = append(c.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// readVersion runs the executable with --version and returns the version token.
func (r *Runtime) readVersion(ctx context.Context) (string, error) {
	env, _ := buildEnv(agent.Request{}, r.lookup)
	var out cappedBuffer
	out.limit = maxVersionOutput
	p, err := process.Start(process.Spec{
		Path:      r.exe,
		Args:      []string{"--version"},
		Env:       env,
		Stdout:    &out,
		Interrupt: syscall.SIGKILL,
		Grace:     versionGrace,
		Clock:     r.clock,
	})
	if err != nil {
		return "", fmt.Errorf("claudecode: run %s --version: %w", r.exe, err)
	}
	select {
	case <-p.Done():
	case <-r.clock.After(r.versionTimeout):
		p.Stop()
		<-p.Done()
		return "", fmt.Errorf("claudecode: %s --version did not end within %s", r.exe, r.versionTimeout)
	case <-ctx.Done():
		p.Stop()
		<-p.Done()
		return "", fmt.Errorf("claudecode: %s --version: %w", r.exe, ctx.Err())
	}
	exit := p.Wait()
	switch {
	case exit.Signal != 0:
		return "", fmt.Errorf("claudecode: %s --version was killed by %s", r.exe, signalName(exit.Signal))
	case exit.Code != 0:
		return "", fmt.Errorf("claudecode: %s --version exited with status %d", r.exe, exit.Code)
	}
	v, ok := parseVersion(string(out.buf))
	if !ok {
		return "", fmt.Errorf("claudecode: %s --version printed %q, which is not a version", r.exe, token(string(out.buf)))
	}
	return v, nil
}

// versionPattern is what a version token looks like: it starts with a digit.
var versionPattern = regexp.MustCompile(`^[0-9][0-9A-Za-z.+_-]{0,127}$`)

// parseVersion returns the leading token of the first non-empty line, which
// is the version in "2.1.332 (Claude Code)".
func parseVersion(out string) (string, bool) {
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		return fields[0], versionPattern.MatchString(fields[0])
	}
	return "", false
}

// Resume is not supported until M2: it returns agent.ErrNotSupported.
func (r *Runtime) Resume(context.Context, domain.SessionID, agent.Request) (agent.Execution, error) {
	return nil, agent.ErrNotSupported
}

// envNamePattern is the form of an environment variable name that Bellona's
// records accept.
var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// check refuses a request that must not launch anything, and returns the
// resolved workspace. Nothing has been started when it fails. The errors match
// the sentinels of package agent where one exists, so that a caller can tell the
// kinds apart.
func check(req agent.Request) (workspace string, err error) {
	switch {
	case req.Timeouts.Grace <= 0:
		return "", fmt.Errorf("claudecode: the grace period must be positive, got %s", req.Timeouts.Grace)
	case req.Timeouts.Turn < 0:
		return "", fmt.Errorf("claudecode: negative Turn timeout %s", req.Timeouts.Turn)
	case req.Timeouts.Startup < 0:
		return "", fmt.Errorf("claudecode: negative startup timeout %s", req.Timeouts.Startup)
	case req.Limits.MaxAgentSteps < 0:
		return "", fmt.Errorf("claudecode: negative cap on agent steps %d", req.Limits.MaxAgentSteps)
	case req.Limits.MaxTurnCostUSD < 0 || math.IsNaN(req.Limits.MaxTurnCostUSD) || math.IsInf(req.Limits.MaxTurnCostUSD, 0):
		return "", fmt.Errorf("claudecode: the cost cap %v is not a finite number of 0 or more", req.Limits.MaxTurnCostUSD)
	case len(req.RoleDefinition) > maxRoleDefinitionBytes:
		return "", fmt.Errorf("claudecode: the role definition has %d bytes, at most %d fit in an argument: %w",
			len(req.RoleDefinition), maxRoleDefinitionBytes, agent.ErrRoleDefinitionTooLarge)
	case req.Customization != "" && !req.Customization.Valid():
		return "", fmt.Errorf("claudecode: %q is not a customization scope", string(req.Customization))
	}
	for i, arg := range req.ExtraArgs {
		if agent.OwnsArgument(ownedArgs, arg) {
			return "", fmt.Errorf("claudecode: extra argument %d, %q, is an option that the adapter sets itself: %w",
				i, arg, agent.ErrOwnedArgument)
		}
	}
	for i, name := range req.Env {
		switch {
		case slices.Contains(ownedEnv, name):
			return "", fmt.Errorf("claudecode: environment name %d, %q, is a variable that the adapter sets itself: %w",
				i, name, agent.ErrOwnedEnvironment)
		case !envNamePattern.MatchString(name):
			return "", fmt.Errorf("claudecode: environment name %d, %q, is not a variable name", i, name)
		}
	}
	if !filepath.IsAbs(req.Workspace) {
		return "", fmt.Errorf("claudecode: the workspace %q is not an absolute path", req.Workspace)
	}
	resolved, err := filepath.EvalSymlinks(req.Workspace)
	if err != nil {
		return "", fmt.Errorf("claudecode: the workspace: %w", err)
	}
	info, err := os.Stat(resolved)
	switch {
	case err != nil:
		return "", fmt.Errorf("claudecode: the workspace: %w", err)
	case !info.IsDir():
		return "", fmt.Errorf("claudecode: the workspace %q is not a directory", resolved)
	}
	return resolved, nil
}

// Start refuses an invalid request, or starts one claude -p process for the Turn
// and returns once it exists. The prompt is req.Instructions on standard input.
// The working directory is the workspace with its symbolic links resolved, which
// is also the Launch's workspace, because the host reports the directory it
// really runs in and the receipt is compared with it.
//
// The context bounds the execution: when it is done, the execution is stopped as
// by Cancel. A context that is already done refuses the start.
func (r *Runtime) Start(ctx context.Context, req agent.Request) (agent.Execution, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("claudecode: start: %w", err)
	}
	workspace, err := check(req)
	if err != nil {
		return nil, err
	}
	env, names := buildEnv(req, r.lookup)
	customization := req.Customization
	if customization == "" {
		customization = domain.CustomizationInherit
	}
	launch := agent.Launch{
		Workspace:      workspace,
		SessionID:      req.SessionID,
		Environment:    names,
		Customization:  customization,
		StepCapApplied: req.Limits.MaxAgentSteps > 0,
		CostCapApplied: req.Limits.MaxTurnCostUSD > 0,
	}
	if !req.MayDelegate {
		launch.RemovedTools = slices.Clone(delegationTools)
	}
	e := &execution{
		clock:     r.clock,
		launch:    launch,
		hasSchema: req.OutputSchema != "",
		timeouts:  req.Timeouts,
		maxRecord: r.maxRecord,
		events:    make(chan agent.Event, eventBuffer),
		ready:     make(chan struct{}),
		superDone: make(chan struct{}),
	}
	e.splitter = &lineSplitter{max: r.maxRecord, handle: e.handleLine, discarded: e.onDiscard}
	p, err := process.Start(process.Spec{
		Path:      r.exe,
		Args:      buildArgs(req),
		Dir:       workspace,
		Env:       env,
		Stdin:     []byte(req.Instructions),
		Stdout:    &outputSink{sink: req.Stdout, split: e.splitter, ready: e.ready},
		Stderr:    &outputSink{sink: req.Stderr},
		Interrupt: syscall.SIGINT,
		Grace:     req.Timeouts.Grace,
		Clock:     r.clock,
	})
	if err != nil {
		return nil, fmt.Errorf("claudecode: %w", err)
	}
	e.proc = p
	// The timers start now, before Start returns, so that a caller that advances
	// a fake clock right after Start cannot pass them. An unset timeout is a nil
	// channel: a duration of 0 would fire at once.
	var turn, startup <-chan time.Time
	if req.Timeouts.Turn > 0 {
		turn = r.clock.After(req.Timeouts.Turn)
	}
	if req.Timeouts.Startup > 0 {
		startup = r.clock.After(req.Timeouts.Startup)
	}
	e.emit(agent.EventLaunched, launchedData{PID: p.PID()})
	close(e.ready)
	go e.supervise(ctx, turn, startup)
	return e, nil
}

// outputSink is the writer that the supervisor of the process drains an output
// stream into. It passes the raw bytes on to the caller's sink first, and then,
// for standard output, to the line splitter. It never fails, because the
// supervisor drops a sink after its first error, and the parser must go on when
// the caller's sink fails. The caller's sink is dropped after its first error or
// short write.
//
// The two streams are written from two goroutines. A caller that passes one
// writer for both must make it safe for concurrent use.
type outputSink struct {
	sink   io.Writer
	split  io.Writer     // nil for standard error
	ready  chan struct{} // nil for standard error; closed when the execution is complete
	failed bool
}

func (s *outputSink) Write(p []byte) (int, error) {
	if s.ready != nil {
		// The splitter acts on the execution, which is complete only when Start
		// has set the process and reported the launch.
		<-s.ready
	}
	if s.sink != nil && !s.failed {
		if n, err := s.sink.Write(p); err != nil || n < len(p) {
			s.failed = true
		}
	}
	if s.split != nil {
		s.split.Write(p) //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write); the raw bytes already reached the log sink
	}
	return len(p), nil
}
