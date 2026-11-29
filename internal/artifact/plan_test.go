package artifact

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// planSpecExample returns the JSON example of SPEC §8: the first json block
// after the heading "### Plan".
func planSpecExample(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "SPEC.md"))
	if err != nil {
		t.Fatalf("read SPEC.md: %v", err)
	}
	_, after, ok := strings.Cut(string(raw), "\n### Plan\n")
	if !ok {
		t.Fatal(`SPEC.md has no heading "### Plan"`)
	}
	_, rest, ok := strings.Cut(after, "```json\n")
	if !ok {
		t.Fatal("SPEC.md has no json block after the plan heading")
	}
	block, _, ok := strings.Cut(rest, "\n```")
	if !ok {
		t.Fatal("the json block of SPEC §8 is not closed")
	}
	return []byte(block)
}

// validPlanJSON is one Phase with every member, modelled on the SPEC §8 example.
const validPlanJSON = `{
  "schemaVersion": 1,
  "phases": [
    {
      "id": "phase-01",
      "title": "Implement authorization middleware",
      "goal": "Reject requests from authenticated users who lack the required permission",
      "dependsOn": [],
      "changeScope": ["internal/auth/**"],
      "contextFiles": ["internal/auth/session.go"],
      "steps": [
        {
          "file": "internal/auth/middleware.go",
          "action": "create",
          "detail": "Add middleware that checks the permission before calling the handler"
        }
      ],
      "constraints": ["Do not change the session cookie format"],
      "resources": {"exclusive": ["port:8080"]},
      "execution": {"effort": "high", "rationale": "Security-sensitive changes across authorization paths"},
      "evaluation": {"effort": "medium"},
      "acceptanceCriteria": [
        {
          "id": "AC-01",
          "description": "Authenticated users without permission receive HTTP 403",
          "verifiedBy": ["unit-tests", "evaluator"]
        }
      ],
      "verificationRefs": ["unit-tests", "lint"]
    }
  ],
  "finalEvaluation": {"effort": "high"}
}`

// validPlan returns a plan of three Phases: phase-02 depends on phase-01, and
// phase-03 on both. Every call returns an independent value.
func validPlan(t *testing.T) Plan {
	t.Helper()
	p, err := DecodePlan([]byte(validPlanJSON))
	if err != nil {
		t.Fatal(err)
	}
	second := PlanPhase{
		ID: "phase-02", Title: "Wire the middleware", Goal: "Install the middleware on the router",
		DependsOn:          []domain.PhaseID{"phase-01"},
		ChangeScope:        []string{"cmd/**", "*.md"},
		ContextFiles:       []string{},
		Steps:              []PlanStep{{File: "cmd/server/main.go", Action: StepModify, Detail: "Use the middleware"}},
		Constraints:        []string{},
		AcceptanceCriteria: []AcceptanceCriterion{},
		VerificationRefs:   []string{},
	}
	third := second
	third.ID = "phase-03"
	third.DependsOn = []domain.PhaseID{"phase-01", "phase-02"}
	p.Phases = append(p.Phases, second, third)
	if err := p.Validate(); err != nil {
		t.Fatalf("the valid plan is invalid: %v", err)
	}
	return p
}

func TestPlanSpecExampleDecodes(t *testing.T) {
	p, err := DecodePlan(planSpecExample(t))
	if err != nil {
		t.Fatalf("DecodePlan of the SPEC §8 example: %v", err)
	}
	if len(p.Phases) != 1 || p.Phases[0].ID != "phase-01" || p.FinalEvaluation == nil || p.FinalEvaluation.Effort != "high" {
		t.Errorf("plan = %+v", p)
	}
	// The example's own text is the plan that validPlanJSON is modelled on.
	ph := p.Phases[0]
	if !slices.Equal(ph.ChangeScope, []string{"internal/auth/**"}) || ph.Execution == nil || ph.Resources == nil ||
		len(ph.Resources.Exclusive) != 0 || ph.AcceptanceCriteria[0].ID != "AC-01" ||
		!slices.Equal(ph.AcceptanceCriteria[0].VerifiedBy, []string{"unit-tests", "evaluator"}) {
		t.Errorf("phase = %+v", ph)
	}
}

func TestPlanTypesFollowTheContractConvention(t *testing.T) {
	if err := strictjson.CheckContractType(reflect.TypeFor[Plan]()); err != nil {
		t.Errorf("CheckContractType(Plan) = %v", err)
	}
}

func TestPlanRoundTrip(t *testing.T) {
	p := validPlan(t)
	data, err := strictjson.EncodeIndent(p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodePlan(data)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, p) {
		t.Errorf("round trip = %+v, want %+v", got, p)
	}
	again, err := strictjson.EncodeIndent(got)
	if err != nil || string(again) != string(data) {
		t.Errorf("re-encoding differs:\n%s\n%s", again, data)
	}
	// An unset optional member is absent, never null.
	minimal := Plan{SchemaVersion: 1, Phases: []PlanPhase{{
		ID: "a", Title: "t", Goal: "g", DependsOn: []domain.PhaseID{}, ChangeScope: []string{"a"},
		ContextFiles: []string{}, Steps: []PlanStep{}, Constraints: []string{}, AcceptanceCriteria: []AcceptanceCriterion{},
		VerificationRefs: []string{},
	}}}
	data, err = strictjson.Encode(minimal)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"resources", "execution", "evaluation", "finalEvaluation", "rationale"} {
		if strings.Contains(string(data), `"`+name+`"`) {
			t.Errorf("the minimal plan has the member %q: %s", name, data)
		}
	}
	if _, err := DecodePlan(data); err != nil {
		t.Errorf("the minimal plan does not decode: %v", err)
	}
}

func TestPlanDecodeRejects(t *testing.T) {
	// with replaces the first occurrence of old in the valid document.
	with := func(old, repl string) string {
		if !strings.Contains(validPlanJSON, old) {
			t.Fatalf("the valid plan has no %q", old)
		}
		return strings.Replace(validPlanJSON, old, repl, 1)
	}
	tests := []decodeCase{
		{"valid", validPlanJSON, nil, ""},
		{"empty input", ``, strictjson.ErrInvalidJSON, ""},
		{"not an object", `[]`, strictjson.ErrInvalidValue, ""},
		{"trailing value", validPlanJSON + validPlanJSON, strictjson.ErrTrailingData, ""},
		{"trailing garbage", validPlanJSON + `x`, strictjson.ErrTrailingData, ""},
		{"null document", `null`, strictjson.ErrNull, ""},
		{"unknown top-level member", with(`"schemaVersion": 1,`, `"schemaVersion": 1, "extra": 1,`), strictjson.ErrUnknownMember, "/extra"},
		{"unknown phase member", with(`"title":`, `"colour": "red", "title":`), strictjson.ErrUnknownMember, "/phases/0/colour"},
		{"unknown step member", with(`"action": "create",`, `"action": "create", "mode": 1,`), strictjson.ErrUnknownMember, "/phases/0/steps/0/mode"},
		{"wrong case member", with(`"title":`, `"Title":`), strictjson.ErrUnknownMember, "/phases/0/Title"},
		{"duplicate top-level member", with(`"schemaVersion": 1,`, `"schemaVersion": 1, "schemaVersion": 1,`), strictjson.ErrDuplicateMember, "/schemaVersion"},
		{"duplicate phase member", with(`"goal":`, `"title": "again", "goal":`), strictjson.ErrDuplicateMember, "/phases/0/title"},
		{"null optional member", with(`"resources": {"exclusive": ["port:8080"]}`, `"resources": null`), strictjson.ErrNull, "/phases/0/resources"},
		{"null required member", with(`"dependsOn": []`, `"dependsOn": null`), strictjson.ErrNull, "/phases/0/dependsOn"},
		{"null in a list", with(`"changeScope": ["internal/auth/**"]`, `"changeScope": [null]`), strictjson.ErrNull, "/phases/0/changeScope/0"},
		{"missing schemaVersion", with(`"schemaVersion": 1,`, ``), strictjson.ErrMissingMember, "/schemaVersion"},
		{"missing phases", `{"schemaVersion": 1}`, strictjson.ErrMissingMember, "/phases"},
		{"missing verificationRefs", with(",\n      \"verificationRefs\": [\"unit-tests\", \"lint\"]", ""), strictjson.ErrMissingMember, "/phases/0/verificationRefs"},
		{"missing step detail", with("\"action\": \"create\",\n          \"detail\": \"Add middleware that checks the permission before calling the handler\"", "\"action\": \"create\""), strictjson.ErrMissingMember, "/phases/0/steps/0/detail"},
		{"missing criterion verifiedBy", with("\"description\": \"Authenticated users without permission receive HTTP 403\",\n          \"verifiedBy\": [\"unit-tests\", \"evaluator\"]", "\"description\": \"d\""), strictjson.ErrMissingMember, "/phases/0/acceptanceCriteria/0/verifiedBy"},
		{"missing resources.exclusive", with(`"resources": {"exclusive": ["port:8080"]}`, `"resources": {}`), strictjson.ErrMissingMember, "/phases/0/resources/exclusive"},
		{"missing execution.effort", with(`"execution": {"effort": "high", "rationale": "Security-sensitive changes across authorization paths"}`, `"execution": {"rationale": "r"}`), strictjson.ErrMissingMember, "/phases/0/execution/effort"},
		{"missing criterion member", with(`"verifiedBy": ["unit-tests", "evaluator"]`, `"colour": "red"`), strictjson.ErrUnknownMember, "/phases/0/acceptanceCriteria/0/colour"},
		{"wrong type schemaVersion", with(`"schemaVersion": 1`, `"schemaVersion": "1"`), strictjson.ErrInvalidValue, "/schemaVersion"},
		{"wrong type title", with(`"title": "Implement authorization middleware"`, `"title": 7`), strictjson.ErrInvalidValue, "/phases/0/title"},
		{"phases is an object", `{"schemaVersion": 1, "phases": {}}`, strictjson.ErrInvalidValue, "/phases"},
		{"invalid phase ID", with(`"id": "phase-01"`, `"id": "phase 01"`), strictjson.ErrInvalidValue, "/phases/0/id"},
		{"invalid step action", with(`"action": "create"`, `"action": "rename"`), strictjson.ErrInvalidValue, "/phases/0/steps/0/action"},
		{"empty step action", with(`"action": "create"`, `"action": ""`), strictjson.ErrInvalidValue, "/phases/0/steps/0/action"},
		{"unsupported schemaVersion", with(`"schemaVersion": 1`, `"schemaVersion": 2`), strictjson.ErrInvalidValue, "/schemaVersion"},
		{"validation failure", with(`"internal/auth/**"`, `"/etc/**"`), strictjson.ErrInvalidValue, "/phases/0/changeScope/0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodePlan([]byte(tt.input))
			if tt.want == nil {
				if err != nil {
					t.Fatalf("DecodePlan error = %v", err)
				}
				return
			}
			checkError(t, err, tt.want, tt.pointer)
			if !reflect.DeepEqual(got, Plan{}) {
				t.Errorf("DecodePlan returned a non-zero value on error: %+v", got)
			}
		})
	}
}

func TestPlanValidateRules(t *testing.T) {
	long := strings.Repeat("x", MaxTextBytes+1)
	atLimit := strings.Repeat("x", MaxTextBytes)
	manyStrings := func(n int, format string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf(format, i)
		}
		return out
	}
	tests := []struct {
		name    string
		mutate  func(*Plan)
		pointer string // empty means the plan stays valid
		cause   error  // an error that must match as well, if set
	}{
		// Accepted shapes.
		{"title and goal at the limit", func(p *Plan) { p.Phases[0].Title = atLimit; p.Phases[0].Goal = atLimit }, "", nil},
		{"multi-line goal", func(p *Plan) { p.Phases[0].Goal = "line one\nline two\n" }, "", nil},
		{"no context files, steps, constraints or criteria", func(p *Plan) {
			p.Phases[0].ContextFiles, p.Phases[0].Steps, p.Phases[0].Constraints = nil, nil, nil
			p.Phases[0].AcceptanceCriteria, p.Phases[0].VerificationRefs = nil, nil
		}, "", nil},
		{"a criterion without a means of verification", func(p *Plan) {
			p.Phases[0].AcceptanceCriteria[0].VerifiedBy = nil
		}, "", nil},
		{"a criterion that names an unlisted check", func(p *Plan) {
			p.Phases[0].AcceptanceCriteria[0].VerifiedBy = []string{"not-listed"}
		}, "", nil},
		{"a step outside the change scope", func(p *Plan) { p.Phases[0].Steps[0].File = "elsewhere/x.go" }, "", nil},
		{"an unknown effort value of the right form", func(p *Plan) { p.Phases[0].Execution.Effort = "ludicrous" }, "", nil},
		{"two steps for one file", func(p *Plan) { p.Phases[0].Steps = append(p.Phases[0].Steps, p.Phases[0].Steps[0]) }, "", nil},
		{"no optional members", func(p *Plan) {
			p.Phases[0].Resources, p.Phases[0].Execution, p.Phases[0].Evaluation, p.FinalEvaluation = nil, nil, nil, nil
		}, "", nil},
		{"an empty rationale", func(p *Plan) { p.Phases[0].Execution.Rationale = "" }, "", nil},
		{"256 phases", func(p *Plan) {
			p.Phases = p.Phases[:1]
			for i := 1; i < 256; i++ {
				ph := p.Phases[0]
				ph.ID = domain.PhaseID(fmt.Sprintf("p%d", i))
				p.Phases = append(p.Phases, ph)
			}
		}, "", nil},

		// The plan.
		{"unsupported schema version", func(p *Plan) { p.SchemaVersion = 2 }, "/schemaVersion", nil},
		{"zero schema version", func(p *Plan) { p.SchemaVersion = 0 }, "/schemaVersion", nil},
		{"no phases", func(p *Plan) { p.Phases = nil }, "/phases", nil},
		{"257 phases", func(p *Plan) {
			p.Phases = p.Phases[:1]
			for i := 1; i < 257; i++ {
				ph := p.Phases[0]
				ph.ID = domain.PhaseID(fmt.Sprintf("p%d", i))
				p.Phases = append(p.Phases, ph)
			}
		}, "/phases", nil},
		{"invalid phase ID", func(p *Plan) { p.Phases[1].ID = "phase 02" }, "/phases/1/id", domain.ErrInvalidID},
		{"empty phase ID", func(p *Plan) { p.Phases[2].ID = "" }, "/phases/2/id", domain.ErrInvalidID},
		{"duplicate phase ID", func(p *Plan) { p.Phases[2].ID = "phase-01" }, "/phases/2/id", nil},
		{"unknown dependency", func(p *Plan) { p.Phases[1].DependsOn = []domain.PhaseID{"phase-09"} }, "/phases/1/dependsOn/0", nil},
		{"unknown second dependency", func(p *Plan) { p.Phases[2].DependsOn = []domain.PhaseID{"phase-01", "phase-09"} }, "/phases/2/dependsOn/1", nil},
		{"self dependency", func(p *Plan) { p.Phases[1].DependsOn = []domain.PhaseID{"phase-02"} }, "/phases/1/dependsOn/0", nil},
		{"repeated dependency", func(p *Plan) { p.Phases[2].DependsOn = []domain.PhaseID{"phase-01", "phase-01"} }, "/phases/2/dependsOn/1", nil},
		{"invalid dependency ID", func(p *Plan) { p.Phases[1].DependsOn = []domain.PhaseID{"no good"} }, "/phases/1/dependsOn/0", domain.ErrInvalidID},
		{"cycle of two", func(p *Plan) { p.Phases[0].DependsOn = []domain.PhaseID{"phase-02"} }, "/phases/0", nil},
		{"cycle behind a phase", func(p *Plan) {
			p.Phases[1].DependsOn = []domain.PhaseID{"phase-03"}
			p.Phases[2].DependsOn = []domain.PhaseID{"phase-02"}
		}, "/phases/1", nil},
		{"invalid final evaluation effort", func(p *Plan) { p.FinalEvaluation.Effort = "High" }, "/finalEvaluation/effort", nil},
		{"empty final evaluation effort", func(p *Plan) { p.FinalEvaluation.Effort = "" }, "/finalEvaluation/effort", nil},

		// Title and goal.
		{"blank title", func(p *Plan) { p.Phases[1].Title = " \t\n" }, "/phases/1/title", nil},
		{"empty goal", func(p *Plan) { p.Phases[0].Goal = "" }, "/phases/0/goal", nil},
		{"blank goal", func(p *Plan) { p.Phases[0].Goal = "\n" }, "/phases/0/goal", nil},
		{"title that is not UTF-8", func(p *Plan) { p.Phases[0].Title = "a\xffb" }, "/phases/0/title", nil},
		{"title over the limit", func(p *Plan) { p.Phases[0].Title = long }, "/phases/0/title", nil},
		{"goal over the limit", func(p *Plan) { p.Phases[0].Goal = long }, "/phases/0/goal", nil},

		// Change scope.
		{"no change scope", func(p *Plan) { p.Phases[0].ChangeScope = []string{} }, "/phases/0/changeScope", nil},
		{"nil change scope", func(p *Plan) { p.Phases[1].ChangeScope = nil }, "/phases/1/changeScope", nil},
		{"257 patterns", func(p *Plan) { p.Phases[0].ChangeScope = manyStrings(257, "dir%d/**") }, "/phases/0/changeScope", nil},
		{"256 patterns", func(p *Plan) { p.Phases[0].ChangeScope = manyStrings(256, "dir%d/**") }, "", nil},
		{"absolute pattern", func(p *Plan) { p.Phases[0].ChangeScope = []string{"a/**", "/etc/**"} }, "/phases/0/changeScope/1", domain.ErrInvalidScopePattern},
		{"pattern with a parent segment", func(p *Plan) { p.Phases[0].ChangeScope = []string{"../x"} }, "/phases/0/changeScope/0", domain.ErrInvalidScopePattern},
		{"negated pattern", func(p *Plan) { p.Phases[0].ChangeScope = []string{"!a"} }, "/phases/0/changeScope/0", domain.ErrInvalidScopePattern},
		{"empty pattern", func(p *Plan) { p.Phases[0].ChangeScope = []string{""} }, "/phases/0/changeScope/0", domain.ErrInvalidScopePattern},
		{"pattern that mixes ** with text", func(p *Plan) { p.Phases[0].ChangeScope = []string{"a**b"} }, "/phases/0/changeScope/0", domain.ErrInvalidScopePattern},
		{"repeated pattern", func(p *Plan) { p.Phases[0].ChangeScope = []string{"a/**", "b/**", "a/**"} }, "/phases/0/changeScope/2", nil},

		// Context files.
		{"absolute context file", func(p *Plan) { p.Phases[0].ContextFiles = []string{"/etc/passwd"} }, "/phases/0/contextFiles/0", nil},
		{"unclean context file", func(p *Plan) { p.Phases[0].ContextFiles = []string{"a/../b"} }, "/phases/0/contextFiles/0", nil},
		{"context file with a dot segment", func(p *Plan) { p.Phases[0].ContextFiles = []string{"./a"} }, "/phases/0/contextFiles/0", nil},
		{"context file with a backslash", func(p *Plan) { p.Phases[0].ContextFiles = []string{`a\b`} }, "/phases/0/contextFiles/0", nil},
		{"empty context file", func(p *Plan) { p.Phases[0].ContextFiles = []string{""} }, "/phases/0/contextFiles/0", nil},
		{"repeated context file", func(p *Plan) { p.Phases[0].ContextFiles = []string{"a", "b", "a"} }, "/phases/0/contextFiles/2", nil},
		{"257 context files", func(p *Plan) { p.Phases[0].ContextFiles = manyStrings(257, "f%d.go") }, "/phases/0/contextFiles", nil},
		{"256 context files", func(p *Plan) { p.Phases[0].ContextFiles = manyStrings(256, "f%d.go") }, "", nil},
		{"dotfile context file", func(p *Plan) { p.Phases[0].ContextFiles = []string{".github/workflows/ci.yml"} }, "", nil},

		// Steps.
		{"absolute step file", func(p *Plan) { p.Phases[0].Steps[0].File = "/x.go" }, "/phases/0/steps/0/file", nil},
		{"unclean step file", func(p *Plan) { p.Phases[0].Steps[0].File = "a//b" }, "/phases/0/steps/0/file", nil},
		{"invalid step action", func(p *Plan) { p.Phases[0].Steps[0].Action = "rename" }, "/phases/0/steps/0/action", nil},
		{"empty step action", func(p *Plan) { p.Phases[0].Steps[0].Action = "" }, "/phases/0/steps/0/action", nil},
		{"blank step detail", func(p *Plan) { p.Phases[0].Steps[0].Detail = "  " }, "/phases/0/steps/0/detail", nil},
		{"step detail over the limit", func(p *Plan) { p.Phases[0].Steps[0].Detail = long }, "/phases/0/steps/0/detail", nil},
		{"257 steps", func(p *Plan) {
			p.Phases[0].Steps = slices.Repeat([]PlanStep{{File: "a", Action: StepCreate, Detail: "d"}}, 257)
		}, "/phases/0/steps", nil},
		{"256 steps", func(p *Plan) {
			p.Phases[0].Steps = slices.Repeat([]PlanStep{{File: "a", Action: StepDelete, Detail: "d"}}, 256)
		}, "", nil},

		// Constraints.
		{"blank constraint", func(p *Plan) { p.Phases[0].Constraints = []string{"ok", ""} }, "/phases/0/constraints/1", nil},
		{"constraint over the limit", func(p *Plan) { p.Phases[0].Constraints = []string{long} }, "/phases/0/constraints/0", nil},
		{"257 constraints", func(p *Plan) { p.Phases[0].Constraints = manyStrings(257, "c%d") }, "/phases/0/constraints", nil},

		// Resources.
		{"blank resource", func(p *Plan) { p.Phases[0].Resources.Exclusive = []string{"port:1", " "} }, "/phases/0/resources/exclusive/1", nil},
		{"resource over 256 bytes", func(p *Plan) { p.Phases[0].Resources.Exclusive = []string{strings.Repeat("r", 257)} }, "/phases/0/resources/exclusive/0", nil},
		{"resource of 256 bytes", func(p *Plan) { p.Phases[0].Resources.Exclusive = []string{strings.Repeat("r", 256)} }, "", nil},
		{"resource that is not UTF-8", func(p *Plan) { p.Phases[0].Resources.Exclusive = []string{"\xff"} }, "/phases/0/resources/exclusive/0", nil},
		{"65 resources", func(p *Plan) { p.Phases[0].Resources.Exclusive = manyStrings(65, "port:%d") }, "/phases/0/resources/exclusive", nil},
		{"64 resources", func(p *Plan) { p.Phases[0].Resources.Exclusive = manyStrings(64, "port:%d") }, "", nil},

		// Efforts and the rationale.
		{"uppercase execution effort", func(p *Plan) { p.Phases[0].Execution.Effort = "High" }, "/phases/0/execution/effort", nil},
		{"empty execution effort", func(p *Plan) { p.Phases[0].Execution.Effort = "" }, "/phases/0/execution/effort", nil},
		{"execution effort that starts with a digit", func(p *Plan) { p.Phases[0].Execution.Effort = "1x" }, "/phases/0/execution/effort", nil},
		{"execution effort with a space", func(p *Plan) { p.Phases[0].Execution.Effort = "very high" }, "/phases/0/execution/effort", nil},
		{"effort with an underscore and a hyphen", func(p *Plan) { p.Phases[0].Execution.Effort = "x_high-2" }, "", nil},
		{"rationale that is not UTF-8", func(p *Plan) { p.Phases[0].Execution.Rationale = "\xff" }, "/phases/0/execution/rationale", nil},
		{"rationale over the limit", func(p *Plan) { p.Phases[0].Execution.Rationale = long }, "/phases/0/execution/rationale", nil},
		{"invalid evaluation effort", func(p *Plan) { p.Phases[0].Evaluation.Effort = "" }, "/phases/0/evaluation/effort", nil},

		// Acceptance criteria.
		{"criterion ID that starts with a hyphen", func(p *Plan) { p.Phases[0].AcceptanceCriteria[0].ID = "-a" }, "/phases/0/acceptanceCriteria/0/id", nil},
		{"empty criterion ID", func(p *Plan) { p.Phases[0].AcceptanceCriteria[0].ID = "" }, "/phases/0/acceptanceCriteria/0/id", nil},
		{"criterion ID of 65 characters", func(p *Plan) {
			p.Phases[0].AcceptanceCriteria[0].ID = strings.Repeat("a", 65)
		}, "/phases/0/acceptanceCriteria/0/id", nil},
		{"criterion ID of 64 characters", func(p *Plan) {
			p.Phases[0].AcceptanceCriteria[0].ID = strings.Repeat("a", 64)
		}, "", nil},
		{"duplicate criterion ID", func(p *Plan) {
			p.Phases[0].AcceptanceCriteria = append(p.Phases[0].AcceptanceCriteria, AcceptanceCriterion{ID: "AC-01", Description: "d", VerifiedBy: []string{}})
		}, "/phases/0/acceptanceCriteria/1/id", nil},
		{"the same criterion ID in two phases", func(p *Plan) {
			p.Phases[1].AcceptanceCriteria = []AcceptanceCriterion{{ID: "AC-01", Description: "d", VerifiedBy: []string{}}}
		}, "", nil},
		{"blank criterion description", func(p *Plan) { p.Phases[0].AcceptanceCriteria[0].Description = "" }, "/phases/0/acceptanceCriteria/0/description", nil},
		{"criterion description over the limit", func(p *Plan) { p.Phases[0].AcceptanceCriteria[0].Description = long }, "/phases/0/acceptanceCriteria/0/description", nil},
		{"verifiedBy with an uppercase name", func(p *Plan) {
			p.Phases[0].AcceptanceCriteria[0].VerifiedBy = []string{"unit-tests", "Unit Tests"}
		}, "/phases/0/acceptanceCriteria/0/verifiedBy/1", domain.ErrInvalidCommandName},
		{"verifiedBy with an empty name", func(p *Plan) { p.Phases[0].AcceptanceCriteria[0].VerifiedBy = []string{""} }, "/phases/0/acceptanceCriteria/0/verifiedBy/0", domain.ErrInvalidCommandName},
		{"verifiedBy with a path", func(p *Plan) { p.Phases[0].AcceptanceCriteria[0].VerifiedBy = []string{"../x"} }, "/phases/0/acceptanceCriteria/0/verifiedBy/0", domain.ErrInvalidCommandName},
		{"repeated verifiedBy entry", func(p *Plan) {
			p.Phases[0].AcceptanceCriteria[0].VerifiedBy = []string{"evaluator", "evaluator"}
		}, "/phases/0/acceptanceCriteria/0/verifiedBy/1", nil},
		{"257 criteria", func(p *Plan) {
			p.Phases[0].AcceptanceCriteria = nil
			for i := range 257 {
				p.Phases[0].AcceptanceCriteria = append(p.Phases[0].AcceptanceCriteria,
					AcceptanceCriterion{ID: fmt.Sprintf("AC-%d", i), Description: "d", VerifiedBy: []string{}})
			}
		}, "/phases/0/acceptanceCriteria", nil},
		{"65 verifiedBy entries", func(p *Plan) {
			p.Phases[0].AcceptanceCriteria[0].VerifiedBy = manyStrings(65, "check-%d")
		}, "/phases/0/acceptanceCriteria/0/verifiedBy", nil},

		// Verification references.
		{"verification reference with an uppercase name", func(p *Plan) {
			p.Phases[0].VerificationRefs = []string{"lint", "Lint"}
		}, "/phases/0/verificationRefs/1", domain.ErrInvalidCommandName},
		{"empty verification reference", func(p *Plan) { p.Phases[1].VerificationRefs = []string{""} }, "/phases/1/verificationRefs/0", domain.ErrInvalidCommandName},
		{"verification reference with a shell string", func(p *Plan) {
			p.Phases[0].VerificationRefs = []string{"go test ./..."}
		}, "/phases/0/verificationRefs/0", domain.ErrInvalidCommandName},
		{"repeated verification reference", func(p *Plan) { p.Phases[0].VerificationRefs = []string{"a", "b", "a"} }, "/phases/0/verificationRefs/2", nil},
		{"65 verification references", func(p *Plan) { p.Phases[0].VerificationRefs = manyStrings(65, "check-%d") }, "/phases/0/verificationRefs", nil},
		{"64 verification references", func(p *Plan) { p.Phases[0].VerificationRefs = manyStrings(64, "check-%d") }, "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := validPlan(t)
			tt.mutate(&p)
			err := p.Validate()
			if tt.pointer == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			checkError(t, err, strictjson.ErrInvalidValue, tt.pointer)
			if tt.cause != nil && !errors.Is(err, tt.cause) {
				t.Errorf("error %v does not match %v", err, tt.cause)
			}
		})
	}
}

func TestPlanPhaseValidateOnItsOwn(t *testing.T) {
	ph := validPlan(t).Phases[2]
	if err := ph.Validate(); err != nil {
		t.Fatalf("Validate of a phase with dependencies outside any plan = %v", err)
	}
	// The pointers are relative to the Phase.
	for _, tt := range []struct {
		name    string
		mutate  func(*PlanPhase)
		pointer string
	}{
		{"invalid ID", func(p *PlanPhase) { p.ID = "no good" }, "/id"},
		{"self dependency", func(p *PlanPhase) { p.DependsOn = []domain.PhaseID{"phase-03"} }, "/dependsOn/0"},
		{"repeated dependency", func(p *PlanPhase) { p.DependsOn = []domain.PhaseID{"phase-01", "phase-01"} }, "/dependsOn/1"},
		{"invalid dependency", func(p *PlanPhase) { p.DependsOn = []domain.PhaseID{"x y"} }, "/dependsOn/0"},
		{"no change scope", func(p *PlanPhase) { p.ChangeScope = nil }, "/changeScope"},
		{"step action", func(p *PlanPhase) { p.Steps[0].Action = "x" }, "/steps/0/action"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := ph
			p.DependsOn = slices.Clone(ph.DependsOn)
			p.Steps = slices.Clone(ph.Steps)
			tt.mutate(&p)
			checkError(t, p.Validate(), strictjson.ErrInvalidValue, tt.pointer)
		})
	}
}

func TestPlanPhaseDefinitionsAndLookup(t *testing.T) {
	p := validPlan(t)
	defs := p.PhaseDefinitions()
	want := []domain.PhaseDefinition{
		{ID: "phase-01", DependsOn: []domain.PhaseID{}},
		{ID: "phase-02", DependsOn: []domain.PhaseID{"phase-01"}},
		{ID: "phase-03", DependsOn: []domain.PhaseID{"phase-01", "phase-02"}},
	}
	if !reflect.DeepEqual(defs, want) {
		t.Errorf("PhaseDefinitions = %+v, want %+v", defs, want)
	}
	if err := domain.ValidatePhaseGraph(defs); err != nil {
		t.Errorf("the definitions do not pass the graph rules: %v", err)
	}
	// The definitions are copies: changing one leaves the plan alone.
	defs[2].DependsOn[0] = "changed"
	if p.Phases[2].DependsOn[0] != "phase-01" {
		t.Error("PhaseDefinitions shares its dependency slices with the plan")
	}
	// They encode as the PlanAccepted payload does: an empty list, never null.
	data, err := strictjson.Encode(want[0])
	if err != nil || string(data) != `{"id":"phase-01","dependsOn":[]}` {
		t.Errorf("a definition encodes as %s, %v", data, err)
	}
	accepted := domain.PlanAccepted{Revision: 1, Plan: domain.ArtifactRef{Path: domain.PlanPath(1), Size: 1, SHA256: strings.Repeat("0", 64)}, Phases: p.PhaseDefinitions()}
	if err := accepted.Validate(); err != nil {
		t.Errorf("PlanAccepted with the definitions: %v", err)
	}

	// The plan order is kept, whatever the dependencies are.
	rev := p
	rev.Phases = []PlanPhase{p.Phases[2], p.Phases[0], p.Phases[1]}
	var ids []domain.PhaseID
	for _, d := range rev.PhaseDefinitions() {
		ids = append(ids, d.ID)
	}
	if !slices.Equal(ids, []domain.PhaseID{"phase-03", "phase-01", "phase-02"}) {
		t.Errorf("PhaseDefinitions order = %v", ids)
	}
	if err := rev.Validate(); err != nil {
		t.Errorf("a plan that lists a Phase before its dependencies is valid (dispatch waits for the dependencies): %v", err)
	}

	got, ok := p.Phase("phase-02")
	if !ok || got.Title != "Wire the middleware" {
		t.Errorf("Phase(phase-02) = %+v, %v", got, ok)
	}
	if _, ok := p.Phase("phase-09"); ok {
		t.Error("Phase found a Phase that is not in the plan")
	}
	if (Plan{}).PhaseDefinitions() == nil || len((Plan{}).PhaseDefinitions()) != 0 {
		t.Error("the definitions of an empty plan are an empty, non-nil list")
	}
}

func TestPlanStepAction(t *testing.T) {
	if StepCreate != "create" || StepModify != "modify" || StepDelete != "delete" {
		t.Error("the step action values changed")
	}
	for _, a := range StepActions() {
		if !a.Valid() || a.String() != string(a) {
			t.Errorf("action %q", a)
		}
		text, err := a.MarshalText()
		if err != nil || string(text) != string(a) {
			t.Errorf("MarshalText(%q) = %q, %v", a, text, err)
		}
		var back StepAction
		if err := back.UnmarshalText(text); err != nil || back != a {
			t.Errorf("UnmarshalText(%q) = %q, %v", text, back, err)
		}
	}
	for _, bad := range []string{"", "Create", "create ", "rename", "creates"} {
		var a StepAction
		if err := a.UnmarshalText([]byte(bad)); !errors.Is(err, domain.ErrInvalidEnum) {
			t.Errorf("UnmarshalText(%q) = %v", bad, err)
		}
		if a != "" {
			t.Errorf("a failed UnmarshalText set the value to %q", a)
		}
		if _, err := StepAction(bad).MarshalText(); !errors.Is(err, domain.ErrInvalidEnum) {
			t.Errorf("MarshalText(%q) = %v", bad, err)
		}
		if StepAction(bad).Valid() {
			t.Errorf("%q is valid", bad)
		}
	}
	as := StepActions()
	as[0] = "x"
	if StepActions()[0] == "x" {
		t.Error("StepActions returns its internal slice")
	}
}

// ---------------------------------------------------------------------------
// The JSON Schema
// ---------------------------------------------------------------------------

func schemaProps(t *testing.T, where string, schema map[string]any) map[string]map[string]any {
	t.Helper()
	raw, _ := schema["properties"].(map[string]any)
	out := make(map[string]map[string]any, len(raw))
	for name, v := range raw {
		p, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("%s: property %q is not an object schema", where, name)
		}
		out[name] = p
	}
	return out
}

func schemaStrings(t *testing.T, where string, v any) []string {
	t.Helper()
	list, ok := v.([]any)
	if !ok {
		t.Fatalf("%s: %v is not a list", where, v)
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, ok := e.(string)
		if !ok {
			t.Fatalf("%s: %v is not a string", where, e)
		}
		out = append(out, s)
	}
	return out
}

// checkSchemaAgainstType walks the schema and the Go type together. Every object
// schema has additionalProperties false, lists exactly the JSON member names of
// the struct, and lists as required, in field order, the members whose tag has no
// omitzero. Arrays have an items schema for the element type, and a scalar has
// the schema type of its kind.
func checkSchemaAgainstType(t *testing.T, where string, schema map[string]any, typ reflect.Type) {
	t.Helper()
	typ = reflect.Indirect(reflect.New(typ)).Type()
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	for _, keyword := range []string{"anyOf", "oneOf", "allOf", "not", "$ref", "if"} {
		if _, ok := schema[keyword]; ok {
			t.Errorf("%s: the schema has %q", where, keyword)
		}
	}
	switch typ.Kind() {
	case reflect.Struct:
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Errorf("%s: want an object without additional properties, got type %v and additionalProperties %v",
				where, schema["type"], schema["additionalProperties"])
		}
		var names, required []string
		fields := make(map[string]reflect.Type)
		for f := range typ.Fields() {
			name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				t.Fatalf("%s: field %s has no JSON name", where, f.Name)
			}
			names = append(names, name)
			fields[name] = f.Type
			if !slices.Contains(strings.Split(opts, ","), "omitzero") {
				required = append(required, name)
			}
		}
		if got := schemaStrings(t, where+" required", schema["required"]); !slices.Equal(got, required) {
			t.Errorf("%s: required is %v, want %v", where, got, required)
		}
		props := schemaProps(t, where, schema)
		if len(props) != len(names) {
			t.Errorf("%s: the schema describes %d members, the type has %d (%v)", where, len(props), len(names), names)
		}
		for _, name := range names {
			prop, ok := props[name]
			if !ok {
				t.Errorf("%s: member %q has no property schema", where, name)
				continue
			}
			if d, _ := prop["description"].(string); d == "" && name != "schemaVersion" {
				t.Errorf("%s/%s: no description", where, name)
			}
			checkSchemaAgainstType(t, where+"/"+name, prop, fields[name])
		}
	case reflect.Slice:
		items, ok := schema["items"].(map[string]any)
		if schema["type"] != "array" || !ok {
			t.Fatalf("%s: want an array with an items schema, got %v", where, schema)
		}
		checkSchemaAgainstType(t, where+"/items", items, typ.Elem())
	case reflect.String:
		if schema["type"] != "string" {
			t.Errorf("%s: want a string, got %v", where, schema)
		}
		if typ == reflect.TypeFor[StepAction]() {
			var want []string
			for _, a := range stepActions {
				want = append(want, string(a))
			}
			if got := schemaStrings(t, where+" enum", schema["enum"]); !slices.Equal(got, want) {
				t.Errorf("%s: enum is %v, want %v", where, got, want)
			}
		} else if schema["minLength"] != float64(1) {
			t.Errorf("%s: want a string of at least one character, got %v", where, schema)
		}
	case reflect.Int:
		if schema["type"] != "integer" || schema["const"] != float64(PlanSchemaVersion) {
			t.Errorf("%s: want the integer constant %d, got %v", where, PlanSchemaVersion, schema)
		}
	default:
		t.Errorf("%s: type %s is not handled by the schema check", where, typ)
	}
}

func decodedPlanSchema(t *testing.T) map[string]any {
	t.Helper()
	var schema map[string]any
	if err := json.Unmarshal([]byte(PlanSchema), &schema); err != nil {
		t.Fatalf("PlanSchema is not JSON: %v", err)
	}
	return schema
}

// TestPlanSchemaMatchesTheGoTypes keeps the JSON Schema that the engine hands to
// the host in step with the Go contract (SPEC §8, §11.3): one top-level object
// without a union, and, at every level (the plan, a phase, a step, a criterion,
// the resources and the proposals), the same member names, the same required
// members and no additional members.
func TestPlanSchemaMatchesTheGoTypes(t *testing.T) {
	schema := decodedPlanSchema(t)
	if schema["type"] != "object" {
		t.Errorf("the top level is %v, want a single object", schema["type"])
	}
	checkSchemaAgainstType(t, "plan", schema, reflect.TypeFor[Plan]())

	// The explicit lists of the plan, a phase, a step and a criterion.
	top := schemaStrings(t, "required", schema["required"])
	if !slices.Equal(top, []string{"schemaVersion", "phases"}) {
		t.Errorf("the plan requires %v", top)
	}
	phase := schemaProps(t, "plan", schema)["phases"]["items"].(map[string]any)
	if got := schemaStrings(t, "phase required", phase["required"]); !slices.Equal(got, []string{
		"id", "title", "goal", "dependsOn", "changeScope", "contextFiles", "steps", "constraints",
		"acceptanceCriteria", "verificationRefs",
	}) {
		t.Errorf("a phase requires %v", got)
	}
	step := schemaProps(t, "phase", phase)["steps"]["items"].(map[string]any)
	if got := schemaStrings(t, "step required", step["required"]); !slices.Equal(got, []string{"file", "action", "detail"}) {
		t.Errorf("a step requires %v", got)
	}
	criterion := schemaProps(t, "phase", phase)["acceptanceCriteria"]["items"].(map[string]any)
	if got := schemaStrings(t, "criterion required", criterion["required"]); !slices.Equal(got, []string{"id", "description", "verifiedBy"}) {
		t.Errorf("a criterion requires %v", got)
	}
}

func TestPlanSchemaUsesOnlyKeywordsThatTheHostHasAccepted(t *testing.T) {
	// The keywords of ImplementationResultSchema, which the host accepted, and the
	// description annotation. Anything else (pattern, maxItems, $ref, ...) has not
	// been shown to pass the host's API.
	allowed := map[string]bool{
		"type": true, "properties": true, "required": true, "additionalProperties": true, "items": true,
		"enum": true, "const": true, "minLength": true, "maxLength": true, "description": true,
	}
	var walk func(where string, v any)
	walk = func(where string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				if where != "" && !strings.HasSuffix(where, "properties") && !allowed[k] {
					t.Errorf("%s has the keyword %q", where, k)
				}
				walk(where+"/"+k, child)
			}
		case []any:
			for i, child := range v {
				walk(fmt.Sprintf("%s/%d", where, i), child)
			}
		}
	}
	walk("", decodedPlanSchema(t))
}

func TestPlanSchemaTextLimits(t *testing.T) {
	// The schema counts characters and Validate counts bytes, so a maxLength is
	// the byte limit divided by 4: whatever the schema accepts passes the byte
	// limit of Validate.
	schema := decodedPlanSchema(t)
	phase := schemaProps(t, "plan", schema)["phases"]["items"].(map[string]any)
	props := schemaProps(t, "phase", phase)
	maxLength := func(where string, m map[string]any) float64 {
		t.Helper()
		v, ok := m["maxLength"].(float64)
		if !ok {
			t.Fatalf("%s has no maxLength: %v", where, m)
		}
		return v
	}
	items := func(m map[string]any) map[string]any { return m["items"].(map[string]any) }
	steps := schemaProps(t, "step", items(props["steps"]))
	criteria := schemaProps(t, "criterion", items(props["acceptanceCriteria"]))
	resources := schemaProps(t, "resources", props["resources"])
	execution := schemaProps(t, "execution", props["execution"])
	for _, c := range []struct {
		name string
		got  float64
		want float64
	}{
		{"title", maxLength("title", props["title"]), schemaMaxTextLength},
		{"goal", maxLength("goal", props["goal"]), schemaMaxTextLength},
		{"step detail", maxLength("detail", steps["detail"]), schemaMaxTextLength},
		{"constraint", maxLength("constraints", items(props["constraints"])), schemaMaxTextLength},
		{"criterion description", maxLength("description", criteria["description"]), schemaMaxTextLength},
		{"rationale", maxLength("rationale", execution["rationale"]), schemaMaxTextLength},
		{"change scope pattern", maxLength("changeScope", items(props["changeScope"])), domain.MaxScopePatternBytes / 4},
		{"exclusive resource", maxLength("exclusive", items(resources["exclusive"])), maxExclusiveBytes / 4},
	} {
		if c.got != c.want {
			t.Errorf("the maxLength of the %s is %v, want %v", c.name, c.got, c.want)
		}
	}
	if schemaMaxTextLength != MaxTextBytes/4 {
		t.Errorf("schemaMaxTextLength is %d, want %d", schemaMaxTextLength, MaxTextBytes/4)
	}
	// The widest text that the schema accepts passes Validate for each character
	// width.
	for _, char := range []string{"x", "é", "日", "😀"} {
		text := strings.Repeat(char, schemaMaxTextLength)
		p := validPlan(t)
		ph := &p.Phases[0]
		ph.Title, ph.Goal, ph.Steps[0].Detail = text, text, text
		ph.Constraints = []string{text}
		ph.AcceptanceCriteria[0].Description = text
		ph.Execution.Rationale = text
		ph.ChangeScope = []string{strings.Repeat(char, domain.MaxScopePatternBytes/4)}
		ph.Resources.Exclusive = []string{strings.Repeat(char, maxExclusiveBytes/4)}
		if err := p.Validate(); err != nil {
			t.Errorf("a plan that the schema accepts (texts of %q at the maximal length) fails Validate: %v", char, err)
		}
	}
}

func TestPlanSchemaMatchesAnEncodedPlan(t *testing.T) {
	// An encoded plan has exactly the members that the schema describes at the top
	// level and in a phase, and it carries every required one.
	schema := decodedPlanSchema(t)
	data, err := strictjson.Encode(validPlan(t))
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	props := schemaProps(t, "plan", schema)
	for name := range value {
		if _, ok := props[name]; !ok {
			t.Errorf("an encoded plan has the member %q, which the schema does not describe", name)
		}
	}
	for _, name := range schemaStrings(t, "required", schema["required"]) {
		if _, ok := value[name]; !ok {
			t.Errorf("an encoded plan lacks the required member %q", name)
		}
	}
	phaseSchema := props["phases"]["items"].(map[string]any)
	phaseProps := schemaProps(t, "phase", phaseSchema)
	for i, ph := range value["phases"].([]any) {
		member := ph.(map[string]any)
		for name := range member {
			if _, ok := phaseProps[name]; !ok {
				t.Errorf("phase %d has the member %q, which the schema does not describe", i, name)
			}
		}
		for _, name := range schemaStrings(t, "phase required", phaseSchema["required"]) {
			if _, ok := member[name]; !ok {
				t.Errorf("phase %d lacks the required member %q", i, name)
			}
		}
	}
}
