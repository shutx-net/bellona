package artifact

import (
	json "encoding/json/v2"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

type decodeCase struct {
	name    string
	input   string
	want    error // nil means the input must decode
	pointer string
}

func checkError(t *testing.T, err, want error, pointer string) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
	var se *strictjson.Error
	if !errors.As(err, &se) {
		t.Fatalf("error %T is not a *strictjson.Error", err)
	}
	if se.Pointer != pointer {
		t.Errorf("pointer = %q, want %q (%v)", se.Pointer, pointer, err)
	}
}

const validTask = `{"schemaVersion":1,"request":"Add a flag"}`

func TestDecodeTask(t *testing.T) {
	tests := []decodeCase{
		{"valid", validTask, nil, ""},
		{"valid with whitespace", " \n" + validTask + "\n", nil, ""},
		{"empty input", ``, strictjson.ErrInvalidJSON, ""},
		{"invalid JSON", `{"schemaVersion":1,`, strictjson.ErrInvalidJSON, "/schemaVersion"},
		{"not an object", `[]`, strictjson.ErrInvalidValue, ""},
		{"invalid UTF-8", "{\"schemaVersion\":1,\"request\":\"a\xffb\"}", strictjson.ErrInvalidJSON, "/request"},
		{"trailing value", validTask + validTask, strictjson.ErrTrailingData, ""},
		{"trailing garbage", validTask + `x`, strictjson.ErrTrailingData, ""},
		{"duplicate key", `{"schemaVersion":1,"request":"a","request":"b"}`, strictjson.ErrDuplicateMember, "/request"},
		{"unknown field", `{"schemaVersion":1,"request":"a","extra":true}`, strictjson.ErrUnknownMember, "/extra"},
		{"wrong case field", `{"schemaVersion":1,"Request":"a"}`, strictjson.ErrUnknownMember, "/Request"},
		{"missing schemaVersion", `{"request":"a"}`, strictjson.ErrMissingMember, "/schemaVersion"},
		{"missing request", `{"schemaVersion":1}`, strictjson.ErrMissingMember, "/request"},
		{"null schemaVersion", `{"schemaVersion":null,"request":"a"}`, strictjson.ErrNull, "/schemaVersion"},
		{"null request", `{"schemaVersion":1,"request":null}`, strictjson.ErrNull, "/request"},
		{"null document", `null`, strictjson.ErrNull, ""},
		{"wrong type schemaVersion", `{"schemaVersion":"1","request":"a"}`, strictjson.ErrInvalidValue, "/schemaVersion"},
		{"wrong type request", `{"schemaVersion":1,"request":1}`, strictjson.ErrInvalidValue, "/request"},
		{"unsupported schemaVersion", `{"schemaVersion":2,"request":"a"}`, strictjson.ErrInvalidValue, "/schemaVersion"},
		{"zero schemaVersion", `{"schemaVersion":0,"request":"a"}`, strictjson.ErrInvalidValue, "/schemaVersion"},
		{"empty request", `{"schemaVersion":1,"request":""}`, strictjson.ErrInvalidValue, "/request"},
		{"blank request", `{"schemaVersion":1,"request":" \t\n"}`, strictjson.ErrInvalidValue, "/request"},
		{"oversize request", `{"schemaVersion":1,"request":"` + strings.Repeat("a", MaxRequestBytes+1) + `"}`, strictjson.ErrInvalidValue, "/request"},
		{"request at the limit", `{"schemaVersion":1,"request":"` + strings.Repeat("a", MaxRequestBytes) + `"}`, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodeTask([]byte(tt.input))
			if tt.want == nil {
				if err != nil {
					t.Fatalf("DecodeTask error = %v", err)
				}
				return
			}
			checkError(t, err, tt.want, tt.pointer)
			if got != (Task{}) {
				t.Errorf("DecodeTask returned a non-zero value on error: %+v", got)
			}
		})
	}
}

func TestTaskKeepsTheRequestVerbatim(t *testing.T) {
	got, err := DecodeTask([]byte(`{"schemaVersion":1,"request":"  two\n  lines äあ  "}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Request != "  two\n  lines äあ  " {
		t.Errorf("Request = %q", got.Request)
	}
	if err := (Task{SchemaVersion: 1, Request: "ok"}).Validate(); err != nil {
		t.Errorf("Validate = %v", err)
	}
	if err := (Task{SchemaVersion: 1, Request: "a\xff"}).Validate(); !errors.Is(err, strictjson.ErrInvalidValue) {
		t.Errorf("Validate accepted invalid UTF-8: %v", err)
	}
	data, err := strictjson.Encode(got)
	if err != nil {
		t.Fatal(err)
	}
	again, err := DecodeTask(data)
	if err != nil || again != got {
		t.Errorf("round trip = %+v, %v", again, err)
	}
}

const validResult = `{"schemaVersion":1,"status":"implemented","summary":"Added middleware",` +
	`"reportedChangedFiles":["internal/auth/middleware.go","internal/auth/middleware_test.go"],"issues":[]}`

func TestDecodeImplementationResult(t *testing.T) {
	long := strings.Repeat("x", MaxTextBytes+1)
	atLimit := strings.Repeat("x", MaxTextBytes)
	result := func(status, summary, files, issues string) string {
		return `{"schemaVersion":1,"status":` + status + `,"summary":` + summary + `,"reportedChangedFiles":` + files + `,"issues":` + issues + `}`
	}
	tests := []decodeCase{
		{"valid", validResult, nil, ""},
		{"valid with issues", result(`"failed"`, `"Tests fail"`, `[]`, `["TestA fails","TestB fails"]`), nil, ""},
		{"valid needs_replan", result(`"needs_replan"`, `"s"`, `[]`, `["scope too small"]`), nil, ""},
		{"valid blocked", result(`"blocked"`, `"s"`, `[]`, `[]`), nil, ""},
		{"dot files are repository paths", result(`"implemented"`, `"s"`, `[".gitignore",".github/workflows/ci.yml"]`, `[]`), nil, ""},
		{"summary at the limit", result(`"implemented"`, `"`+atLimit+`"`, `[]`, `[]`), nil, ""},
		{"empty input", ``, strictjson.ErrInvalidJSON, ""},
		{"invalid JSON", `{"schemaVersion":1,"status":`, strictjson.ErrInvalidJSON, "/status"},
		{"not JSON", `implemented`, strictjson.ErrInvalidJSON, ""},
		{"trailing value", validResult + `{}`, strictjson.ErrTrailingData, ""},
		{"trailing garbage", validResult + `]`, strictjson.ErrTrailingData, ""},
		{"duplicate key", strings.Replace(validResult, `"issues":[]`, `"issues":[],"issues":[]`, 1), strictjson.ErrDuplicateMember, "/issues"},
		{"duplicate status", strings.Replace(validResult, `"status":"implemented"`, `"status":"implemented","status":"failed"`, 1), strictjson.ErrDuplicateMember, "/status"},
		{"unknown field", strings.Replace(validResult, `"issues":[]`, `"issues":[],"confidence":0.9`, 1), strictjson.ErrUnknownMember, "/confidence"},
		{"engine-assigned field", strings.Replace(validResult, `"status"`, `"attemptId":"attempt-1","status"`, 1), strictjson.ErrUnknownMember, "/attemptId"},
		{"missing schemaVersion", `{"status":"implemented","summary":"s","reportedChangedFiles":[],"issues":[]}`, strictjson.ErrMissingMember, "/schemaVersion"},
		{"missing status", `{"schemaVersion":1,"summary":"s","reportedChangedFiles":[],"issues":[]}`, strictjson.ErrMissingMember, "/status"},
		{"missing summary", `{"schemaVersion":1,"status":"implemented","reportedChangedFiles":[],"issues":[]}`, strictjson.ErrMissingMember, "/summary"},
		{"missing reportedChangedFiles", `{"schemaVersion":1,"status":"implemented","summary":"s","issues":[]}`, strictjson.ErrMissingMember, "/reportedChangedFiles"},
		{"missing issues", `{"schemaVersion":1,"status":"implemented","summary":"s","reportedChangedFiles":[]}`, strictjson.ErrMissingMember, "/issues"},
		{"null schemaVersion", `{"schemaVersion":null,"status":"implemented","summary":"s","reportedChangedFiles":[],"issues":[]}`, strictjson.ErrNull, "/schemaVersion"},
		{"null status", result(`null`, `"s"`, `[]`, `[]`), strictjson.ErrNull, "/status"},
		{"null summary", result(`"implemented"`, `null`, `[]`, `[]`), strictjson.ErrNull, "/summary"},
		{"null reportedChangedFiles", result(`"implemented"`, `"s"`, `null`, `[]`), strictjson.ErrNull, "/reportedChangedFiles"},
		{"null issues", result(`"implemented"`, `"s"`, `[]`, `null`), strictjson.ErrNull, "/issues"},
		{"null file element", result(`"implemented"`, `"s"`, `["a.go",null]`, `[]`), strictjson.ErrNull, "/reportedChangedFiles/1"},
		{"null issue element", result(`"implemented"`, `"s"`, `[]`, `[null]`), strictjson.ErrNull, "/issues/0"},
		{"unknown status", result(`"done"`, `"s"`, `[]`, `[]`), strictjson.ErrInvalidValue, "/status"},
		{"empty status", result(`""`, `"s"`, `[]`, `[]`), strictjson.ErrInvalidValue, "/status"},
		{"status case", result(`"Implemented"`, `"s"`, `[]`, `[]`), strictjson.ErrInvalidValue, "/status"},
		{"needs_user_input is not a result", result(`"needs_user_input"`, `"s"`, `[]`, `[]`), strictjson.ErrInvalidValue, "/status"},
		{"wrong type status", result(`1`, `"s"`, `[]`, `[]`), strictjson.ErrInvalidValue, "/status"},
		{"wrong type summary", result(`"implemented"`, `5`, `[]`, `[]`), strictjson.ErrInvalidValue, "/summary"},
		{"wrong type files", result(`"implemented"`, `"s"`, `"a.go"`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles"},
		{"wrong type file", result(`"implemented"`, `"s"`, `[1]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/0"},
		{"wrong schemaVersion", strings.Replace(validResult, `"schemaVersion":1`, `"schemaVersion":2`, 1), strictjson.ErrInvalidValue, "/schemaVersion"},
		{"zero schemaVersion", strings.Replace(validResult, `"schemaVersion":1`, `"schemaVersion":0`, 1), strictjson.ErrInvalidValue, "/schemaVersion"},
		{"empty summary", result(`"implemented"`, `""`, `[]`, `[]`), strictjson.ErrInvalidValue, "/summary"},
		{"blank summary", result(`"implemented"`, `"  \n"`, `[]`, `[]`), strictjson.ErrInvalidValue, "/summary"},
		{"oversize summary", result(`"implemented"`, `"`+long+`"`, `[]`, `[]`), strictjson.ErrInvalidValue, "/summary"},
		{"absolute file", result(`"implemented"`, `"s"`, `["/etc/passwd"]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/0"},
		{"dot-dot file", result(`"implemented"`, `"s"`, `["a.go","../secrets.txt"]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/1"},
		{"embedded dot-dot file", result(`"implemented"`, `"s"`, `["a/../b.go"]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/0"},
		{"dot file", result(`"implemented"`, `"s"`, `["./a.go"]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/0"},
		{"empty segment file", result(`"implemented"`, `"s"`, `["a//b.go"]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/0"},
		{"empty file", result(`"implemented"`, `"s"`, `[""]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/0"},
		{"directory-like file", result(`"implemented"`, `"s"`, `["pkg/"]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/0"},
		{"backslash file", result(`"implemented"`, `"s"`, `["pkg\\a.go"]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/0"},
		{"NUL file", result(`"implemented"`, `"s"`, `["a\u0000.go"]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/0"},
		{"duplicate file", result(`"implemented"`, `"s"`, `["a.go","b.go","a.go"]`, `[]`), strictjson.ErrInvalidValue, "/reportedChangedFiles/2"},
		{"empty issue", result(`"failed"`, `"s"`, `[]`, `["ok",""]`), strictjson.ErrInvalidValue, "/issues/1"},
		{"blank issue", result(`"failed"`, `"s"`, `[]`, `[" "]`), strictjson.ErrInvalidValue, "/issues/0"},
		{"oversize issue", result(`"failed"`, `"s"`, `[]`, `["`+long+`"]`), strictjson.ErrInvalidValue, "/issues/0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodeImplementationResult([]byte(tt.input))
			if tt.want == nil {
				if err != nil {
					t.Fatalf("DecodeImplementationResult error = %v", err)
				}
				return
			}
			checkError(t, err, tt.want, tt.pointer)
			if !reflect.DeepEqual(got, ImplementationResult{}) {
				t.Errorf("DecodeImplementationResult returned a non-zero value on error: %+v", got)
			}
		})
	}
}

func TestImplementationResultValue(t *testing.T) {
	got, err := DecodeImplementationResult([]byte(validResult))
	if err != nil {
		t.Fatal(err)
	}
	want := ImplementationResult{
		SchemaVersion:        1,
		Status:               StatusImplemented,
		Summary:              "Added middleware",
		ReportedChangedFiles: []string{"internal/auth/middleware.go", "internal/auth/middleware_test.go"},
		Issues:               []string{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	data, err := strictjson.EncodeIndent(got)
	if err != nil {
		t.Fatal(err)
	}
	again, err := DecodeImplementationResult(data)
	if err != nil || !reflect.DeepEqual(again, got) {
		t.Fatalf("round trip = %+v, %v", again, err)
	}
	// A programmatic value with nil lists encodes as empty arrays.
	nilLists := ImplementationResult{SchemaVersion: 1, Status: StatusBlocked, Summary: "s"}
	if err := nilLists.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	data, err = strictjson.Encode(nilLists)
	if err != nil || !strings.Contains(string(data), `"reportedChangedFiles":[],"issues":[]`) {
		t.Fatalf("Encode = %s, %v", data, err)
	}
	if _, err := DecodeImplementationResult(data); err != nil {
		t.Fatalf("Decode(Encode(nil lists)) = %v", err)
	}
}

func TestResultStatus(t *testing.T) {
	for _, s := range []ResultStatus{StatusImplemented, StatusNeedsReplan, StatusBlocked, StatusFailed} {
		var got ResultStatus
		b, err := s.MarshalText()
		if err != nil || got.UnmarshalText(b) != nil || got != s || !s.Valid() {
			t.Errorf("status %q: %q %v", s, got, err)
		}
	}
	for _, bad := range []string{"", "done", "Implemented", "implemented "} {
		var s ResultStatus
		if err := s.UnmarshalText([]byte(bad)); !errors.Is(err, ErrInvalidStatus) {
			t.Errorf("UnmarshalText(%q) = %v", bad, err)
		}
		if _, err := ResultStatus(bad).MarshalText(); err == nil {
			t.Errorf("MarshalText(%q) succeeded", bad)
		}
	}
	if StatusImplemented != "implemented" || StatusNeedsReplan != "needs_replan" || StatusBlocked != "blocked" || StatusFailed != "failed" {
		t.Error("status constants")
	}
}

func TestContractTypes(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeFor[Task](), reflect.TypeFor[ImplementationResult]()} {
		if err := strictjson.CheckContractType(typ); err != nil {
			t.Errorf("CheckContractType(%s) = %v", typ, err)
		}
	}
}

// ---------------------------------------------------------------------------
// M1a: the Attempt binding
// ---------------------------------------------------------------------------

const (
	testAttempt domain.AttemptID = "attempt-0123456789abcdef"
	testSession domain.SessionID = "0b0f1f0e-1d2c-4b3a-8f4e-5d6c7b8a9f01"
)

func ptr[T any](v T) *T { return &v }

func validBinding() AttemptBinding {
	return AttemptBinding{
		SchemaVersion: AttemptBindingSchemaVersion,
		AttemptID:     testAttempt,
		Role:          domain.RoleImplementer,
		PlanRevision:  2,
		PhaseID:       "phase-01",
		SessionID:     testSession,
		Runtime:       "claude-code",
		Model:         "sonnet",
		Effort:        "high",
		Workspace:     "/tmp/work/repo",
		BaseCommit:    testCommit,
	}
}

func TestAttemptBindingFollowsTheContractConvention(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeFor[AttemptBinding](), reflect.TypeFor[TurnRecord]()} {
		if err := strictjson.CheckContractType(typ); err != nil {
			t.Errorf("CheckContractType(%s) = %v", typ, err)
		}
	}
}

func TestAttemptBindingRoundTrip(t *testing.T) {
	full := validBinding()
	minimal := AttemptBinding{SchemaVersion: AttemptBindingSchemaVersion, AttemptID: testAttempt, Role: domain.RolePlanner, BaseCommit: testCommit}
	for name, b := range map[string]AttemptBinding{"full": full, "minimal": minimal} {
		data, err := strictjson.EncodeIndent(b)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := DecodeAttemptBinding(data)
		if err != nil || got != b {
			t.Errorf("%s: round trip = %+v, %v, want %+v", name, got, err, b)
		}
		again, err := strictjson.EncodeIndent(got)
		if err != nil || string(again) != string(data) {
			t.Errorf("%s: re-encoding differs:\n%s\n%s", name, again, data)
		}
	}
	// An unset member is absent from the document, never null and never zero.
	data, err := strictjson.Encode(minimal)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"planner","baseCommit":"` + string(testCommit) + `"}`; string(data) != want {
		t.Errorf("the minimal binding is encoded as %s, want %s", data, want)
	}
	data, err = strictjson.Encode(full)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"implementer","planRevision":2,` +
		`"phaseId":"phase-01","sessionId":"0b0f1f0e-1d2c-4b3a-8f4e-5d6c7b8a9f01","runtime":"claude-code",` +
		`"model":"sonnet","effort":"high","workspace":"/tmp/work/repo","baseCommit":"` + string(testCommit) + `"}`
	if string(data) != want {
		t.Errorf("the full binding is encoded as %s, want %s", data, want)
	}
}

func TestAttemptBindingDecodeRejects(t *testing.T) {
	const (
		base = `"baseCommit":"0123456789abcdef0123456789abcdef01234567"`
		head = `"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"planner",` + base
	)
	tests := []decodeCase{
		{"minimal", `{` + head + `}`, nil, ""},
		{"an unknown member", `{` + head + `,"subject":{}}`, strictjson.ErrUnknownMember, "/subject"},
		{"a missing baseCommit", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"planner"}`, strictjson.ErrMissingMember, "/baseCommit"},
		{"a null baseCommit", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"planner","baseCommit":null}`, strictjson.ErrNull, "/baseCommit"},
		{"an empty baseCommit", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"planner","baseCommit":""}`, strictjson.ErrInvalidValue, "/baseCommit"},
		{"a baseCommit that is not a commit", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"planner","baseCommit":"main"}`, strictjson.ErrInvalidValue, "/baseCommit"},
		{"an abbreviated baseCommit", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"planner","baseCommit":"0123456"}`, strictjson.ErrInvalidValue, "/baseCommit"},
		{"an upper case baseCommit", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"planner","baseCommit":"0123456789ABCDEF0123456789ABCDEF01234567"}`, strictjson.ErrInvalidValue, "/baseCommit"},
		{"a baseCommit of 64 digits", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"planner","baseCommit":"` + strings.Repeat("ab", 32) + `"}`, nil, ""},
		{"schema version 1 with a baseCommit", `{"schemaVersion":1,"attemptId":"attempt-0123456789abcdef","role":"planner",` + base + `}`, strictjson.ErrInvalidValue, "/schemaVersion"},
		{"a binding of schema version 1", `{"schemaVersion":1,"attemptId":"attempt-0123456789abcdef","role":"planner"}`, strictjson.ErrMissingMember, "/baseCommit"},
		{"a member of another case", `{` + head + `,"Model":"m"}`, strictjson.ErrUnknownMember, "/Model"},
		{"a missing schemaVersion", `{"attemptId":"attempt-0123456789abcdef","role":"planner",` + base + `}`, strictjson.ErrMissingMember, "/schemaVersion"},
		{"a missing attemptId", `{"schemaVersion":2,"role":"planner",` + base + `}`, strictjson.ErrMissingMember, "/attemptId"},
		{"a missing role", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef",` + base + `}`, strictjson.ErrMissingMember, "/role"},
		{"a null role", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":null,` + base + `}`, strictjson.ErrNull, "/role"},
		{"a null optional member", `{` + head + `,"model":null}`, strictjson.ErrNull, "/model"},
		{"a null phaseId", `{` + head + `,"phaseId":null}`, strictjson.ErrNull, "/phaseId"},
		{"a duplicate member", `{` + head + `,"model":"a","model":"b"}`, strictjson.ErrDuplicateMember, "/model"},
		{"a wrong type", `{` + head + `,"planRevision":"1"}`, strictjson.ErrInvalidValue, "/planRevision"},
		{"another schemaVersion", `{"schemaVersion":3,"attemptId":"attempt-0123456789abcdef","role":"planner",` + base + `}`, strictjson.ErrInvalidValue, "/schemaVersion"},
		{"an invalid attempt ID", `{"schemaVersion":2,"attemptId":"attempt-1","role":"planner",` + base + `}`, strictjson.ErrInvalidValue, "/attemptId"},
		{"an unknown role", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"judge",` + base + `}`, strictjson.ErrInvalidValue, "/role"},
		{"a negative revision", `{` + head + `,"planRevision":-1}`, strictjson.ErrInvalidValue, "/planRevision"},
		{"an implementer without a phase", `{"schemaVersion":2,"attemptId":"attempt-0123456789abcdef","role":"implementer",` + base + `}`, strictjson.ErrInvalidValue, ""},
		{"a planner with a phase", `{` + head + `,"phaseId":"phase-01"}`, strictjson.ErrInvalidValue, "/phaseId"},
		{"a relative workspace", `{` + head + `,"workspace":"repo"}`, strictjson.ErrInvalidValue, "/workspace"},
		{"an empty workspace", `{` + head + `,"workspace":""}`, nil, ""},
		{"invalid UTF-8", "{" + head + `,"model":"a` + "\xff" + `b"}`, strictjson.ErrInvalidJSON, "/model"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodeAttemptBinding([]byte(tt.input))
			if tt.want == nil {
				if err != nil {
					t.Fatalf("DecodeAttemptBinding: %v", err)
				}
				return
			}
			checkError(t, err, tt.want, tt.pointer)
			if got != (AttemptBinding{}) {
				t.Errorf("DecodeAttemptBinding returned a non-zero value on error: %+v", got)
			}
		})
	}
	if err := (AttemptBinding{}).Validate(); err == nil {
		t.Error("the zero binding validates")
	}
}

// rootPointer stands for the empty JSON Pointer in a table whose empty pointer
// means that no error is expected.
const rootPointer = "<root>"

func TestAttemptBindingValidateRules(t *testing.T) {
	text := func(n int) string { return strings.Repeat("a", n) }
	tests := []struct {
		name   string
		mutate func(b *AttemptBinding)
		ptr    string // empty when the binding must be valid, rootPointer for an error that names no member
		is     error
	}{
		{"the valid binding", func(b *AttemptBinding) {}, "", nil},
		{"schema version 1", func(b *AttemptBinding) { b.SchemaVersion = 1 }, "/schemaVersion", nil},
		{"a newer schema version", func(b *AttemptBinding) { b.SchemaVersion = AttemptBindingSchemaVersion + 1 }, "/schemaVersion", nil},
		{"schema version 0", func(b *AttemptBinding) { b.SchemaVersion = 0 }, "/schemaVersion", nil},
		{"an invalid attempt ID", func(b *AttemptBinding) { b.AttemptID = "a1" }, "/attemptId", domain.ErrInvalidID},
		{"no attempt ID", func(b *AttemptBinding) { b.AttemptID = "" }, "/attemptId", domain.ErrInvalidID},
		{"an unknown role", func(b *AttemptBinding) { b.Role = "judge" }, "/role", domain.ErrInvalidRole},
		{"a negative revision", func(b *AttemptBinding) { b.PlanRevision = -1 }, "/planRevision", nil},
		{"an invalid phase ID", func(b *AttemptBinding) { b.PhaseID = "a b" }, "/phaseId", domain.ErrInvalidID},
		{"an invalid session ID", func(b *AttemptBinding) { b.SessionID = "-x" }, "/sessionId", domain.ErrInvalidID},
		{"an implementer without a phase", func(b *AttemptBinding) { b.PhaseID = "" }, rootPointer, nil},
		{"an implementer without a revision", func(b *AttemptBinding) { b.PlanRevision = 0 }, rootPointer, nil},
		{"an evaluator with a phase only", func(b *AttemptBinding) { b.Role = domain.RoleEvaluator; b.PlanRevision = 0 }, rootPointer, nil},
		{"an evaluator with a revision only", func(b *AttemptBinding) { b.Role = domain.RoleEvaluator; b.PhaseID = "" }, rootPointer, nil},
		{"a phase review", func(b *AttemptBinding) { b.Role = domain.RoleEvaluator }, "", nil},
		{"the final evaluation", func(b *AttemptBinding) { b.Role = domain.RoleEvaluator; b.PlanRevision = 0; b.PhaseID = "" }, "", nil},
		{"a planner with a phase", func(b *AttemptBinding) { b.Role = domain.RolePlanner }, "/phaseId", nil},
		{"a coordinator with a phase", func(b *AttemptBinding) { b.Role = domain.RoleCoordinator }, "/phaseId", nil},
		{"a planner with a revision", func(b *AttemptBinding) { b.Role = domain.RolePlanner; b.PhaseID = "" }, "", nil},
		{"a runtime at the limit", func(b *AttemptBinding) { b.Runtime = text(256) }, "", nil},
		{"a runtime over the limit", func(b *AttemptBinding) { b.Runtime = text(257) }, "/runtime", nil},
		{"a model at the limit", func(b *AttemptBinding) { b.Model = text(256) }, "", nil},
		{"a model over the limit", func(b *AttemptBinding) { b.Model = text(257) }, "/model", nil},
		{"an effort at the limit", func(b *AttemptBinding) { b.Effort = text(256) }, "", nil},
		{"an effort over the limit", func(b *AttemptBinding) { b.Effort = text(257) }, "/effort", nil},
		{"invalid UTF-8 in the model", func(b *AttemptBinding) { b.Model = "a\xffb" }, "/model", nil},
		{"invalid UTF-8 in the effort", func(b *AttemptBinding) { b.Effort = "a\xffb" }, "/effort", nil},
		{"a NUL byte in the model", func(b *AttemptBinding) { b.Model = "opus\x00" }, "/model", nil},
		{"a NUL byte in the effort", func(b *AttemptBinding) { b.Effort = "high\x00" }, "/effort", nil},
		{"a workspace at the limit", func(b *AttemptBinding) { b.Workspace = "/" + text(4095) }, "", nil},
		{"a workspace over the limit", func(b *AttemptBinding) { b.Workspace = "/" + text(4096) }, "/workspace", nil},
		{"a relative workspace", func(b *AttemptBinding) { b.Workspace = "work/repo" }, "/workspace", nil},
		{"a workspace with a dot-dot", func(b *AttemptBinding) { b.Workspace = "/work/../repo" }, "/workspace", nil},
		{"a workspace with a trailing slash", func(b *AttemptBinding) { b.Workspace = "/work/repo/" }, "/workspace", nil},
		{"a workspace with a double slash", func(b *AttemptBinding) { b.Workspace = "/work//repo" }, "/workspace", nil},
		{"the root as the workspace", func(b *AttemptBinding) { b.Workspace = "/" }, "", nil},
		{"no base commit", func(b *AttemptBinding) { b.BaseCommit = "" }, "/baseCommit", domain.ErrInvalidID},
		{"a base commit that is not hex", func(b *AttemptBinding) { b.BaseCommit = "main" }, "/baseCommit", domain.ErrInvalidID},
		{"an abbreviated base commit", func(b *AttemptBinding) { b.BaseCommit = testCommit[:7] }, "/baseCommit", domain.ErrInvalidID},
		{"an upper case base commit", func(b *AttemptBinding) { b.BaseCommit = domain.CommitID(strings.ToUpper(string(testCommit))) }, "/baseCommit", domain.ErrInvalidID},
		{"a base commit of 64 digits", func(b *AttemptBinding) { b.BaseCommit = domain.CommitID(strings.Repeat("0f", 32)) }, "", nil},
		{"no optional member", func(b *AttemptBinding) {
			b.SessionID, b.Runtime, b.Model, b.Effort, b.Workspace = "", "", "", "", ""
		}, "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := validBinding()
			tt.mutate(&b)
			err := b.Validate()
			if tt.ptr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate accepted %+v", b)
			}
			want := tt.ptr
			if want == rootPointer {
				want = ""
			}
			checkError(t, err, strictjson.ErrInvalidValue, want)
			if tt.is != nil && !errors.Is(err, tt.is) {
				t.Errorf("error %v does not match %v", err, tt.is)
			}
		})
	}
}

// TestAttemptBindingMatchesTheRulesOfAttemptScheduled keeps the rules for the
// Phase and the revision of the binding the same as those of the event that
// persists it. The two are written apart because artifact does not call into the
// payload types; this test is what keeps them from drifting.
func TestAttemptBindingMatchesTheRulesOfAttemptScheduled(t *testing.T) {
	data := []byte("{}")
	bindingRef, err := domain.NewArtifactRef(domain.AttemptBindingPath(testAttempt), data)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range append(domain.Roles(), "judge") {
		for _, revision := range []int{-1, 0, 1} {
			for _, phase := range []domain.PhaseID{"", "phase-01", "a b"} {
				binding := AttemptBinding{SchemaVersion: AttemptBindingSchemaVersion, AttemptID: testAttempt, Role: role, PlanRevision: revision, PhaseID: phase, BaseCommit: testCommit}
				event := domain.AttemptScheduled{AttemptID: testAttempt, Role: role, Revision: revision, PhaseID: phase, BaseCommit: testCommit, Binding: bindingRef}
				if got, want := binding.Validate() == nil, event.Validate() == nil; got != want {
					t.Errorf("role %q, revision %d, phase %q: the binding is valid=%v, the event is valid=%v", role, revision, phase, got, want)
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// M1a: the Turn record
// ---------------------------------------------------------------------------

var turnTime = time.Date(2026, 11, 28, 1, 2, 3, 456789, time.UTC)

func logsOf(id domain.AttemptID, turn int) TurnLogs {
	return TurnLogs{
		Stdout: LogRecord{Path: domain.TurnLogPath(id, turn, domain.LogStdout), Bytes: 1200, Dropped: 0},
		Stderr: LogRecord{Path: domain.TurnLogPath(id, turn, domain.LogStderr), Bytes: 0, Dropped: 0},
		Events: LogRecord{Path: domain.TurnLogPath(id, turn, domain.LogEvents), Bytes: 800, Dropped: 12},
	}
}

// validTurnRecord is a record in which every member is set.
func validTurnRecord() TurnRecord {
	return TurnRecord{
		SchemaVersion: TurnRecordSchemaVersion,
		AttemptID:     testAttempt,
		Turn:          1,
		Runtime:       "claude-code",
		SessionID:     testSession,
		Request: TurnRequest{
			Model:                  "sonnet",
			Effort:                 "high",
			Workspace:              "/tmp/work/repo",
			Customization:          domain.CustomizationIsolated,
			Environment:            []string{"HOME", "LANG", "PATH"},
			DelegationToolsRemoved: []string{"Task", "Workflow"},
			Caps: []CapRecord{
				{Limit: domain.LimitMaxAgentSteps, Value: "50", Applied: true},
				{Limit: domain.LimitMaxTurnCostUSD, Value: "1.5", Applied: false},
			},
			TurnTimeout:    "1h0m0s",
			StartupTimeout: "2m0s",
			GracePeriod:    "10s",
		},
		Outcome:     domain.OutcomeInterrupted,
		Stop:        domain.StopCauseCancelled,
		CancelCause: CancelCauseRequested,
		Signal:      "SIGKILL",
		Stages: []domain.StopStage{
			{Action: domain.StopActionInterrupt, At: turnTime},
			{Action: domain.StopActionTerminate, At: turnTime.Add(10 * time.Second)},
			{Action: domain.StopActionKill, At: turnTime.Add(20 * time.Second)},
		},
		Detail: "cancelled by the caller",
		Receipt: domain.LaunchReceipt{
			Model: "sonnet", WorkingDirectory: "/tmp/work/repo", SessionID: string(testSession), HostVersion: "2.1.332",
			PermissionMode: "default", CredentialSource: "subscription", Tools: []string{"Read", "Bash"}, Extensions: []string{},
			ToolServers: []domain.ToolServer{{Name: "srv", Status: "connected"}}, SandboxEnabled: ptr(false),
		},
		ReceiptMismatches: []domain.ReceiptMismatch{{Field: domain.ReceiptFieldTools, Expected: "no Task tool", Reported: "Task is listed"}},
		PermissionDenials: []domain.PermissionDenial{{Tool: "Bash", ToolUseID: "toolu_01"}},
		Models:            []string{"claude-sonnet-4-5"},
		Usage: domain.Usage{
			InputTokens: ptr(int64(10)), OutputTokens: ptr(int64(20)), CacheReadInputTokens: ptr(int64(0)),
			CostUSD: ptr(0.25), Form: domain.UsageFormSessionCumulative,
		},
		SubagentsSpawned: ptr(0),
		OutputDiscarded:  true,
		PipesHeldOpen:    true,
		Logs:             logsOf(testAttempt, 1),
	}
}

// minimalTurnRecord has only the required members.
func minimalTurnRecord() TurnRecord {
	return TurnRecord{
		SchemaVersion: TurnRecordSchemaVersion,
		AttemptID:     testAttempt,
		Turn:          3,
		Request:       TurnRequest{Environment: []string{}},
		Outcome:       domain.OutcomeCompleted,
		Logs:          logsOf(testAttempt, 3),
	}
}

func TestTurnRecordTypesFollowTheContractConvention(t *testing.T) {
	for _, typ := range []reflect.Type{
		reflect.TypeFor[TurnRecord](), reflect.TypeFor[TurnRequest](), reflect.TypeFor[CapRecord](),
		reflect.TypeFor[TurnLogs](), reflect.TypeFor[LogRecord](),
	} {
		if err := strictjson.CheckContractType(typ); err != nil {
			t.Errorf("CheckContractType(%s) = %v", typ, err)
		}
	}
}

func TestTurnRecordRoundTrip(t *testing.T) {
	for name, rec := range map[string]TurnRecord{"full": validTurnRecord(), "minimal": minimalTurnRecord()} {
		if err := rec.Validate(); err != nil {
			t.Fatalf("%s: Validate: %v", name, err)
		}
		data, err := strictjson.EncodeIndent(rec)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := DecodeTurnRecord(data)
		if err != nil {
			t.Fatalf("%s: DecodeTurnRecord: %v\n%s", name, err, data)
		}
		if !reflect.DeepEqual(got, rec) {
			t.Errorf("%s: round trip\n got %+v\nwant %+v", name, got, rec)
		}
		again, err := strictjson.EncodeIndent(got)
		if err != nil || string(again) != string(data) {
			t.Errorf("%s: re-encoding differs:\n%s\n%s", name, again, data)
		}
	}
	// The record keeps what the events leave out, and nothing for what was not
	// reported: the minimal record has no optional member at all.
	data, err := strictjson.Encode(minimalTurnRecord())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schemaVersion":1,"attemptId":"attempt-0123456789abcdef","turn":3,"request":{"environment":[]},"outcome":"completed",` +
		`"logs":{"stdout":{"path":"attempts/attempt-0123456789abcdef/turns/0003/stdout.log","bytes":1200,"dropped":0},` +
		`"stderr":{"path":"attempts/attempt-0123456789abcdef/turns/0003/stderr.log","bytes":0,"dropped":0},` +
		`"events":{"path":"attempts/attempt-0123456789abcdef/turns/0003/events.jsonl","bytes":800,"dropped":12}}}`
	if string(data) != want {
		t.Errorf("the minimal record is encoded as\n%s\nwant\n%s", data, want)
	}
}

func TestTurnRecordKeepsAReportedZeroAndDistinguishesNoRefusalsFromNoReport(t *testing.T) {
	// ExitCode 0 is a reported 0.
	rec := minimalTurnRecord()
	rec.ExitCode = ptr(0)
	rec.SubagentsSpawned = ptr(0)
	data, err := strictjson.Encode(rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"exitCode":0`, `"subagentsSpawned":0`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the record lacks %s: %s", want, data)
		}
	}
	got, err := DecodeTurnRecord(data)
	if err != nil || got.ExitCode == nil || *got.ExitCode != 0 || got.SubagentsSpawned == nil || *got.SubagentsSpawned != 0 {
		t.Errorf("round trip = %+v, %v", got, err)
	}

	// nil permission denials: the host did not report refusals.
	rec = minimalTurnRecord()
	rec.PermissionDenials = nil
	data, err = strictjson.Encode(rec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "permissionDenials") {
		t.Errorf("an unreported list of refusals is encoded: %s", data)
	}
	got, err = DecodeTurnRecord(data)
	if err != nil || got.PermissionDenials != nil {
		t.Errorf("round trip of nil = %#v, %v, want nil", got.PermissionDenials, err)
	}

	// an empty list: the host reported that there were none.
	rec.PermissionDenials = []domain.PermissionDenial{}
	data, err = strictjson.Encode(rec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"permissionDenials":[]`) {
		t.Errorf("a reported empty list of refusals is not encoded: %s", data)
	}
	got, err = DecodeTurnRecord(data)
	if err != nil || got.PermissionDenials == nil || len(got.PermissionDenials) != 0 {
		t.Errorf("round trip of an empty list = %#v, %v, want an empty non-nil list", got.PermissionDenials, err)
	}
}

func TestTurnRecordDecodeRejects(t *testing.T) {
	good, err := strictjson.Encode(validTurnRecord())
	if err != nil {
		t.Fatal(err)
	}
	rec := string(good)
	replace := func(old, replacement string) string {
		t.Helper()
		if n := strings.Count(rec, old); n != 1 {
			t.Fatalf("%q occurs %d times in the record, want once", old, n)
		}
		return strings.Replace(rec, old, replacement, 1)
	}
	tests := []decodeCase{
		{"the valid record", rec, nil, ""},
		{"an unknown member", replace(`"turn":1,`, `"turn":1,"extra":true,`), strictjson.ErrUnknownMember, "/extra"},
		{"an unknown member of the request", replace(`"effort":"high",`, `"effort":"high","extra":1,`), strictjson.ErrUnknownMember, "/request/extra"},
		{"an unknown member of a log", replace(`"bytes":1200,`, `"bytes":1200,"extra":1,`), strictjson.ErrUnknownMember, "/logs/stdout/extra"},
		{"a missing turn", replace(`"turn":1,`, ``), strictjson.ErrMissingMember, "/turn"},
		{"a missing request", replace(`"request":{`, `"requesx":{`), strictjson.ErrUnknownMember, "/requesx"},
		{"a missing outcome", replace(`"outcome":"interrupted",`, ``), strictjson.ErrMissingMember, "/outcome"},
		{"a missing environment", replace(`"environment":["HOME","LANG","PATH"],`, ``), strictjson.ErrMissingMember, "/request/environment"},
		{"a missing log member", replace(`"dropped":12`, `"dropper":12`), strictjson.ErrUnknownMember, "/logs/events/dropper"},
		{"a missing applied", replace(`"applied":true`, `"appliec":true`), strictjson.ErrUnknownMember, "/request/caps/0/appliec"},
		{"a null optional member", replace(`"stop":"cancelled"`, `"stop":null`), strictjson.ErrNull, "/stop"},
		{"a null required member", replace(`"outcome":"interrupted"`, `"outcome":null`), strictjson.ErrNull, "/outcome"},
		{"a null exit code", replace(`"signal":"SIGKILL"`, `"signal":"SIGKILL","exitCode":null`), strictjson.ErrNull, "/exitCode"},
		{"a null in a list", replace(`"models":["claude-sonnet-4-5"]`, `"models":[null]`), strictjson.ErrNull, "/models/0"},
		{"a duplicate member", replace(`"turn":1,`, `"turn":1,"turn":2,`), strictjson.ErrDuplicateMember, "/turn"},
		{"a wrong type", replace(`"turn":1`, `"turn":"1"`), strictjson.ErrInvalidValue, "/turn"},
		{"a fractional exit code", replace(`"signal":"SIGKILL"`, `"signal":"SIGKILL","exitCode":1.5`), strictjson.ErrInvalidValue, "/exitCode"},
		{"an unknown outcome", replace(`"outcome":"interrupted"`, `"outcome":"exploded"`), strictjson.ErrInvalidValue, "/outcome"},
		{"an unknown stop cause", replace(`"stop":"cancelled"`, `"stop":"boredom"`), strictjson.ErrInvalidValue, "/stop"},
		{"an unknown cancel cause", replace(`"cancelCause":"requested"`, `"cancelCause":"whim"`), strictjson.ErrInvalidValue, "/cancelCause"},
		{"an unknown stop action", replace(`"action":"interrupt"`, `"action":"nudge"`), strictjson.ErrInvalidValue, "/stages/0/action"},
		{"an unknown receipt field", replace(`"field":"tools"`, `"field":"cwd"`), strictjson.ErrInvalidValue, "/receiptMismatches/0/field"},
		{"an unknown customization", replace(`"customization":"isolated"`, `"customization":"none"`), strictjson.ErrInvalidValue, "/request/customization"},
		{"an unknown usage form", replace(`"form":"session_cumulative"`, `"form":"daily"`), strictjson.ErrInvalidValue, "/usage/form"},
		{"a stage time with an offset", replace(`"at":"2026-11-28T01:02:03.000456789Z"`, `"at":"2026-11-28T10:02:03.000456789+09:00"`), strictjson.ErrInvalidValue, "/stages/0/at"},
		{"trailing data", rec + ` {}`, strictjson.ErrTrailingData, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodeTurnRecord([]byte(tt.input))
			if tt.want == nil {
				if err != nil {
					t.Fatalf("DecodeTurnRecord: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("DecodeTurnRecord accepted %s", tt.input)
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			var se *strictjson.Error
			if errors.As(err, &se) && tt.pointer != "" && se.Pointer != tt.pointer {
				t.Errorf("pointer = %q, want %q (%v)", se.Pointer, tt.pointer, err)
			}
			if !reflect.DeepEqual(got, TurnRecord{}) {
				t.Errorf("DecodeTurnRecord returned a non-zero value on error")
			}
		})
	}
}

func TestTurnRecordValidateRules(t *testing.T) {
	text := func(n int) string { return strings.Repeat("a", n) }
	const otherAttempt domain.AttemptID = "attempt-fedcba9876543210"
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = "V" + strconv.Itoa(1000000+i) // sorted: the same width
		}
		return out
	}
	type tweak = func(r *TurnRecord)
	tests := []struct {
		name   string
		mutate tweak
		ptr    string // empty when the record must be valid
	}{
		{"the valid record", func(r *TurnRecord) {}, ""},
		{"another schema version", func(r *TurnRecord) { r.SchemaVersion = 2 }, "/schemaVersion"},
		{"an invalid attempt ID", func(r *TurnRecord) { r.AttemptID = "a1" }, "/attemptId"},
		{"turn 0", func(r *TurnRecord) { r.Turn = 0; r.Logs = logsOf(testAttempt, 1) }, "/turn"},
		{"turn 9999", func(r *TurnRecord) { r.Turn = 9999; r.Logs = logsOf(testAttempt, 9999) }, ""},
		{"turn 10000", func(r *TurnRecord) { r.Turn = 10000; r.Logs = logsOf(testAttempt, 10000) }, "/turn"},
		{"a runtime at the limit", func(r *TurnRecord) { r.Runtime = text(256) }, ""},
		{"a runtime over the limit", func(r *TurnRecord) { r.Runtime = text(257) }, "/runtime"},
		{"an invalid session ID", func(r *TurnRecord) { r.SessionID = "-x" }, "/sessionId"},
		{"an unknown outcome", func(r *TurnRecord) { r.Outcome = "exploded" }, "/outcome"},
		{"no outcome", func(r *TurnRecord) { r.Outcome = "" }, "/outcome"},
		{"an unknown stop", func(r *TurnRecord) { r.Stop = "boredom" }, "/stop"},
		{"a cancel cause with the stop cancelled", func(r *TurnRecord) { r.Stop = domain.StopCauseCancelled; r.CancelCause = CancelCauseRunTimeLimit }, ""},
		{"the stop cancelled without a cancel cause", func(r *TurnRecord) { r.Stop = domain.StopCauseCancelled; r.CancelCause = "" }, ""},
		{"a cancel cause with the stop turn_timeout", func(r *TurnRecord) { r.Stop = domain.StopCauseTurnTimeout }, "/cancelCause"},
		{"a cancel cause with the stop startup_timeout", func(r *TurnRecord) { r.Stop = domain.StopCauseStartupTimeout }, "/cancelCause"},
		{"a cancel cause with the stop receipt_mismatch", func(r *TurnRecord) { r.Stop = domain.StopCauseReceiptMismatch }, "/cancelCause"},
		{"a cancel cause without a stop", func(r *TurnRecord) { r.Stop = "" }, "/cancelCause"},
		{"an unknown cancel cause", func(r *TurnRecord) { r.CancelCause = "whim" }, "/cancelCause"},
		{"exit code 0", func(r *TurnRecord) { r.ExitCode = ptr(0) }, ""},
		{"exit code 255", func(r *TurnRecord) { r.ExitCode = ptr(255) }, ""},
		{"exit code 256", func(r *TurnRecord) { r.ExitCode = ptr(256) }, "/exitCode"},
		{"exit code -1", func(r *TurnRecord) { r.ExitCode = ptr(-1) }, "/exitCode"},
		{"the signal SIGTERM", func(r *TurnRecord) { r.Signal = "SIGTERM" }, ""},
		{"the signal SIGRTMIN1", func(r *TurnRecord) { r.Signal = "SIGRTMIN1" }, ""},
		{"a lower case signal", func(r *TurnRecord) { r.Signal = "sigkill" }, "/signal"},
		{"a signal without the prefix", func(r *TurnRecord) { r.Signal = "KILL" }, "/signal"},
		{"a bare SIG", func(r *TurnRecord) { r.Signal = "SIG" }, "/signal"},
		{"a signal with a space", func(r *TurnRecord) { r.Signal = "SIGKILL " }, "/signal"},
		{"eight stages", func(r *TurnRecord) {
			r.Stages = nil
			for range 8 {
				r.Stages = append(r.Stages, domain.StopStage{Action: domain.StopActionCleanup, At: turnTime})
			}
		}, ""},
		{"nine stages", func(r *TurnRecord) {
			r.Stages = nil
			for range 9 {
				r.Stages = append(r.Stages, domain.StopStage{Action: domain.StopActionCleanup, At: turnTime})
			}
		}, "/stages"},
		{"a stage without a time", func(r *TurnRecord) { r.Stages[1].At = time.Time{} }, "/stages/1/at"},
		{"a stage with an unknown action", func(r *TurnRecord) { r.Stages[2].Action = "nudge" }, "/stages/2/action"},
		{"a stage time in another zone", func(r *TurnRecord) { r.Stages[0].At = turnTime.In(time.FixedZone("JST", 9*3600)) }, "/stages/0/at"},
		{"a detail at the limit", func(r *TurnRecord) { r.Detail = text(4096) }, ""},
		{"a detail over the limit", func(r *TurnRecord) { r.Detail = text(4097) }, "/detail"},
		{"invalid UTF-8 in the detail", func(r *TurnRecord) { r.Detail = "a\xffb" }, "/detail"},
		{"an invalid receipt", func(r *TurnRecord) { r.Receipt.Model = text(domain.MaxReceiptTextBytes + 1) }, "/receipt/model"},
		{"an invalid tool server", func(r *TurnRecord) { r.Receipt.ToolServers[0].Name = "" }, "/receipt/toolServers/0/name"},
		{"64 receipt mismatches", func(r *TurnRecord) { r.ReceiptMismatches = manyMismatches(64) }, ""},
		{"65 receipt mismatches", func(r *TurnRecord) { r.ReceiptMismatches = manyMismatches(65) }, "/receiptMismatches"},
		{"an invalid receipt mismatch", func(r *TurnRecord) { r.ReceiptMismatches[0].Field = "cwd" }, "/receiptMismatches/0/field"},
		{"1024 refused calls", func(r *TurnRecord) { r.PermissionDenials = manyDenials(1024) }, ""},
		{"1025 refused calls", func(r *TurnRecord) { r.PermissionDenials = manyDenials(1025) }, "/permissionDenials"},
		{"a refused call without a tool", func(r *TurnRecord) { r.PermissionDenials[0].Tool = "" }, "/permissionDenials/0/tool"},
		{"64 models", func(r *TurnRecord) { r.Models = names(64) }, ""},
		{"65 models", func(r *TurnRecord) { r.Models = names(65) }, "/models"},
		{"a model at the limit", func(r *TurnRecord) { r.Models = []string{text(256)} }, ""},
		{"a model over the limit", func(r *TurnRecord) { r.Models = []string{"ok", text(257)} }, "/models/1"},
		{"an invalid usage", func(r *TurnRecord) { r.Usage.InputTokens = ptr(int64(-1)) }, "/usage/inputTokens"},
		{"usage without a form", func(r *TurnRecord) { r.Usage.Form = "" }, "/usage/form"},
		{"no subagents", func(r *TurnRecord) { r.SubagentsSpawned = ptr(0) }, ""},
		{"a negative count of subagents", func(r *TurnRecord) { r.SubagentsSpawned = ptr(-1) }, "/subagentsSpawned"},

		{"a log path of another attempt", func(r *TurnRecord) { r.Logs.Stdout.Path = domain.TurnLogPath(otherAttempt, 1, domain.LogStdout) }, "/logs/stdout/path"},
		{"a log path of another turn", func(r *TurnRecord) { r.Logs.Stderr.Path = domain.TurnLogPath(testAttempt, 2, domain.LogStderr) }, "/logs/stderr/path"},
		{"a log path of another log", func(r *TurnRecord) { r.Logs.Events.Path = domain.TurnLogPath(testAttempt, 1, domain.LogStdout) }, "/logs/events/path"},
		{"swapped log paths", func(r *TurnRecord) { r.Logs.Stdout, r.Logs.Stderr = r.Logs.Stderr, r.Logs.Stdout }, "/logs/stdout/path"},
		{"a missing log path", func(r *TurnRecord) { r.Logs.Stdout.Path = "" }, "/logs/stdout/path"},
		{"a log path that is the output", func(r *TurnRecord) { r.Logs.Events.Path = domain.AttemptOutputPath(testAttempt, 1) }, "/logs/events/path"},
		{"negative log bytes", func(r *TurnRecord) { r.Logs.Stderr.Bytes = -1 }, "/logs/stderr/bytes"},
		{"negative dropped bytes", func(r *TurnRecord) { r.Logs.Events.Dropped = -1 }, "/logs/events/dropped"},
		{"zero log counts", func(r *TurnRecord) { r.Logs.Stdout.Bytes, r.Logs.Stdout.Dropped = 0, 0 }, ""},

		{"a request model over the limit", func(r *TurnRecord) { r.Request.Model = text(257) }, "/request/model"},
		{"a request effort over the limit", func(r *TurnRecord) { r.Request.Effort = text(257) }, "/request/effort"},
		{"a request workspace over the limit", func(r *TurnRecord) { r.Request.Workspace = "/" + text(4096) }, "/request/workspace"},
		{"a relative request workspace", func(r *TurnRecord) { r.Request.Workspace = "repo" }, "/request/workspace"},
		{"an unclean request workspace", func(r *TurnRecord) { r.Request.Workspace = "/a/../b" }, "/request/workspace"},
		{"an unknown customization", func(r *TurnRecord) { r.Request.Customization = "none" }, "/request/customization"},
		{"no customization", func(r *TurnRecord) { r.Request.Customization = "" }, ""},
		{"a nil environment", func(r *TurnRecord) { r.Request.Environment = nil }, ""},
		{"an environment name with a dash", func(r *TurnRecord) { r.Request.Environment = []string{"A-B"} }, "/request/environment/0"},
		{"an environment name that starts with a digit", func(r *TurnRecord) { r.Request.Environment = []string{"1A"} }, "/request/environment/0"},
		{"an environment name with an equals sign", func(r *TurnRecord) { r.Request.Environment = []string{"HOME=/root"} }, "/request/environment/0"},
		{"an empty environment name", func(r *TurnRecord) { r.Request.Environment = []string{""} }, "/request/environment/0"},
		{"an environment name that starts with an underscore", func(r *TurnRecord) { r.Request.Environment = []string{"_A1"} }, ""},
		{"an unsorted environment", func(r *TurnRecord) { r.Request.Environment = []string{"B", "A"} }, "/request/environment/1"},
		{"a duplicate environment name", func(r *TurnRecord) { r.Request.Environment = []string{"A", "B", "B"} }, "/request/environment/2"},
		{"1024 environment names", func(r *TurnRecord) { r.Request.Environment = names(1024) }, ""},
		{"1025 environment names", func(r *TurnRecord) { r.Request.Environment = names(1025) }, "/request/environment"},
		{"an environment name over the limit", func(r *TurnRecord) { r.Request.Environment = []string{"A" + text(256)} }, "/request/environment/0"},
		{"an empty delegation tool name", func(r *TurnRecord) { r.Request.DelegationToolsRemoved = []string{"Task", ""} }, "/request/delegationToolsRemoved/1"},
		{"a delegation tool name over the limit", func(r *TurnRecord) { r.Request.DelegationToolsRemoved = []string{text(257)} }, "/request/delegationToolsRemoved/0"},
		{"a cap listed twice", func(r *TurnRecord) {
			r.Request.Caps = []CapRecord{{Limit: domain.LimitMaxAgentSteps, Value: "5", Applied: true}, {Limit: domain.LimitMaxAgentSteps, Value: "6", Applied: false}}
		}, "/request/caps/1/limit"},
		{"a cap that is not per Turn", func(r *TurnRecord) {
			r.Request.Caps = []CapRecord{{Limit: domain.LimitMaxReplans, Value: "1", Applied: true}}
		}, "/request/caps/0/limit"},
		{"a cap without a limit", func(r *TurnRecord) { r.Request.Caps = []CapRecord{{Value: "1"}} }, "/request/caps/0/limit"},
		{"a cap value that is not canonical", func(r *TurnRecord) {
			r.Request.Caps = []CapRecord{{Limit: domain.LimitMaxTurnCostUSD, Value: "2.50"}}
		}, "/request/caps/0/value"},
		{"a negative cap value", func(r *TurnRecord) {
			r.Request.Caps = []CapRecord{{Limit: domain.LimitMaxAgentSteps, Value: "-1"}}
		}, "/request/caps/0/value"},
		{"a turn timeout that is not canonical", func(r *TurnRecord) { r.Request.TurnTimeout = "60m" }, "/request/turnTimeout"},
		{"a turn timeout of zero", func(r *TurnRecord) { r.Request.TurnTimeout = "0s" }, "/request/turnTimeout"},
		{"a negative turn timeout", func(r *TurnRecord) { r.Request.TurnTimeout = "-1m0s" }, "/request/turnTimeout"},
		{"a turn timeout that is not a duration", func(r *TurnRecord) { r.Request.TurnTimeout = "soon" }, "/request/turnTimeout"},
		{"a startup timeout that is not canonical", func(r *TurnRecord) { r.Request.StartupTimeout = "120s" }, "/request/startupTimeout"},
		{"a startup timeout of zero", func(r *TurnRecord) { r.Request.StartupTimeout = "0s" }, "/request/startupTimeout"},
		{"a grace period of zero", func(r *TurnRecord) { r.Request.GracePeriod = "0s" }, ""},
		{"a negative grace period", func(r *TurnRecord) { r.Request.GracePeriod = "-1s" }, "/request/gracePeriod"},
		{"a grace period that is not canonical", func(r *TurnRecord) { r.Request.GracePeriod = "10000ms" }, "/request/gracePeriod"},
		{"a fractional timeout in canonical form", func(r *TurnRecord) { r.Request.TurnTimeout = "1.5s" }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := validTurnRecord()
			tt.mutate(&r)
			err := r.Validate()
			if tt.ptr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate accepted the record")
			}
			checkError(t, err, strictjson.ErrInvalidValue, tt.ptr)
			// The encoder does not validate; the decoder does.
			if data, encErr := strictjson.Encode(r); encErr == nil {
				if _, decErr := DecodeTurnRecord(data); decErr == nil {
					t.Errorf("DecodeTurnRecord accepted a record that does not validate")
				}
			}
		})
	}
	if err := (TurnRecord{}).Validate(); err == nil {
		t.Error("the zero record validates")
	}
}

func manyMismatches(n int) []domain.ReceiptMismatch {
	out := make([]domain.ReceiptMismatch, n)
	for i := range out {
		out[i] = domain.ReceiptMismatch{Field: domain.ReceiptFieldTools, Expected: "absent", Reported: "present " + strconv.Itoa(i)}
	}
	return out
}

func manyDenials(n int) []domain.PermissionDenial {
	out := make([]domain.PermissionDenial, n)
	for i := range out {
		out[i] = domain.PermissionDenial{Tool: "Bash", ToolUseID: "toolu_" + strconv.Itoa(i)}
	}
	return out
}

func TestTurnRecordCapRecords(t *testing.T) {
	for _, c := range []CapRecord{
		{Limit: domain.LimitMaxAgentSteps, Value: "50", Applied: true},
		{Limit: domain.LimitMaxAgentSteps, Value: "1", Applied: false},
		{Limit: domain.LimitMaxTurnCostUSD, Value: "0.5", Applied: true},
		{Limit: domain.LimitMaxTurnCostUSD, Value: "100", Applied: false},
	} {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	for _, c := range []CapRecord{
		{Limit: domain.LimitMaxAgentSteps, Value: "050"},
		{Limit: domain.LimitMaxAgentSteps, Value: "1.5"},
		{Limit: domain.LimitMaxAgentSteps, Value: "0"},
		{Limit: domain.LimitMaxAgentSteps, Value: ""},
		{Limit: domain.LimitMaxTurnCostUSD, Value: "1e1"},
		{Limit: domain.LimitMaxTurnCostUSD, Value: "NaN"},
		{Limit: domain.LimitMaxTurnCostUSD, Value: "-1"},
		{Limit: domain.LimitTimeout, Value: "1h0m0s"},
		{Limit: domain.LimitMaxPhaseRetries, Value: "1"},
		{Limit: "other", Value: "1"},
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("%+v validates", c)
		}
	}
	// applied is required: false is present, and a missing one is rejected.
	data, err := strictjson.Encode(CapRecord{Limit: domain.LimitMaxAgentSteps, Value: "5"})
	if err != nil || string(data) != `{"limit":"maxAgentSteps","value":"5","applied":false}` {
		t.Errorf("Encode = %s, %v", data, err)
	}
	if _, err := strictjson.Decode[CapRecord]([]byte(`{"limit":"maxAgentSteps","value":"5"}`)); !errors.Is(err, strictjson.ErrMissingMember) {
		t.Errorf("a cap without applied: %v", err)
	}
}

func TestTurnRecordCancelCauseText(t *testing.T) {
	if len(CancelCauses()) != 3 {
		t.Errorf("%d cancel causes, want 3", len(CancelCauses()))
	}
	for _, c := range CancelCauses() {
		b, err := c.MarshalText()
		if err != nil || string(b) != string(c) || !c.Valid() || c.String() != string(c) {
			t.Errorf("%q: MarshalText = %q, %v", c, b, err)
		}
		var back CancelCause
		if err := back.UnmarshalText(b); err != nil || back != c {
			t.Errorf("UnmarshalText(%q) = %q, %v", b, back, err)
		}
	}
	if CancelCauseRequested != "requested" || CancelCausePhaseTimeLimit != "phase_time_limit" || CancelCauseRunTimeLimit != "run_time_limit" {
		t.Error("the cancel cause values changed")
	}
	for _, bad := range []string{"", "Requested", "requested ", "timeout", "run_time_limit\n"} {
		var c CancelCause
		if err := c.UnmarshalText([]byte(bad)); !errors.Is(err, domain.ErrInvalidEnum) {
			t.Errorf("UnmarshalText(%q) = %v", bad, err)
		}
		if c != "" {
			t.Errorf("a failed UnmarshalText set the value to %q", c)
		}
		if _, err := CancelCause(bad).MarshalText(); !errors.Is(err, domain.ErrInvalidEnum) {
			t.Errorf("MarshalText(%q) = %v", bad, err)
		}
	}
	cs := CancelCauses()
	cs[0] = "x"
	if CancelCauses()[0] == "x" {
		t.Error("CancelCauses returns its internal slice")
	}
}

// TestImplementationResultSchema keeps the JSON Schema that the engine hands to
// the host in step with the Go contract (SPEC §8, §11.3): one top-level object
// without anyOf or oneOf, no additional members, and the required members, the
// status enumeration, the schema version and the text limits of
// ImplementationResult.
func TestImplementationResultSchema(t *testing.T) {
	var schema map[string]any
	if err := json.Unmarshal([]byte(ImplementationResultSchema), &schema); err != nil {
		t.Fatalf("the schema is not JSON: %v", err)
	}
	if schema["type"] != "object" {
		t.Errorf("the top level is %v, want a single object", schema["type"])
	}
	for _, keyword := range []string{"anyOf", "oneOf", "allOf", "not", "$ref", "if"} {
		if _, ok := schema[keyword]; ok {
			t.Errorf("the top level has %q: the host's API rejected a union at the top level (SPEC §11.3)", keyword)
		}
	}
	if schema["additionalProperties"] != false {
		t.Errorf("additionalProperties is %v, want false", schema["additionalProperties"])
	}

	// The member names of the Go contract come from its JSON tags.
	var names []string
	typ := reflect.TypeFor[ImplementationResult]()
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			t.Fatalf("field %s has no JSON name", f.Name)
		}
		names = append(names, name)
	}
	required, _ := schema["required"].([]any)
	var gotRequired []string
	for _, r := range required {
		gotRequired = append(gotRequired, r.(string))
	}
	if !reflect.DeepEqual(gotRequired, names) {
		t.Errorf("required is %v, want the members of ImplementationResult %v", gotRequired, names)
	}
	props, _ := schema["properties"].(map[string]any)
	if len(props) != len(names) {
		t.Errorf("the schema describes %d members, the contract has %d", len(props), len(names))
	}
	for _, name := range names {
		if _, ok := props[name].(map[string]any); !ok {
			t.Errorf("member %q has no property schema", name)
		}
	}
	prop := func(name string) map[string]any {
		t.Helper()
		p, _ := props[name].(map[string]any)
		if p == nil {
			t.Fatalf("member %q has no property schema", name)
		}
		return p
	}

	// schemaVersion is the integer constant of the contract.
	version := prop("schemaVersion")
	if version["type"] != "integer" || version["const"] != float64(ImplementationResultSchemaVersion) {
		t.Errorf("schemaVersion is %v, want the integer constant %d", version, ImplementationResultSchemaVersion)
	}

	// status lists exactly the four statuses.
	status := prop("status")
	var gotStatuses []ResultStatus
	for _, v := range status["enum"].([]any) {
		gotStatuses = append(gotStatuses, ResultStatus(v.(string)))
	}
	if status["type"] != "string" || !reflect.DeepEqual(gotStatuses, resultStatuses) {
		t.Errorf("status is %v, want a string among %v", status, resultStatuses)
	}

	// The texts and the lists carry the limits of Validate.
	// The schema counts characters and Validate counts bytes, so maxLength is the
	// byte limit divided by 4, the worst case of UTF-8 (schemaMaxTextLength).
	const wantLength = MaxTextBytes / 4
	if got := prop("summary"); got["type"] != "string" || got["minLength"] != float64(1) || got["maxLength"] != float64(wantLength) {
		t.Errorf("summary is %v, want a string of 1 to %d characters", got, wantLength)
	}
	files := prop("reportedChangedFiles")
	fileItems, _ := files["items"].(map[string]any)
	if files["type"] != "array" || fileItems["type"] != "string" || fileItems["minLength"] != float64(1) {
		t.Errorf("reportedChangedFiles is %v, want an array of non-empty strings", files)
	}
	issues := prop("issues")
	issueItems, _ := issues["items"].(map[string]any)
	if issues["type"] != "array" || issueItems["type"] != "string" ||
		issueItems["minLength"] != float64(1) || issueItems["maxLength"] != float64(wantLength) {
		t.Errorf("issues is %v, want an array of strings of 1 to %d characters", issues, wantLength)
	}
	if schemaMaxTextLength != wantLength {
		t.Errorf("schemaMaxTextLength is %d, want %d", schemaMaxTextLength, wantLength)
	}

	// Any text that the schema accepts passes the byte limit of Validate: the
	// longest one, of the widest characters, still fits. A character of 1, 2, 3
	// and 4 bytes each is tried at the maximal length of the schema.
	for _, char := range []string{"x", "é", "日", "😀"} {
		if len(char) > 4 || utf8.RuneCountInString(char) != 1 {
			t.Fatalf("%q is not one character of at most 4 bytes", char)
		}
		for _, field := range []struct {
			name   string
			length float64
			result func(text string) ImplementationResult
		}{
			{"summary", prop("summary")["maxLength"].(float64), func(text string) ImplementationResult {
				return ImplementationResult{SchemaVersion: 1, Status: StatusImplemented, Summary: text}
			}},
			{"issue", issueItems["maxLength"].(float64), func(text string) ImplementationResult {
				return ImplementationResult{SchemaVersion: 1, Status: StatusImplemented, Summary: "s", Issues: []string{text}}
			}},
		} {
			text := strings.Repeat(char, int(field.length))
			if len(text) > MaxTextBytes {
				t.Errorf("a %s of %v characters of %q has %d bytes, over the byte limit %d", field.name, field.length, char, len(text), MaxTextBytes)
			}
			if err := field.result(text).Validate(); err != nil {
				t.Errorf("a %s that the schema accepts (%v characters of %q) fails Validate: %v", field.name, field.length, char, err)
			}
		}
	}
	if got := len(strings.Repeat("😀", wantLength)); got != MaxTextBytes {
		t.Errorf("the widest text that the schema accepts has %d bytes, want exactly the limit %d", got, MaxTextBytes)
	}

	// A valid result, encoded as the engine stores it, has exactly the schema's
	// members: nothing the schema forbids, nothing it requires missing.
	data, err := strictjson.Encode(ImplementationResult{
		SchemaVersion: ImplementationResultSchemaVersion, Status: StatusImplemented, Summary: "s",
		ReportedChangedFiles: []string{"a.go"}, Issues: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	for name := range value {
		if _, ok := props[name]; !ok {
			t.Errorf("an encoded result has the member %q, which the schema does not describe", name)
		}
	}
	for _, name := range gotRequired {
		if _, ok := value[name]; !ok {
			t.Errorf("an encoded result lacks the required member %q", name)
		}
	}
}
