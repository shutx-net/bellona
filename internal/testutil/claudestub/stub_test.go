package claudestub_test

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"encoding/json/jsontext"
	json "encoding/json/v2"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/testutil/claudestub"
)

// TestMain is the whole integration of a test package: the calls that are
// meant for the stub or its child run through Run, and everything else is a
// test run. syscall.Exit skips the exit hooks: under -race, os.Exit(0) would
// make the race runtime sleep for a second before the process ends.
func TestMain(m *testing.M) {
	if code, ok := claudestub.Run(os.Args[0], os.Args[1:], os.Stdin, os.Stdout, os.Stderr); ok {
		syscall.Exit(code)
	}
	os.Exit(m.Run())
}

// safety only turns a hang into a failure. No test waits for it on the success
// path, and no test sleeps: each one waits on a record, a line, an exit or a
// lock.
const safety = 30 * time.Second

// baseArgs is the argument vector of an agent run.
var baseArgs = []string{"-p", "--output-format", "stream-json", "--verbose"}

func ptr[T any](v T) *T { return &v }

// args returns the arguments of an agent run with more options.
func args(more ...string) []string { return append(slices.Clone(baseArgs), more...) }

// prompt returns a prompt that carries the scenario in the middle of other text.
func prompt(sc claudestub.Scenario) string {
	return "Implement the task.\n" + claudestub.Directive(sc) + "Then stop.\n"
}

// ---------------------------------------------------------------------------
// Running the stub
// ---------------------------------------------------------------------------

// stream collects the lines of one output stream and keeps its raw text.
type stream struct {
	mu      sync.Mutex
	raw     bytes.Buffer
	pending []byte
	lines   []string
	pos     int
	wake    chan struct{}
	closed  chan struct{}
}

func newStream() *stream {
	return &stream{wake: make(chan struct{}, 1), closed: make(chan struct{})}
}

func (s *stream) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.raw.Write(p)
	s.pending = append(s.pending, p...)
	for {
		i := bytes.IndexByte(s.pending, '\n')
		if i < 0 {
			break
		}
		s.lines = append(s.lines, string(s.pending[:i]))
		s.pending = s.pending[i+1:]
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return len(p), nil
}

// next returns the next line that no earlier call returned, waiting for it. It
// returns false when the stream is complete or ctx ends.
func (s *stream) next(ctx context.Context) (string, bool) {
	take := func() (string, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.pos < len(s.lines) {
			s.pos++
			return s.lines[s.pos-1], true
		}
		return "", false
	}
	for {
		if line, ok := take(); ok {
			return line, true
		}
		select {
		case <-s.wake:
		case <-s.closed:
			return take()
		case <-ctx.Done():
			return "", false
		}
	}
}

// all returns every complete line so far.
func (s *stream) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lines)
}

func (s *stream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.raw.String()
}

func (s *stream) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.raw.Len()
}

// launch describes one start of the stub.
type launch struct {
	args   []string // nil: baseArgs
	prompt string   // written to standard input
	env    []string // the whole environment of the stub; nil: empty
	dir    string   // working directory; empty: a new t.TempDir()
	shared bool     // one writer for standard output and standard error
	open   bool     // standard input stays open: the test writes the prompt
}

// host is a started stub.
type host struct {
	t       *testing.T
	ctx     context.Context
	cmd     *exec.Cmd
	out     *stream
	errs    *stream
	stdin   interface{ Write([]byte) (int, error) }
	closeIn func() error
	done    chan struct{}
}

// start runs the stub, which is always the path from Install, never the bare
// name claude. The environment is explicit, so that nothing of the user's
// reaches the stub and the working directory is not steered by a PWD. The stub
// runs in a process group of its own, which the cleanup kills.
func (l launch) start(t *testing.T) *host {
	t.Helper()
	exe := claudestub.Install(t)
	argv := l.args
	if argv == nil {
		argv = baseArgs
	}
	cmd := exec.Command(exe, argv...)
	cmd.Dir = cmp.Or(l.dir, t.TempDir())
	cmd.Env = append([]string{}, l.env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = safety

	h := &host{t: t, cmd: cmd, out: newStream(), errs: newStream(), done: make(chan struct{})}
	cmd.Stdout = h.out
	cmd.Stderr = h.errs
	if l.shared {
		cmd.Stderr = h.out
	}
	if l.open {
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		h.stdin, h.closeIn = in, in.Close
	} else {
		cmd.Stdin = strings.NewReader(l.prompt)
	}
	var cancel context.CancelFunc
	h.ctx, cancel = context.WithTimeout(t.Context(), safety)
	t.Cleanup(cancel)

	if err := cmd.Start(); err != nil {
		t.Fatalf("start the stub: %v", err)
	}
	go func() {
		cmd.Wait() //nolint:errcheck // reaps the stub; the test reads its exit from cmd.ProcessState, which Wait sets
		close(h.out.closed)
		close(h.errs.closed)
		close(h.done)
	}()
	t.Cleanup(h.reap)
	return h
}

// reap makes sure that nothing of the test outlives it: SIGKILL to the whole
// group, the stub and the child it may have started, and then the end of the
// stub. The group may be gone already.
func (h *host) reap() {
	syscall.Kill(-h.cmd.Process.Pid, syscall.SIGKILL) //nolint:errcheck // cleanup: the group may be gone already (ESRCH)
	select {
	case <-h.done:
	case <-time.After(safety):
		h.t.Errorf("the stub did not end %s after SIGKILL to its process group", safety)
	}
}

// exit is how the stub ended.
type exit struct {
	code   int
	signal syscall.Signal
}

// wait waits for the end of the stub and its output.
func (h *host) wait() exit {
	h.t.Helper()
	select {
	case <-h.done:
	case <-h.ctx.Done():
		h.t.Fatalf("the stub did not end; standard output so far: %q, standard error: %q", h.out.all(), h.errs.all())
	}
	status := h.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if status.Signaled() {
		return exit{code: -1, signal: status.Signal()}
	}
	return exit{code: status.ExitStatus()}
}

// exited reports, without waiting, whether the stub has ended.
func (h *host) exited() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

func (h *host) signal(sig syscall.Signal) {
	h.t.Helper()
	if err := syscall.Kill(h.cmd.Process.Pid, sig); err != nil {
		h.t.Fatalf("send %v: %v", sig, err)
	}
}

func (h *host) killGroup() {
	h.t.Helper()
	if err := syscall.Kill(-h.cmd.Process.Pid, syscall.SIGKILL); err != nil {
		h.t.Fatalf("SIGKILL to the group: %v", err)
	}
}

// waitStderr waits for a line of standard error.
func (h *host) waitStderr(want string) {
	h.t.Helper()
	for {
		line, ok := h.errs.next(h.ctx)
		if !ok {
			h.t.Fatalf("standard error has no line %q; it has %q", want, h.errs.all())
		}
		if line == want {
			return
		}
	}
}

// record waits for the next standard output record that match accepts.
func (h *host) record(what string, match func(rec) bool) rec {
	h.t.Helper()
	for {
		line, ok := h.out.next(h.ctx)
		if !ok {
			h.t.Fatalf("standard output has no %s record; it has %q", what, h.out.all())
		}
		if r := parse(h.t, line); match(r) {
			return r
		}
	}
}

func (h *host) recordOfKind(kind string) rec {
	h.t.Helper()
	return h.record(kind, func(r rec) bool { return kindOf(r) == kind })
}

// records returns every standard output record, after the stub has ended.
func (h *host) records() []rec {
	h.t.Helper()
	var out []rec
	for _, line := range h.out.all() {
		out = append(out, parse(h.t, line))
	}
	return out
}

// result returns the one result record of a finished run.
func (h *host) result() rec {
	h.t.Helper()
	var found []rec
	for _, r := range h.records() {
		if kindOf(r) == "result" {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		h.t.Fatalf("want one result record, have %d in %q", len(found), h.out.all())
	}
	return found[0]
}

// ---------------------------------------------------------------------------
// Reading records
// ---------------------------------------------------------------------------

type rec = map[string]any

func parse(t *testing.T, line string) rec {
	t.Helper()
	var r rec
	if err := json.Unmarshal([]byte(line), &r); err != nil {
		t.Fatalf("a standard output line is not a JSON object: %v\n%.200s", err, line)
	}
	return r
}

// kindOf names a record: its type, and for a system record also its subtype.
func kindOf(r rec) string {
	typ, _ := r["type"].(string)
	if sub, ok := r["subtype"].(string); ok && typ == "system" {
		return typ + "/" + sub
	}
	return typ
}

func kinds(rs []rec) []string {
	var out []string
	for _, r := range rs {
		out = append(out, kindOf(r))
	}
	return out
}

func get[T any](t *testing.T, r rec, key string) T {
	t.Helper()
	v, ok := r[key]
	if !ok {
		t.Fatalf("the record has no member %q: %v", key, r)
	}
	got, ok := v.(T)
	if !ok {
		t.Fatalf("member %q is %T, want %T: %v", key, v, *new(T), r)
	}
	return got
}

func absent(t *testing.T, r rec, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if v, ok := r[key]; ok {
			t.Errorf("the record must have no member %q, it has %v", key, v)
		}
	}
}

func strs(t *testing.T, v any) []string {
	t.Helper()
	list, ok := v.([]any)
	if !ok {
		t.Fatalf("%v is %T, want a list", v, v)
	}
	out := []string{}
	for _, e := range list {
		s, ok := e.(string)
		if !ok {
			t.Fatalf("%v in a list of names is %T", e, e)
		}
		out = append(out, s)
	}
	return out
}

func decode(t *testing.T, text string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("%q is not JSON: %v", text, err)
	}
	return v
}

func wantExit(t *testing.T, got exit, code int) {
	t.Helper()
	if got.code != code || got.signal != 0 {
		t.Errorf("the stub ended with code %d, signal %v; want code %d", got.code, got.signal, code)
	}
}

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// ---------------------------------------------------------------------------
// Install and Run
// ---------------------------------------------------------------------------

func TestInstallReturnsALinkNamedClaudeToTheTestBinary(t *testing.T) {
	a, b := claudestub.Install(t), claudestub.Install(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{a, b} {
		if !filepath.IsAbs(p) || filepath.Base(p) != "claude" {
			t.Errorf("Install returned %q, want an absolute path named claude", p)
		}
		if target, err := os.Readlink(p); err != nil || target != exe {
			t.Errorf("%s points to %q (%v), want %q", p, target, err, exe)
		}
	}
	if filepath.Dir(a) == filepath.Dir(b) {
		t.Errorf("two calls share the directory %s", filepath.Dir(a))
	}
}

func TestRunDispatchesOnTheBaseNameOfTheProgram(t *testing.T) {
	var out, errs bytes.Buffer
	if code, handled := claudestub.Run("/elsewhere/other", []string{"--version"}, nil, &out, &errs); handled || code != 0 || out.Len()+errs.Len() != 0 {
		t.Errorf("another program: code %d, handled %v, output %q %q; want 0, false and nothing", code, handled, out.String(), errs.String())
	}
	if _, handled := claudestub.Run("/elsewhere/claude-code", nil, nil, &out, &errs); handled {
		t.Error("claude-code is not the stub")
	}
	if code, handled := claudestub.Run("/elsewhere/claude", []string{"--version"}, nil, &out, &errs); !handled || code != 0 || out.String() != "2.1.332 (Claude Code)\n" {
		t.Errorf("claude: code %d, handled %v, output %q", code, handled, out.String())
	}
	errs.Reset()
	if code, handled := claudestub.Run("/elsewhere/claude-stub-child", nil, nil, &out, &errs); !handled || code != 2 || !strings.Contains(errs.String(), "usage") {
		t.Errorf("the child without a mode: code %d, handled %v, standard error %q; want 2, true and a usage message", code, handled, errs.String())
	}
}

// ---------------------------------------------------------------------------
// The arguments
// ---------------------------------------------------------------------------

func TestVersionPrintsTheVersionLineAndNothingElse(t *testing.T) {
	for _, flag := range []string{"--version", "-v"} {
		t.Run(flag, func(t *testing.T) {
			h := launch{args: []string{flag}}.start(t)
			wantExit(t, h.wait(), 0)
			if got := h.out.text(); got != "2.1.332 (Claude Code)\n" {
				t.Errorf("standard output %q", got)
			}
			if got := h.errs.text(); got != "" {
				t.Errorf("standard error %q, want nothing", got)
			}
		})
	}
}

func TestAnAgentRunNeedsThePrintModeTheStreamFormatAndVerbose(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no print mode", []string{"--output-format", "stream-json", "--verbose"}, "-p"},
		{"no output format", []string{"-p", "--verbose"}, "--output-format"},
		{"another output format", []string{"-p", "--output-format", "json", "--verbose"}, "stream-json"},
		{"no verbose", []string{"-p", "--output-format", "stream-json"}, "--verbose"},
		{"a missing value", []string{"-p", "--verbose", "--output-format"}, "argument missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := launch{args: tc.args, prompt: "hello\n"}.start(t)
			wantExit(t, h.wait(), 1)
			if got := h.errs.text(); !strings.HasPrefix(got, "Error: ") || !strings.Contains(got, tc.want) || strings.Contains(got, claudestub.ReadyLine) {
				t.Errorf("standard error %q, want an error that names %q and no ready line", got, tc.want)
			}
			if got := h.out.text(); got != "" {
				t.Errorf("standard output %q, want nothing", got)
			}
		})
	}
}

func TestTheLongFormsAndTheEqualsFormAreAccepted(t *testing.T) {
	h := launch{args: []string{"--print", "--output-format=stream-json", "--verbose"}}.start(t)
	wantExit(t, h.wait(), 0)
	if got := kinds(h.records()); !slices.Equal(got, []string{"system/init", "assistant", "result"}) {
		t.Errorf("records %v", got)
	}
}

// ---------------------------------------------------------------------------
// The default run
// ---------------------------------------------------------------------------

func TestDefaultRunWithoutSchema(t *testing.T) {
	// A prompt without a directive, and a line that only looks like one.
	h := launch{prompt: "Implement the task.\nBELLONA-STUBBED {not json}\n"}.start(t)
	wantExit(t, h.wait(), 0)

	if got := kinds(h.records()); !slices.Equal(got, []string{"system/init", "assistant", "result"}) {
		t.Fatalf("records %v", got)
	}
	if got := h.errs.all(); !slices.Equal(got, []string{claudestub.ReadyLine}) {
		t.Errorf("standard error %q, want the ready line only", got)
	}
	r := h.result()
	if get[string](t, r, "subtype") != "success" || get[bool](t, r, "is_error") || get[string](t, r, "terminal_reason") != "completed" {
		t.Errorf("result %v", r)
	}
	if get[string](t, r, "result") != "done by the stub" || get[float64](t, r, "num_turns") != 2 {
		t.Errorf("result %v", r)
	}
	if d := get[float64](t, r, "duration_ms"); d < 0 {
		t.Errorf("duration_ms %v", d)
	}
	if !uuidV4.MatchString(get[string](t, r, "session_id")) {
		t.Errorf("session_id %q is not a version-4 UUID", r["session_id"])
	}
	if denials := get[[]any](t, r, "permission_denials"); len(denials) != 0 {
		t.Errorf("permission_denials %v, want an empty list", denials)
	}
	absent(t, r, "structured_output", "subagent_stats")
}

func TestDefaultRunWithSchemaReportsAValidImplementationResult(t *testing.T) {
	h := launch{args: args("--json-schema", `{"type":"object"}`), prompt: "Implement the task.\n"}.start(t)
	wantExit(t, h.wait(), 0)
	want := decode(t, claudestub.DefaultOutput)
	if got := h.result()["structured_output"]; !reflect.DeepEqual(got, want) {
		t.Errorf("structured_output %v, want %v", got, want)
	}
	// The output the stub wrote, not only the constant, is a valid Implementation
	// result of the contract that the engine validates.
	var line struct {
		StructuredOutput jsontext.Value `json:"structured_output"`
	}
	for _, l := range h.out.all() {
		if kindOf(parse(t, l)) == "result" {
			if err := json.Unmarshal([]byte(l), &line); err != nil {
				t.Fatal(err)
			}
		}
	}
	if res, err := artifact.DecodeImplementationResult(line.StructuredOutput); err != nil || res.Status != artifact.StatusImplemented {
		t.Errorf("the structured output of the result does not decode as an Implementation result: %+v, %v", res, err)
	}
	m := want.(map[string]any)
	if m["schemaVersion"] != float64(1) || m["status"] != "implemented" || m["summary"] != "done by the stub" ||
		len(m["reportedChangedFiles"].([]any)) != 0 || len(m["issues"].([]any)) != 0 {
		t.Errorf("DefaultOutput %v", m)
	}
}

func TestScenarioOutputReplacesTheDefaultOutput(t *testing.T) {
	custom := jsontext.Value(`{"schemaVersion":1,"status":"blocked","summary":"custom","reportedChangedFiles":["a.go"],"issues":["x"]}`)
	for _, withSchema := range []bool{true, false} {
		t.Run(fmt.Sprintf("schema %v", withSchema), func(t *testing.T) {
			a := baseArgs
			if withSchema {
				a = args("--json-schema", `{"type":"object"}`)
			}
			h := launch{args: a, prompt: prompt(claudestub.Scenario{Output: custom})}.start(t)
			wantExit(t, h.wait(), 0)
			if got, want := h.result()["structured_output"], decode(t, string(custom)); !reflect.DeepEqual(got, want) {
				t.Errorf("structured_output %v, want %v", got, want)
			}
		})
	}
}

func TestSessionID(t *testing.T) {
	const given = "11111111-2222-4333-8444-555555555555"
	h := launch{args: args("--session-id", given)}.start(t)
	wantExit(t, h.wait(), 0)
	for _, r := range h.records() {
		if id, ok := r["session_id"]; ok && id != given {
			t.Errorf("%s record reports session %v, want %s", kindOf(r), id, given)
		}
	}
	if got := h.recordsOfKind("system/init")[0]["session_id"]; got != given {
		t.Errorf("the init event reports %v", got)
	}

	a, b := launch{}.start(t), launch{}.start(t)
	a.wait()
	b.wait()
	ida, idb := get[string](t, a.result(), "session_id"), get[string](t, b.result(), "session_id")
	if !uuidV4.MatchString(ida) || !uuidV4.MatchString(idb) || ida == idb {
		t.Errorf("generated session IDs %q and %q, want two different version-4 UUIDs", ida, idb)
	}
}

func (h *host) recordsOfKind(kind string) []rec {
	h.t.Helper()
	var out []rec
	for _, r := range h.records() {
		if kindOf(r) == kind {
			out = append(out, r)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// The init event
// ---------------------------------------------------------------------------

func TestInitEventIsTheFirstRecordAndReportsTheReceipt(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := launch{dir: dir}.start(t)
	first, ok := h.out.next(h.ctx)
	if !ok {
		t.Fatal("no standard output")
	}
	initRec := parse(t, first)
	if kindOf(initRec) != "system/init" {
		t.Fatalf("the first record is %v", initRec)
	}
	wantExit(t, h.wait(), 0)

	if get[string](t, initRec, "cwd") != dir {
		t.Errorf("cwd %v, want %s", initRec["cwd"], dir)
	}
	if get[string](t, initRec, "model") != claudestub.DefaultModel || get[string](t, initRec, "permissionMode") != "default" {
		t.Errorf("init %v", initRec)
	}
	if got := strs(t, initRec["tools"]); !slices.Equal(got, claudestub.DefaultTools()) {
		t.Errorf("tools %v", got)
	}
	if get[string](t, initRec, "claude_code_version") != "2.1.332" || get[string](t, initRec, "apiKeySource") != "none" {
		t.Errorf("init %v", initRec)
	}
	if get[bool](t, initRec, "sandbox_enabled") {
		t.Error("sandbox_enabled is true")
	}
	plugins := get[[]any](t, initRec, "plugins")
	if len(plugins) != 1 || plugins[0].(map[string]any)["name"] != "stub-plugin" || plugins[0].(map[string]any)["path"] == "" {
		t.Errorf("plugins %v", plugins)
	}
	if servers := get[[]any](t, initRec, "mcp_servers"); len(servers) != 0 {
		t.Errorf("mcp_servers %v", servers)
	}
	if !uuidV4.MatchString(get[string](t, initRec, "session_id")) {
		t.Errorf("session_id %v", initRec["session_id"])
	}
}

func TestInitEventTakesTheModelAndThePermissionModeFromTheArguments(t *testing.T) {
	h := launch{args: args("--model", "requested-model", "--permission-mode", "plan", "--max-turns", "3")}.start(t)
	wantExit(t, h.wait(), 0)
	initRec := h.recordsOfKind("system/init")[0]
	if initRec["model"] != "requested-model" || initRec["permissionMode"] != "plan" {
		t.Errorf("init %v", initRec)
	}
	for model := range h.result()["modelUsage"].(map[string]any) {
		if model != "requested-model" {
			t.Errorf("modelUsage names %q", model)
		}
	}
}

func TestToolList(t *testing.T) {
	def := claudestub.DefaultTools()
	without := func(names ...string) []string {
		return slices.DeleteFunc(slices.Clone(def), func(n string) bool { return slices.Contains(names, n) })
	}
	for _, tc := range []struct {
		name string
		args []string
		add  []string
		want []string
	}{
		{"default", nil, nil, def},
		{"tools list", []string{"--tools", "Read,Grep,Glob"}, nil, []string{"Read", "Grep", "Glob"}},
		{"tools separated by spaces", []string{"--tools", "Read Grep"}, nil, []string{"Read", "Grep"}},
		{"tools as several values", []string{"--tools", "Read", "Grep"}, nil, []string{"Read", "Grep"}},
		{"no tools", []string{"--tools", ""}, nil, []string{}},
		{"the word default", []string{"--tools", "default"}, nil, def},
		{"disallowed with commas", []string{"--disallowedTools", "Task,Workflow"}, nil, without("Task", "Workflow")},
		{"disallowed with spaces", []string{"--disallowedTools", "Task Workflow"}, nil, without("Task", "Workflow")},
		{"disallowed repeated", []string{"--disallowedTools", "Task", "--disallowedTools", "SendMessage"}, nil, without("Task", "SendMessage")},
		{"disallowed with an equals sign", []string{"--disallowedTools=Task"}, nil, without("Task")},
		{"disallowed beats tools", []string{"--tools", "Task,Read", "--disallowedTools", "Task"}, nil, []string{"Read"}},
		{"disallowed from the default list", []string{"--tools", "default", "--disallowedTools", "Task"}, nil, without("Task")},
		{"disallowed absorbs a prompt argument", []string{"--disallowedTools", "Task", "a prompt argument"}, nil, without("Task")},
		{"an unknown name changes nothing", []string{"--disallowedTools", "Nothing"}, nil, def},
		{"a rule with a specifier removes no tool", []string{"--disallowedTools", "Edit(src/**)"}, nil, def},
		{"added tools follow the removals", []string{"--disallowedTools", "Task"}, []string{"Task", "Extra"}, append(without("Task"), "Task", "Extra")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := claudestub.Scenario{Receipt: claudestub.ReceiptOverride{AddTools: tc.add}}
			h := launch{args: args(tc.args...), prompt: prompt(sc)}.start(t)
			wantExit(t, h.wait(), 0)
			if got := strs(t, h.recordsOfKind("system/init")[0]["tools"]); !slices.Equal(got, tc.want) {
				t.Errorf("tools %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReceiptOverrides(t *testing.T) {
	const actual = "11111111-2222-4333-8444-555555555555"
	t.Run("working directory and session", func(t *testing.T) {
		sc := claudestub.Scenario{Receipt: claudestub.ReceiptOverride{Cwd: "/override/cwd", SessionID: "other-session"}}
		h := launch{args: args("--session-id", actual), prompt: prompt(sc)}.start(t)
		wantExit(t, h.wait(), 0)
		initRec := h.recordsOfKind("system/init")[0]
		if initRec["cwd"] != "/override/cwd" || initRec["session_id"] != "other-session" {
			t.Errorf("init %v", initRec)
		}
		if got := h.result()["session_id"]; got != actual {
			t.Errorf("the result reports session %v, want the real %s", got, actual)
		}
	})
	t.Run("model", func(t *testing.T) {
		sc := claudestub.Scenario{Receipt: claudestub.ReceiptOverride{Model: "served-model"}}
		h := launch{args: args("--model", "requested-model"), prompt: prompt(sc)}.start(t)
		wantExit(t, h.wait(), 0)
		if got := h.recordsOfKind("system/init")[0]["model"]; got != "served-model" {
			t.Errorf("init model %v", got)
		}
		usage := h.result()["modelUsage"].(map[string]any)
		if _, ok := usage["served-model"]; !ok || len(usage) != 1 {
			t.Errorf("modelUsage %v, want the served model only", usage)
		}
	})
	t.Run("omitted init", func(t *testing.T) {
		h := launch{prompt: prompt(claudestub.Scenario{Receipt: claudestub.ReceiptOverride{OmitInit: true}})}.start(t)
		wantExit(t, h.wait(), 0)
		if got := kinds(h.records()); !slices.Equal(got, []string{"assistant", "result"}) {
			t.Errorf("records %v", got)
		}
	})
}

// ---------------------------------------------------------------------------
// The result
// ---------------------------------------------------------------------------

func TestResultKinds(t *testing.T) {
	for _, tc := range []struct {
		result   string
		subtype  string
		isError  bool
		terminal string
		exit     int
	}{
		{"", "success", false, "completed", 0},
		{claudestub.ResultSuccess, "success", false, "completed", 0},
		{claudestub.ResultAPIError, "success", true, "api_error", 1},
		{claudestub.ResultMaxTurns, "error_max_turns", true, "max_turns", 1},
		{claudestub.ResultMaxBudget, "error_max_budget_usd", true, "budget_exhausted", 1},
		{claudestub.ResultStructuredRetries, "error_max_structured_output_retries", true, "completed", 1},
		{claudestub.ResultDuringExecution, "error_during_execution", true, "aborted_tools", 0},
	} {
		t.Run(cmp.Or(tc.result, "empty"), func(t *testing.T) {
			h := launch{args: args("--json-schema", `{"type":"object"}`), prompt: prompt(claudestub.Scenario{Result: tc.result})}.start(t)
			wantExit(t, h.wait(), tc.exit)
			r := h.result()
			if get[string](t, r, "subtype") != tc.subtype || get[bool](t, r, "is_error") != tc.isError || get[string](t, r, "terminal_reason") != tc.terminal {
				t.Errorf("result %v, want subtype %s, is_error %v, terminal_reason %s", r, tc.subtype, tc.isError, tc.terminal)
			}
			for _, key := range []string{"result", "session_id", "usage", "modelUsage", "total_cost_usd", "duration_ms", "num_turns", "permission_denials"} {
				if _, ok := r[key]; !ok {
					t.Errorf("the result has no member %q", key)
				}
			}
			if _, has := r["structured_output"]; has != (tc.subtype == "success" && !tc.isError) {
				t.Errorf("structured_output present: %v", has)
			}
			if kinds(h.records())[len(h.records())-1] != "result" {
				t.Errorf("the result is not the last record: %v", kinds(h.records()))
			}
		})
	}
}

func TestResultNoneWritesNoResultAndExitsWithZero(t *testing.T) {
	h := launch{prompt: prompt(claudestub.Scenario{Result: claudestub.ResultNone})}.start(t)
	wantExit(t, h.wait(), 0)
	if got := kinds(h.records()); !slices.Equal(got, []string{"system/init", "assistant"}) {
		t.Errorf("records %v", got)
	}
}

func TestExitCodeOverridesTheCodeOfTheNormalEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		sc   claudestub.Scenario
		want int
	}{
		{"success", claudestub.Scenario{ExitCode: ptr(5)}, 5},
		{"a zero over an error", claudestub.Scenario{Result: claudestub.ResultAPIError, ExitCode: ptr(0)}, 0},
		{"no result", claudestub.Scenario{Result: claudestub.ResultNone, ExitCode: ptr(7)}, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := launch{prompt: prompt(tc.sc)}.start(t)
			wantExit(t, h.wait(), tc.want)
		})
	}
}

func TestMaxTurnsReportsTheCapItWasGiven(t *testing.T) {
	h := launch{args: args("--max-turns", "3"), prompt: prompt(claudestub.Scenario{Result: claudestub.ResultMaxTurns})}.start(t)
	wantExit(t, h.wait(), 1)
	if got := h.result()["num_turns"]; got != float64(3) {
		t.Errorf("num_turns %v", got)
	}
}

func TestUsageVariants(t *testing.T) {
	model := claudestub.DefaultModel
	modelUsage := func(t *testing.T, r rec) map[string]any {
		t.Helper()
		all := get[map[string]any](t, r, "modelUsage")
		if len(all) != 1 {
			t.Fatalf("modelUsage %v, want one model", all)
		}
		return get[map[string]any](t, all, model)
	}
	run := func(t *testing.T, sc claudestub.Scenario) rec {
		t.Helper()
		h := launch{prompt: prompt(sc)}.start(t)
		wantExit(t, h.wait(), 0)
		return h.result()
	}

	t.Run("full", func(t *testing.T) {
		r := run(t, claudestub.Scenario{})
		if get[float64](t, r, "total_cost_usd") != claudestub.DefaultCostUSD {
			t.Errorf("total_cost_usd %v", r["total_cost_usd"])
		}
		u := get[map[string]any](t, r, "usage")
		if u["input_tokens"] != float64(1200) || u["output_tokens"] != float64(300) ||
			u["cache_read_input_tokens"] != float64(0) || u["cache_creation_input_tokens"] != float64(5300) {
			t.Errorf("usage %v", u)
		}
		m := modelUsage(t, r)
		want := map[string]any{
			"inputTokens": float64(1200), "outputTokens": float64(300),
			"cacheReadInputTokens": float64(0), "cacheCreationInputTokens": float64(5300),
			"costUSD": claudestub.DefaultCostUSD,
		}
		if !reflect.DeepEqual(m, want) {
			t.Errorf("modelUsage %v, want %v", m, want)
		}
	})
	t.Run("a reported zero cost is kept", func(t *testing.T) {
		r := run(t, claudestub.Scenario{CostUSD: ptr(0.0)})
		if cost, ok := r["total_cost_usd"]; !ok || cost != float64(0) {
			t.Errorf("total_cost_usd %v (present %v), want a reported 0", cost, ok)
		}
		if modelUsage(t, r)["costUSD"] != float64(0) {
			t.Errorf("modelUsage %v", r["modelUsage"])
		}
	})
	t.Run("another cost", func(t *testing.T) {
		if got := run(t, claudestub.Scenario{CostUSD: ptr(0.5)})["total_cost_usd"]; got != 0.5 {
			t.Errorf("total_cost_usd %v", got)
		}
	})
	t.Run("none", func(t *testing.T) {
		absent(t, run(t, claudestub.Scenario{Usage: claudestub.UsageNone, CostUSD: ptr(1.0)}), "usage", "modelUsage", "total_cost_usd")
	})
	t.Run("partial", func(t *testing.T) {
		r := run(t, claudestub.Scenario{Usage: claudestub.UsagePartial})
		absent(t, r, "total_cost_usd")
		want := map[string]any{"inputTokens": float64(1200), "outputTokens": float64(300), "costUSD": claudestub.DefaultCostUSD}
		if m := modelUsage(t, r); !reflect.DeepEqual(m, want) {
			t.Errorf("modelUsage %v, want %v without the cache members", m, want)
		}
		if u := get[map[string]any](t, r, "usage"); u["cache_read_input_tokens"] != nil || u["cache_creation_input_tokens"] != nil {
			t.Errorf("usage %v has cache members", u)
		}
	})
}

func TestDenialsAndSubagentStats(t *testing.T) {
	sc := claudestub.Scenario{
		Denials: []claudestub.Denial{
			{Tool: "Bash", ToolUseID: "toolu_1", Input: jsontext.Value(`{"command":"rm -rf x"}`)},
			{Tool: "Write", ToolUseID: "toolu_2"},
		},
		SubagentsSpawned: ptr(2),
	}
	h := launch{prompt: prompt(sc)}.start(t)
	wantExit(t, h.wait(), 0)
	r := h.result()
	want := []any{
		map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_1", "tool_input": map[string]any{"command": "rm -rf x"}},
		map[string]any{"tool_name": "Write", "tool_use_id": "toolu_2", "tool_input": map[string]any{}},
	}
	if got := r["permission_denials"]; !reflect.DeepEqual(got, want) {
		t.Errorf("permission_denials %v, want %v", got, want)
	}
	if got := get[map[string]any](t, r, "subagent_stats"); !reflect.DeepEqual(got, map[string]any{"spawned": float64(2)}) {
		t.Errorf("subagent_stats %v", got)
	}
}

// ---------------------------------------------------------------------------
// Signals and blocking points
// ---------------------------------------------------------------------------

func TestSIGINTWritesTheErrorResultAndExitsWithZero(t *testing.T) {
	h := launch{args: args("--json-schema", `{"type":"object"}`), prompt: prompt(claudestub.Scenario{HangBeforeResult: true})}.start(t)
	h.waitStderr(claudestub.HangingBeforeResultLine)
	h.signal(syscall.SIGINT)
	wantExit(t, h.wait(), 0)

	if got := kinds(h.records()); !slices.Equal(got, []string{"system/init", "assistant", "result"}) {
		t.Fatalf("records %v", got)
	}
	r := h.result()
	if r["subtype"] != "error_during_execution" || r["terminal_reason"] != "aborted_tools" || r["is_error"] != true {
		t.Errorf("result %v", r)
	}
	absent(t, r, "structured_output")
}

func TestSIGINTWithInterruptResultWritesASuccessResultThatCarriesTheOutput(t *testing.T) {
	custom := jsontext.Value(`{"schemaVersion":1,"status":"implemented","summary":"during the interrupt","reportedChangedFiles":[],"issues":[]}`)
	for _, tc := range []struct {
		name   string
		output jsontext.Value
		want   string
	}{
		{"the scenario output", custom, string(custom)},
		{"the default output", nil, claudestub.DefaultOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := claudestub.Scenario{HangBeforeResult: true, InterruptResult: true, Output: tc.output}
			h := launch{args: args("--json-schema", `{"type":"object"}`), prompt: prompt(sc)}.start(t)
			h.waitStderr(claudestub.HangingBeforeResultLine)
			h.signal(syscall.SIGINT)
			wantExit(t, h.wait(), 0)

			r := h.result()
			if r["subtype"] != "success" || r["is_error"] != false || r["terminal_reason"] != "completed" {
				t.Errorf("result %v", r)
			}
			if got, want := r["structured_output"], decode(t, tc.want); !reflect.DeepEqual(got, want) {
				t.Errorf("structured_output %v, want %v", got, want)
			}
		})
	}
}

func TestSIGTERMExitsWith143AndWritesNoResult(t *testing.T) {
	h := launch{prompt: prompt(claudestub.Scenario{HangBeforeResult: true})}.start(t)
	h.waitStderr(claudestub.HangingBeforeResultLine)
	h.signal(syscall.SIGTERM)
	wantExit(t, h.wait(), 143)
	if got := kinds(h.records()); !slices.Equal(got, []string{"system/init", "assistant"}) {
		t.Errorf("records %v, want no result", got)
	}
}

func TestIgnoreSignalsSurvivesSIGINTAndSIGTERMAndDiesOnSIGKILL(t *testing.T) {
	h := launch{prompt: prompt(claudestub.Scenario{HangBeforeResult: true, IgnoreSignals: true})}.start(t)
	h.waitStderr(claudestub.HangingBeforeResultLine)
	h.signal(syscall.SIGINT)
	h.waitStderr(claudestub.IgnoredInterruptLine)
	h.signal(syscall.SIGTERM)
	h.waitStderr(claudestub.IgnoredTerminateLine)
	if h.exited() {
		t.Fatal("the stub ended on a signal it should ignore")
	}
	h.signal(syscall.SIGKILL)
	if got := h.wait(); got.signal != syscall.SIGKILL {
		t.Errorf("the stub ended with %+v, want SIGKILL", got)
	}
	if got := kinds(h.records()); !slices.Equal(got, []string{"system/init", "assistant"}) {
		t.Errorf("records %v, want no result", got)
	}
}

// A signal that comes before the stub has read its scenario waits, and the
// scenario then decides: the stub is not ended by it, nor does it forget it.
func TestASignalBeforeTheScenarioIsKnownIsHandledByTheScenario(t *testing.T) {
	h := launch{open: true}.start(t)
	h.waitStderr(claudestub.ReadyLine)
	h.signal(syscall.SIGTERM)
	if _, err := h.stdin.Write([]byte(prompt(claudestub.Scenario{HangBeforeResult: true, IgnoreSignals: true}))); err != nil {
		t.Fatal(err)
	}
	if err := h.closeIn(); err != nil {
		t.Fatal(err)
	}
	// The note and the hang marker come in either order, depending on whether
	// the queued signal is looked at before the stub blocks.
	h.waitStderr(claudestub.IgnoredTerminateLine)
	if h.exited() {
		t.Fatal("the stub ended on a SIGTERM that its scenario ignores")
	}
	h.signal(syscall.SIGKILL)
	h.wait()
}

func TestLingerAfterResultStaysAliveUntilSIGTERM(t *testing.T) {
	h := launch{prompt: prompt(claudestub.Scenario{LingerAfterResult: true})}.start(t)
	h.waitStderr(claudestub.LingeringAfterResultLine)
	h.recordOfKind("result")
	h.signal(syscall.SIGTERM)
	wantExit(t, h.wait(), 143)
	if got := kinds(h.records()); !slices.Equal(got, []string{"system/init", "assistant", "result"}) {
		t.Errorf("records %v", got)
	}
}

func TestSIGINTAfterTheResultExitsWithZeroWithoutAnotherResult(t *testing.T) {
	h := launch{prompt: prompt(claudestub.Scenario{LingerAfterResult: true})}.start(t)
	h.waitStderr(claudestub.LingeringAfterResultLine)
	h.signal(syscall.SIGINT)
	wantExit(t, h.wait(), 0)
	if r := h.result(); r["subtype"] != "success" {
		t.Errorf("result %v, want the first one only", r)
	}
}

func TestHangBeforeInitWritesNoInitBeforeASignal(t *testing.T) {
	t.Run("SIGINT", func(t *testing.T) {
		h := launch{prompt: prompt(claudestub.Scenario{HangBeforeInit: true})}.start(t)
		h.waitStderr(claudestub.HangingBeforeInitLine)
		h.signal(syscall.SIGINT)
		wantExit(t, h.wait(), 0)
		// The stub was blocked when the signal came, so an init event would
		// have to precede the line it wrote before blocking.
		if got := kinds(h.records()); !slices.Equal(got, []string{"result"}) {
			t.Errorf("records %v, want the interrupt result only", got)
		}
	})
	t.Run("SIGTERM", func(t *testing.T) {
		h := launch{prompt: prompt(claudestub.Scenario{HangBeforeInit: true})}.start(t)
		h.waitStderr(claudestub.HangingBeforeInitLine)
		h.signal(syscall.SIGTERM)
		wantExit(t, h.wait(), 143)
		if got := h.out.text(); got != "" {
			t.Errorf("standard output %q, want nothing", got)
		}
	})
}

func TestHangBeforeResultWritesTheInitAndTheAssistantRecordsButNoResultUntilSIGINT(t *testing.T) {
	h := launch{prompt: prompt(claudestub.Scenario{HangBeforeResult: true})}.start(t)
	h.recordOfKind("system/init")
	h.recordOfKind("assistant")
	h.waitStderr(claudestub.HangingBeforeResultLine)
	h.signal(syscall.SIGINT)
	wantExit(t, h.wait(), 0)
	// Without the hang the result would be the success result.
	if r := h.result(); r["subtype"] != "error_during_execution" {
		t.Errorf("result %v", r)
	}
}

// Every blocking point ends on its own with code 3, even where the stub
// ignores the signals, and the child it started ends and frees its lock.
func TestLifetimeEndsEveryBlockingPointWithCode3(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sc     claudestub.Scenario
		marker string
	}{
		{"before init", claudestub.Scenario{HangBeforeInit: true}, claudestub.HangingBeforeInitLine},
		{"before the result", claudestub.Scenario{HangBeforeResult: true}, claudestub.HangingBeforeResultLine},
		{"after the result", claudestub.Scenario{LingerAfterResult: true}, claudestub.LingeringAfterResultLine},
		{"with a child", claudestub.Scenario{HangBeforeResult: true}, claudestub.HangingBeforeResultLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sc := tc.sc
			sc.IgnoreSignals, sc.LifetimeSeconds = true, 1
			var lock string
			if tc.name == "with a child" {
				lock = filepath.Join(t.TempDir(), "child.lock")
				sc.SpawnChild, sc.ChildLock = true, lock
			}
			h := launch{prompt: prompt(sc)}.start(t)
			h.waitStderr(tc.marker)
			wantExit(t, h.wait(), 3)
			if got := h.errs.text(); !strings.Contains(got, "lifetime") {
				t.Errorf("standard error %q does not say that the lifetime ended", got)
			}
			if lock != "" {
				waitLockFree(t, h.ctx, lock)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The child
// ---------------------------------------------------------------------------

// lockHeld reports whether another process holds the lock on path.
func lockHeld(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() //nolint:errcheck // the file is only probed for its lock; a close error loses nothing
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	switch {
	case err == nil:
		return false
	case errors.Is(err, syscall.EWOULDBLOCK):
		return true
	}
	t.Fatalf("flock: %v", err)
	return false
}

// waitLockFree waits until nothing holds the lock on path. The death of a
// process group is asynchronous, so the test blocks on the lock itself.
func waitLockFree(t *testing.T, ctx context.Context, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() { got <- syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("flock: %v", err)
		}
		f.Close() //nolint:errcheck // the file is only probed for its lock; a close error loses nothing
	case <-ctx.Done():
		t.Fatalf("the lock on %s is still held", path)
	}
}

// ignoredSignals returns the mask of the signals that a process ignores.
func ignoredSignals(t *testing.T, pid int) uint64 {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "SigIgn:"); ok {
			mask, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			if err != nil {
				t.Fatal(err)
			}
			return mask
		}
	}
	t.Fatalf("no SigIgn line in /proc/%d/status", pid)
	return 0
}

func TestSpawnChildHoldsALockInTheProcessGroupUntilTheGroupIsKilled(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "child.lock")
	sc := claudestub.Scenario{SpawnChild: true, ChildLock: lock, HangBeforeResult: true}
	h := launch{prompt: prompt(sc)}.start(t)

	// The child holds its lock before the init event, and the init event is
	// still the first record; the child is reported after it.
	h.recordOfKind("system/init")
	if !lockHeld(t, lock) {
		t.Fatal("the lock is free when the init event is written")
	}
	child := int(get[float64](t, h.recordOfKind("stub_child"), "pid"))
	h.waitStderr(claudestub.HangingBeforeResultLine)

	if pgid, err := syscall.Getpgid(child); err != nil || pgid != h.cmd.Process.Pid {
		t.Errorf("the child is in process group %d (%v), want the stub's group %d", pgid, err, h.cmd.Process.Pid)
	}
	if child == h.cmd.Process.Pid {
		t.Error("the child is the stub itself")
	}
	want := uint64(1)<<(syscall.SIGINT-1) | uint64(1)<<(syscall.SIGTERM-1)
	if got := ignoredSignals(t, child); got&want != want {
		t.Errorf("the child ignores signals %#x, want SIGINT and SIGTERM (%#x)", got, want)
	}

	// The stub ends on SIGTERM; the child ignores it and stays.
	h.signal(syscall.SIGTERM)
	wantExit(t, h.wait(), 143)
	if !lockHeld(t, lock) {
		t.Error("the lock is free after the stub ended: the child is gone")
	}
	// The group still holds the child, so SIGKILL to the group reaches it.
	h.killGroup()
	waitLockFree(t, h.ctx, lock)
}

func TestSIGKILLToTheGroupEndsTheStubAndTheChild(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "child.lock")
	sc := claudestub.Scenario{SpawnChild: true, ChildLock: lock, HangBeforeResult: true, IgnoreSignals: true}
	h := launch{prompt: prompt(sc)}.start(t)
	h.recordOfKind("stub_child")
	h.waitStderr(claudestub.HangingBeforeResultLine)
	if !lockHeld(t, lock) {
		t.Fatal("the lock is free")
	}
	h.killGroup()
	if got := h.wait(); got.signal != syscall.SIGKILL {
		t.Errorf("the stub ended with %+v, want SIGKILL", got)
	}
	waitLockFree(t, h.ctx, lock)
}

func TestTheChildNeedsALockPath(t *testing.T) {
	h := launch{prompt: prompt(claudestub.Scenario{SpawnChild: true})}.start(t)
	wantExit(t, h.wait(), 2)
	if got := h.errs.text(); !strings.Contains(got, "childLock") {
		t.Errorf("standard error %q", got)
	}
}

// ---------------------------------------------------------------------------
// Reports and the other scenario switches
// ---------------------------------------------------------------------------

func TestReportEnvListsTheNamesAndNeverAValue(t *testing.T) {
	const canary = "canary-value-7f3e9c1d"
	env := []string{"BELLONA_STUB_CANARY=" + canary, "B_VAR=1", "A_VAR=2"}
	h := launch{env: env, prompt: prompt(claudestub.Scenario{ReportEnv: true})}.start(t)
	wantExit(t, h.wait(), 0)
	got := strs(t, h.recordsOfKind("stub_env")[0]["names"])
	if want := []string{"A_VAR", "BELLONA_STUB_CANARY", "B_VAR"}; !slices.Equal(got, want) {
		t.Errorf("names %v, want %v", got, want)
	}
	for name, text := range map[string]string{"standard output": h.out.text(), "standard error": h.errs.text()} {
		if strings.Contains(text, canary) {
			t.Errorf("the value of the variable appears in %s", name)
		}
	}
}

func TestReportEnvOfAnEmptyEnvironmentIsAnEmptyList(t *testing.T) {
	h := launch{prompt: prompt(claudestub.Scenario{ReportEnv: true})}.start(t)
	wantExit(t, h.wait(), 0)
	if got := strs(t, h.recordsOfKind("stub_env")[0]["names"]); len(got) != 0 {
		t.Errorf("names %v", got)
	}
}

func TestReportArgsListsEveryArgumentAndPositionalArgumentsAreIgnored(t *testing.T) {
	a := args("--session-id", "11111111-2222-4333-8444-555555555555", "a positional prompt", "--model", "m", "--max-turns", "3")
	h := launch{args: a, prompt: prompt(claudestub.Scenario{ReportArgs: true})}.start(t)
	wantExit(t, h.wait(), 0)
	if got := strs(t, h.recordsOfKind("stub_args")[0]["args"]); !slices.Equal(got, a) {
		t.Errorf("args %q, want %q", got, a)
	}
	if got := h.recordsOfKind("system/init")[0]["model"]; got != "m" {
		t.Errorf("the options after a positional argument were not read: model %v", got)
	}
}

func TestRecordLaunchAppendsThePIDAndTheSessionID(t *testing.T) {
	file := filepath.Join(t.TempDir(), "launches")
	sc := claudestub.Scenario{RecordLaunch: file, Receipt: claudestub.ReceiptOverride{SessionID: "reported-only"}}
	const first = "11111111-2222-4333-8444-555555555555"

	a := launch{args: args("--session-id", first), prompt: prompt(sc)}.start(t)
	wantExit(t, a.wait(), 0)
	b := launch{prompt: prompt(sc)}.start(t)
	wantExit(t, b.wait(), 0)

	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%d %s\n%d %s\n", a.cmd.Process.Pid, first, b.cmd.Process.Pid, get[string](t, b.result(), "session_id"))
	if string(data) != want {
		t.Errorf("the launch file holds %q, want %q", data, want)
	}
}

func TestAPIRetriesWritesRetryEvents(t *testing.T) {
	h := launch{prompt: prompt(claudestub.Scenario{APIRetries: 3})}.start(t)
	wantExit(t, h.wait(), 0)
	retries := h.recordsOfKind("system/api_retry")
	if len(retries) != 3 {
		t.Fatalf("%d retry events, want 3", len(retries))
	}
	var previous float64
	for i, r := range retries {
		delay := get[float64](t, r, "retry_delay_ms")
		if get[float64](t, r, "attempt") != float64(i+1) || get[float64](t, r, "max_retries") < 3 || delay <= previous {
			t.Errorf("retry event %d is %v", i, r)
		}
		if _, ok := r["error_status"].(float64); !ok {
			t.Errorf("retry event %d has no numeric error_status: %v", i, r)
		}
		previous = delay
	}
}

func TestRateLimitWritesOneRateLimitEvent(t *testing.T) {
	h := launch{prompt: prompt(claudestub.Scenario{RateLimit: true})}.start(t)
	wantExit(t, h.wait(), 0)
	events := h.recordsOfKind("rate_limit_event")
	if len(events) != 1 {
		t.Fatalf("%d rate limit events, want 1", len(events))
	}
	info := get[map[string]any](t, events[0], "rate_limit_info")
	if info["status"] != "allowed" || info["resetsAt"] == nil {
		t.Errorf("rate_limit_info %v", info)
	}
}

func TestFloodBytesWritesNoiseToBothStreamsBeforeTheResult(t *testing.T) {
	const flood = 8 << 20
	h := launch{prompt: prompt(claudestub.Scenario{FloodBytes: flood})}.start(t)
	wantExit(t, h.wait(), 0)

	if h.out.size() < flood || h.errs.size() < flood {
		t.Errorf("standard output has %d bytes and standard error %d, want at least %d each", h.out.size(), h.errs.size(), flood)
	}
	lines := h.out.all()
	if first, last := parse(t, lines[0]), parse(t, lines[len(lines)-1]); kindOf(first) != "system/init" || kindOf(last) != "result" {
		t.Errorf("the first record is %s and the last %s", kindOf(first), kindOf(last))
	}
	noise := 0
	for _, line := range lines {
		if r := parse(t, line); kindOf(r) == "stub_noise" {
			noise++
			if len(line) >= 1024 {
				t.Fatalf("a noise line has %d bytes, want less than 1 KiB", len(line))
			}
		}
	}
	if noise < flood/1024 {
		t.Errorf("%d noise records, want at least %d", noise, flood/1024)
	}
	errLines := h.errs.all()
	if errLines[0] != claudestub.ReadyLine {
		t.Errorf("the first line of standard error is %q", errLines[0])
	}
	for _, line := range errLines[1:] {
		if !strings.HasPrefix(line, "stub stderr noise ") || len(line) >= 1024 {
			t.Fatalf("an unexpected line of standard error: %.80q (%d bytes)", line, len(line))
		}
	}
}

func TestOversizedRecordIsOneLineOfTheGivenSize(t *testing.T) {
	const size = 1<<20 + 7
	h := launch{prompt: prompt(claudestub.Scenario{OversizedRecord: size})}.start(t)
	wantExit(t, h.wait(), 0)

	var big []string
	for _, line := range h.out.all() {
		if len(line) > 4096 {
			big = append(big, line)
		}
	}
	if len(big) != 1 || len(big[0]) != size {
		t.Fatalf("%d lines over 4096 bytes, want one of %d bytes", len(big), size)
	}
	if r := parse(t, big[0]); kindOf(r) != "stub_oversized" {
		t.Errorf("the oversized record is %.80v", r)
	}
	if got := kinds(h.records()); !slices.Equal(got, []string{"system/init", "assistant", "stub_oversized", "result"}) {
		t.Errorf("records %v", got)
	}
}

func TestEveryRecordComesInTheDocumentedOrder(t *testing.T) {
	lock := filepath.Join(t.TempDir(), "child.lock")
	sc := claudestub.Scenario{
		SpawnChild: true, ChildLock: lock,
		ReportEnv: true, ReportArgs: true, APIRetries: 2, RateLimit: true,
		FloodBytes: 2048, OversizedRecord: 300,
	}
	h := launch{prompt: prompt(sc)}.start(t)
	wantExit(t, h.wait(), 0)
	want := []string{
		"system/init", "stub_child", "stub_env", "stub_args",
		"system/api_retry", "system/api_retry", "rate_limit_event",
		"assistant", "stub_noise", "stub_noise", "stub_oversized", "result",
	}
	if got := kinds(h.records()); !slices.Equal(got, want) {
		t.Errorf("records %v, want %v", got, want)
	}
	assistant := h.recordsOfKind("assistant")[0]
	blocks := get[[]any](t, get[map[string]any](t, assistant, "message"), "content")
	if len(blocks) != 2 || blocks[0].(map[string]any)["type"] != "text" ||
		blocks[1].(map[string]any)["type"] != "tool_use" || blocks[1].(map[string]any)["name"] != "Read" {
		t.Errorf("the assistant record has the blocks %v, want text and a tool_use block named Read", blocks)
	}
}

func TestTheReadyLineComesBeforeEveryByteOfStandardOutput(t *testing.T) {
	// One writer for both streams makes the operating system keep their order.
	h := launch{shared: true}.start(t)
	wantExit(t, h.wait(), 0)
	const prefix = claudestub.ReadyLine + "\n" + `{"type":"system","subtype":"init"`
	if got := h.out.text(); !strings.HasPrefix(got, prefix) {
		t.Errorf("the output starts with %.100q, want %q", got, prefix)
	}
}

// ---------------------------------------------------------------------------
// WriteFiles
// ---------------------------------------------------------------------------

// filesBelow returns the regular files below dir, as slash-separated paths
// relative to it, with the mode of each, and the directories below it, with a
// trailing slash.
func filesBelow(t *testing.T, dir string) map[string]fs.FileMode {
	t.Helper()
	out := map[string]fs.FileMode{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			rel += "/"
		}
		out[filepath.ToSlash(rel)] = info.Mode().Perm()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A barrier of one party holds the stub after the files are written and before
// the result, so that the test can look at the state in between.
func TestWriteFilesWritesTheFilesAndReplacesAFileThatExists(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "existing.txt"), []byte("old content, longer than the new one"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"top.txt":              "top\n",
		"existing.txt":         "new",
		"src/pkg/deep/file.go": "package deep\n\n// Non-ASCII text: café\n",
		"src/pkg/empty.go":     "",
	}
	b := claudestub.NewBarrier(t, 1)
	h := launch{dir: dir, prompt: prompt(claudestub.Scenario{WriteFiles: files, Barrier: b.Name()})}.start(t)

	if _, err := b.Arrived(h.ctx); err != nil {
		t.Fatal(err)
	}
	// The stub holds at the barrier: it wrote the init event and the assistant
	// record, wrote the files and has not written the result.
	h.recordOfKind("system/init")
	h.recordOfKind("assistant")
	if h.exited() || slices.Contains(kinds(h.records()), "result") {
		t.Fatalf("the stub ended or wrote a result before the barrier released it: %q", h.out.all())
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
		if err != nil || string(got) != want {
			t.Errorf("%s holds %q (%v), want %q", name, got, err, want)
		}
	}
	modes := filesBelow(t, dir)
	wantNames := []string{
		"existing.txt", "src/", "src/pkg/", "src/pkg/deep/", "src/pkg/deep/file.go", "src/pkg/empty.go", "top.txt",
	}
	if got := slices.Sorted(maps.Keys(modes)); !slices.Equal(got, wantNames) {
		t.Errorf("the working directory holds %v, want %v", got, wantNames)
	}
	for name, mode := range modes {
		limit := fs.FileMode(0o644) // umask can only remove bits
		if strings.HasSuffix(name, "/") {
			limit = 0o750
		}
		if name != "existing.txt" && mode&^limit != 0 {
			t.Errorf("%s has mode %o, want no bit beyond %o", name, mode, limit)
		}
	}

	b.Release()
	wantExit(t, h.wait(), 0)
	if r := h.result(); r["subtype"] != "success" {
		t.Errorf("result %v", r)
	}
}

// The files are written after the init event and before the result: a hang
// before the init event, and one before the result, bound the step.
func TestWriteFilesComesAfterTheInitEventAndBeforeTheResult(t *testing.T) {
	files := map[string]string{"dir/file.txt": "x"}

	t.Run("before init", func(t *testing.T) {
		dir := t.TempDir()
		h := launch{dir: dir, prompt: prompt(claudestub.Scenario{HangBeforeInit: true, WriteFiles: files})}.start(t)
		h.waitStderr(claudestub.HangingBeforeInitLine)
		if got := filesBelow(t, dir); len(got) != 0 {
			t.Errorf("the stub wrote %v before its init event", got)
		}
		h.signal(syscall.SIGTERM)
		wantExit(t, h.wait(), 143)
		if got := filesBelow(t, dir); len(got) != 0 {
			t.Errorf("the stub wrote %v after it was stopped before its init event", got)
		}
	})
	t.Run("before result", func(t *testing.T) {
		dir := t.TempDir()
		h := launch{dir: dir, prompt: prompt(claudestub.Scenario{HangBeforeResult: true, WriteFiles: files})}.start(t)
		h.waitStderr(claudestub.HangingBeforeResultLine)
		if got, err := os.ReadFile(filepath.Join(dir, "dir", "file.txt")); err != nil || string(got) != "x" {
			t.Errorf("dir/file.txt holds %q (%v) when the stub hangs before the result, want x", got, err)
		}
		h.signal(syscall.SIGTERM)
		wantExit(t, h.wait(), 143)
	})
}

func TestWriteFilesRefusesEveryInvalidPath(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"an absolute path", map[string]string{"/abs.txt": "x"}, "writeFiles"},
		{"an empty path", map[string]string{"": "x"}, "writeFiles"},
		{"an empty segment", map[string]string{"a//b": "x"}, "writeFiles"},
		{"a trailing slash", map[string]string{"a/": "x"}, "writeFiles"},
		{"a dot", map[string]string{".": "x"}, "writeFiles"},
		{"a leading dot segment", map[string]string{"./a": "x"}, "writeFiles"},
		{"a dot segment in the middle", map[string]string{"a/./b": "x"}, "writeFiles"},
		{"a double dot", map[string]string{"..": "x"}, "writeFiles"},
		{"a path that leaves the directory", map[string]string{"../outside.txt": "x"}, "writeFiles"},
		{"a double dot in the middle", map[string]string{"a/../b": "x"}, "writeFiles"},
		{"a trailing double dot", map[string]string{"a/..": "x"}, "writeFiles"},
		{"the .git entry", map[string]string{".git": "x"}, ".git"},
		{"a file under .git", map[string]string{".git/config": "x"}, ".git"},
		{"a deep file under .git", map[string]string{".git/hooks/post-checkout": "x"}, ".git"},
		{"a NUL", map[string]string{"a\x00b": "x"}, "NUL"},
		{"a file and its directory", map[string]string{"a": "x", "a/b": "y"}, "directory"},
		{"a valid path next to an invalid one", map[string]string{"ok.txt": "x", "../bad.txt": "y"}, "writeFiles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "work")
			if err := os.Mkdir(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			h := launch{dir: dir, prompt: prompt(claudestub.Scenario{WriteFiles: tc.files})}.start(t)
			wantExit(t, h.wait(), 2)
			got := h.errs.text()
			if !strings.Contains(got, "stub: invalid directive") || !strings.Contains(got, "writeFiles") || !strings.Contains(got, tc.want) {
				t.Errorf("standard error %q, want an invalid directive that names writeFiles and %q", got, tc.want)
			}
			if got := h.out.text(); got != "" {
				t.Errorf("standard output %q, want nothing", got)
			}
			if got := filesBelow(t, dir); len(got) != 0 {
				t.Errorf("the working directory holds %v, want nothing", got)
			}
			if entries, err := os.ReadDir(parent); err != nil || len(entries) != 1 {
				t.Errorf("the parent directory holds %v (%v), want only the working directory", entries, err)
			}
		})
	}
}

// A symbolic link that leaves the working directory does not take a write out
// of it, and the stub ends with code 2 without a result.
func TestWriteFilesNeverWritesOutsideTheWorkingDirectory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target func(outside string) string
	}{
		{"an absolute link", func(outside string) string { return outside }},
		{"a relative link", func(string) string { return filepath.Join("..", "outside") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			dir, outside := filepath.Join(parent, "work"), filepath.Join(parent, "outside")
			for _, d := range []string{dir, outside} {
				if err := os.Mkdir(d, 0o750); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(tc.target(outside), filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{"link/escaped.txt": "x", "other.txt": "y"}
			h := launch{dir: dir, prompt: prompt(claudestub.Scenario{WriteFiles: files})}.start(t)
			wantExit(t, h.wait(), 2)
			if got := h.errs.text(); !strings.Contains(got, "cannot write") || !strings.Contains(got, "link/escaped.txt") {
				t.Errorf("standard error %q, want a failed write of link/escaped.txt", got)
			}
			if got := filesBelow(t, outside); len(got) != 0 {
				t.Errorf("the stub wrote %v outside its working directory", got)
			}
			if slices.Contains(kinds(h.records()), "result") {
				t.Errorf("the stub wrote a result after it failed to write: %q", h.out.all())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The barrier
// ---------------------------------------------------------------------------

// rawSeq makes the names of the abstract sockets that the tests listen on
// themselves unique within the test binary.
var rawSeq atomic.Int32

// rawBarrier listens on a fresh abstract socket, as a test double of a barrier
// that behaves as the test says, and hands every accepted connection to the
// test. The listener closes at the end of the test.
func rawBarrier(t *testing.T) (name string, conns <-chan net.Conn, closeListener func()) {
	t.Helper()
	name = fmt.Sprintf("@claudestub-test-raw-%d-%d", os.Getpid(), rawSeq.Add(1))
	ln, err := net.Listen("unix", name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() }) // a second close, after closeListener, reports an error that changes nothing
	ch := make(chan net.Conn, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			ch <- conn
		}
	}()
	return name, ch, func() { _ = ln.Close() } // the test only needs the name to stop answering
}

// accepted returns the next connection that rawBarrier accepted, and closes it
// at the end of the test.
func accepted(t *testing.T, h *host, conns <-chan net.Conn) net.Conn {
	t.Helper()
	select {
	case conn := <-conns:
		t.Cleanup(func() { _ = conn.Close() }) // the test may have closed the connection already
		if err := conn.SetDeadline(time.Now().Add(safety)); err != nil {
			t.Fatal(err)
		}
		return conn
	case <-h.ctx.Done():
		t.Fatalf("the stub did not connect to the barrier; standard error: %q", h.errs.all())
		return nil
	}
}

func TestBarrierHoldsTwoStubsAtTheSameTimeUntilItIsReleased(t *testing.T) {
	const idA, idB = "aaaaaaaa-1111-4222-8333-444444444444", "bbbbbbbb-1111-4222-8333-444444444444"
	b := claudestub.NewBarrier(t, 2)
	if got := b.Name(); !strings.HasPrefix(got, "@") || len(got) < 2 {
		t.Fatalf("the barrier is named %q, want an abstract socket name that starts with @", got)
	}
	// The reported session ID is not the one that the barrier gets.
	a := launch{args: args("--session-id", idA), prompt: prompt(claudestub.Scenario{
		Barrier: b.Name(), Receipt: claudestub.ReceiptOverride{SessionID: "reported-only"},
	})}.start(t)
	c := launch{args: args("--session-id", idB), prompt: prompt(claudestub.Scenario{Barrier: b.Name()})}.start(t)

	ids, err := b.Arrived(a.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(slices.Values(ids)); !slices.Equal(got, []string{idA, idB}) {
		t.Errorf("the barrier saw %q, want the session IDs %q", ids, []string{idA, idB})
	}
	// Both stubs are in the middle of their run: each has written its init
	// event, and neither has ended or written a result.
	for _, h := range []*host{a, c} {
		h.recordOfKind("system/init")
		if h.exited() || slices.Contains(kinds(h.records()), "result") {
			t.Errorf("a stub ended or wrote a result before the release: %q", h.out.all())
		}
	}

	b.Release()
	b.Release() // a second release changes nothing
	for _, h := range []*host{a, c} {
		wantExit(t, h.wait(), 0)
		if r := h.result(); r["subtype"] != "success" {
			t.Errorf("result %v", r)
		}
	}
	again, err := b.Arrived(a.ctx)
	if err != nil || len(again) != 2 {
		t.Errorf("Arrived after the release returned %q (%v), want the two session IDs again", again, err)
	}
}

func TestBarrierThatIsReleasedBeforeAPartyArrivesLetsItThrough(t *testing.T) {
	b := claudestub.NewBarrier(t, 1)
	b.Release()
	h := launch{args: args("--session-id", "cccccccc-1111-4222-8333-444444444444"), prompt: prompt(claudestub.Scenario{Barrier: b.Name()})}.start(t)
	wantExit(t, h.wait(), 0)
	if r := h.result(); r["subtype"] != "success" {
		t.Errorf("result %v", r)
	}
	if ids, err := b.Arrived(h.ctx); err != nil || !slices.Equal(ids, []string{"cccccccc-1111-4222-8333-444444444444"}) {
		t.Errorf("the barrier saw %q (%v), want the session ID of the stub", ids, err)
	}
}

func TestBarrierArrivedEndsWithTheContext(t *testing.T) {
	b := claudestub.NewBarrier(t, 2)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ids, err := b.Arrived(ctx)
	if !errors.Is(err, context.Canceled) || ids != nil {
		t.Errorf("Arrived returned %q and %v, want no IDs and context.Canceled", ids, err)
	}
	if !strings.Contains(err.Error(), "0 of 2") {
		t.Errorf("the error %q does not say how many parties arrived", err)
	}
}

// The listener closes at the end of the test, and with it the name: a stub that
// outlived the test would find nobody to connect to.
func TestBarrierListenerClosesAtTheEndOfTheTest(t *testing.T) {
	var name string
	t.Run("the test that owns the barrier", func(t *testing.T) {
		b := claudestub.NewBarrier(t, 1)
		name = b.Name()
		conn, err := net.Dial("unix", name)
		if err != nil {
			t.Fatalf("the barrier does not accept a connection during the test: %v", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	})
	if conn, err := net.Dial("unix", name); err == nil {
		_ = conn.Close()
		t.Errorf("the barrier %s still accepts connections after its test ended", name)
	}
}

func TestBarrierNamesAreFresh(t *testing.T) {
	a, b := claudestub.NewBarrier(t, 1), claudestub.NewBarrier(t, 1)
	if a.Name() == b.Name() {
		t.Errorf("two barriers share the name %q", a.Name())
	}
}

func TestBarrierNameMustBeAnAbstractSocketName(t *testing.T) {
	for _, tc := range []struct{ name, directive string }{
		{"a path", `BELLONA-STUB {"barrier":"/tmp/barrier"}`},
		{"a name without the @", `BELLONA-STUB {"barrier":"barrier"}`},
		{"the @ alone", `BELLONA-STUB {"barrier":"@"}`},
		{"a NUL", `BELLONA-STUB {"barrier":"@a\u0000b"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := launch{prompt: tc.directive + "\n"}.start(t)
			wantExit(t, h.wait(), 2)
			if got := h.errs.text(); !strings.Contains(got, "stub: invalid directive") || !strings.Contains(got, "barrier") {
				t.Errorf("standard error %q, want an invalid directive that names barrier", got)
			}
			if got := h.out.text(); got != "" {
				t.Errorf("standard output %q, want nothing", got)
			}
		})
	}
}

// A barrier that is never released ends the stub with code 3 when the lifetime
// ends. The lifetime of 1 second is the bound of the test, not a way to wait.
func TestBarrierThatIsNeverReleasedEndsTheStubWithCode3AfterItsLifetime(t *testing.T) {
	b := claudestub.NewBarrier(t, 1)
	h := launch{prompt: prompt(claudestub.Scenario{Barrier: b.Name(), LifetimeSeconds: 1})}.start(t)
	if _, err := b.Arrived(h.ctx); err != nil {
		t.Fatal(err)
	}
	wantExit(t, h.wait(), 3)
	got := h.errs.text()
	if !strings.Contains(got, claudestub.BarrierTimeoutLine+"\n") || !strings.Contains(got, "lifetime") {
		t.Errorf("standard error %q, want the line %q and a note that the lifetime ended", got, claudestub.BarrierTimeoutLine)
	}
	if slices.Contains(kinds(h.records()), "result") {
		t.Errorf("the stub wrote a result without a release: %q", h.out.all())
	}
}

// With nobody listening the stub fails at once, not after its lifetime: the
// default lifetime of 60 seconds is longer than the time that a test waits.
func TestBarrierThatCannotBeReachedEndsTheStubWithCode3(t *testing.T) {
	name, _, closeListener := rawBarrier(t)
	closeListener()
	h := launch{prompt: prompt(claudestub.Scenario{Barrier: name})}.start(t)
	wantExit(t, h.wait(), 3)
	got := h.errs.text()
	if !strings.Contains(got, claudestub.BarrierTimeoutLine+"\n") || !strings.Contains(got, "cannot connect") {
		t.Errorf("standard error %q, want the line %q and the failed connection", got, claudestub.BarrierTimeoutLine)
	}
	if slices.Contains(kinds(h.records()), "result") {
		t.Errorf("the stub wrote a result without a barrier: %q", h.out.all())
	}
}

// The wire protocol: the stub writes its session ID and a newline, and any line
// releases it. A connection that ends without a line is no release.
func TestBarrierProtocolIsTheSessionIDLineAndAnyLineReleases(t *testing.T) {
	const id = "dddddddd-1111-4222-8333-444444444444"
	name, conns, _ := rawBarrier(t)
	h := launch{args: args("--session-id", id), prompt: prompt(claudestub.Scenario{Barrier: name})}.start(t)
	conn := accepted(t, h, conns)
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || line != id+"\n" {
		t.Fatalf("the stub wrote %q (%v), want its session ID and a newline", line, err)
	}
	if h.exited() {
		t.Fatal("the stub ended before the line that releases it")
	}
	if _, err := conn.Write([]byte("whatever\n")); err != nil {
		t.Fatal(err)
	}
	wantExit(t, h.wait(), 0)
	if r := h.result(); r["subtype"] != "success" {
		t.Errorf("result %v", r)
	}
}

func TestBarrierThatClosesTheConnectionWithoutALineDoesNotReleaseTheStub(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write string
	}{
		{"nothing", ""},
		{"a partial line", "no newline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, conns, _ := rawBarrier(t)
			h := launch{prompt: prompt(claudestub.Scenario{Barrier: name})}.start(t)
			conn := accepted(t, h, conns)
			if _, err := bufio.NewReader(conn).ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			if _, err := conn.Write([]byte(tc.write)); err != nil {
				t.Fatal(err)
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			wantExit(t, h.wait(), 3)
			got := h.errs.text()
			if !strings.Contains(got, claudestub.BarrierTimeoutLine+"\n") || !strings.Contains(got, "did not release") {
				t.Errorf("standard error %q, want the line %q and the cause", got, claudestub.BarrierTimeoutLine)
			}
			if slices.Contains(kinds(h.records()), "result") {
				t.Errorf("the stub wrote a result without a release: %q", h.out.all())
			}
		})
	}
}

// The barrier is a blocking point like the others: a signal that is not ignored
// ends the wait.
func TestBarrierIsInterruptedBySignalsLikeEveryBlockingPoint(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
		code int
	}{
		{"SIGINT", syscall.SIGINT, 0},
		{"SIGTERM", syscall.SIGTERM, 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := claudestub.NewBarrier(t, 1)
			h := launch{prompt: prompt(claudestub.Scenario{Barrier: b.Name()})}.start(t)
			if _, err := b.Arrived(h.ctx); err != nil {
				t.Fatal(err)
			}
			h.signal(tc.sig)
			wantExit(t, h.wait(), tc.code)
			if tc.sig == syscall.SIGINT {
				if r := h.result(); r["subtype"] != "error_during_execution" {
					t.Errorf("result %v, want the error_during_execution result of an interrupted Turn", r)
				}
			} else if slices.Contains(kinds(h.records()), "result") {
				t.Errorf("a terminated stub wrote a result: %q", h.out.all())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The directive
// ---------------------------------------------------------------------------

func TestMalformedDirectivesExitWith2AndWriteNothingToStandardOutput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt string
		want   string
	}{
		{"broken JSON", "BELLONA-STUB {\n", "malformed"},
		{"no JSON", "BELLONA-STUB\n", "malformed"},
		{"not an object", "BELLONA-STUB 3\n", "malformed"},
		{"an unknown member", `BELLONA-STUB {"bogus":1}` + "\n", "bogus"},
		{"an unknown member of the receipt", `BELLONA-STUB {"receipt":{"bogus":1}}` + "\n", "bogus"},
		{"a member in the wrong case", `BELLONA-STUB {"Result":"success"}` + "\n", "Result"},
		{"a duplicate member", `BELLONA-STUB {"result":"success","result":"success"}` + "\n", "result"},
		{"an unknown result", `BELLONA-STUB {"result":"nonsense"}` + "\n", "nonsense"},
		{"an unknown usage", `BELLONA-STUB {"usage":"much"}` + "\n", "much"},
		{"a wrong type", `BELLONA-STUB {"floodBytes":"many"}` + "\n", "malformed"},
		{"a string for a number", `BELLONA-STUB {"exitCode":"x"}` + "\n", "malformed"},
		{"a child without a lock path", `BELLONA-STUB {"spawnChild":true}` + "\n", "childLock"},
		{"an oversized record that is too small", `BELLONA-STUB {"oversizedRecord":5}` + "\n", "oversizedRecord"},
		{"a negative flood", `BELLONA-STUB {"floodBytes":-1}` + "\n", "floodBytes"},
		{"a negative lifetime", `BELLONA-STUB {"lifetimeSeconds":-1}` + "\n", "lifetimeSeconds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := launch{prompt: tc.prompt}.start(t)
			wantExit(t, h.wait(), 2)
			if got := h.errs.text(); !strings.Contains(got, tc.want) || !strings.Contains(got, "stub: ") {
				t.Errorf("standard error %q, want a message that names %q", got, tc.want)
			}
			if got := h.out.text(); got != "" {
				t.Errorf("standard output %q, want nothing", got)
			}
		})
	}
}

func TestDirectiveRendersOneLineThatDecodesToTheScenario(t *testing.T) {
	if got := claudestub.Directive(claudestub.Scenario{}); got != "BELLONA-STUB {}\n" {
		t.Errorf("the directive of the zero scenario is %q", got)
	}
	full := claudestub.Scenario{
		Result:           claudestub.ResultAPIError,
		Output:           jsontext.Value(`{"a":1}`),
		ExitCode:         ptr(2),
		Denials:          []claudestub.Denial{{Tool: "Bash", ToolUseID: "toolu_1", Input: jsontext.Value(`{"command":"ls"}`)}},
		Usage:            claudestub.UsagePartial,
		CostUSD:          ptr(0.5),
		SubagentsSpawned: ptr(1),
		Receipt: claudestub.ReceiptOverride{
			Cwd: "/c", SessionID: "s", Model: "m", AddTools: []string{"Task"}, OmitInit: true,
		},
		IgnoreSignals: true, InterruptResult: true, SpawnChild: true, ChildLock: "/l",
		FloodBytes: 1, OversizedRecord: 60, HangBeforeInit: true, HangBeforeResult: true,
		LingerAfterResult: true, ReportEnv: true, ReportArgs: true, RecordLaunch: "/r",
		APIRetries: 1, RateLimit: true, LifetimeSeconds: 5,
		WriteFiles: map[string]string{"a/b.txt": "b", "c": ""}, Barrier: "@barrier",
	}
	line := claudestub.Directive(full)
	for range 20 {
		// The members of a map come in the order of their names, every time.
		if again := claudestub.Directive(full); again != line {
			t.Fatalf("the directive of one scenario differs between calls:\n%s%s", line, again)
		}
	}
	body, ok := strings.CutPrefix(line, claudestub.DirectivePrefix+" ")
	if !ok || !strings.HasSuffix(body, "\n") || strings.Count(line, "\n") != 1 {
		t.Fatalf("the directive %q is not the prefix, a space and one line", line)
	}

	var got claudestub.Scenario
	if err := json.Unmarshal([]byte(body), &got, json.RejectUnknownMembers(true)); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, full) {
		t.Errorf("the scenario came back as %+v, want %+v", got, full)
	}

	var members map[string]any
	if err := json.Unmarshal([]byte(body), &members); err != nil {
		t.Fatal(err)
	}
	var names []string
	for name := range members {
		names = append(names, name)
	}
	slices.Sort(names)
	want := []string{
		"apiRetries", "barrier", "childLock", "costUsd", "denials", "exitCode", "floodBytes", "hangBeforeInit",
		"hangBeforeResult", "ignoreSignals", "interruptResult", "lifetimeSeconds", "lingerAfterResult",
		"output", "oversizedRecord", "rateLimit", "receipt", "recordLaunch", "reportArgs", "reportEnv",
		"result", "spawnChild", "subagentsSpawned", "usage", "writeFiles",
	}
	if !slices.Equal(names, want) {
		t.Errorf("member names %v, want %v", names, want)
	}
	receipt := slices.Sorted(maps.Keys(members["receipt"].(map[string]any)))
	if want := []string{"addTools", "cwd", "model", "omitInit", "sessionId"}; !slices.Equal(receipt, want) {
		t.Errorf("receipt member names %v, want %v", receipt, want)
	}
}
