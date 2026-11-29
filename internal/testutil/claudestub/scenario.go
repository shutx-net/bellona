package claudestub

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"encoding/json/jsontext"
	json "encoding/json/v2"
)

// Values of Scenario.Result. The empty string means ResultSuccess. Each value
// stands for one outcome of SPEC §11.3:
//
//	value                    subtype                               is_error  terminal_reason    exit code
//	ResultSuccess            success                               false     completed          0
//	ResultAPIError           success                               true      api_error          1
//	ResultMaxTurns           error_max_turns                       true      max_turns          1
//	ResultMaxBudget          error_max_budget_usd                  true      budget_exhausted   1
//	ResultStructuredRetries  error_max_structured_output_retries   true      completed (*)      1
//	ResultDuringExecution    error_during_execution                true      aborted_tools      0
//	ResultNone               no result record at all                                            0 (*)
//
// (*) SPEC §11.3 does not give these two values. The stub assumes that a host
// whose structured-output retries ran out still reports that its turn
// completed, and that a host that ends without a result record exits with 0,
// the case in which an adapter must not trust the exit code. ExitCode
// overrides the code.
const (
	ResultSuccess           = "success"
	ResultAPIError          = "api_error"
	ResultMaxTurns          = "max_turns"
	ResultMaxBudget         = "max_budget"
	ResultStructuredRetries = "structured_retries"
	ResultDuringExecution   = "during_execution"
	ResultNone              = "none"
)

// Values of Scenario.Usage. The empty string means UsageFull.
const (
	// UsageFull reports usage, modelUsage and total_cost_usd, with a cache
	// read of 0 tokens: a reported zero, which an adapter must keep.
	UsageFull = "full"
	// UsageNone omits usage, modelUsage and total_cost_usd.
	UsageNone = "none"
	// UsagePartial reports usage and modelUsage with the input and output
	// tokens and the model's cost only: no cache members, and no
	// total_cost_usd.
	UsagePartial = "partial"
)

// Scenario tells the stub what to do. It travels in the prompt as one line,
// see Directive. Every member is optional; the zero Scenario is the default
// success scenario. The JSON names are lower camel case, and the decoder
// rejects a member that is not listed here.
type Scenario struct {
	// Result is one of the Result constants. It also decides the exit code of
	// the stub's normal end.
	Result string `json:"result,omitzero"`
	// Output is the structured output of a successful result, as raw JSON.
	// When it is empty and --json-schema was given, the stub reports a valid
	// Implementation result (schemaVersion 1, status implemented, summary
	// "done by the stub", no changed files, no issues). The member
	// structured_output is present only on a success result without an error,
	// that is, with Result success, and with InterruptResult. Without
	// --json-schema it is present only when Output is set.
	Output jsontext.Value `json:"output,omitzero"`
	// ExitCode overrides the exit code of the normal end: after the result,
	// or after the run without a result. A signal ends the stub with its own
	// code (0 for SIGINT, 143 for SIGTERM).
	ExitCode *int `json:"exitCode,omitzero"`
	// Denials are the calls that the host reports as refused, in the result.
	Denials []Denial `json:"denials,omitzero"`
	// Usage is one of the Usage constants.
	Usage string `json:"usage,omitzero"`
	// CostUSD replaces the default total cost of 0.0123. A reported 0 is kept.
	CostUSD *float64 `json:"costUsd,omitzero"`
	// SubagentsSpawned adds subagent_stats.spawned to the result.
	SubagentsSpawned *int `json:"subagentsSpawned,omitzero"`
	// Receipt overrides what the init event reports.
	Receipt ReceiptOverride `json:"receipt,omitzero"`
	// IgnoreSignals makes the stub ignore SIGINT and SIGTERM, so that only
	// SIGKILL ends it. It writes the line IgnoredInterruptLine or
	// IgnoredTerminateLine to standard error for each signal it ignored.
	IgnoreSignals bool `json:"ignoreSignals,omitzero"`
	// InterruptResult makes SIGINT end the stub with a success result that
	// carries Output, the output of a host that finishes during the graceful
	// interrupt. Without it, SIGINT ends it with the error_during_execution
	// result. Either way the exit code is 0.
	InterruptResult bool `json:"interruptResult,omitzero"`
	// SpawnChild starts the claude-stub-child program in the stub's own
	// process group, before the init event. The child takes an exclusive
	// flock on ChildLock and ignores SIGINT and SIGTERM, so that only SIGKILL
	// ends it and the lock shows whether it is gone. The stub waits for the
	// child to hold the lock, and then reports it in a stub_child record that
	// follows the init event.
	SpawnChild bool `json:"spawnChild,omitzero"`
	// ChildLock is the path of the lock file. It is required with SpawnChild
	// and belongs to the test, in its t.TempDir().
	ChildLock string `json:"childLock,omitzero"`
	// FloodBytes writes at least this many bytes of JSON noise lines of 1 KiB
	// to standard output and of text lines of 1 KiB to standard error, before
	// the result. The two streams are written concurrently.
	FloodBytes int `json:"floodBytes,omitzero"`
	// OversizedRecord writes one standard output line, a valid JSON record of
	// type stub_oversized, of exactly this many bytes without the newline.
	OversizedRecord int `json:"oversizedRecord,omitzero"`
	// HangBeforeInit blocks before the init event, after writing the line
	// HangingBeforeInitLine to standard error.
	HangBeforeInit bool `json:"hangBeforeInit,omitzero"`
	// HangBeforeResult blocks after the init event and the assistant record,
	// before the result, after writing HangingBeforeResultLine to standard
	// error.
	HangBeforeResult bool `json:"hangBeforeResult,omitzero"`
	// LingerAfterResult keeps the stub running after the result, after
	// writing LingeringAfterResultLine to standard error. SIGINT then ends it
	// with exit code 0 and no further record.
	LingerAfterResult bool `json:"lingerAfterResult,omitzero"`
	// ReportEnv writes a stub_env record with the sorted names of the stub's
	// environment variables, never a value.
	ReportEnv bool `json:"reportEnv,omitzero"`
	// ReportArgs writes a stub_args record with the arguments the stub got.
	ReportArgs bool `json:"reportArgs,omitzero"`
	// RecordLaunch is the path of a file to which the stub appends one line,
	// "<pid> <session id>", with the session ID of the run (not a receipt
	// override). The file belongs to the test, outside any Run directory.
	RecordLaunch string `json:"recordLaunch,omitzero"`
	// APIRetries writes that many system/api_retry events.
	APIRetries int `json:"apiRetries,omitzero"`
	// RateLimit writes one rate_limit_event.
	RateLimit bool `json:"rateLimit,omitzero"`
	// LifetimeSeconds is the real-time life of every blocking point, the
	// barrier included, 60 when it is 0. When it ends, the stub returns code 3.
	LifetimeSeconds int `json:"lifetimeSeconds,omitzero"`
	// WriteFiles makes the stub write files below its working directory, after
	// the init event and the assistant record and before the result, as an
	// Implementer that changes its worktree does. The key is a relative path
	// with "/" as separator, the value the whole content. Missing directories
	// are created (mode 0o750), a file that exists is replaced (mode 0o644 for
	// a new one). A key is invalid, and so is the directive, when it is empty,
	// absolute, has an empty, "." or ".." segment, starts with the segment
	// ".git", holds a NUL, or is the directory of another key. The stub never
	// writes outside its working directory: a symbolic link that leaves it
	// makes the write fail, and the stub ends with code 2.
	WriteFiles map[string]string `json:"writeFiles,omitzero"`
	// Barrier holds the stub at a barrier, after WriteFiles and before the
	// result. It is the name of an abstract Unix socket, which starts with "@"
	// (see NewBarrier). The stub connects, writes its session ID and a
	// newline, and blocks until it reads a line. When it cannot connect, the
	// barrier closes the connection without a line, or the lifetime ends, the
	// stub writes BarrierTimeoutLine to standard error and ends with code 3. A
	// signal that is not ignored ends the wait as at every blocking point.
	Barrier string `json:"barrier,omitzero"`
}

// Denial is a call that the host refused, as reported in the result.
type Denial struct {
	Tool      string         `json:"tool,omitzero"`
	ToolUseID string         `json:"toolUseId,omitzero"`
	Input     jsontext.Value `json:"input,omitzero"`
}

// ReceiptOverride replaces members of the init event, the launch receipt. The
// result record keeps the real session ID.
type ReceiptOverride struct {
	// Cwd replaces the reported working directory (default os.Getwd).
	Cwd string `json:"cwd,omitzero"`
	// SessionID replaces the reported session ID.
	SessionID string `json:"sessionId,omitzero"`
	// Model replaces the reported model, and the model in modelUsage, which
	// stands for the model that served the Turn.
	Model string `json:"model,omitzero"`
	// AddTools adds tool names to the reported tool list after the removals
	// of --disallowedTools, so that they contradict a removal.
	AddTools []string `json:"addTools,omitzero"`
	// OmitInit suppresses the init event.
	OmitInit bool `json:"omitInit,omitzero"`
}

// Directive renders the line that carries a Scenario in a prompt: the
// directive prefix, a space, the compact JSON of the Scenario and a newline.
// A caller puts it anywhere in the instructions of a Turn. The line is the same
// for the same Scenario: the members of WriteFiles come in the order of their
// names.
func Directive(s Scenario) string {
	b, err := json.Marshal(s, json.Deterministic(true))
	if err != nil {
		panic("claudestub: cannot encode the scenario: " + err.Error())
	}
	return DirectivePrefix + " " + string(b) + "\n"
}

// minOversized is the smallest valid OversizedRecord: the record without
// padding.
const minOversized = len(oversizedHead) + len(oversizedTail)

// resultKinds maps a Scenario.Result value to its outcome (see the constants).
var resultKinds = map[string]resultKind{
	ResultSuccess:           {subtype: "success", terminal: "completed", text: "done by the stub"},
	ResultAPIError:          {subtype: "success", isError: true, terminal: "api_error", exit: 1, text: "API Error: the stub refused the connection"},
	ResultMaxTurns:          {subtype: "error_max_turns", isError: true, terminal: "max_turns", exit: 1, text: "Reached the maximum number of turns"},
	ResultMaxBudget:         {subtype: "error_max_budget_usd", isError: true, terminal: "budget_exhausted", exit: 1, text: "Reached the maximum budget"},
	ResultStructuredRetries: {subtype: "error_max_structured_output_retries", isError: true, terminal: "completed", exit: 1, text: "The structured output stayed invalid"},
	ResultDuringExecution:   {subtype: "error_during_execution", isError: true, terminal: "aborted_tools", text: "Aborted by the user"},
	ResultNone:              {},
}

// resultKind is the outcome of one Scenario.Result value.
type resultKind struct {
	subtype  string
	isError  bool
	terminal string
	exit     int
	text     string
}

// kind returns the outcome that Result names, with the empty string for
// success.
func (s Scenario) kind() resultKind {
	if s.Result == "" {
		return resultKinds[ResultSuccess]
	}
	return resultKinds[s.Result]
}

// lifetime is the real-time life of a blocking point.
func (s Scenario) lifetime() time.Duration {
	if s.LifetimeSeconds == 0 {
		return defaultLifetime
	}
	return time.Duration(s.LifetimeSeconds) * time.Second
}

// parseDirective finds the first directive line of a prompt and decodes it.
// A prompt without one gives the zero Scenario. A malformed directive, an
// unknown member, a duplicate member or an invalid value is an error.
func parseDirective(prompt string) (Scenario, error) {
	var sc Scenario
	for line := range strings.Lines(prompt) {
		rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), DirectivePrefix)
		if !ok || (rest != "" && rest[0] != ' ') {
			continue
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(rest)), &sc, json.RejectUnknownMembers(true)); err != nil {
			return Scenario{}, fmt.Errorf("malformed directive: %w", err)
		}
		if err := sc.validate(); err != nil {
			return Scenario{}, fmt.Errorf("invalid directive: %w", err)
		}
		return sc, nil
	}
	return sc, nil
}

// validate checks the values that the types leave open.
func (s Scenario) validate() error {
	if s.Result != "" {
		if _, ok := resultKinds[s.Result]; !ok {
			return fmt.Errorf("unknown result %q", s.Result)
		}
	}
	switch s.Usage {
	case "", UsageFull, UsageNone, UsagePartial:
	default:
		return fmt.Errorf("unknown usage %q", s.Usage)
	}
	if s.SpawnChild && s.ChildLock == "" {
		return errors.New("spawnChild needs childLock")
	}
	switch {
	case s.FloodBytes < 0:
		return errors.New("floodBytes is negative")
	case s.OversizedRecord < 0 || (s.OversizedRecord > 0 && s.OversizedRecord < minOversized):
		return fmt.Errorf("oversizedRecord must be 0 or at least %d", minOversized)
	case s.APIRetries < 0:
		return errors.New("apiRetries is negative")
	case s.LifetimeSeconds < 0:
		return errors.New("lifetimeSeconds is negative")
	case s.SubagentsSpawned != nil && *s.SubagentsSpawned < 0:
		return errors.New("subagentsSpawned is negative")
	case s.CostUSD != nil && *s.CostUSD < 0:
		return errors.New("costUsd is negative")
	}
	if s.Barrier != "" {
		if name, ok := strings.CutPrefix(s.Barrier, "@"); !ok || name == "" || strings.ContainsRune(name, 0) {
			return fmt.Errorf("barrier %q is not the name of an abstract socket: it starts with @ and has a name after it", s.Barrier)
		}
	}
	return checkWriteFiles(s.WriteFiles)
}

// checkWriteFiles checks the keys of Scenario.WriteFiles. It reports the first
// invalid key in sorted order.
func checkWriteFiles(files map[string]string) error {
	names := slices.Sorted(maps.Keys(files))
	for _, name := range names {
		if err := checkWritePath(name); err != nil {
			return fmt.Errorf("writeFiles %q: %w", name, err)
		}
	}
	// A key that is the directory of another key cannot be both a file and a
	// directory.
	for _, name := range names {
		for i := range len(name) {
			if name[i] != '/' {
				continue
			}
			if _, ok := files[name[:i]]; ok {
				return fmt.Errorf("writeFiles %q is a file and the directory of %q", name[:i], name)
			}
		}
	}
	return nil
}

// checkWritePath checks one key of Scenario.WriteFiles: a plain relative path
// that stays below the working directory and is not under .git, where the
// stub would damage the worktree it stands in for.
func checkWritePath(name string) error {
	if strings.ContainsRune(name, 0) {
		return errors.New("the path holds a NUL")
	}
	segments := strings.Split(name, "/")
	for _, seg := range segments {
		switch seg {
		case "":
			return errors.New("the path is empty, absolute or has an empty segment")
		case ".", "..":
			return fmt.Errorf("the path has the segment %q", seg)
		}
	}
	if segments[0] == ".git" {
		return errors.New("the path is under .git")
	}
	return nil
}
