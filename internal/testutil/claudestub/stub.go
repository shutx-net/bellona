// Package claudestub is a stand-in for the Claude Code CLI (version 2.1.332,
// SPEC §11.3) for tests, so that no test ever runs the real CLI. It writes the
// stream-json records that SPEC §11.3 records, and it reproduces the signal,
// child-process, flood and receipt behaviours that the adapter and engine
// tests need. Only _test.go files import it.
//
// The stub is the test binary itself. A test package routes the calls that
// are meant for the stub through its TestMain, and starts the stub through the
// path that Install returns:
//
//	func TestMain(m *testing.M) {
//		if code, ok := claudestub.Run(os.Args[0], os.Args[1:], os.Stdin, os.Stdout, os.Stderr); ok {
//			syscall.Exit(code)
//		}
//		os.Exit(m.Run())
//	}
//
// The example ends the stub with syscall.Exit and not with os.Exit: under
// -race, os.Exit(0) costs one second of real time, which a helper process has
// no use for. Run never ends the process itself; it returns the exit code.
//
// A test never starts a program by the name claude, which would reach the real
// CLI through the search path. It starts Install(t) by its absolute path.
//
// # Behaviour
//
// An agent run needs -p (or --print), --output-format stream-json and
// --verbose, and reads the prompt from standard input. It ignores positional
// arguments. --version prints the version line and nothing else. The
// scenario, which says what the run does, is a line in the prompt (see
// Directive and Scenario); a prompt without one gets the default success
// scenario.
//
// A run does these things in this order, and each step that the scenario does
// not ask for is skipped:
//
//  1. It installs its signal handling for SIGINT and SIGTERM, and then writes
//     the line "stub: ready" to standard error, before anything on standard
//     output. The signals that arrive before the scenario is known wait in a
//     queue and are handled once it is.
//  2. It reads the prompt to the end and parses the directive.
//  3. RecordLaunch, then SpawnChild (the child holds its lock before the init
//     event; the stub_child record follows the init event, so that the init
//     event stays the first record on standard output), then HangBeforeInit.
//  4. The init event, then the stub_child, stub_env and stub_args records.
//  5. The api_retry events and the rate_limit_event.
//  6. One assistant record with a text block and a tool_use block named Read.
//  7. WriteFiles, then Barrier.
//  8. FloodBytes and OversizedRecord, then HangBeforeResult.
//  9. The result record, then LingerAfterResult, then the exit.
//
// Every record is one line of compact JSON. The queued signals are looked at
// between the steps and at every blocking point. A blocking point also ends
// when the real-time lifetime of the scenario ends, with code 3, so that a
// failing test leaks no process.
//
// WriteFiles stands in for an Implementer that changes the files of its
// worktree, and Barrier for the proof that two agent processes run at the same
// time: every party that reaches the barrier waits there until the test, which
// holds the Barrier that NewBarrier returned, has seen all of them arrive and
// releases them. A test waits for the arrival, never for a delay.
//
// The lines that the stub writes to standard error at its blocking points
// (the *Line constants) are there for tests: a test waits for one instead of
// sleeping.
//
// # Assumptions
//
// SPEC §11.3 lists the members of the init event but does not give the shape
// of every one. The stub assumes: plugins is a list of objects with name and
// path, mcp_servers a list of objects with name and status (empty by default),
// sandbox_enabled a boolean, the rate_limit_event an object with a
// rate_limit_info that holds status, resetsAt and rateLimitType, and the error
// status of an api_retry event an HTTP status. The opt-in run of the real CLI
// confirms or corrects them. The stub accepts any session ID, where the real
// CLI wants a UUID.
package claudestub

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode"

	"encoding/json/jsontext"
	json "encoding/json/v2"
)

// The identity of the stub and of its child.
const (
	// Version is the Claude Code version that the stub stands in for.
	Version = "2.1.332"
	// ProgramName is the base name of the program that runs as the stub.
	ProgramName = "claude"
	// ChildProgramName is the base name of the program that runs as the
	// stub's child, see Scenario.SpawnChild.
	ChildProgramName = "claude-stub-child"
	// DirectivePrefix starts the line of a prompt that carries a Scenario. A
	// space and the JSON of the Scenario follow it.
	DirectivePrefix = "BELLONA-STUB"
)

// Defaults that a test can rely on.
const (
	// DefaultModel is the model that the stub reports and that serves the
	// Turn, unless --model or Scenario.Receipt.Model names another.
	DefaultModel = "claude-stub-model"
	// DefaultCostUSD is the total cost that a full usage reports.
	DefaultCostUSD = 0.0123
	// DefaultOutput is the structured output of a success result when
	// --json-schema was given and Scenario.Output is empty: a valid
	// Implementation result.
	DefaultOutput = `{"schemaVersion":1,"status":"implemented","summary":"done by the stub","reportedChangedFiles":[],"issues":[]}`
)

// The lines that the stub writes to standard error. A test waits for a line
// instead of sleeping.
const (
	// ReadyLine follows the installation of the signal handling.
	ReadyLine = "stub: ready"
	// HangingBeforeInitLine is written before Scenario.HangBeforeInit blocks.
	HangingBeforeInitLine = "stub: hanging before init"
	// HangingBeforeResultLine is written before Scenario.HangBeforeResult
	// blocks.
	HangingBeforeResultLine = "stub: hanging before result"
	// LingeringAfterResultLine is written before Scenario.LingerAfterResult
	// blocks.
	LingeringAfterResultLine = "stub: lingering after result"
	// IgnoredInterruptLine and IgnoredTerminateLine are written for each
	// SIGINT and SIGTERM that Scenario.IgnoreSignals made the stub ignore.
	IgnoredInterruptLine = "stub: ignored SIGINT"
	IgnoredTerminateLine = "stub: ignored SIGTERM"
	// BarrierTimeoutLine is written when Scenario.Barrier ends the stub with
	// code 3 because the stub did not pass the barrier: it could not connect,
	// the barrier closed the connection without a release line, or the lifetime
	// ended first. In the last case the line "stub: the lifetime ended" follows;
	// in the others a line that names the cause does.
	BarrierTimeoutLine = "stub: barrier not passed"
)

// defaultLifetime is the real-time life of a blocking point when the scenario
// does not give one.
const defaultLifetime = 60 * time.Second

// defaultTools is the tool list that the stub reports, as 2.1.332 gives it to
// the model (SPEC §11.3, Subagents).
var defaultTools = []string{
	"Task", "Bash", "Glob", "Grep", "Read", "Edit", "Write",
	"WebFetch", "WebSearch",
	"Workflow", "RemoteTrigger", "SendMessage", "ListAgents",
	"CronCreate", "ScheduleWakeup",
}

// DefaultTools returns the tool list that the stub reports when no --tools
// option narrows it.
func DefaultTools() []string { return slices.Clone(defaultTools) }

// Run runs the stub or its child when the base name of argv0 says so, and
// returns the exit code the process must end with: ProgramName runs the stub
// (a stand-in for claude), ChildProgramName runs the child that the stub
// starts, and any other name returns handled false and runs nothing. The
// streams and the arguments come in as parameters: the caller passes os.Args
// without the program name and the standard streams. Run never ends the
// process.
func Run(argv0 string, args []string, stdin io.Reader, stdout, stderr io.Writer) (code int, handled bool) {
	switch filepath.Base(argv0) {
	case ProgramName:
		return runStub(args, stdin, stdout, stderr), true
	case ChildProgramName:
		return runChild(args, stdout, stderr), true
	}
	return 0, false
}

// Install returns the path of a symbolic link named claude, in a fresh
// directory from tb.TempDir(), that points to the running test binary. The
// test binary must dispatch to Run in its TestMain. A test hands the path to
// the program under test as the Claude Code executable.
func Install(tb testing.TB) string {
	tb.Helper()
	exe, err := os.Executable()
	if err != nil {
		tb.Fatalf("claudestub: %v", err)
	}
	link := filepath.Join(tb.TempDir(), ProgramName)
	if err := os.Symlink(exe, link); err != nil {
		tb.Fatalf("claudestub: %v", err)
	}
	return link
}

// ---------------------------------------------------------------------------
// The arguments
// ---------------------------------------------------------------------------

// valueOptions take one value; listOptions take values until the next option,
// so that, as in the real CLI, they absorb a prompt that follows them. Every
// other option is a flag. The stub knows only the options that it reads or
// that an adapter is likely to pass.
var (
	valueOptions = []string{
		"--output-format", "--input-format", "--json-schema", "--session-id", "--resume", "-r",
		"--model", "--effort", "--max-turns", "--max-budget-usd", "--append-system-prompt",
		"--system-prompt", "--permission-mode", "--settings", "--setting-sources",
	}
	listOptions = []string{
		"--tools", "--disallowedTools", "--disallowed-tools", "--allowedTools", "--allowed-tools",
		"--add-dir",
	}
)

// options are the options that the stub reads.
type options struct {
	version        bool
	print          bool
	verbose        bool
	schema         bool // --json-schema was given
	outputFormat   string
	sessionID      string
	model          string
	permissionMode string
	maxTurns       int
	toolsGiven     bool
	tools          []string
	disallowed     []string
}

// parseArgs reads the arguments. A positional argument is skipped.
func parseArgs(args []string) (options, error) {
	var o options
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if len(arg) < 2 || arg[0] != '-' {
			continue
		}
		name, inline, hasInline := arg, "", false
		if strings.HasPrefix(arg, "--") {
			name, inline, hasInline = strings.Cut(arg, "=")
		}
		var values []string
		switch {
		case slices.Contains(listOptions, name):
			if hasInline {
				values = []string{inline}
				break
			}
			for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				values = append(values, args[i])
			}
		case slices.Contains(valueOptions, name):
			switch {
			case hasInline:
				values = []string{inline}
			case i+1 < len(args):
				i++
				values = []string{args[i]}
			default:
				return o, fmt.Errorf("option '%s' argument missing", name)
			}
		}
		first := ""
		if len(values) > 0 {
			first = values[0]
		}
		switch name {
		case "--version", "-v", "-V":
			o.version = true
		case "-p", "--print":
			o.print = true
		case "--verbose":
			o.verbose = true
		case "--json-schema":
			o.schema = true
		case "--output-format":
			o.outputFormat = first
		case "--session-id":
			o.sessionID = first
		case "--model":
			o.model = first
		case "--permission-mode":
			o.permissionMode = first
		case "--max-turns":
			o.maxTurns, _ = strconv.Atoi(first)
		case "--tools":
			o.toolsGiven = true
			o.tools = append(o.tools, splitNames(values)...)
		case "--disallowedTools", "--disallowed-tools":
			o.disallowed = append(o.disallowed, splitNames(values)...)
		}
	}
	return o, nil
}

// splitNames splits each value at commas and white space and drops the empty
// pieces.
func splitNames(values []string) []string {
	var out []string
	for _, v := range values {
		out = append(out, strings.FieldsFunc(v, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })...)
	}
	return out
}

// checkAgentForm refuses an agent run that lacks the print mode, the
// streaming output format or --verbose, which the real CLI needs together for
// stream-json.
func (o options) checkAgentForm() error {
	switch {
	case !o.print:
		return errors.New("the stub runs only with -p (--print)")
	case o.outputFormat != "stream-json":
		return errors.New("the stub runs only with --output-format stream-json")
	case !o.verbose:
		return errors.New("--output-format stream-json requires --verbose")
	}
	return nil
}

// ---------------------------------------------------------------------------
// The records
// ---------------------------------------------------------------------------

type initRecord struct {
	Type              string      `json:"type"`
	Subtype           string      `json:"subtype"`
	Cwd               string      `json:"cwd"`
	SessionID         string      `json:"session_id"`
	Tools             []string    `json:"tools"`
	MCPServers        []mcpServer `json:"mcp_servers"`
	Model             string      `json:"model"`
	PermissionMode    string      `json:"permissionMode"`
	APIKeySource      string      `json:"apiKeySource"`
	ClaudeCodeVersion string      `json:"claude_code_version"`
	Plugins           []plugin    `json:"plugins"`
	SandboxEnabled    bool        `json:"sandbox_enabled"`
}

type mcpServer struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

type plugin struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type assistantRecord struct {
	Type      string           `json:"type"`
	Message   assistantMessage `json:"message"`
	SessionID string           `json:"session_id"`
}

type assistantMessage struct {
	Role    string         `json:"role"`
	Model   string         `json:"model"`
	Content []contentBlock `json:"content"`
}

type contentBlock struct {
	Type  string         `json:"type"`
	Text  string         `json:"text,omitzero"`
	ID    string         `json:"id,omitzero"`
	Name  string         `json:"name,omitzero"`
	Input jsontext.Value `json:"input,omitzero"`
}

type retryRecord struct {
	Type         string `json:"type"`
	Subtype      string `json:"subtype"`
	Attempt      int    `json:"attempt"`
	MaxRetries   int    `json:"max_retries"`
	RetryDelayMS int    `json:"retry_delay_ms"`
	ErrorStatus  int    `json:"error_status"`
	SessionID    string `json:"session_id"`
}

type rateLimitRecord struct {
	Type      string        `json:"type"`
	Info      rateLimitInfo `json:"rate_limit_info"`
	SessionID string        `json:"session_id"`
}

type rateLimitInfo struct {
	Status        string `json:"status"`
	ResetsAt      int64  `json:"resetsAt"`
	RateLimitType string `json:"rateLimitType"`
}

type childRecord struct {
	Type string `json:"type"`
	PID  int    `json:"pid"`
}

type envRecord struct {
	Type  string   `json:"type"`
	Names []string `json:"names"`
}

type argsRecord struct {
	Type string   `json:"type"`
	Args []string `json:"args"`
}

type resultRecord struct {
	Type              string                `json:"type"`
	Subtype           string                `json:"subtype"`
	IsError           bool                  `json:"is_error"`
	TerminalReason    string                `json:"terminal_reason"`
	DurationMS        int64                 `json:"duration_ms"`
	NumTurns          int                   `json:"num_turns"`
	Result            string                `json:"result"`
	SessionID         string                `json:"session_id"`
	PermissionDenials []deniedCall          `json:"permission_denials"`
	StructuredOutput  jsontext.Value        `json:"structured_output,omitzero"`
	TotalCostUSD      *float64              `json:"total_cost_usd,omitzero"`
	Usage             *usage                `json:"usage,omitzero"`
	ModelUsage        map[string]modelUsage `json:"modelUsage,omitzero"`
	SubagentStats     *subagentStats        `json:"subagent_stats,omitzero"`
}

type deniedCall struct {
	ToolName  string         `json:"tool_name"`
	ToolUseID string         `json:"tool_use_id"`
	ToolInput jsontext.Value `json:"tool_input"`
}

type usage struct {
	InputTokens              *int `json:"input_tokens,omitzero"`
	OutputTokens             *int `json:"output_tokens,omitzero"`
	CacheReadInputTokens     *int `json:"cache_read_input_tokens,omitzero"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens,omitzero"`
}

type modelUsage struct {
	InputTokens              *int     `json:"inputTokens,omitzero"`
	OutputTokens             *int     `json:"outputTokens,omitzero"`
	CacheReadInputTokens     *int     `json:"cacheReadInputTokens,omitzero"`
	CacheCreationInputTokens *int     `json:"cacheCreationInputTokens,omitzero"`
	CostUSD                  *float64 `json:"costUSD,omitzero"`
}

type subagentStats struct {
	Spawned int `json:"spawned"`
}

func ptr[T any](v T) *T { return &v }

// ---------------------------------------------------------------------------
// The run
// ---------------------------------------------------------------------------

// outcome says how a step of the run ended: proceed goes on, every other value
// ends the run.
type outcome int

const (
	proceed     outcome = iota
	interrupted         // SIGINT, not ignored
	terminated          // SIGTERM, not ignored
	expired             // the lifetime ended
	failed              // the stub itself failed: failCode and failMsg
)

// lockedWriter makes a writer safe for the flood goroutines and the main
// goroutine to share.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// stub is one agent run.
type stub struct {
	opts      options
	sc        Scenario
	stdout    io.Writer
	stderr    io.Writer
	args      []string
	sigs      chan os.Signal
	lifetime  *time.Timer
	start     time.Time
	sessionID string
	model     string
	childPID  int
	finished  bool // the result step is behind the run
	failCode  int
	failMsg   string
}

// runStub is the program of the stub: ProgramName.
func runStub(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, err := parseArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err) //nolint:errcheck // the stub reports through its exit code and its stderr; a failed diagnostic write surfaces as a failed assertion in the test that reads it
		return 1
	}
	if opts.version {
		io.WriteString(stdout, Version+" (Claude Code)\n") //nolint:errcheck // a failed write surfaces as a failed assertion in the test that reads the stub's output
		return 0
	}
	if err := opts.checkAgentForm(); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err) //nolint:errcheck // the stub reports through its exit code and its stderr; a failed diagnostic write surfaces as a failed assertion in the test that reads it
		return 1
	}

	s := &stub{
		opts:      opts,
		args:      args,
		stdout:    &lockedWriter{w: stdout},
		stderr:    &lockedWriter{w: stderr},
		sigs:      make(chan os.Signal, 8),
		lifetime:  time.NewTimer(defaultLifetime),
		start:     time.Now(),
		sessionID: opts.sessionID,
	}
	defer s.lifetime.Stop()
	if s.sessionID == "" {
		s.sessionID = newUUID()
	}

	// The signal handling comes first. Signals wait in the buffered channel
	// until the scenario says what to do with them.
	signal.Notify(s.sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(s.sigs)
	s.note(ReadyLine)

	prompt, o := s.readPrompt(stdin)
	if o != proceed {
		return s.end(o)
	}
	sc, err := parseDirective(prompt)
	if err != nil {
		fmt.Fprintf(stderr, "stub: %v\n", err) //nolint:errcheck // the stub reports through its exit code and its stderr; a failed diagnostic write surfaces as a failed assertion in the test that reads it
		return 2
	}
	s.sc = sc
	s.lifetime.Reset(sc.lifetime())
	s.model = cmp.Or(sc.Receipt.Model, opts.model, DefaultModel)

	for _, step := range []func() outcome{
		s.recordLaunch, s.spawnChild, s.hangBeforeInit, s.emitInit, s.emitReports,
		s.emitAPIRetries, s.emitRateLimit, s.emitAssistant, s.writeFiles, s.passBarrier,
		s.flood, s.oversized, s.hangBeforeResult, s.emitResult, s.linger,
	} {
		o := s.poll()
		if o == proceed {
			o = step()
		}
		if o != proceed {
			return s.end(o)
		}
	}
	if sc.ExitCode != nil {
		return *sc.ExitCode
	}
	return sc.kind().exit
}

// newUUID returns a random version-4 UUID.
func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// note writes a line to standard error, the stub's channel for the tests.
func (s *stub) note(line string) { io.WriteString(s.stderr, line+"\n") } //nolint:errcheck // a failed write surfaces as a failed assertion in the test that reads the stub's stderr

// fail ends the run with the stub's own failure.
func (s *stub) fail(code int, format string, args ...any) outcome {
	s.failCode, s.failMsg = code, "stub: "+fmt.Sprintf(format, args...)
	return failed
}

// emit writes one record as a line of compact JSON.
func (s *stub) emit(v any) outcome {
	b, err := json.Marshal(v)
	if err != nil {
		return s.fail(4, "cannot encode a record: %v", err)
	}
	if _, err := s.stdout.Write(append(b, '\n')); err != nil {
		return s.fail(4, "cannot write standard output: %v", err)
	}
	return proceed
}

// readPrompt reads the whole prompt. It waits for the end of file, for at most
// the default lifetime; a signal that comes meanwhile is handled later.
func (s *stub) readPrompt(stdin io.Reader) (string, outcome) {
	if stdin == nil {
		return "", proceed
	}
	type read struct {
		data []byte
		err  error
	}
	ch := make(chan read, 1)
	go func() {
		data, err := io.ReadAll(stdin)
		ch <- read{data, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			return "", s.fail(2, "cannot read the prompt: %v", r.err)
		}
		return string(r.data), proceed
	case <-s.lifetime.C:
		return "", expired
	}
}

// handle decides what a signal does.
func (s *stub) handle(sig os.Signal) outcome {
	if s.sc.IgnoreSignals {
		if sig == syscall.SIGTERM {
			s.note(IgnoredTerminateLine)
		} else {
			s.note(IgnoredInterruptLine)
		}
		return proceed
	}
	if sig == syscall.SIGTERM {
		return terminated
	}
	return interrupted
}

// poll looks at the queued signals and the lifetime without blocking.
func (s *stub) poll() outcome {
	for {
		select {
		case sig := <-s.sigs:
			if o := s.handle(sig); o != proceed {
				return o
			}
		case <-s.lifetime.C:
			return expired
		default:
			return proceed
		}
	}
}

// wait blocks until done is closed, and returns proceed then. A signal that
// is not ignored, or the end of the lifetime, ends the wait earlier. A nil
// done blocks until one of those.
func (s *stub) wait(done <-chan struct{}) outcome {
	for {
		select {
		case <-done:
			return proceed
		case sig := <-s.sigs:
			if o := s.handle(sig); o != proceed {
				return o
			}
		case <-s.lifetime.C:
			return expired
		}
	}
}

// end performs what the end of the run asks for and returns the exit code.
func (s *stub) end(o outcome) int {
	switch o {
	case interrupted:
		// A host that is interrupted ends its Turn: with the error result, or,
		// when it finishes in time, with its answer. Past the result there is
		// nothing left to write.
		if !s.finished {
			k := resultKinds[ResultDuringExecution]
			if s.sc.InterruptResult {
				k = resultKinds[ResultSuccess]
			}
			s.emit(s.buildResult(k))
			s.finished = true
		}
		return 0
	case terminated:
		return 143
	case expired:
		s.note("stub: the lifetime ended")
		return 3
	default:
		s.note(s.failMsg)
		return s.failCode
	}
}

// ---------------------------------------------------------------------------
// The steps
// ---------------------------------------------------------------------------

// recordLaunch appends the PID and the session ID to the file of the test.
func (s *stub) recordLaunch() outcome {
	if s.sc.RecordLaunch == "" {
		return proceed
	}
	f, err := os.OpenFile(s.sc.RecordLaunch, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return s.fail(2, "cannot record the launch: %v", err)
	}
	_, werr := fmt.Fprintf(f, "%d %s\n", os.Getpid(), s.sessionID)
	if err := errors.Join(werr, f.Close()); err != nil {
		return s.fail(2, "cannot record the launch: %v", err)
	}
	return proceed
}

// spawnChild starts the child in the stub's own process group and waits until
// it holds its lock.
func (s *stub) spawnChild() outcome {
	if !s.sc.SpawnChild {
		return proceed
	}
	exe, err := os.Executable()
	if err != nil {
		return s.fail(2, "cannot find the executable: %v", err)
	}
	// No SysProcAttr: the child stays in the process group of the stub. Its
	// standard output is a private pipe, so that it never holds the pipes of
	// the stub open; its standard input and error are /dev/null. The
	// environment is empty.
	cmd := &exec.Cmd{
		Path: exe,
		Args: []string{
			ChildProgramName, "hold-lock", s.sc.ChildLock,
			strconv.Itoa(int(s.sc.lifetime() / time.Second)),
		},
		Env: []string{},
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return s.fail(2, "cannot start the child: %v", err)
	}
	if err := cmd.Start(); err != nil {
		return s.fail(2, "cannot start the child: %v", err)
	}
	var handshake error
	done := make(chan struct{})
	go func() {
		defer close(done)
		line := make([]byte, len(lockedLine))
		if _, err := io.ReadFull(out, line); err != nil {
			handshake = err
		} else if string(line) != lockedLine {
			handshake = fmt.Errorf("unexpected handshake %q", line)
		}
	}()
	if o := s.wait(done); o != proceed {
		return o
	}
	if handshake != nil {
		return s.fail(2, "the child did not report that it holds the lock: %v", handshake)
	}
	s.childPID = cmd.Process.Pid
	go cmd.Wait() //nolint:errcheck // reaps the child when it ends while the stub still runs
	return proceed
}

func (s *stub) hangBeforeInit() outcome {
	if !s.sc.HangBeforeInit {
		return proceed
	}
	s.note(HangingBeforeInitLine)
	return s.wait(nil)
}

// emitInit writes the system/init event, the launch receipt of SPEC §11.3.
func (s *stub) emitInit() outcome {
	if s.sc.Receipt.OmitInit {
		return proceed
	}
	cwd := s.sc.Receipt.Cwd
	if cwd == "" {
		var err error
		if cwd, err = os.Getwd(); err != nil {
			return s.fail(2, "cannot find the working directory: %v", err)
		}
	}
	return s.emit(initRecord{
		Type:              "system",
		Subtype:           "init",
		Cwd:               cwd,
		SessionID:         cmp.Or(s.sc.Receipt.SessionID, s.sessionID),
		Tools:             s.tools(),
		MCPServers:        []mcpServer{},
		Model:             s.model,
		PermissionMode:    cmp.Or(s.opts.permissionMode, "default"),
		APIKeySource:      "none",
		ClaudeCodeVersion: Version,
		Plugins:           []plugin{{Name: "stub-plugin", Path: "/stub/plugins/stub-plugin"}},
		SandboxEnabled:    false,
	})
}

// tools is the tool list of the init event: the default list, or the --tools
// list, without every name of --disallowedTools, and with the names of
// Receipt.AddTools.
func (s *stub) tools() []string {
	base := defaultTools
	if s.opts.toolsGiven && !slices.Equal(s.opts.tools, []string{"default"}) {
		base = s.opts.tools
	}
	out := make([]string, 0, len(base)+len(s.sc.Receipt.AddTools))
	for _, name := range base {
		if !slices.Contains(s.opts.disallowed, name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, name := range s.sc.Receipt.AddTools {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// emitReports writes the stub_child, stub_env and stub_args records.
func (s *stub) emitReports() outcome {
	if s.childPID != 0 {
		if o := s.emit(childRecord{Type: "stub_child", PID: s.childPID}); o != proceed {
			return o
		}
	}
	if s.sc.ReportEnv {
		names := []string{}
		for _, kv := range os.Environ() {
			name, _, _ := strings.Cut(kv, "=")
			names = append(names, name)
		}
		slices.Sort(names)
		if o := s.emit(envRecord{Type: "stub_env", Names: names}); o != proceed {
			return o
		}
	}
	if s.sc.ReportArgs {
		return s.emit(argsRecord{Type: "stub_args", Args: append([]string{}, s.args...)})
	}
	return proceed
}

func (s *stub) emitAPIRetries() outcome {
	for attempt := 1; attempt <= s.sc.APIRetries; attempt++ {
		o := s.emit(retryRecord{
			Type:         "system",
			Subtype:      "api_retry",
			Attempt:      attempt,
			MaxRetries:   max(10, s.sc.APIRetries),
			RetryDelayMS: min(600<<min(attempt-1, 6), 40000),
			ErrorStatus:  503,
			SessionID:    s.sessionID,
		})
		if o != proceed {
			return o
		}
	}
	return proceed
}

func (s *stub) emitRateLimit() outcome {
	if !s.sc.RateLimit {
		return proceed
	}
	return s.emit(rateLimitRecord{
		Type:      "rate_limit_event",
		Info:      rateLimitInfo{Status: "allowed", ResetsAt: 1798761600, RateLimitType: "five_hour"},
		SessionID: s.sessionID,
	})
}

// emitAssistant writes one assistant record with a text block and a tool_use
// block named Read.
func (s *stub) emitAssistant() outcome {
	return s.emit(assistantRecord{
		Type: "assistant",
		Message: assistantMessage{
			Role:  "assistant",
			Model: s.model,
			Content: []contentBlock{
				{Type: "text", Text: "The stub reads a file."},
				{Type: "tool_use", ID: "toolu_stub_1", Name: "Read", Input: jsontext.Value(`{"file_path":"README.md"}`)},
			},
		},
		SessionID: s.sessionID,
	})
}

// writeFiles writes the files of Scenario.WriteFiles below the working
// directory, in the order of their names. It goes through os.Root, so that a
// symbolic link that leaves the working directory cannot take a file out of it.
func (s *stub) writeFiles() outcome {
	if len(s.sc.WriteFiles) == 0 {
		return proceed
	}
	root, err := os.OpenRoot(".")
	if err != nil {
		return s.fail(2, "cannot open the working directory: %v", err)
	}
	defer closeQuietly(root)
	for _, name := range slices.Sorted(maps.Keys(s.sc.WriteFiles)) {
		if dir := path.Dir(name); dir != "." {
			if err := root.MkdirAll(dir, 0o750); err != nil {
				return s.fail(2, "cannot write %q: %v", name, err)
			}
		}
		if err := root.WriteFile(name, []byte(s.sc.WriteFiles[name]), 0o644); err != nil {
			return s.fail(2, "cannot write %q: %v", name, err)
		}
	}
	return proceed
}

// passBarrier connects to the barrier of the scenario, reports the session ID of
// the run and waits for the line that releases it. The exchange runs in a
// goroutine so that the wait is the one of every blocking point: a signal that
// is not ignored, or the end of the lifetime, ends it.
func (s *stub) passBarrier() outcome {
	if s.sc.Barrier == "" {
		return proceed
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var failure error
	done := make(chan struct{})
	go func() {
		defer close(done)
		failure = s.crossBarrier(ctx)
	}()
	if o := s.wait(done); o != proceed {
		cancel()
		<-done
		if o == expired {
			s.note(BarrierTimeoutLine)
		}
		return o
	}
	if failure != nil {
		s.note(BarrierTimeoutLine)
		return s.fail(3, "%v", failure)
	}
	return proceed
}

// crossBarrier is the exchange with the barrier: it writes the session ID of
// the run, not the one that Receipt.SessionID reports, and a newline, and reads
// one line. A connection that ends before a whole line came in is a failure,
// not a release. Cancelling ctx ends the exchange.
func (s *stub) crossBarrier(ctx context.Context) error {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", s.sc.Barrier)
	if err != nil {
		return fmt.Errorf("cannot connect to the barrier %s: %w", s.sc.Barrier, err)
	}
	defer closeQuietly(conn)
	stop := context.AfterFunc(ctx, func() { closeQuietly(conn) })
	defer stop()
	if _, err := io.WriteString(conn, s.sessionID+"\n"); err != nil {
		return fmt.Errorf("cannot report to the barrier %s: %w", s.sc.Barrier, err)
	}
	if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
		return fmt.Errorf("the barrier %s did not release the stub: %w", s.sc.Barrier, err)
	}
	return nil
}

// closeQuietly closes c and drops the error: what it closes is a connection or a
// directory handle that the stub has no further use for.
func closeQuietly(c io.Closer) { _ = c.Close() }

// noiseLine is the size of a line of flood noise, newline included.
const noiseLine = 1024

var noisePad = bytes.Repeat([]byte{'x'}, noiseLine)

// noiseLineAt appends the noise line with the given number to buf: a JSON
// record of type stub_noise on standard output, a text line on standard error.
func noiseLineAt(buf []byte, n int, text bool) []byte {
	tail := 1 // the newline
	if text {
		buf = fmt.Appendf(buf, "stub stderr noise %d ", n)
	} else {
		buf = fmt.Appendf(buf, `{"type":"stub_noise","n":%d,"pad":"`, n)
		tail += len(`"}`)
	}
	buf = append(buf, noisePad[:noiseLine-tail-len(buf)]...)
	if !text {
		buf = append(buf, `"}`...)
	}
	return append(buf, '\n')
}

// writeNoise writes noise lines until it has written total bytes, or stop is
// set.
func writeNoise(w io.Writer, total int, text bool, stop *atomic.Bool) error {
	line := make([]byte, 0, noiseLine)
	for n, written := 0, 0; written < total; n++ {
		if stop.Load() {
			return nil
		}
		line = noiseLineAt(line[:0], n, text)
		if _, err := w.Write(line); err != nil {
			return err
		}
		written += len(line)
	}
	return nil
}

// flood writes FloodBytes of noise to both standard streams, concurrently. A
// signal that ends the run stops the writers first, so that nothing
// interleaves with what end writes.
func (s *stub) flood() outcome {
	total := s.sc.FloodBytes
	if total == 0 {
		return proceed
	}
	var (
		stop atomic.Bool
		wg   sync.WaitGroup
		mu   sync.Mutex
		werr error
	)
	for _, stream := range []struct {
		w    io.Writer
		text bool
	}{{s.stdout, false}, {s.stderr, true}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := writeNoise(stream.w, total, stream.text, &stop); err != nil {
				mu.Lock()
				werr = errors.Join(werr, err)
				mu.Unlock()
			}
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	if o := s.wait(done); o != proceed {
		stop.Store(true)
		select {
		case <-done:
			return o
		case <-s.lifetime.C:
			return expired
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if werr != nil {
		return s.fail(4, "cannot write the flood: %v", werr)
	}
	return proceed
}

const (
	oversizedHead = `{"type":"stub_oversized","pad":"`
	oversizedTail = `"}`
)

// oversized writes one record of exactly OversizedRecord bytes.
func (s *stub) oversized() outcome {
	n := s.sc.OversizedRecord
	if n == 0 {
		return proceed
	}
	b := make([]byte, 0, n+1)
	b = append(b, oversizedHead...)
	for len(b) < n-len(oversizedTail) {
		b = append(b, noisePad[:min(len(noisePad), n-len(oversizedTail)-len(b))]...)
	}
	b = append(b, oversizedTail...)
	b = append(b, '\n')
	if _, err := s.stdout.Write(b); err != nil {
		return s.fail(4, "cannot write standard output: %v", err)
	}
	return proceed
}

func (s *stub) hangBeforeResult() outcome {
	if !s.sc.HangBeforeResult {
		return proceed
	}
	s.note(HangingBeforeResultLine)
	return s.wait(nil)
}

// output is the structured output of a success result: Scenario.Output, else
// the default output when --json-schema was given, else none.
func (s *stub) output() jsontext.Value {
	switch {
	case len(s.sc.Output) > 0:
		return s.sc.Output
	case s.opts.schema:
		return jsontext.Value(DefaultOutput)
	}
	return nil
}

// buildResult assembles the result record of an outcome.
func (s *stub) buildResult(k resultKind) resultRecord {
	r := resultRecord{
		Type:              "result",
		Subtype:           k.subtype,
		IsError:           k.isError,
		TerminalReason:    k.terminal,
		DurationMS:        time.Since(s.start).Milliseconds(),
		NumTurns:          2,
		Result:            k.text,
		SessionID:         s.sessionID,
		PermissionDenials: []deniedCall{},
	}
	if k.subtype == "error_max_turns" && s.opts.maxTurns > 0 {
		r.NumTurns = s.opts.maxTurns
	}
	if k.subtype == "success" && !k.isError {
		r.StructuredOutput = s.output()
	}
	for _, d := range s.sc.Denials {
		input := d.Input
		if len(input) == 0 {
			input = jsontext.Value("{}")
		}
		r.PermissionDenials = append(r.PermissionDenials, deniedCall{ToolName: d.Tool, ToolUseID: d.ToolUseID, ToolInput: input})
	}
	if s.sc.SubagentsSpawned != nil {
		r.SubagentStats = &subagentStats{Spawned: *s.sc.SubagentsSpawned}
	}

	cost := DefaultCostUSD
	if s.sc.CostUSD != nil {
		cost = *s.sc.CostUSD
	}
	switch s.sc.Usage {
	case UsageNone:
	case UsagePartial:
		r.Usage = &usage{InputTokens: ptr(1200), OutputTokens: ptr(300)}
		r.ModelUsage = map[string]modelUsage{
			s.model: {InputTokens: ptr(1200), OutputTokens: ptr(300), CostUSD: ptr(cost)},
		}
	default:
		// The cache read is 0, a reported zero that an adapter must keep.
		r.TotalCostUSD = ptr(cost)
		r.Usage = &usage{
			InputTokens: ptr(1200), OutputTokens: ptr(300),
			CacheReadInputTokens: ptr(0), CacheCreationInputTokens: ptr(5300),
		}
		r.ModelUsage = map[string]modelUsage{
			s.model: {
				InputTokens: ptr(1200), OutputTokens: ptr(300),
				CacheReadInputTokens: ptr(0), CacheCreationInputTokens: ptr(5300),
				CostUSD: ptr(cost),
			},
		}
	}
	return r
}

// emitResult writes the result of the scenario, unless it is none.
func (s *stub) emitResult() outcome {
	defer func() { s.finished = true }()
	if s.sc.Result == ResultNone {
		return proceed
	}
	return s.emit(s.buildResult(s.sc.kind()))
}

func (s *stub) linger() outcome {
	if !s.sc.LingerAfterResult {
		return proceed
	}
	s.note(LingeringAfterResultLine)
	return s.wait(nil)
}
