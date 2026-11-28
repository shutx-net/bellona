package artifact

import (
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// TurnRecordSchemaVersion is the schema version of a Turn record.
const TurnRecordSchemaVersion = 1

// Limits of a Turn record. The lists keep the record small enough to read
// whole, and a longer list of removed tools never makes a record invalid because
// the list of mismatches is capped, not rejected, by the adapter.
const (
	maxTurnNumber           = 9999
	maxTurnDetailBytes      = 4096
	maxTurnStages           = 8
	maxReceiptMismatches    = 64
	maxPermissionDenials    = 1024
	maxTurnModels           = 64
	maxTurnModelBytes       = 256
	maxEnvironmentNames     = 1024
	maxEnvironmentNameBytes = 256
	maxDelegationTools      = domain.MaxReceiptListLen
)

var (
	environmentNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	signalPattern          = regexp.MustCompile(`^SIG[A-Z0-9]+$`)
)

// CancelCause says who cut a Turn that ended as cancelled.
type CancelCause string

// The cancel causes.
const (
	// CancelCauseRequested: the caller cancelled the Turn.
	CancelCauseRequested CancelCause = "requested"
	// CancelCausePhaseTimeLimit: the Phase time limit was reached.
	CancelCausePhaseTimeLimit CancelCause = "phase_time_limit"
	// CancelCauseRunTimeLimit: the Run time limit was reached.
	CancelCauseRunTimeLimit CancelCause = "run_time_limit"
)

var cancelCauses = []CancelCause{CancelCauseRequested, CancelCausePhaseTimeLimit, CancelCauseRunTimeLimit}

// CancelCauses returns every cancel cause in declaration order. The caller may
// modify the returned slice.
func CancelCauses() []CancelCause { return slices.Clone(cancelCauses) }

// Valid reports whether c is a cancel cause.
func (c CancelCause) Valid() bool { return slices.Contains(cancelCauses, c) }

// String returns the cause.
func (c CancelCause) String() string { return string(c) }

// MarshalText implements encoding.TextMarshaler and refuses an invalid cause.
func (c CancelCause) MarshalText() ([]byte, error) {
	if !c.Valid() {
		return nil, fmt.Errorf("%w: %q is not a cancel cause", domain.ErrInvalidEnum, string(c))
	}
	return []byte(c), nil
}

// UnmarshalText implements encoding.TextUnmarshaler and refuses an invalid
// cause, including the empty string.
func (c *CancelCause) UnmarshalText(b []byte) error {
	v := CancelCause(b)
	if !v.Valid() {
		return fmt.Errorf("%w: %q is not a cancel cause", domain.ErrInvalidEnum, string(b))
	}
	*c = v
	return nil
}

// CapRecord records one per-Turn cap that was asked for and whether the host
// could apply it (SPEC §14.2, R-BUD-02).
type CapRecord struct {
	// Limit is maxAgentSteps or maxTurnCostUsd.
	Limit domain.LimitName `json:"limit"`
	// Value is the canonical text of the limit (domain.Limits.Value).
	Value string `json:"value"`
	// Applied is false when the host could not apply the cap. The Turn timeout
	// remains the bound then.
	Applied bool `json:"applied"`
}

// Validate checks that the limit is one of the two per-Turn caps and that the
// value is the canonical text of a valid value of it.
func (c CapRecord) Validate() error {
	if c.Limit != domain.LimitMaxAgentSteps && c.Limit != domain.LimitMaxTurnCostUSD {
		return invalid("/limit", "%q is not a per-Turn cap", string(c.Limit))
	}
	if _, err := (domain.Limits{}).With(c.Limit, c.Value); err != nil {
		return invalidCause("/value", err)
	}
	return nil
}

// TurnRequest is what Bellona asked for in one Turn. It records names, never
// the values of environment variables.
type TurnRequest struct {
	Model     string `json:"model,omitzero"`
	Effort    string `json:"effort,omitzero"`
	Workspace string `json:"workspace,omitzero"`
	// Customization is the host customization scope of the role.
	Customization domain.Customization `json:"customization,omitzero"`
	// Environment lists the names of the variables that were passed to the
	// process: sorted, unique, and never the values. It may be empty.
	Environment []string `json:"environment"`
	// DelegationToolsRemoved lists the tool names that the adapter removed for a
	// role that may not delegate.
	DelegationToolsRemoved []string    `json:"delegationToolsRemoved,omitzero"`
	Caps                   []CapRecord `json:"caps,omitzero"`
	// TurnTimeout, StartupTimeout and GracePeriod are durations in the
	// canonical form of time.Duration.String. A limit that was not set is
	// absent.
	TurnTimeout    string `json:"turnTimeout,omitzero"`
	StartupTimeout string `json:"startupTimeout,omitzero"`
	GracePeriod    string `json:"gracePeriod,omitzero"`
}

// checkDuration checks a duration in the canonical form of time.Duration.String
// that is positive, or, with allowZero, not negative. An empty text is absent
// and valid.
func checkDuration(pointer, s string, allowZero bool) error {
	if s == "" {
		return nil
	}
	d, err := time.ParseDuration(s)
	switch {
	case err != nil:
		return invalid(pointer, "%q is not a duration: %v", s, err)
	case d.String() != s:
		return invalid(pointer, "%q is not in the canonical form %q", s, d.String())
	case d < 0 || (d == 0 && !allowZero):
		return invalid(pointer, "%q is not positive", s)
	}
	return nil
}

// Validate checks the texts, the environment names and the caps. The model,
// effort and delegation tool names are valid UTF-8 of at most 256 bytes. The
// workspace is absolute and in clean form. The environment names match
// [A-Za-z_][A-Za-z0-9_]*, are sorted and unique, and number at most 1024. Each
// cap is listed at most once. The turn and startup timeouts are positive and the
// grace period is not negative, each in canonical form.
func (r TurnRequest) Validate() error {
	for _, c := range []struct{ pointer, value string }{{"/model", r.Model}, {"/effort", r.Effort}} {
		if err := checkLimitedText(c.pointer, c.value, maxBindingTextBytes); err != nil {
			return err
		}
	}
	if err := checkWorkspace("/workspace", r.Workspace); err != nil {
		return err
	}
	if r.Customization != "" && !r.Customization.Valid() {
		return invalid("/customization", "%q is not a customization scope", string(r.Customization))
	}
	if n := len(r.Environment); n > maxEnvironmentNames {
		return invalid("/environment", "%d names exceed the limit of %d", n, maxEnvironmentNames)
	}
	for i, name := range r.Environment {
		at := fmt.Sprintf("/environment/%d", i)
		switch {
		case len(name) > maxEnvironmentNameBytes:
			return invalid(at, "%d bytes exceed the limit of %d", len(name), maxEnvironmentNameBytes)
		case !environmentNamePattern.MatchString(name):
			return invalid(at, "%q does not match %s", name, environmentNamePattern)
		case i > 0 && r.Environment[i-1] >= name:
			return invalid(at, "%q does not come after %q: the names are sorted and unique", name, r.Environment[i-1])
		}
	}
	if n := len(r.DelegationToolsRemoved); n > maxDelegationTools {
		return invalid("/delegationToolsRemoved", "%d names exceed the limit of %d", n, maxDelegationTools)
	}
	for i, name := range r.DelegationToolsRemoved {
		at := fmt.Sprintf("/delegationToolsRemoved/%d", i)
		if name == "" {
			return invalid(at, "the tool name is empty")
		}
		if err := checkLimitedText(at, name, maxBindingTextBytes); err != nil {
			return err
		}
	}
	seen := make(map[domain.LimitName]bool, len(r.Caps))
	for i, c := range r.Caps {
		at := fmt.Sprintf("/caps/%d", i)
		if err := nest(at, c.Validate()); err != nil {
			return err
		}
		if seen[c.Limit] {
			return invalid(at+"/limit", "%s is listed twice", c.Limit)
		}
		seen[c.Limit] = true
	}
	if err := checkDuration("/turnTimeout", r.TurnTimeout, false); err != nil {
		return err
	}
	if err := checkDuration("/startupTimeout", r.StartupTimeout, false); err != nil {
		return err
	}
	return checkDuration("/gracePeriod", r.GracePeriod, true)
}

// LogRecord describes one Turn log: where it is and how much it holds.
type LogRecord struct {
	// Path is the path of the log (domain.TurnLogPath).
	Path string `json:"path"`
	// Bytes is the number of bytes in the log.
	Bytes int64 `json:"bytes"`
	// Dropped is the number of bytes that the size cap discarded.
	Dropped int64 `json:"dropped"`
}

// Validate checks that the counts are not negative. The path is checked by the
// Turn record, which knows the Attempt and the Turn.
func (l LogRecord) Validate() error {
	switch {
	case l.Bytes < 0:
		return invalid("/bytes", "%d bytes, want 0 or more", l.Bytes)
	case l.Dropped < 0:
		return invalid("/dropped", "%d dropped bytes, want 0 or more", l.Dropped)
	}
	return nil
}

// TurnLogs describes the three logs of a Turn (SPEC §12).
type TurnLogs struct {
	Stdout LogRecord `json:"stdout"`
	Stderr LogRecord `json:"stderr"`
	Events LogRecord `json:"events"`
}

// TurnRecord is the record of one Turn that the engine writes when the Turn
// ends, stored at attempts/<attempt-id>/turns/<nnnn>/turn.json
// (domain.TurnRecordPath) and referenced by the completion event of the
// Attempt. It keeps what the events keep small: the launch receipt, the refused
// calls, the stop and its stages, the models and the usage (R-RUN-05, R-RUN-06,
// R-BUD-03, R-MAN-04). The raw output stays in the three logs, which are never
// artifacts.
//
// A member that was not reported or does not apply is absent, never zero. In
// particular PermissionDenials is nil when the host did not report refusals and
// an empty list when it reported that there were none; the two encode
// differently.
type TurnRecord struct {
	SchemaVersion int              `json:"schemaVersion"`
	AttemptID     domain.AttemptID `json:"attemptId"`
	// Turn is the number of the Turn within the Attempt, 1 to 9999.
	Turn int `json:"turn"`
	// Runtime is the name of the adapter that served the Turn.
	Runtime   string           `json:"runtime,omitzero"`
	SessionID domain.SessionID `json:"sessionId,omitzero"`
	Request   TurnRequest      `json:"request"`
	// Outcome is what the host reported, or what the adapter derived when the
	// Turn was stopped.
	Outcome domain.ExecutionOutcome `json:"outcome"`
	// Stop is why the execution was stopped; it is absent when the process
	// ended on its own before any stop.
	Stop domain.StopCause `json:"stop,omitzero"`
	// CancelCause says who cancelled; it is allowed only when Stop is
	// cancelled.
	CancelCause CancelCause `json:"cancelCause,omitzero"`
	// ExitCode is absent when the process was killed by a signal or the status
	// is unknown.
	ExitCode *int `json:"exitCode,omitzero"`
	// Signal is the name of the signal that ended the process, such as SIGKILL.
	Signal string             `json:"signal,omitzero"`
	Stages []domain.StopStage `json:"stages,omitzero"`
	Detail string             `json:"detail,omitzero"`
	// Receipt is what the host reported it applied at the start of the session.
	Receipt domain.LaunchReceipt `json:"receipt,omitzero"`
	// ReceiptMismatches lists the contradictions between the receipt and what
	// the adapter set; at most 64.
	ReceiptMismatches []domain.ReceiptMismatch `json:"receiptMismatches,omitzero"`
	// PermissionDenials lists the calls that the host refused: nil when the
	// host did not report refusals, empty when it reported none.
	PermissionDenials []domain.PermissionDenial `json:"permissionDenials,omitzero"`
	// Models lists the models that served the Turn, when the host reported
	// them.
	Models []string `json:"models,omitzero"`
	// Usage is what the host reported for the Turn.
	Usage domain.Usage `json:"usage,omitzero"`
	// SubagentsSpawned is the number of subagents that the host reported.
	SubagentsSpawned *int `json:"subagentsSpawned,omitzero"`
	// OutputDiscarded is set when the host produced output that was not
	// accepted because the Turn was stopped or failed.
	OutputDiscarded bool `json:"outputDiscarded,omitzero"`
	// PipesHeldOpen is set when descendants that escaped the process group held
	// the output pipes open past the bounded wait.
	PipesHeldOpen bool     `json:"pipesHeldOpen,omitzero"`
	Logs          TurnLogs `json:"logs"`
}

// Validate checks the record. Beyond the shape it requires: the schema version;
// a valid Attempt ID and Turn number (1 to 9999); a runtime of at most 256 bytes;
// a valid request, outcome, stop and cancel cause, where the cancel cause needs
// the stop cancelled; an exit code from 0 to 255; a signal name of the form
// SIG[A-Z0-9]+; at most 8 stages; a detail of at most 4096 bytes; a valid receipt;
// at most 64 receipt mismatches, 1024 refused calls and 64 models of at most 256
// bytes; a valid usage; a count of subagents that is 0 or more; and the three
// logs at the paths of this Attempt and Turn with counts of 0 or more.
func (r TurnRecord) Validate() error {
	if r.SchemaVersion != TurnRecordSchemaVersion {
		return invalid("/schemaVersion", "schema version %d is not supported, want %d", r.SchemaVersion, TurnRecordSchemaVersion)
	}
	if err := r.AttemptID.Validate(); err != nil {
		return invalidCause("/attemptId", err)
	}
	if r.Turn < 1 || r.Turn > maxTurnNumber {
		return invalid("/turn", "turn %d, want 1 to %d", r.Turn, maxTurnNumber)
	}
	if err := checkLimitedText("/runtime", r.Runtime, maxBindingTextBytes); err != nil {
		return err
	}
	if r.SessionID != "" {
		if err := r.SessionID.Validate(); err != nil {
			return invalidCause("/sessionId", err)
		}
	}
	if err := nest("/request", r.Request.Validate()); err != nil {
		return err
	}
	if !r.Outcome.Valid() {
		return invalid("/outcome", "%q is not an execution outcome", string(r.Outcome))
	}
	if r.Stop != "" && !r.Stop.Valid() {
		return invalid("/stop", "%q is not a stop cause", string(r.Stop))
	}
	switch {
	case r.CancelCause != "" && !r.CancelCause.Valid():
		return invalid("/cancelCause", "%q is not a cancel cause", string(r.CancelCause))
	case r.CancelCause != "" && r.Stop != domain.StopCauseCancelled:
		return invalid("/cancelCause", "a cancel cause is allowed only when the stop is %s", domain.StopCauseCancelled)
	}
	if r.ExitCode != nil && (*r.ExitCode < 0 || *r.ExitCode > 255) {
		return invalid("/exitCode", "exit code %d, want 0 to 255", *r.ExitCode)
	}
	if r.Signal != "" && !signalPattern.MatchString(r.Signal) {
		return invalid("/signal", "%q does not match %s", r.Signal, signalPattern)
	}
	if n := len(r.Stages); n > maxTurnStages {
		return invalid("/stages", "%d stages exceed the limit of %d", n, maxTurnStages)
	}
	for i, st := range r.Stages {
		if err := nest(fmt.Sprintf("/stages/%d", i), st.Validate()); err != nil {
			return err
		}
	}
	if err := checkLimitedText("/detail", r.Detail, maxTurnDetailBytes); err != nil {
		return err
	}
	if err := nest("/receipt", r.Receipt.Validate()); err != nil {
		return err
	}
	if n := len(r.ReceiptMismatches); n > maxReceiptMismatches {
		return invalid("/receiptMismatches", "%d mismatches exceed the limit of %d", n, maxReceiptMismatches)
	}
	for i, m := range r.ReceiptMismatches {
		if err := nest(fmt.Sprintf("/receiptMismatches/%d", i), m.Validate()); err != nil {
			return err
		}
	}
	if n := len(r.PermissionDenials); n > maxPermissionDenials {
		return invalid("/permissionDenials", "%d refused calls exceed the limit of %d", n, maxPermissionDenials)
	}
	for i, d := range r.PermissionDenials {
		if err := nest(fmt.Sprintf("/permissionDenials/%d", i), d.Validate()); err != nil {
			return err
		}
	}
	if n := len(r.Models); n > maxTurnModels {
		return invalid("/models", "%d models exceed the limit of %d", n, maxTurnModels)
	}
	for i, m := range r.Models {
		if err := checkLimitedText(fmt.Sprintf("/models/%d", i), m, maxTurnModelBytes); err != nil {
			return err
		}
	}
	if err := nest("/usage", r.Usage.Validate()); err != nil {
		return err
	}
	if r.SubagentsSpawned != nil && *r.SubagentsSpawned < 0 {
		return invalid("/subagentsSpawned", "%d subagents, want 0 or more", *r.SubagentsSpawned)
	}
	for _, l := range []struct {
		pointer string
		record  LogRecord
		name    domain.LogName
	}{
		{"/logs/stdout", r.Logs.Stdout, domain.LogStdout},
		{"/logs/stderr", r.Logs.Stderr, domain.LogStderr},
		{"/logs/events", r.Logs.Events, domain.LogEvents},
	} {
		if want := domain.TurnLogPath(r.AttemptID, r.Turn, l.name); l.record.Path != want {
			return invalid(l.pointer+"/path", "%q, want %q", l.record.Path, want)
		}
		if err := nest(l.pointer, l.record.Validate()); err != nil {
			return err
		}
	}
	return nil
}

// DecodeTurnRecord strictly decodes and validates a Turn record.
func DecodeTurnRecord(data []byte) (TurnRecord, error) {
	return strictjson.Decode[TurnRecord](data)
}
