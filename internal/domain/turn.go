package domain

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/strictjson"
)

// Value types that M1a shares between the completion events, the Turn record
// (package artifact) and the agent contract (package agent). Each follows the
// contract convention of package strictjson, and each validates itself: a
// Validate method returns a *strictjson.Error whose JSON Pointer is relative to
// the value, so that a type that holds the value can place it under its own
// member name.

// Limits of the launch receipt (SPEC §11). A host reports free text, so the
// adapter cuts it to these limits and records that it did (LaunchReceipt.Truncated)
// instead of failing the Attempt.
const (
	// MaxReceiptTextBytes is the longest text member of a receipt, and the
	// longest expected or reported value of a ReceiptMismatch.
	MaxReceiptTextBytes = 4096
	// MaxReceiptListLen is the largest number of entries of a list of a
	// receipt.
	MaxReceiptListLen = 1024
	// MaxReceiptEntryBytes is the longest entry of a list of a receipt, the
	// longest tool name of a refused call and the longest status of a tool
	// server.
	MaxReceiptEntryBytes = 256
)

// checkBounded validates a text: valid UTF-8 of at most limit bytes. The
// pointer locates the member within the value that is being validated.
func checkBounded(pointer, s string, limit int) error {
	switch {
	case !utf8.ValidString(s):
		return invalidField(pointer, "not valid UTF-8")
	case len(s) > limit:
		return invalidField(pointer, "%d bytes exceed the limit of %d", len(s), limit)
	}
	return nil
}

// checkBoundedList validates a list of texts: at most MaxReceiptListLen
// entries, each valid UTF-8 of at most MaxReceiptEntryBytes bytes.
func checkBoundedList(pointer string, list []string) error {
	if len(list) > MaxReceiptListLen {
		return invalidField(pointer, "%d entries exceed the limit of %d", len(list), MaxReceiptListLen)
	}
	for i, s := range list {
		if err := checkBounded(fmt.Sprintf("%s/%d", pointer, i), s, MaxReceiptEntryBytes); err != nil {
			return err
		}
	}
	return nil
}

// nested places the JSON Pointer of the error of a nested value under prefix.
// An error that is not a strictjson error gets the prefix as its pointer.
func nested(prefix string, err error) error {
	if err == nil {
		return nil
	}
	var se *strictjson.Error
	if errors.As(err, &se) {
		return withPointerPrefix(err, prefix)
	}
	return fieldError(prefix, err)
}

// clonePointer returns a pointer to a copy of what p points to, or nil.
func clonePointer[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// ---------------------------------------------------------------------------
// Usage
// ---------------------------------------------------------------------------

// UsageForm says what a usage report covers (SPEC §14.2).
type UsageForm string

// The usage forms.
const (
	// UsageFormTurn: the report covers one Turn.
	UsageFormTurn UsageForm = "turn"
	// UsageFormSessionCumulative: the report is cumulative for the session, so
	// the aggregate of a session is its latest report, never the sum.
	UsageFormSessionCumulative UsageForm = "session_cumulative"
)

var usageForms = []UsageForm{UsageFormTurn, UsageFormSessionCumulative}

// UsageForms returns every usage form in declaration order. The caller may
// modify the returned slice.
func UsageForms() []UsageForm { return slices.Clone(usageForms) }

// Valid reports whether f is a usage form.
func (f UsageForm) Valid() bool { return slices.Contains(usageForms, f) }

// String returns the form.
func (f UsageForm) String() string { return string(f) }

// MarshalText implements encoding.TextMarshaler and refuses an invalid form.
func (f UsageForm) MarshalText() ([]byte, error) { return marshalEnum("usage form", ErrInvalidEnum, f) }

// UnmarshalText implements encoding.TextUnmarshaler and refuses an invalid
// form, including the empty string.
func (f *UsageForm) UnmarshalText(b []byte) error {
	return unmarshalEnum("usage form", ErrInvalidEnum, f, b)
}

// Usage is what the host reported for the use of tokens and money (SPEC §14.2).
// A member is a pointer so that a reported 0 and a value that was not reported
// stay distinct: an unreported member is absent, never 0 (R-BUD-03). Cost is the
// host's API-equivalent estimate, never a subscription charge.
//
// The zero Usage means that nothing was reported. Otherwise at least one value
// is set and Form says whether the values cover one Turn or the session so far.
type Usage struct {
	InputTokens              *int64    `json:"inputTokens,omitzero"`
	OutputTokens             *int64    `json:"outputTokens,omitzero"`
	CacheCreationInputTokens *int64    `json:"cacheCreationInputTokens,omitzero"`
	CacheReadInputTokens     *int64    `json:"cacheReadInputTokens,omitzero"`
	CostUSD                  *float64  `json:"costUsd,omitzero"`
	Form                     UsageForm `json:"form,omitzero"`
}

// IsZero reports whether no member is set: nothing was reported. A Usage with
// only a form is not zero, and does not validate.
func (u Usage) IsZero() bool {
	return u.InputTokens == nil && u.OutputTokens == nil && u.CacheCreationInputTokens == nil &&
		u.CacheReadInputTokens == nil && u.CostUSD == nil && u.Form == ""
}

// hasValue reports whether at least one value member is set.
func (u Usage) hasValue() bool {
	return u.InputTokens != nil || u.OutputTokens != nil || u.CacheCreationInputTokens != nil ||
		u.CacheReadInputTokens != nil || u.CostUSD != nil
}

// Validate accepts the zero value, which means not reported. Otherwise the form
// must be valid, at least one value must be set, every token count must be 0 or
// more, and the cost must be finite, 0 or more and not negative zero.
func (u Usage) Validate() error {
	if u.IsZero() {
		return nil
	}
	switch {
	case u.Form != "" && !u.Form.Valid():
		return invalidField("/form", "%q is not a usage form", string(u.Form))
	case !u.hasValue():
		return invalidField("/form", "the form %s is set, but no value is reported", u.Form)
	case u.Form == "":
		return invalidField("/form", "values are reported without a form")
	}
	for _, c := range []struct {
		pointer string
		value   *int64
	}{
		{"/inputTokens", u.InputTokens},
		{"/outputTokens", u.OutputTokens},
		{"/cacheCreationInputTokens", u.CacheCreationInputTokens},
		{"/cacheReadInputTokens", u.CacheReadInputTokens},
	} {
		if c.value != nil && *c.value < 0 {
			return invalidField(c.pointer, "%d tokens, want 0 or more", *c.value)
		}
	}
	if u.CostUSD != nil {
		switch cost := *u.CostUSD; {
		case math.IsNaN(cost) || math.IsInf(cost, 0):
			return invalidField("/costUsd", "the cost is not finite")
		case cost < 0 || math.Signbit(cost):
			return invalidField("/costUsd", "the cost is %v, want 0 or more", cost)
		}
	}
	return nil
}

// Clone returns a copy of u that shares no pointer target with it.
func (u Usage) Clone() Usage {
	u.InputTokens = clonePointer(u.InputTokens)
	u.OutputTokens = clonePointer(u.OutputTokens)
	u.CacheCreationInputTokens = clonePointer(u.CacheCreationInputTokens)
	u.CacheReadInputTokens = clonePointer(u.CacheReadInputTokens)
	u.CostUSD = clonePointer(u.CostUSD)
	return u
}

// ---------------------------------------------------------------------------
// Customization
// ---------------------------------------------------------------------------

// Customization is the scope of the host's own customization that a role runs
// with (SPEC §14, agents.<role>.hostCustomization).
type Customization string

// The customization scopes.
const (
	// CustomizationInherit: the host loads its usual user and project
	// customization.
	CustomizationInherit Customization = "inherit"
	// CustomizationIsolated: the host runs without that customization.
	CustomizationIsolated Customization = "isolated"
)

var customizations = []Customization{CustomizationInherit, CustomizationIsolated}

// Customizations returns every customization scope in declaration order. The
// caller may modify the returned slice.
func Customizations() []Customization { return slices.Clone(customizations) }

// Valid reports whether c is a customization scope.
func (c Customization) Valid() bool { return slices.Contains(customizations, c) }

// String returns the scope.
func (c Customization) String() string { return string(c) }

// MarshalText implements encoding.TextMarshaler and refuses an invalid scope.
func (c Customization) MarshalText() ([]byte, error) {
	return marshalEnum("customization", ErrInvalidEnum, c)
}

// UnmarshalText implements encoding.TextUnmarshaler and refuses an invalid
// scope, including the empty string.
func (c *Customization) UnmarshalText(b []byte) error {
	return unmarshalEnum("customization", ErrInvalidEnum, c, b)
}

// ---------------------------------------------------------------------------
// Stopping an execution
// ---------------------------------------------------------------------------

// StopCause says why Bellona or the adapter stopped an execution. A process
// that ended on its own before any stop has no stop cause.
type StopCause string

// The stop causes.
const (
	// StopCauseCancelled: the caller cancelled the execution.
	StopCauseCancelled StopCause = "cancelled"
	// StopCauseTurnTimeout: the Turn timeout expired.
	StopCauseTurnTimeout StopCause = "turn_timeout"
	// StopCauseStartupTimeout: the host did not respond within the startup
	// timeout.
	StopCauseStartupTimeout StopCause = "startup_timeout"
	// StopCauseReceiptMismatch: the launch receipt contradicts a value that the
	// adapter set itself.
	StopCauseReceiptMismatch StopCause = "receipt_mismatch"
)

var stopCauses = []StopCause{
	StopCauseCancelled, StopCauseTurnTimeout, StopCauseStartupTimeout, StopCauseReceiptMismatch,
}

// StopCauses returns every stop cause in declaration order. The caller may
// modify the returned slice.
func StopCauses() []StopCause { return slices.Clone(stopCauses) }

// Valid reports whether c is a stop cause.
func (c StopCause) Valid() bool { return slices.Contains(stopCauses, c) }

// String returns the cause.
func (c StopCause) String() string { return string(c) }

// MarshalText implements encoding.TextMarshaler and refuses an invalid cause.
func (c StopCause) MarshalText() ([]byte, error) { return marshalEnum("stop cause", ErrInvalidEnum, c) }

// UnmarshalText implements encoding.TextUnmarshaler and refuses an invalid
// cause, including the empty string.
func (c *StopCause) UnmarshalText(b []byte) error {
	return unmarshalEnum("stop cause", ErrInvalidEnum, c, b)
}

// StopAction is one step of the staged stop of SPEC §11.2.
type StopAction string

// The stop actions.
const (
	// StopActionInterrupt: the graceful interrupt to the leader process.
	StopActionInterrupt StopAction = "interrupt"
	// StopActionTerminate: SIGTERM to the process group.
	StopActionTerminate StopAction = "terminate"
	// StopActionKill: SIGKILL to the process group.
	StopActionKill StopAction = "kill"
	// StopActionCleanup: SIGKILL to what remained of the process group after
	// the leader exited.
	StopActionCleanup StopAction = "cleanup"
)

var stopActions = []StopAction{StopActionInterrupt, StopActionTerminate, StopActionKill, StopActionCleanup}

// StopActions returns every stop action in declaration order. The caller may
// modify the returned slice.
func StopActions() []StopAction { return slices.Clone(stopActions) }

// Valid reports whether a is a stop action.
func (a StopAction) Valid() bool { return slices.Contains(stopActions, a) }

// String returns the action.
func (a StopAction) String() string { return string(a) }

// MarshalText implements encoding.TextMarshaler and refuses an invalid action.
func (a StopAction) MarshalText() ([]byte, error) {
	return marshalEnum("stop action", ErrInvalidEnum, a)
}

// UnmarshalText implements encoding.TextUnmarshaler and refuses an invalid
// action, including the empty string.
func (a *StopAction) UnmarshalText(b []byte) error {
	return unmarshalEnum("stop action", ErrInvalidEnum, a, b)
}

// StopStage records one stop action and when it was taken.
type StopStage struct {
	Action StopAction `json:"action"`
	// At is the time of the action: non-zero and in UTC.
	At time.Time `json:"at"`
}

// Validate checks the action and the time.
func (s StopStage) Validate() error {
	switch {
	case !s.Action.Valid():
		return invalidField("/action", "%q is not a stop action", string(s.Action))
	case s.At.IsZero():
		return invalidField("/at", "the time is not set")
	case s.At.Location() != time.UTC:
		return invalidField("/at", "the time %s is not in UTC", s.At.Format(time.RFC3339Nano))
	}
	return nil
}

// ---------------------------------------------------------------------------
// The launch receipt and the refused calls
// ---------------------------------------------------------------------------

// ToolServer is a tool server that the host reported in its launch receipt.
type ToolServer struct {
	Name   string `json:"name"`
	Status string `json:"status,omitzero"`
}

// Validate checks that the name is not empty and that the texts are valid UTF-8
// of at most MaxReceiptEntryBytes bytes.
func (t ToolServer) Validate() error {
	if t.Name == "" {
		return invalidField("/name", "the name is empty")
	}
	if err := checkBounded("/name", t.Name, MaxReceiptEntryBytes); err != nil {
		return err
	}
	return checkBounded("/status", t.Status, MaxReceiptEntryBytes)
}

// LaunchReceipt holds what the host reported it applied at the start of the
// session (SPEC §11): the configuration that the adapter asked for may be
// ignored by the host without an error, so the receipt is the evidence. It never
// holds a credential, only where the credential came from.
//
// A member that the host did not report is absent. A list that the host
// reported as empty is present and empty, which differs from a list that was not
// reported. SessionID is a plain string: the engine compares it with the session
// it assigned and does not trust it as an identifier.
//
// Texts are valid UTF-8 of at most MaxReceiptTextBytes bytes, and a list has at
// most MaxReceiptListLen entries of at most MaxReceiptEntryBytes bytes. The
// adapter cuts what exceeds the limits and sets Truncated.
type LaunchReceipt struct {
	Model            string       `json:"model,omitzero"`
	WorkingDirectory string       `json:"workingDirectory,omitzero"`
	SessionID        string       `json:"sessionId,omitzero"`
	HostVersion      string       `json:"hostVersion,omitzero"`
	PermissionMode   string       `json:"permissionMode,omitzero"`
	CredentialSource string       `json:"credentialSource,omitzero"`
	Tools            []string     `json:"tools,omitzero"`
	Extensions       []string     `json:"extensions,omitzero"`
	ToolServers      []ToolServer `json:"toolServers,omitzero"`
	SandboxEnabled   *bool        `json:"sandboxEnabled,omitzero"`
	// Truncated is set when the adapter cut a value to the limits above.
	Truncated bool `json:"truncated,omitzero"`
}

// IsZero reports whether the host reported nothing: every text is empty, every
// list is nil and the sandbox state is absent. An empty list that is not nil
// counts as reported, as the JSON encoding does.
func (r LaunchReceipt) IsZero() bool {
	return r.Model == "" && r.WorkingDirectory == "" && r.SessionID == "" && r.HostVersion == "" &&
		r.PermissionMode == "" && r.CredentialSource == "" && r.Tools == nil && r.Extensions == nil &&
		r.ToolServers == nil && r.SandboxEnabled == nil && !r.Truncated
}

// Validate checks the limits of the receipt.
func (r LaunchReceipt) Validate() error {
	for _, c := range []struct{ pointer, value string }{
		{"/model", r.Model},
		{"/workingDirectory", r.WorkingDirectory},
		{"/sessionId", r.SessionID},
		{"/hostVersion", r.HostVersion},
		{"/permissionMode", r.PermissionMode},
		{"/credentialSource", r.CredentialSource},
	} {
		if err := checkBounded(c.pointer, c.value, MaxReceiptTextBytes); err != nil {
			return err
		}
	}
	if err := checkBoundedList("/tools", r.Tools); err != nil {
		return err
	}
	if err := checkBoundedList("/extensions", r.Extensions); err != nil {
		return err
	}
	if len(r.ToolServers) > MaxReceiptListLen {
		return invalidField("/toolServers", "%d entries exceed the limit of %d", len(r.ToolServers), MaxReceiptListLen)
	}
	for i, s := range r.ToolServers {
		if err := nested(fmt.Sprintf("/toolServers/%d", i), s.Validate()); err != nil {
			return err
		}
	}
	return nil
}

// Clone returns a copy of r that shares no slice and no pointer target with it.
// A nil list stays nil and an empty list stays empty.
func (r LaunchReceipt) Clone() LaunchReceipt {
	r.Tools = slices.Clone(r.Tools)
	r.Extensions = slices.Clone(r.Extensions)
	r.ToolServers = slices.Clone(r.ToolServers)
	r.SandboxEnabled = clonePointer(r.SandboxEnabled)
	return r
}

// PermissionDenial records a call that the host refused (SPEC §11). The tool
// input is deliberately not kept here: it can hold confidential content and
// stays only in the raw log (R-CLI-06).
type PermissionDenial struct {
	Tool      string `json:"tool"`
	ToolUseID string `json:"toolUseId,omitzero"`
}

// Validate checks that the tool is not empty and that both texts are valid
// UTF-8 of at most MaxReceiptEntryBytes bytes.
func (d PermissionDenial) Validate() error {
	if d.Tool == "" {
		return invalidField("/tool", "the tool is empty")
	}
	if err := checkBounded("/tool", d.Tool, MaxReceiptEntryBytes); err != nil {
		return err
	}
	return checkBounded("/toolUseId", d.ToolUseID, MaxReceiptEntryBytes)
}

// ReceiptField names a value of the launch receipt that the adapter compares
// with what it set itself.
type ReceiptField string

// The receipt fields.
const (
	ReceiptFieldWorkingDirectory ReceiptField = "workingDirectory"
	ReceiptFieldSessionID        ReceiptField = "sessionId"
	ReceiptFieldTools            ReceiptField = "tools"
	// ReceiptFieldPermissionMode is compared only under scope enforcement,
	// which is post-MVP.
	ReceiptFieldPermissionMode ReceiptField = "permissionMode"
)

var receiptFields = []ReceiptField{
	ReceiptFieldWorkingDirectory, ReceiptFieldSessionID, ReceiptFieldTools, ReceiptFieldPermissionMode,
}

// ReceiptFields returns every receipt field in declaration order. The caller may
// modify the returned slice.
func ReceiptFields() []ReceiptField { return slices.Clone(receiptFields) }

// Valid reports whether f is a receipt field.
func (f ReceiptField) Valid() bool { return slices.Contains(receiptFields, f) }

// String returns the field.
func (f ReceiptField) String() string { return string(f) }

// MarshalText implements encoding.TextMarshaler and refuses an invalid field.
func (f ReceiptField) MarshalText() ([]byte, error) {
	return marshalEnum("receipt field", ErrInvalidEnum, f)
}

// UnmarshalText implements encoding.TextUnmarshaler and refuses an invalid
// field, including the empty string.
func (f *ReceiptField) UnmarshalText(b []byte) error {
	return unmarshalEnum("receipt field", ErrInvalidEnum, f, b)
}

// ReceiptMismatch records one contradiction between the launch receipt and a
// value that the adapter set itself (SPEC §11): what was expected and what the
// host reported. Both texts are valid UTF-8 of at most MaxReceiptTextBytes
// bytes.
type ReceiptMismatch struct {
	Field    ReceiptField `json:"field"`
	Expected string       `json:"expected"`
	Reported string       `json:"reported"`
}

// Validate checks the field and the texts.
func (m ReceiptMismatch) Validate() error {
	if !m.Field.Valid() {
		return invalidField("/field", "%q is not a receipt field", string(m.Field))
	}
	if err := checkBounded("/expected", m.Expected, MaxReceiptTextBytes); err != nil {
		return err
	}
	return checkBounded("/reported", m.Reported, MaxReceiptTextBytes)
}
