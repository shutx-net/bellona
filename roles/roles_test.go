package roles

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/domain"
)

func TestDefinitionsAreValidAndInRoleOrder(t *testing.T) {
	defs := Definitions()
	if err := domain.ValidateRoleDefinitions(defs); err != nil {
		t.Fatalf("the embedded definitions are invalid: %v", err)
	}
	if len(defs) != 4 {
		t.Fatalf("%d definitions, want 4", len(defs))
	}
	for i, r := range domain.Roles() {
		if defs[i].Role != r {
			t.Errorf("definition %d is for %s, want %s", i, defs[i].Role, r)
		}
		text := string(defs[i].Content)
		if !strings.HasPrefix(text, "# ") || !strings.Contains(strings.ToLower(text), strings.ToLower(string(r))) {
			t.Errorf("the definition of %s does not look like a definition of that role:\n%s", r, text)
		}
		if !strings.HasSuffix(text, "\n") {
			t.Errorf("the definition of %s does not end with a newline", r)
		}
		// The Implementer is the one role that M1b launches with a definition of its own
		// (TestImplementerDefinition). The other three are M0 placeholders until the milestones
		// that launch them.
		if r == domain.RoleImplementer {
			continue
		}
		if !strings.Contains(text, "placeholder") {
			t.Errorf("the definition of %s does not say that it is a placeholder:\n%s", r, text)
		}
	}
	// The four definitions differ, so that a change of one is detectable.
	seen := make(map[string]domain.Role)
	for _, d := range defs {
		if other, ok := seen[string(d.Content)]; ok {
			t.Errorf("the definitions of %s and %s are identical", d.Role, other)
		}
		seen[string(d.Content)] = d.Role
	}
}

// adapterRoleDefinitionLimit is the longest role definition that the Claude Code adapter
// accepts (maxRoleDefinitionBytes in internal/runtime/claudecode, which this package cannot
// import: the host takes the definition as one argument of the command line). The end to end
// tests of internal/engine create Runs with the real definitions, and Create refuses one that
// is longer.
const adapterRoleDefinitionLimit = 131071

// implementerContract is what the definition of the Implementer must keep saying: the role
// contract of SPEC §4, §8, §11.1 and §13 in the words that the agent reads. Each entry is a
// phrase and the reason for it.
var implementerContract = []struct{ phrase, why string }{
	{"Git worktree that is your working directory", "work only in the given worktree"},
	{"not the user's working tree", "never in the user's working tree"},
	{"change scope", "work within the change scope"},
	{"needs_replan", "a file outside the scope is reported, not edited"},
	{"protected", "protected files need a step that names them"},
	{"actual change set", "the engine snapshots the actual change set"},
	{"Do not start other agents", "no delegation (SPEC §11.1)"},
	{"refused", "refusals of the host are evidence, not something to work around"},
	{"not evidence", "the Implementer's own runs are no evidence"},
	{"`implemented`", "the status that the plan relies on"},
	{"`blocked`", "a status other than implemented is reported honestly"},
	{"`failed`", "a status other than implemented is reported honestly"},
	{"reportedChangedFiles", "the member that the engine compares with the diff"},
	{"`issues`", "refusals and doubts are listed"},
	{"Report honestly", "the report is honest, and the engine verifies it"},
}

// The Implementer has the real definition of M1b: not a placeholder, valid text of a size that
// the adapter accepts, and it states the role contract. The text is the same for every Attempt
// (R-RUN-08), so it names no Phase and no Run.
func TestImplementerDefinition(t *testing.T) {
	var def domain.RoleDefinition
	for _, d := range Definitions() {
		if d.Role == domain.RoleImplementer {
			def = d
		}
	}
	text := string(def.Content)
	if text == "" {
		t.Fatal("there is no definition of the Implementer")
	}
	if strings.Contains(strings.ToLower(text), "placeholder") || strings.Contains(text, "M0") {
		t.Errorf("the definition of the Implementer is still a placeholder:\n%s", text)
	}
	if !utf8.Valid(def.Content) || bytes.IndexByte(def.Content, 0) >= 0 {
		t.Error("the definition is not valid UTF-8 text without NUL bytes")
	}
	if len(def.Content) > adapterRoleDefinitionLimit || len(def.Content) > domain.MaxRoleDefinitionBytes {
		t.Errorf("the definition has %d bytes, the adapter accepts at most %d", len(def.Content), adapterRoleDefinitionLimit)
	}
	if !strings.HasPrefix(text, "# ") || !strings.HasSuffix(text, "\n") {
		t.Error("the definition does not start with a heading and end with a newline")
	}
	for _, c := range implementerContract {
		if !strings.Contains(text, c.phrase) {
			t.Errorf("the definition does not contain %q (%s)", c.phrase, c.why)
		}
	}
	for _, prefix := range []string{"phase-", "attempt-", "run-"} {
		if strings.Contains(strings.ToLower(text), prefix) {
			t.Errorf("the definition contains %q: it is frozen into every Run and must not name a Phase, an Attempt or a Run", prefix)
		}
	}
	if err := domain.ValidateRoleDefinitions(Definitions()); err != nil {
		t.Errorf("the definitions are invalid: %v", err)
	}
}

func TestDefinitionsReturnFreshCopies(t *testing.T) {
	first := Definitions()
	want := make([][]byte, len(first))
	for i, d := range first {
		want[i] = bytes.Clone(d.Content)
	}
	// Change the content of every definition and the slice itself.
	for i := range first {
		for j := range first[i].Content {
			first[i].Content[j] = 'X'
		}
	}
	first[0], first[1] = first[1], first[0]
	first[2].Content = nil

	second := Definitions()
	if err := domain.ValidateRoleDefinitions(second); err != nil {
		t.Fatalf("a later call is affected by changes to an earlier result: %v", err)
	}
	for i, d := range second {
		if !bytes.Equal(d.Content, want[i]) {
			t.Errorf("definition %d of a later call changed:\n%s", i, d.Content)
		}
	}
}

func TestValidateRoleDefinitionsRejects(t *testing.T) {
	good := Definitions
	tests := []struct {
		name   string
		mutate func([]domain.RoleDefinition) []domain.RoleDefinition
	}{
		{"nil", func([]domain.RoleDefinition) []domain.RoleDefinition { return nil }},
		{"three definitions", func(d []domain.RoleDefinition) []domain.RoleDefinition { return d[:3] }},
		{"five definitions", func(d []domain.RoleDefinition) []domain.RoleDefinition {
			return append(d, domain.RoleDefinition{Role: domain.RoleEvaluator, Content: []byte("x")})
		}},
		{"wrong order", func(d []domain.RoleDefinition) []domain.RoleDefinition {
			d[0], d[1] = d[1], d[0]
			return d
		}},
		{"duplicate role", func(d []domain.RoleDefinition) []domain.RoleDefinition {
			d[3].Role = domain.RoleCoordinator
			return d
		}},
		{"unknown role", func(d []domain.RoleDefinition) []domain.RoleDefinition {
			d[2].Role = "reviewer"
			return d
		}},
		{"empty role", func(d []domain.RoleDefinition) []domain.RoleDefinition {
			d[0].Role = ""
			return d
		}},
		{"empty content", func(d []domain.RoleDefinition) []domain.RoleDefinition {
			d[1].Content = []byte{}
			return d
		}},
		{"nil content", func(d []domain.RoleDefinition) []domain.RoleDefinition {
			d[2].Content = nil
			return d
		}},
		{"invalid UTF-8", func(d []domain.RoleDefinition) []domain.RoleDefinition {
			d[3].Content = []byte("ok \xff")
			return d
		}},
		{"over the limit", func(d []domain.RoleDefinition) []domain.RoleDefinition {
			d[0].Content = bytes.Repeat([]byte("a"), domain.MaxRoleDefinitionBytes+1)
			return d
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := domain.ValidateRoleDefinitions(tt.mutate(good()))
			if !errors.Is(err, domain.ErrInvalidRoleDefinition) {
				t.Errorf("ValidateRoleDefinitions = %v, want ErrInvalidRoleDefinition", err)
			}
		})
	}
	// The limit itself, and multi-byte text, are accepted.
	d := good()
	d[0].Content = bytes.Repeat([]byte("a"), domain.MaxRoleDefinitionBytes)
	d[1].Content = []byte("日本語 §\n")
	if !utf8.Valid(d[1].Content) {
		t.Fatal("test text is not UTF-8")
	}
	if err := domain.ValidateRoleDefinitions(d); err != nil {
		t.Errorf("a definition at the limit or with multi-byte text: %v", err)
	}
}
