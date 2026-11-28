package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/strictjson"
)

func newReader(seed byte) *rand.ChaCha8 {
	var s [32]byte
	s[0] = seed
	return rand.NewChaCha8(s)
}

func TestGenerators(t *testing.T) {
	type gen struct {
		name   string
		prefix string
		make   func(r *rand.ChaCha8) (string, error)
		parse  func(s string) error
	}
	gens := []gen{
		{"run", "run-", func(r *rand.ChaCha8) (string, error) { id, err := NewRunID(r); return id.String(), err },
			func(s string) error { _, err := ParseRunID(s); return err }},
		{"attempt", "attempt-", func(r *rand.ChaCha8) (string, error) { id, err := NewAttemptID(r); return id.String(), err },
			func(s string) error { _, err := ParseAttemptID(s); return err }},
		{"request", "req-", func(r *rand.ChaCha8) (string, error) { id, err := NewRequestID(r); return id.String(), err },
			func(s string) error { _, err := ParseRequestID(s); return err }},
		{"session", "", func(r *rand.ChaCha8) (string, error) { id, err := NewSessionID(r); return id.String(), err },
			func(s string) error { _, err := ParseSessionID(s); return err }},
	}
	for _, g := range gens {
		t.Run(g.name, func(t *testing.T) {
			r := newReader(1)
			seen := make(map[string]bool)
			for range 50 {
				s, err := g.make(r)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(s, g.prefix) {
					t.Errorf("%q lacks prefix %q", s, g.prefix)
				}
				if err := g.parse(s); err != nil {
					t.Errorf("generated %q does not parse: %v", s, err)
				}
				if seen[s] {
					t.Errorf("duplicate id %q", s)
				}
				seen[s] = true
			}
			// The same reader state yields the same ID.
			a, _ := g.make(newReader(7))
			b, _ := g.make(newReader(7))
			if a != b {
				t.Errorf("same randomness gave %q and %q", a, b)
			}
		})
	}
	if _, err := NewRunID(strings.NewReader("short")); err == nil {
		t.Error("NewRunID accepted a short reader")
	}
	if _, err := NewAttemptID(strings.NewReader("")); err == nil {
		t.Error("NewAttemptID accepted an empty reader")
	}
	if _, err := NewRequestID(strings.NewReader("1234567")); err == nil {
		t.Error("NewRequestID accepted a short reader")
	}
	if _, err := NewSessionID(strings.NewReader("0123456789abcde")); err == nil {
		t.Error("NewSessionID accepted a short reader")
	}
}

func TestNewSessionIDIsUUIDv4(t *testing.T) {
	r := newReader(3)
	for range 100 {
		id, err := NewSessionID(r)
		if err != nil {
			t.Fatal(err)
		}
		s := id.String()
		if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			t.Fatalf("%q is not in 8-4-4-4-12 form", s)
		}
		if s != strings.ToLower(s) {
			t.Fatalf("%q is not lowercase", s)
		}
		if s[14] != '4' {
			t.Errorf("%q: version nibble is %c, want 4", s, s[14])
		}
		if !strings.ContainsRune("89ab", rune(s[19])) {
			t.Errorf("%q: variant nibble is %c, want one of 89ab", s, s[19])
		}
		if _, err := hex.DecodeString(strings.ReplaceAll(s, "-", "")); err != nil {
			t.Errorf("%q is not hex: %v", s, err)
		}
	}
	// All-ones randomness still gets the version and variant bits.
	id, err := NewSessionID(strings.NewReader(strings.Repeat("\xff", 16)))
	if err != nil || id != "ffffffff-ffff-4fff-bfff-ffffffffffff" {
		t.Errorf("NewSessionID(0xff...) = %q, %v", id, err)
	}
	id, err = NewSessionID(strings.NewReader(strings.Repeat("\x00", 16)))
	if err != nil || id != "00000000-0000-4000-8000-000000000000" {
		t.Errorf("NewSessionID(0x00...) = %q, %v", id, err)
	}
}

func TestIDKnownValues(t *testing.T) {
	id, err := NewRunID(strings.NewReader("\x00\x01\x02\x03\x04\x05\x06\xff"))
	if err != nil || id != "run-00010203040506ff" {
		t.Errorf("NewRunID = %q, %v", id, err)
	}
	aid, _ := NewAttemptID(strings.NewReader("\xab\xcd\xef\x01\x23\x45\x67\x89"))
	if aid != "attempt-abcdef0123456789" {
		t.Errorf("NewAttemptID = %q", aid)
	}
	rid, _ := NewRequestID(strings.NewReader("\x10\x20\x30\x40\x50\x60\x70\x80"))
	if rid != "req-1020304050607080" {
		t.Errorf("NewRequestID = %q", rid)
	}
}

// idCase describes one identifier type for the table tests.
type idCase struct {
	name      string
	valid     []string
	invalid   []string
	unmarshal func(b []byte) error
	marshal   func(s string) ([]byte, error)
	validate  func(s string) error
}

func idCases() []idCase {
	return []idCase{
		{
			name:  "RunID",
			valid: []string{"run-0123456789abcdef", "run-ffffffffffffffff"},
			invalid: []string{"", "run-", "run-0123456789ABCDEF", "run-0123456789abcde", "run-0123456789abcdef0",
				"Run-0123456789abcdef", "attempt-0123456789abcdef", "0123456789abcdef", "run-0123456789abcdeg",
				"run-0123456789abcdef\n", " run-0123456789abcdef", "run_0123456789abcdef"},
			unmarshal: func(b []byte) error { var v RunID; return v.UnmarshalText(b) },
			marshal:   func(s string) ([]byte, error) { return RunID(s).MarshalText() },
			validate:  func(s string) error { return RunID(s).Validate() },
		},
		{
			name:  "AttemptID",
			valid: []string{"attempt-0123456789abcdef"},
			invalid: []string{"", "attempt-", "attempt-0123456789ABCDEF", "run-0123456789abcdef", "att-0123456789abcdef",
				"attempt-0123456789abcdef00", "attempt-xyz"},
			unmarshal: func(b []byte) error { var v AttemptID; return v.UnmarshalText(b) },
			marshal:   func(s string) ([]byte, error) { return AttemptID(s).MarshalText() },
			validate:  func(s string) error { return AttemptID(s).Validate() },
		},
		{
			name:      "RequestID",
			valid:     []string{"req-0123456789abcdef"},
			invalid:   []string{"", "req-", "req-0123456789ABCDEF", "request-0123456789abcdef", "req-0123456789abcdef0"},
			unmarshal: func(b []byte) error { var v RequestID; return v.UnmarshalText(b) },
			marshal:   func(s string) ([]byte, error) { return RequestID(s).MarshalText() },
			validate:  func(s string) error { return RequestID(s).Validate() },
		},
		{
			name: "SessionID",
			valid: []string{
				"6ba7b810-9dad-41d1-80b4-00c04fd430c8", "session-01", "a", "0", "abc:def.ghi_jkl-mno", "A",
				strings.Repeat("a", 128),
			},
			invalid: []string{"", "-abc", ".abc", ":abc", "_abc", "has space", "a/b", "a\\b", "über", "a\x00b", "a\n",
				strings.Repeat("a", 129)},
			unmarshal: func(b []byte) error { var v SessionID; return v.UnmarshalText(b) },
			marshal:   func(s string) ([]byte, error) { return SessionID(s).MarshalText() },
			validate:  func(s string) error { return SessionID(s).Validate() },
		},
		{
			name:  "PhaseID",
			valid: []string{"phase-01", "p", "Phase.1_a-b", "1", strings.Repeat("p", 64)},
			invalid: []string{"", "-phase", ".phase", "_phase", "phase 01", "phase/01", "phase:01", "phase\n",
				strings.Repeat("p", 65), "ph\xffase"},
			unmarshal: func(b []byte) error { var v PhaseID; return v.UnmarshalText(b) },
			marshal:   func(s string) ([]byte, error) { return PhaseID(s).MarshalText() },
			validate:  func(s string) error { return PhaseID(s).Validate() },
		},
	}
}

func TestIDValidation(t *testing.T) {
	for _, c := range idCases() {
		t.Run(c.name, func(t *testing.T) {
			for _, s := range c.valid {
				if err := c.validate(s); err != nil {
					t.Errorf("Validate(%q) = %v", s, err)
				}
				if err := c.unmarshal([]byte(s)); err != nil {
					t.Errorf("UnmarshalText(%q) = %v", s, err)
				}
				if b, err := c.marshal(s); err != nil || string(b) != s {
					t.Errorf("MarshalText(%q) = %q, %v", s, b, err)
				}
			}
			for _, s := range c.invalid {
				if err := c.validate(s); !errors.Is(err, ErrInvalidID) {
					t.Errorf("Validate(%q) = %v, want ErrInvalidID", s, err)
				}
				if err := c.unmarshal([]byte(s)); !errors.Is(err, ErrInvalidID) {
					t.Errorf("UnmarshalText(%q) = %v, want ErrInvalidID", s, err)
				}
				if b, err := c.marshal(s); err == nil {
					t.Errorf("MarshalText(%q) = %q, want an error", s, b)
				}
			}
		})
	}
}

func TestUnmarshalTextLeavesTargetOnError(t *testing.T) {
	id := RunID("run-0123456789abcdef")
	if err := id.UnmarshalText([]byte("nope")); err == nil || id != "run-0123456789abcdef" {
		t.Errorf("UnmarshalText changed the target on error: %q, %v", id, err)
	}
	st := RunStateExecuting
	if err := st.UnmarshalText([]byte("nope")); err == nil || st != RunStateExecuting {
		t.Errorf("UnmarshalText changed the target on error: %q, %v", st, err)
	}
}

func TestParseFunctions(t *testing.T) {
	if id, err := ParseRunID("run-0123456789abcdef"); err != nil || id != "run-0123456789abcdef" {
		t.Errorf("ParseRunID = %q, %v", id, err)
	}
	if _, err := ParseRunID(""); !errors.Is(err, ErrInvalidID) {
		t.Errorf("ParseRunID(\"\") = %v", err)
	}
	if id, err := ParsePhaseID("phase-01"); err != nil || id.String() != "phase-01" {
		t.Errorf("ParsePhaseID = %q, %v", id, err)
	}
	if _, err := ParsePhaseID("bad id"); !errors.Is(err, ErrInvalidID) {
		t.Errorf("ParsePhaseID = %v", err)
	}
	if _, err := ParseAttemptID("attempt-0123456789abcdef"); err != nil {
		t.Error(err)
	}
	if _, err := ParseRequestID("req-0123456789abcdef"); err != nil {
		t.Error(err)
	}
	if _, err := ParseSessionID("a b"); !errors.Is(err, ErrInvalidID) {
		t.Errorf("ParseSessionID = %v", err)
	}
}

type idHolder struct {
	Run     RunID                  `json:"run"`
	Attempt AttemptID              `json:"attempt"`
	Phase   PhaseID                `json:"phase"`
	State   RunState               `json:"state"`
	PState  PhaseState             `json:"phaseState"`
	AState  AttemptState           `json:"attemptState"`
	Role    Role                   `json:"role"`
	Ref     ArtifactRef            `json:"ref"`
	Opt     ArtifactRef            `json:"opt,omitzero"`
	ByPhase map[PhaseID]PhaseState `json:"byPhase,omitzero"`
}

func TestJSONRoundTrip(t *testing.T) {
	ref, err := NewArtifactRef("plans/rev-0001/plan.json", []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	v := idHolder{
		Run: "run-0123456789abcdef", Attempt: "attempt-0123456789abcdef", Phase: "phase-01",
		State: RunStateWaitingForUser, PState: PhaseStateIntegrationPending, AState: AttemptStateTimedOut,
		Role: RoleEvaluator, Ref: ref,
		ByPhase: map[PhaseID]PhaseState{"phase-01": PhaseStateAccepted, "phase-02": PhaseStatePending},
	}
	if err := strictjson.CheckContractType(reflect.TypeFor[idHolder]()); err != nil {
		t.Fatal(err)
	}
	data, err := strictjson.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"run":"run-0123456789abcdef","attempt":"attempt-0123456789abcdef","phase":"phase-01","state":"WaitingForUser",` +
		`"phaseState":"IntegrationPending","attemptState":"TimedOut","role":"evaluator",` +
		`"ref":{"path":"plans/rev-0001/plan.json","size":2,"sha256":"` + ref.SHA256 + `"},` +
		`"byPhase":{"phase-01":"Accepted","phase-02":"Pending"}}`
	if string(data) != want {
		t.Fatalf("Encode =\n%s\nwant\n%s", data, want)
	}
	got, err := strictjson.Decode[idHolder](data)
	if err != nil || !reflect.DeepEqual(got, v) {
		t.Fatalf("round trip = %+v, %v", got, err)
	}
	// Invalid members are rejected while decoding, with a pointer.
	for _, tt := range []struct{ old, new, pointer string }{
		{`"run-0123456789abcdef"`, `"run-0123456789ABCDEF"`, "/run"},
		{`"WaitingForUser"`, `"waitingforuser"`, "/state"},
		{`"evaluator"`, `"Evaluator"`, "/role"},
		{`"phase-01","state"`, `"","state"`, "/phase"},
		{`"phase-02":"Pending"`, `"phase 02":"Pending"`, "/byPhase/phase 02"},
	} {
		_, err := strictjson.Decode[idHolder]([]byte(strings.Replace(string(data), tt.old, tt.new, 1)))
		var se *strictjson.Error
		if !errors.Is(err, strictjson.ErrInvalidValue) || !errors.As(err, &se) || se.Pointer != tt.pointer {
			t.Errorf("replace %s: error = %v, want ErrInvalidValue at %q", tt.new, err, tt.pointer)
		}
	}
	// The zero ArtifactRef is an absent optional member.
	if strings.Contains(string(data), `"opt"`) {
		t.Errorf("zero ArtifactRef was encoded: %s", data)
	}
}

func TestStateLists(t *testing.T) {
	names := func(n int, get func(i int) string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = get(i)
		}
		return out
	}
	runs := RunStates()
	if got, want := names(len(runs), func(i int) string { return string(runs[i]) }), []string{
		"Created", "StrategySelection", "Planning", "PlanValidation", "WaitingApproval", "Executing",
		"FinalVerification", "FinalEvaluation", "Completed", "Cancelled", "WaitingForUser", "Blocked", "RecoveryRequired",
	}; !slices.Equal(got, want) || len(runs) != 13 {
		t.Errorf("RunStates = %v", got)
	}
	phases := PhaseStates()
	if got, want := names(len(phases), func(i int) string { return string(phases[i]) }), []string{
		"Pending", "Ready", "Running", "Verifying", "Evaluating", "IntegrationPending", "Integrating", "Accepted",
		"Recovering", "Failed", "Superseded", "WaitingForUser", "RecoveryRequired",
	}; !slices.Equal(got, want) || len(phases) != 13 {
		t.Errorf("PhaseStates = %v", got)
	}
	attempts := AttemptStates()
	if got, want := names(len(attempts), func(i int) string { return string(attempts[i]) }), []string{
		"Scheduled", "Running", "Finished", "Failed", "TimedOut", "Cancelled", "WaitingForUser", "Abandoned", "Unknown",
	}; !slices.Equal(got, want) || len(attempts) != 9 {
		t.Errorf("AttemptStates = %v", got)
	}
	// The returned slices are copies.
	runs[0] = "Mutated"
	if RunStates()[0] != RunStateCreated {
		t.Error("RunStates returns the internal slice")
	}
}

func TestStateConstants(t *testing.T) {
	if RunStateCreated != "Created" || RunStateRecoveryRequired != "RecoveryRequired" ||
		PhaseStateIntegrationPending != "IntegrationPending" || PhaseStateRunning != "Running" ||
		AttemptStateTimedOut != "TimedOut" || AttemptStateRunning != "Running" {
		t.Error("state constants do not carry the bare SPEC names")
	}
}

func TestStateSets(t *testing.T) {
	wantTerminal := []RunState{RunStateCompleted, RunStateCancelled}
	wantSuspended := []RunState{RunStateWaitingForUser, RunStateBlocked, RunStateRecoveryRequired}
	for _, s := range RunStates() {
		if got, want := s.Terminal(), slices.Contains(wantTerminal, s); got != want {
			t.Errorf("RunState(%s).Terminal() = %v", s, got)
		}
		if got, want := s.Suspended(), slices.Contains(wantSuspended, s); got != want {
			t.Errorf("RunState(%s).Suspended() = %v", s, got)
		}
		if !s.Valid() {
			t.Errorf("%s is not valid", s)
		}
	}
	wantAttemptTerminal := []AttemptState{
		AttemptStateFinished, AttemptStateFailed, AttemptStateTimedOut, AttemptStateCancelled, AttemptStateAbandoned,
	}
	for _, s := range AttemptStates() {
		if got, want := s.Terminal(), slices.Contains(wantAttemptTerminal, s); got != want {
			t.Errorf("AttemptState(%s).Terminal() = %v", s, got)
		}
		if !s.Valid() {
			t.Errorf("%s is not valid", s)
		}
	}
	for _, s := range PhaseStates() {
		if !s.Valid() {
			t.Errorf("%s is not valid", s)
		}
	}
	if RunState("").Valid() || PhaseState("pending").Valid() || AttemptState("Done").Valid() {
		t.Error("unknown states must not be valid")
	}
}

func TestStateText(t *testing.T) {
	for _, s := range RunStates() {
		b, err := s.MarshalText()
		if err != nil || string(b) != string(s) {
			t.Errorf("RunState %s MarshalText = %q, %v", s, b, err)
		}
		var got RunState
		if err := got.UnmarshalText(b); err != nil || got != s {
			t.Errorf("RunState %s UnmarshalText = %q, %v", s, got, err)
		}
	}
	for _, s := range PhaseStates() {
		var got PhaseState
		b, _ := s.MarshalText()
		if err := got.UnmarshalText(b); err != nil || got != s {
			t.Errorf("PhaseState %s UnmarshalText = %q, %v", s, got, err)
		}
	}
	for _, s := range AttemptStates() {
		var got AttemptState
		b, _ := s.MarshalText()
		if err := got.UnmarshalText(b); err != nil || got != s {
			t.Errorf("AttemptState %s UnmarshalText = %q, %v", s, got, err)
		}
	}
	for _, bad := range []string{"", "created", "CREATED", "Created ", "Done", "Unknown"} {
		var r RunState
		if err := r.UnmarshalText([]byte(bad)); !errors.Is(err, ErrInvalidState) {
			t.Errorf("RunState.UnmarshalText(%q) = %v", bad, err)
		}
	}
	var p PhaseState
	if err := p.UnmarshalText([]byte("Scheduled")); !errors.Is(err, ErrInvalidState) {
		t.Errorf("PhaseState accepted an Attempt state: %v", err)
	}
	var a AttemptState
	if err := a.UnmarshalText([]byte("Pending")); !errors.Is(err, ErrInvalidState) {
		t.Errorf("AttemptState accepted a Phase state: %v", err)
	}
	if _, err := RunState("bogus").MarshalText(); err == nil {
		t.Error("MarshalText accepted an unknown state")
	}
	if _, err := PhaseState("").MarshalText(); err == nil {
		t.Error("MarshalText accepted an empty state")
	}
	if _, err := AttemptState("bogus").MarshalText(); err == nil {
		t.Error("MarshalText accepted an unknown state")
	}
}

func TestRole(t *testing.T) {
	want := []Role{"coordinator", "planner", "implementer", "evaluator"}
	if got := Roles(); !slices.Equal(got, want) {
		t.Errorf("Roles() = %v", got)
	}
	if RoleCoordinator != "coordinator" || RolePlanner != "planner" || RoleImplementer != "implementer" || RoleEvaluator != "evaluator" {
		t.Error("role constants")
	}
	for _, r := range Roles() {
		if !r.Valid() || r.Validate() != nil {
			t.Errorf("%s is not valid", r)
		}
		b, err := r.MarshalText()
		var got Role
		if err != nil || got.UnmarshalText(b) != nil || got != r {
			t.Errorf("round trip of %s: %q %v", r, got, err)
		}
		if got, want := r.PhaseBound(), r == RoleImplementer || r == RoleEvaluator; got != want {
			t.Errorf("%s.PhaseBound() = %v", r, got)
		}
	}
	for _, bad := range []string{"", "Planner", "engine", "planner "} {
		var r Role
		if err := r.UnmarshalText([]byte(bad)); !errors.Is(err, ErrInvalidRole) {
			t.Errorf("UnmarshalText(%q) = %v", bad, err)
		}
		if Role(bad).Valid() {
			t.Errorf("Role(%q).Valid()", bad)
		}
	}
	if _, err := Role("x").MarshalText(); err == nil {
		t.Error("MarshalText accepted an unknown role")
	}
	roles := Roles()
	roles[0] = "mutated"
	if Roles()[0] != RoleCoordinator {
		t.Error("Roles returns the internal slice")
	}
}

const goodSum = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" // sha256 of empty input

func TestValidateRunPathAccepts(t *testing.T) {
	long := strings.Repeat("a", 100) + "/" + strings.Repeat("b", 100) + "/" + strings.Repeat("c", 53)
	if len(long) != MaxPathBytes {
		t.Fatalf("fixture has %d bytes", len(long))
	}
	for _, p := range []string{
		"plans/rev-0001/plan.json",
		"attempts/attempt-0123456789abcdef/turns/0001/output.json",
		"definitions/roles/planner.md",
		"task.json", "a", "_x", "A-b_c.d",
		"interactions/req-0123456789abcdef/answers/Q-001.json",
		strings.Repeat("s", 128),
		long,
	} {
		if err := ValidateRunPath(p); err != nil {
			t.Errorf("ValidateRunPath(%q) = %v", p, err)
		}
	}
}

func TestValidateRunPathRejects(t *testing.T) {
	tests := []struct{ name, path string }{
		{"empty", ""},
		{"absolute", "/etc/passwd"},
		{"absolute root only", "/"},
		{"dot-dot segment", "plans/../task.json"},
		{"leading dot-dot", "../task.json"},
		{"only dot-dot", ".."},
		{"dot segment", "plans/./plan.json"},
		{"only dot", "."},
		{"empty segment", "plans//plan.json"},
		{"trailing slash", "plans/"},
		{"backslash", `plans\plan.json`},
		{"backslash only", `\`},
		{"NUL byte", "plans/pl\x00an.json"},
		{"hidden file", ".plan.json"},
		{"hidden segment", "plans/.tmp/plan.json"},
		{"temporary file", "plans/.plan.json.tmp123"},
		{"hidden directory", ".git/config"},
		{"invalid UTF-8", "plans/\xff.json"},
		{"non-ASCII", "plans/pl\u00e4n.json"},
		{"space", "plans/my plan.json"},
		{"colon", "c:/plan.json"},
		{"256 bytes", strings.Repeat("a", 100) + "/" + strings.Repeat("b", 100) + "/" + strings.Repeat("c", 54)},
		{"129 byte segment", strings.Repeat("s", 129)},
		{"129 byte inner segment", "x/" + strings.Repeat("s", 129) + "/y"},
		{"newline", "plans/plan.json\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := ValidateRunPath(tt.path); !errors.Is(err, ErrInvalidPath) {
				t.Errorf("ValidateRunPath(%q) = %v, want ErrInvalidPath", tt.path, err)
			}
		})
	}
}

func TestArtifactRefValidate(t *testing.T) {
	good := ArtifactRef{Path: "plans/rev-0001/plan.json", Size: 0, SHA256: goodSum}
	if err := good.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	tests := []struct {
		name   string
		mutate func(r *ArtifactRef)
		want   error
	}{
		{"absolute path", func(r *ArtifactRef) { r.Path = "/plan.json" }, ErrInvalidPath},
		{"dot-dot", func(r *ArtifactRef) { r.Path = "../plan.json" }, ErrInvalidPath},
		{"dot segment", func(r *ArtifactRef) { r.Path = "a/./b" }, ErrInvalidPath},
		{"empty segment", func(r *ArtifactRef) { r.Path = "a//b" }, ErrInvalidPath},
		{"backslash", func(r *ArtifactRef) { r.Path = `a\b` }, ErrInvalidPath},
		{"NUL", func(r *ArtifactRef) { r.Path = "a\x00b" }, ErrInvalidPath},
		{"dot segment start", func(r *ArtifactRef) { r.Path = "a/.b" }, ErrInvalidPath},
		{"invalid UTF-8", func(r *ArtifactRef) { r.Path = "a/\xfe" }, ErrInvalidPath},
		{"overlong path", func(r *ArtifactRef) { r.Path = strings.Repeat("a/", 128) + "a" }, ErrInvalidPath},
		{"empty path", func(r *ArtifactRef) { r.Path = "" }, ErrInvalidPath},
		{"negative size", func(r *ArtifactRef) { r.Size = -1 }, ErrInvalidArtifactRef},
		{"uppercase sha", func(r *ArtifactRef) { r.SHA256 = strings.ToUpper(goodSum) }, ErrInvalidArtifactRef},
		{"short sha", func(r *ArtifactRef) { r.SHA256 = goodSum[:63] }, ErrInvalidArtifactRef},
		{"long sha", func(r *ArtifactRef) { r.SHA256 = goodSum + "0" }, ErrInvalidArtifactRef},
		{"non-hex sha", func(r *ArtifactRef) { r.SHA256 = goodSum[:63] + "g" }, ErrInvalidArtifactRef},
		{"empty sha", func(r *ArtifactRef) { r.SHA256 = "" }, ErrInvalidArtifactRef},
		{"sha prefix", func(r *ArtifactRef) { r.SHA256 = "sha256:" + goodSum }, ErrInvalidArtifactRef},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := good
			tt.mutate(&r)
			if err := r.Validate(); !errors.Is(err, tt.want) {
				t.Errorf("Validate(%+v) = %v, want %v", r, err, tt.want)
			}
		})
	}
}

func TestNewArtifactRef(t *testing.T) {
	data := []byte("hello\n")
	ref, err := NewArtifactRef("attempts/attempt-0123456789abcdef/turns/0001/output.json", data)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if ref.Size != 6 || ref.SHA256 != hex.EncodeToString(sum[:]) || ref.Validate() != nil || ref.IsZero() {
		t.Errorf("NewArtifactRef = %+v", ref)
	}
	if empty, err := NewArtifactRef("task.json", nil); err != nil || empty.Size != 0 || empty.SHA256 != goodSum {
		t.Errorf("NewArtifactRef(nil) = %+v, %v", empty, err)
	}
	if _, err := NewArtifactRef("../x", data); !errors.Is(err, ErrInvalidPath) {
		t.Errorf("NewArtifactRef with a bad path = %v", err)
	}
	if !(ArtifactRef{}).IsZero() {
		t.Error("the zero ArtifactRef must be zero")
	}
	if (ArtifactRef{}).Validate() == nil {
		t.Error("the zero ArtifactRef must not validate")
	}
}

func TestArtifactRefIsAContract(t *testing.T) {
	if err := strictjson.CheckContractType(reflect.TypeFor[ArtifactRef]()); err != nil {
		t.Fatal(err)
	}
	ref, _ := NewArtifactRef("task.json", []byte("x"))
	got, err := strictjson.Decode[ArtifactRef]([]byte(`{"path":"task.json","size":1,"sha256":"` + ref.SHA256 + `"}`))
	if err != nil || got != ref {
		t.Fatalf("Decode = %+v, %v", got, err)
	}
	if _, err := strictjson.Decode[ArtifactRef]([]byte(`{"path":"task.json","size":1}`)); !errors.Is(err, strictjson.ErrMissingMember) {
		t.Errorf("missing sha256: %v", err)
	}
	if _, err := strictjson.Decode[ArtifactRef]([]byte(`{"path":"../task.json","size":1,"sha256":"` + ref.SHA256 + `"}`)); !errors.Is(err, strictjson.ErrInvalidValue) {
		t.Errorf("bad path: %v", err)
	}
}

func TestLayout(t *testing.T) {
	checks := []struct{ got, want string }{
		{RoleDefinitionPath(RolePlanner), "definitions/roles/planner.md"},
		{RoleDefinitionPath(RoleEvaluator), "definitions/roles/evaluator.md"},
		{PlanPath(1), "plans/rev-0001/plan.json"},
		{PlanPath(12), "plans/rev-0012/plan.json"},
		{AttemptOutputPath("attempt-0123456789abcdef", 1), "attempts/attempt-0123456789abcdef/turns/0001/output.json"},
		{AttemptOutputPath("attempt-0123456789abcdef", 23), "attempts/attempt-0123456789abcdef/turns/0023/output.json"},
		{AttemptDir("attempt-0123456789abcdef"), "attempts/attempt-0123456789abcdef"},
		{AttemptBindingPath("attempt-0123456789abcdef"), "attempts/attempt-0123456789abcdef/attempt.json"},
		{TurnDir("attempt-0123456789abcdef", 1), "attempts/attempt-0123456789abcdef/turns/0001"},
		{TurnRecordPath("attempt-0123456789abcdef", 1), "attempts/attempt-0123456789abcdef/turns/0001/turn.json"},
		{TurnRecordPath("attempt-0123456789abcdef", 9999), "attempts/attempt-0123456789abcdef/turns/9999/turn.json"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
		if err := ValidateRunPath(c.got); err != nil {
			t.Errorf("layout path %q is not a valid Run path: %v", c.got, err)
		}
		if IsReservedPath(c.got) {
			t.Errorf("layout path %q must not be reserved", c.got)
		}
	}
	// The three Turn logs are valid Run paths, and reserved: they are never
	// artifacts.
	for _, name := range []LogName{LogStdout, LogStderr, LogEvents} {
		p := TurnLogPath("attempt-0123456789abcdef", 1, name)
		if want := "attempts/attempt-0123456789abcdef/turns/0001/" + string(name); p != want {
			t.Errorf("TurnLogPath = %q, want %q", p, want)
		}
		if err := ValidateRunPath(p); err != nil {
			t.Errorf("Turn log path %q is not a valid Run path: %v", p, err)
		}
		if !IsReservedPath(p) {
			t.Errorf("Turn log path %q must be reserved", p)
		}
	}
	for _, p := range []string{TaskPath, ManifestPath, PolicyPath, EventsPath, SnapshotPath, LockPath, DefinitionsDir, LogsDir, WorktreesDir} {
		if err := ValidateRunPath(p); err != nil {
			t.Errorf("layout constant %q is not a valid Run path: %v", p, err)
		}
	}
	if TaskPath != "task.json" || ManifestPath != "manifest.json" || PolicyPath != "policy.json" ||
		EventsPath != "events.jsonl" || SnapshotPath != "state.json" || LockPath != "run.lock" ||
		DefinitionsDir != "definitions" || LogsDir != "logs" || WorktreesDir != "worktrees" {
		t.Error("layout constants differ from SPEC §12")
	}
	if LogStdout != "stdout.log" || LogStderr != "stderr.log" || LogEvents != "events.jsonl" {
		t.Error("the Turn log names differ from SPEC §12")
	}
}

func TestIsReservedPath(t *testing.T) {
	for _, p := range []string{
		"events.jsonl", "state.json", "run.lock", "logs", "logs/a.log", "logs/attempt-1/stdout.log", "worktrees",
		"worktrees/phase-01/README.md",
	} {
		if !IsReservedPath(p) {
			t.Errorf("IsReservedPath(%q) = false", p)
		}
	}
	for _, p := range []string{
		"task.json", "manifest.json", "policy.json", "plans/rev-0001/plan.json", "definitions/roles/planner.md",
		"logs2/a", "mylogs/a", "events.jsonl.bak", "attempts/attempt-0123456789abcdef/logs/x", "", "state.json/x",
		"a/events.jsonl",
	} {
		if IsReservedPath(p) {
			t.Errorf("IsReservedPath(%q) = true", p)
		}
	}
}

// ---------------------------------------------------------------------------
// M1a: layout of the Turn files
// ---------------------------------------------------------------------------

func TestTurnRecordPathRoundTrip(t *testing.T) {
	id := AttemptID("attempt-0123456789abcdef")
	other := AttemptID("attempt-fedcba9876543210")
	for _, n := range []int{1, 2, 9, 10, 99, 100, 999, 1000, 4321, 9999} {
		p := TurnRecordPath(id, n)
		if err := ValidateRunPath(p); err != nil {
			t.Errorf("TurnRecordPath(%d) = %q is not a valid Run path: %v", n, p, err)
		}
		if got, ok := ParseTurnRecordPath(id, p); !ok || got != n {
			t.Errorf("ParseTurnRecordPath(%q) = %d, %v, want %d", p, got, ok, n)
		}
		if _, ok := ParseTurnRecordPath(other, p); ok {
			t.Errorf("ParseTurnRecordPath accepted %q for another Attempt", p)
		}
	}
	prefix := "attempts/" + string(id) + "/turns/"
	for _, p := range []string{
		"",
		TaskPath,
		prefix + "0000/turn.json",  // turn 0
		prefix + "10000/turn.json", // five digits
		prefix + "00001/turn.json", // leading zeros
		prefix + "001/turn.json",   // unpadded
		prefix + "1/turn.json",
		prefix + "+001/turn.json",
		prefix + "-001/turn.json",
		prefix + " 001/turn.json",
		prefix + "0x01/turn.json",
		prefix + "1e01/turn.json",
		prefix + "abcd/turn.json",
		prefix + "/turn.json",
		prefix + "0001/output.json",
		prefix + "0001/turn.json/",
		prefix + "0001/turn.json/x",
		prefix + "0001/x/turn.json",
		prefix + "0001/Turn.json",
		"/" + prefix + "0001/turn.json",
		"x/" + prefix + "0001/turn.json",
		"attempts/" + string(id) + "/turn.json",
		"attempts/" + string(id) + "/turns/0001",
		"attempts/" + string(id) + "/attempt.json",
		strings.Repeat("a", 5),
	} {
		if got, ok := ParseTurnRecordPath(id, p); ok || got != 0 {
			t.Errorf("ParseTurnRecordPath(%q) = %d, %v, want no match", p, got, ok)
		}
	}
	// The same Turn number that AttemptOutputPath uses names the Turn files.
	if got, want := TurnDir(id, 7), "attempts/"+string(id)+"/turns/0007"; got != want {
		t.Errorf("TurnDir = %q, want %q", got, want)
	}
	if !strings.HasPrefix(AttemptOutputPath(id, 7), TurnDir(id, 7)+"/") || !strings.HasPrefix(TurnRecordPath(id, 7), TurnDir(id, 7)+"/") {
		t.Error("the output and the Turn record are not in the Turn directory")
	}
}

func TestIsReservedPathCoversTheTurnLogs(t *testing.T) {
	id := "attempt-0123456789abcdef"
	for _, name := range []string{"stdout.log", "stderr.log", "events.jsonl"} {
		for _, p := range []string{
			"attempts/" + id + "/turns/0001/" + name,
			"attempts/" + id + "/turns/0042/" + name,
			"attempts/x/turns/y/" + name, // the shape is what counts
		} {
			if !IsTurnLogPath(p) {
				t.Errorf("IsTurnLogPath(%q) = false", p)
			}
			if !IsReservedPath(p) {
				t.Errorf("IsReservedPath(%q) = false", p)
			}
		}
	}
	for _, p := range []string{
		"attempts/" + id + "/turns/0001/output.json",
		"attempts/" + id + "/turns/0001/turn.json",
		"attempts/" + id + "/attempt.json",
		"attempts/" + id + "/turns/0001/stdout.log.bak",
		"attempts/" + id + "/turns/0001/Stdout.log",
		"attempts/" + id + "/turns/0001/stdout",
		"attempts/" + id + "/turns/0001/events.json",
		"attempts/" + id + "/turns/0001/x/stdout.log", // one level too deep
		"attempts/" + id + "/turns/stdout.log",        // one level too shallow
		"attempts/" + id + "/stdout.log",
		"attempts/" + id + "/evidence/stdout.log",
		"attempts/" + id + "/turns/0001/stdout.log/x",
		"attempts//turns/0001/stdout.log",          // empty segment
		"attempts/" + id + "/turns//stdout.log",    // empty segment
		"attempt/" + id + "/turns/0001/stdout.log", // another top-level name
		"x/attempts/" + id + "/turns/0001/stdout.log",
		"plans/" + id + "/turns/0001/stdout.log",
		"interactions/" + id + "/turns/0001/stdout.log",
		"",
	} {
		if IsTurnLogPath(p) {
			t.Errorf("IsTurnLogPath(%q) = true", p)
		}
		// None of these is reserved either, because none is under logs or
		// worktrees and none is one of the three files.
		if IsReservedPath(p) {
			t.Errorf("IsReservedPath(%q) = true", p)
		}
	}
	// output.json and turn.json of a Turn stay ordinary artifacts.
	for _, p := range []string{AttemptOutputPath(AttemptID(id), 1), TurnRecordPath(AttemptID(id), 1), AttemptBindingPath(AttemptID(id))} {
		if IsReservedPath(p) {
			t.Errorf("IsReservedPath(%q) = true, want an artifact path", p)
		}
	}
}

// ---------------------------------------------------------------------------
// M1a: the value types of a Turn
// ---------------------------------------------------------------------------

func TestTurnValueTypesFollowTheContractConvention(t *testing.T) {
	for _, typ := range []reflect.Type{
		reflect.TypeFor[Usage](),
		reflect.TypeFor[StopStage](),
		reflect.TypeFor[ToolServer](),
		reflect.TypeFor[LaunchReceipt](),
		reflect.TypeFor[PermissionDenial](),
		reflect.TypeFor[ReceiptMismatch](),
	} {
		t.Run(typ.Name(), func(t *testing.T) {
			if err := strictjson.CheckContractType(typ); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestTurnEnumerationWireValues(t *testing.T) {
	wire := func(values ...string) map[string]bool {
		m := make(map[string]bool)
		for _, v := range values {
			m[v] = true
		}
		return m
	}
	check := func(name string, got []string, want map[string]bool) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s has %d values, want %d", name, len(got), len(want))
		}
		for _, v := range got {
			if !want[v] {
				t.Errorf("%s has the unexpected value %q", name, v)
			}
		}
	}
	strs := func(n int, f func(i int) string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = f(i)
		}
		return out
	}
	forms, customizations, causes, actions, fields := UsageForms(), Customizations(), StopCauses(), StopActions(), ReceiptFields()
	check("UsageForm", strs(len(forms), func(i int) string { return string(forms[i]) }), wire("turn", "session_cumulative"))
	check("Customization", strs(len(customizations), func(i int) string { return string(customizations[i]) }), wire("inherit", "isolated"))
	check("StopCause", strs(len(causes), func(i int) string { return string(causes[i]) }),
		wire("cancelled", "turn_timeout", "startup_timeout", "receipt_mismatch"))
	check("StopAction", strs(len(actions), func(i int) string { return string(actions[i]) }),
		wire("interrupt", "terminate", "kill", "cleanup"))
	check("ReceiptField", strs(len(fields), func(i int) string { return string(fields[i]) }),
		wire("workingDirectory", "sessionId", "tools", "permissionMode"))
	// The returned slices are copies.
	forms[0], causes[0], actions[0] = "x", "x", "x"
	if UsageForms()[0] == "x" || StopCauses()[0] == "x" || StopActions()[0] == "x" {
		t.Error("an enumeration function returns its internal slice")
	}
	// The wire value of the customization is the configuration value.
	if CustomizationInherit.String() != "inherit" || CustomizationIsolated.String() != "isolated" {
		t.Error("the customization values differ from SPEC §14")
	}
}

func TestUsageIsZeroAndValidate(t *testing.T) {
	i := func(v int64) *int64 { return &v }
	if !(Usage{}).IsZero() || (Usage{}).Validate() != nil {
		t.Error("the zero Usage must be zero and valid: it means not reported")
	}
	for _, u := range []Usage{
		{Form: UsageFormTurn},
		{InputTokens: i(0)},
		{OutputTokens: i(0)},
		{CacheCreationInputTokens: i(0)},
		{CacheReadInputTokens: i(0)},
		{CostUSD: new(float64)},
	} {
		if u.IsZero() {
			t.Errorf("%+v is zero, but a member is set", u)
		}
	}
	// A reported zero is valid.
	if err := (Usage{InputTokens: i(0), CostUSD: new(float64), Form: UsageFormTurn}).Validate(); err != nil {
		t.Errorf("reported zeros: %v", err)
	}
	for _, tc := range []struct {
		name  string
		usage Usage
		ptr   string
	}{
		{"a negative count", Usage{OutputTokens: i(-1), Form: UsageFormTurn}, "/outputTokens"},
		{"a NaN cost", Usage{CostUSD: func() *float64 { v := nanValue(); return &v }(), Form: UsageFormTurn}, "/costUsd"},
		{"an infinite cost", Usage{CostUSD: func() *float64 { v := infValue(); return &v }(), Form: UsageFormTurn}, "/costUsd"},
		{"a negative cost", Usage{CostUSD: func() *float64 { v := -0.01; return &v }(), Form: UsageFormTurn}, "/costUsd"},
		{"values without a form", Usage{InputTokens: i(1)}, "/form"},
		{"a form without values", Usage{Form: UsageFormSessionCumulative}, "/form"},
		{"an unknown form", Usage{InputTokens: i(1), Form: "yearly"}, "/form"},
	} {
		err := tc.usage.Validate()
		if err == nil {
			t.Errorf("%s: Validate accepted %+v", tc.name, tc.usage)
			continue
		}
		wantIs(t, err, strictjson.ErrInvalidValue)
		if got, ok := pointerOf(err); !ok || got != tc.ptr {
			t.Errorf("%s: JSON Pointer %q (found %v), want %q", tc.name, got, ok, tc.ptr)
		}
	}
}

func TestUsageJSONKeepsAReportedZero(t *testing.T) {
	zero := int64(0)
	u := Usage{CacheReadInputTokens: &zero, Form: UsageFormTurn}
	b, err := strictjson.Encode(u)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"cacheReadInputTokens":0,"form":"turn"}` {
		t.Errorf("the encoding is %s", b)
	}
	got, err := strictjson.Decode[Usage](b)
	if err != nil {
		t.Fatal(err)
	}
	if got.CacheReadInputTokens == nil || *got.CacheReadInputTokens != 0 || got.InputTokens != nil || got.CostUSD != nil {
		t.Errorf("Decode = %+v, want only the cache read count, present and 0", got)
	}
	// The zero Usage is absent from the JSON of a type that holds it.
	b, err = strictjson.Encode(struct {
		Usage Usage `json:"usage,omitzero"`
	}{})
	if err != nil || string(b) != `{}` {
		t.Errorf("a zero Usage is encoded as %s, %v", b, err)
	}
	for name, doc := range map[string]string{
		"null count":          `{"inputTokens":null,"form":"turn"}`,
		"null form":           `{"inputTokens":1,"form":null}`,
		"unknown member":      `{"inputTokens":1,"form":"turn","extra":1}`,
		"negative count":      `{"inputTokens":-1,"form":"turn"}`,
		"a fractional count":  `{"inputTokens":1.5,"form":"turn"}`,
		"a string count":      `{"inputTokens":"1","form":"turn"}`,
		"a negative cost":     `{"costUsd":-1,"form":"turn"}`,
		"no form":             `{"inputTokens":1}`,
		"an unknown form":     `{"inputTokens":1,"form":"hourly"}`,
		"an empty form":       `{"inputTokens":1,"form":""}`,
		"a form without data": `{"form":"turn"}`,
	} {
		if _, err := strictjson.Decode[Usage]([]byte(doc)); err == nil {
			t.Errorf("%s: Decode accepted %s", name, doc)
		}
	}
	// Marshaling a value with an unknown form fails.
	if _, err := strictjson.Encode(Usage{InputTokens: &zero, Form: "hourly"}); err == nil {
		t.Error("Encode accepted an unknown form")
	}
}

func TestUsageCloneSharesNothing(t *testing.T) {
	i1, i2, i3, i4, c := int64(1), int64(2), int64(3), int64(4), 0.5
	orig := Usage{InputTokens: &i1, OutputTokens: &i2, CacheCreationInputTokens: &i3, CacheReadInputTokens: &i4, CostUSD: &c, Form: UsageFormTurn}
	clone := orig.Clone()
	if !reflect.DeepEqual(orig, clone) {
		t.Fatalf("Clone = %+v, want %+v", clone, orig)
	}
	for name, pair := range map[string][2]*int64{
		"InputTokens": {orig.InputTokens, clone.InputTokens}, "OutputTokens": {orig.OutputTokens, clone.OutputTokens},
		"CacheCreationInputTokens": {orig.CacheCreationInputTokens, clone.CacheCreationInputTokens},
		"CacheReadInputTokens":     {orig.CacheReadInputTokens, clone.CacheReadInputTokens},
	} {
		if pair[0] == pair[1] {
			t.Errorf("%s: Clone shares the pointer target", name)
		}
	}
	if orig.CostUSD == clone.CostUSD {
		t.Error("CostUSD: Clone shares the pointer target")
	}
	*clone.InputTokens, *clone.CostUSD = 99, 99
	if *orig.InputTokens != 1 || *orig.CostUSD != 0.5 {
		t.Error("changing the clone changed the original")
	}
	if got := (Usage{}).Clone(); !got.IsZero() {
		t.Errorf("the clone of the zero Usage is %+v", got)
	}
}

func TestStopStageValidate(t *testing.T) {
	at := time.Date(2026, 11, 28, 1, 2, 3, 456, time.UTC)
	if err := (StopStage{Action: StopActionInterrupt, At: at}).Validate(); err != nil {
		t.Errorf("a valid stage: %v", err)
	}
	for _, tc := range []struct {
		name  string
		stage StopStage
		ptr   string
	}{
		{"an unknown action", StopStage{Action: "pause", At: at}, "/action"},
		{"an empty action", StopStage{At: at}, "/action"},
		{"a zero time", StopStage{Action: StopActionKill}, "/at"},
		{"a time in another zone", StopStage{Action: StopActionKill, At: at.In(time.FixedZone("JST", 9*3600))}, "/at"},
		{"a time in a fixed UTC zone", StopStage{Action: StopActionKill, At: at.In(time.FixedZone("UTC", 0))}, "/at"},
	} {
		err := tc.stage.Validate()
		if err == nil {
			t.Errorf("%s: Validate accepted %+v", tc.name, tc.stage)
			continue
		}
		wantIs(t, err, strictjson.ErrInvalidValue)
		if got, ok := pointerOf(err); !ok || got != tc.ptr {
			t.Errorf("%s: JSON Pointer %q (found %v), want %q", tc.name, got, ok, tc.ptr)
		}
	}
	b, err := strictjson.Encode(StopStage{Action: StopActionCleanup, At: at})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"action":"cleanup","at":"2026-11-28T01:02:03.000000456Z"}` {
		t.Errorf("the encoding is %s", b)
	}
	got, err := strictjson.Decode[StopStage](b)
	if err != nil || !got.At.Equal(at) || got.Action != StopActionCleanup {
		t.Errorf("Decode = %+v, %v", got, err)
	}
	for name, doc := range map[string]string{
		"an offset":      `{"action":"kill","at":"2026-11-28T10:02:03+09:00"}`,
		"no time":        `{"action":"kill"}`,
		"a null time":    `{"action":"kill","at":null}`,
		"unknown action": `{"action":"halt","at":"2026-11-28T01:02:03Z"}`,
	} {
		if _, err := strictjson.Decode[StopStage]([]byte(doc)); err == nil {
			t.Errorf("%s: Decode accepted %s", name, doc)
		}
	}
}

func TestReceiptLimits(t *testing.T) {
	text := func(n int) string { return strings.Repeat("a", n) }
	list := func(n, entry int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = text(entry)
		}
		return out
	}
	// At the limit: every member is full.
	full := LaunchReceipt{
		Model: text(MaxReceiptTextBytes), WorkingDirectory: text(MaxReceiptTextBytes), SessionID: text(MaxReceiptTextBytes),
		HostVersion: text(MaxReceiptTextBytes), PermissionMode: text(MaxReceiptTextBytes), CredentialSource: text(MaxReceiptTextBytes),
		Tools: list(MaxReceiptListLen, MaxReceiptEntryBytes), Extensions: list(MaxReceiptListLen, MaxReceiptEntryBytes),
		Truncated: true,
	}
	for range MaxReceiptListLen {
		full.ToolServers = append(full.ToolServers, ToolServer{Name: text(MaxReceiptEntryBytes), Status: text(MaxReceiptEntryBytes)})
	}
	if err := full.Validate(); err != nil {
		t.Fatalf("a receipt at every limit: %v", err)
	}

	// One over the limit, member by member.
	over := []struct {
		name   string
		mutate func(r *LaunchReceipt)
		ptr    string
	}{
		{"model", func(r *LaunchReceipt) { r.Model = text(MaxReceiptTextBytes + 1) }, "/model"},
		{"working directory", func(r *LaunchReceipt) { r.WorkingDirectory = text(MaxReceiptTextBytes + 1) }, "/workingDirectory"},
		{"session ID", func(r *LaunchReceipt) { r.SessionID = text(MaxReceiptTextBytes + 1) }, "/sessionId"},
		{"host version", func(r *LaunchReceipt) { r.HostVersion = text(MaxReceiptTextBytes + 1) }, "/hostVersion"},
		{"permission mode", func(r *LaunchReceipt) { r.PermissionMode = text(MaxReceiptTextBytes + 1) }, "/permissionMode"},
		{"credential source", func(r *LaunchReceipt) { r.CredentialSource = text(MaxReceiptTextBytes + 1) }, "/credentialSource"},
		{"too many tools", func(r *LaunchReceipt) { r.Tools = list(MaxReceiptListLen+1, 1) }, "/tools"},
		{"a long tool name", func(r *LaunchReceipt) { r.Tools[7] = text(MaxReceiptEntryBytes + 1) }, "/tools/7"},
		{"too many extensions", func(r *LaunchReceipt) { r.Extensions = list(MaxReceiptListLen+1, 1) }, "/extensions"},
		{"a long extension name", func(r *LaunchReceipt) { r.Extensions[3] = text(MaxReceiptEntryBytes + 1) }, "/extensions/3"},
		{"too many tool servers", func(r *LaunchReceipt) {
			r.ToolServers = append(r.ToolServers, ToolServer{Name: "extra"})
		}, "/toolServers"},
		{"a long tool server name", func(r *LaunchReceipt) { r.ToolServers[2].Name = text(MaxReceiptEntryBytes + 1) }, "/toolServers/2/name"},
		{"a long tool server status", func(r *LaunchReceipt) { r.ToolServers[4].Status = text(MaxReceiptEntryBytes + 1) }, "/toolServers/4/status"},
		{"an empty tool server name", func(r *LaunchReceipt) { r.ToolServers[5].Name = "" }, "/toolServers/5/name"},
		{"invalid UTF-8 in a text", func(r *LaunchReceipt) { r.Model = "a\xffb" }, "/model"},
		{"invalid UTF-8 in a tool name", func(r *LaunchReceipt) { r.Tools[0] = "a\xffb" }, "/tools/0"},
		{"invalid UTF-8 in a status", func(r *LaunchReceipt) { r.ToolServers[0].Status = "a\xffb" }, "/toolServers/0/status"},
	}
	for _, tc := range over {
		t.Run(tc.name, func(t *testing.T) {
			r := full.Clone()
			tc.mutate(&r)
			err := r.Validate()
			if err == nil {
				t.Fatal("Validate accepted the receipt")
			}
			wantIs(t, err, strictjson.ErrInvalidValue)
			if got, ok := pointerOf(err); !ok || got != tc.ptr {
				t.Errorf("JSON Pointer %q (found %v), want %q; error: %v", got, ok, tc.ptr, err)
			}
		})
	}
	if err := (LaunchReceipt{}).Validate(); err != nil {
		t.Errorf("the zero receipt: %v", err)
	}
}

func TestReceiptIsZeroCloneAndJSONAgreeOnEmptyLists(t *testing.T) {
	// A list that the host reported as empty is present and empty. It differs
	// from a list that was not reported, in IsZero, in Clone and in the JSON.
	if !(LaunchReceipt{}).IsZero() {
		t.Fatal("the zero receipt is not zero")
	}
	for name, r := range map[string]LaunchReceipt{
		"empty tools":        {Tools: []string{}},
		"empty extensions":   {Extensions: []string{}},
		"empty tool servers": {ToolServers: []ToolServer{}},
		"a sandbox state":    {SandboxEnabled: new(bool)},
		"truncated":          {Truncated: true},
		"a model":            {Model: "m"},
	} {
		if r.IsZero() {
			t.Errorf("%s: IsZero is true", name)
		}
		clone := r.Clone()
		if !reflect.DeepEqual(r, clone) || clone.IsZero() {
			t.Errorf("%s: Clone = %#v, want %#v", name, clone, r)
		}
		b, err := strictjson.Encode(r)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(b) == `{}` {
			t.Errorf("%s: a receipt that is not zero is encoded as {}", name)
		}
		got, err := strictjson.Decode[LaunchReceipt](b)
		if err != nil || !reflect.DeepEqual(got, r) {
			t.Errorf("%s: round trip = %#v, %v, want %#v", name, got, err, r)
		}
	}
	// The zero receipt and the clone of a nil list stay absent.
	b, err := strictjson.Encode(struct {
		Receipt LaunchReceipt `json:"receipt,omitzero"`
	}{})
	if err != nil || string(b) != `{}` {
		t.Errorf("a zero receipt is encoded as %s, %v", b, err)
	}
	if c := (LaunchReceipt{Model: "m"}).Clone(); c.Tools != nil || c.Extensions != nil || c.ToolServers != nil {
		t.Errorf("Clone turned a nil list into an empty one: %#v", c)
	}
	// A reported false sandbox state stays present.
	off := false
	b, err = strictjson.Encode(LaunchReceipt{SandboxEnabled: &off})
	if err != nil || string(b) != `{"sandboxEnabled":false}` {
		t.Errorf("a false sandbox state is encoded as %s, %v", b, err)
	}
}

func TestReceiptCloneSharesNothing(t *testing.T) {
	on := true
	orig := LaunchReceipt{
		Model: "m", Tools: []string{"Read", "Bash"}, Extensions: []string{"x"},
		ToolServers: []ToolServer{{Name: "srv", Status: "connected"}}, SandboxEnabled: &on,
	}
	clone := orig.Clone()
	if !reflect.DeepEqual(orig, clone) {
		t.Fatalf("Clone = %#v, want %#v", clone, orig)
	}
	clone.Tools[0] = "changed"
	clone.Extensions[0] = "changed"
	clone.ToolServers[0].Name = "changed"
	*clone.SandboxEnabled = false
	if orig.Tools[0] != "Read" || orig.Extensions[0] != "x" || orig.ToolServers[0].Name != "srv" || !*orig.SandboxEnabled {
		t.Errorf("changing the clone changed the original: %#v", orig)
	}
	clone.Tools = append(clone.Tools, "more")
	if len(orig.Tools) != 2 {
		t.Error("appending to the clone changed the original")
	}
}

func TestReceiptMismatchAndPermissionDenialValidate(t *testing.T) {
	long := strings.Repeat("a", MaxReceiptTextBytes+1)
	atLimit := strings.Repeat("a", MaxReceiptTextBytes)
	if err := (ReceiptMismatch{Field: ReceiptFieldTools, Expected: atLimit, Reported: atLimit}).Validate(); err != nil {
		t.Errorf("a mismatch at the limit: %v", err)
	}
	if err := (ReceiptMismatch{Field: ReceiptFieldSessionID}).Validate(); err != nil {
		t.Errorf("a mismatch with empty texts: %v", err)
	}
	for _, tc := range []struct {
		name string
		m    ReceiptMismatch
		ptr  string
	}{
		{"an unknown field", ReceiptMismatch{Field: "cwd"}, "/field"},
		{"no field", ReceiptMismatch{}, "/field"},
		{"a long expected value", ReceiptMismatch{Field: ReceiptFieldTools, Expected: long}, "/expected"},
		{"a long reported value", ReceiptMismatch{Field: ReceiptFieldTools, Reported: long}, "/reported"},
		{"invalid UTF-8", ReceiptMismatch{Field: ReceiptFieldTools, Reported: "a\xffb"}, "/reported"},
	} {
		err := tc.m.Validate()
		if err == nil {
			t.Errorf("%s: Validate accepted %+v", tc.name, tc.m)
			continue
		}
		wantIs(t, err, strictjson.ErrInvalidValue)
		if got, ok := pointerOf(err); !ok || got != tc.ptr {
			t.Errorf("%s: JSON Pointer %q (found %v), want %q", tc.name, got, ok, tc.ptr)
		}
	}

	name := strings.Repeat("t", MaxReceiptEntryBytes)
	if err := (PermissionDenial{Tool: name, ToolUseID: name}).Validate(); err != nil {
		t.Errorf("a denial at the limit: %v", err)
	}
	if err := (PermissionDenial{Tool: "Bash"}).Validate(); err != nil {
		t.Errorf("a denial without a tool use ID: %v", err)
	}
	for _, tc := range []struct {
		name string
		d    PermissionDenial
		ptr  string
	}{
		{"no tool", PermissionDenial{ToolUseID: "u"}, "/tool"},
		{"a long tool", PermissionDenial{Tool: name + "x"}, "/tool"},
		{"a long tool use ID", PermissionDenial{Tool: "Bash", ToolUseID: name + "x"}, "/toolUseId"},
		{"invalid UTF-8", PermissionDenial{Tool: "a\xffb"}, "/tool"},
	} {
		err := tc.d.Validate()
		if err == nil {
			t.Errorf("%s: Validate accepted %+v", tc.name, tc.d)
			continue
		}
		wantIs(t, err, strictjson.ErrInvalidValue)
		if got, ok := pointerOf(err); !ok || got != tc.ptr {
			t.Errorf("%s: JSON Pointer %q (found %v), want %q", tc.name, got, ok, tc.ptr)
		}
	}
	// The tool input is not part of a refusal: the type has no such member.
	for f := range reflect.TypeFor[PermissionDenial]().Fields() {
		if strings.Contains(strings.ToLower(f.Name), "input") {
			t.Errorf("PermissionDenial has the member %s; the tool input stays in the raw log", f.Name)
		}
	}
	// A wrong enumeration value is refused when marshaled and unmarshaled.
	if _, err := strictjson.Encode(ReceiptMismatch{Field: "cwd"}); err == nil {
		t.Error("Encode accepted an unknown receipt field")
	}
	if _, err := strictjson.Decode[ReceiptMismatch]([]byte(`{"field":"cwd","expected":"","reported":""}`)); err == nil {
		t.Error("Decode accepted an unknown receipt field")
	}
}

// R-RUN-04: a role definition with a NUL byte is refused, wherever the byte is,
// because a command line cannot carry it and every launch would fail. The other
// rules of the validation are not touched.
func TestValidateRoleDefinitionsRejectsANULByte(t *testing.T) {
	good := func() []RoleDefinition {
		defs := make([]RoleDefinition, 0, len(Roles()))
		for _, r := range Roles() {
			defs = append(defs, RoleDefinition{Role: r, Content: []byte("the definition of " + string(r) + "\n")})
		}
		return defs
	}
	if err := ValidateRoleDefinitions(good()); err != nil {
		t.Fatalf("the definitions of the test are invalid: %v", err)
	}
	for _, tt := range []struct {
		name    string
		content string
	}{
		{"only a NUL byte", "\x00"},
		{"at the start", "\x00text"},
		{"in the middle", "text\x00text"},
		{"at the end", "text\x00"},
		{"valid UTF-8 around it", "日本語\x00§\n"},
	} {
		for i, r := range Roles() {
			t.Run(tt.name+" for "+string(r), func(t *testing.T) {
				defs := good()
				defs[i].Content = []byte(tt.content)
				err := ValidateRoleDefinitions(defs)
				if !errors.Is(err, ErrInvalidRoleDefinition) {
					t.Fatalf("ValidateRoleDefinitions = %v, want ErrInvalidRoleDefinition", err)
				}
				if !strings.Contains(err.Error(), string(r)) || !strings.Contains(err.Error(), "NUL") {
					t.Errorf("the error %q does not name the role %s and the NUL byte", err, r)
				}
			})
		}
	}
}
