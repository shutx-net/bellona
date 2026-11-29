package artifact

import (
	"reflect"
	"strings"
	"testing"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

func validPlannerInput() PlannerInput {
	return PlannerInput{
		SchemaVersion: RoleInputSchemaVersion,
		Request:       "Add a flag that prints more.\nKeep the exit codes.",
		Workspace:     "/state/run-01/worktrees/integration",
		BaseCommit:    testBase,
		Checks:        []string{"lint", "unit-tests"},
	}
}

// validImplementerInput is the second Phase of a plan, which depends on the
// first. Its texts name no check and no resource, so that a test can look for
// the check names in the rendered instructions.
func validImplementerInput() ImplementerInput {
	return ImplementerInput{
		SchemaVersion: RoleInputSchemaVersion,
		Revision:      2,
		Phase: PlanPhase{
			ID:           "phase-02",
			Title:        "Wire the middleware",
			Goal:         "Install the middleware on the router\nand keep the old route",
			DependsOn:    []domain.PhaseID{"phase-01"},
			ChangeScope:  []string{"cmd/**", "*.md"},
			ContextFiles: []string{"cmd/server/main.go", "docs/routes.md"},
			Steps: []PlanStep{
				{File: "cmd/server/main.go", Action: StepModify, Detail: "Use the middleware\nbefore the handlers"},
				{File: "docs/routes.md", Action: StepCreate, Detail: "Describe the routes"},
			},
			Constraints: []string{"Do not rename a route\nand keep the log format", "Keep the binary small"},
			Resources:   &PhaseResources{Exclusive: []string{"port:8080"}},
			Execution:   &ExecutionProposal{Effort: "high", Rationale: "Touches the startup path"},
			Evaluation:  &EvaluationProposal{Effort: "medium"},
			AcceptanceCriteria: []AcceptanceCriterion{
				{ID: "AC-01", Description: "A request without permission receives HTTP 403", VerifiedBy: []string{"unit-tests", "evaluator"}},
				{ID: "AC-02", Description: "The routes document lists every route\nin the router", VerifiedBy: []string{}},
			},
			VerificationRefs: []string{"unit-tests", "lint"},
		},
		Dependencies: []DependencyResult{
			{PhaseID: "phase-01", Summary: "Added the middleware and its tests", IntegrationCommit: testCommit},
		},
		Workspace:  "/state/run-01/worktrees/rev-0002/phase-02",
		BaseCommit: testCommit,
	}
}

func TestInputRoundTrip(t *testing.T) {
	planner := validPlannerInput()
	data, err := strictjson.EncodeIndent(planner)
	if err != nil {
		t.Fatal(err)
	}
	gotPlanner, err := DecodePlannerInput(data)
	if err != nil || !reflect.DeepEqual(gotPlanner, planner) {
		t.Errorf("planner round trip = %+v, %v", gotPlanner, err)
	}
	implementer := validImplementerInput()
	data, err = strictjson.EncodeIndent(implementer)
	if err != nil {
		t.Fatal(err)
	}
	gotImplementer, err := DecodeImplementerInput(data)
	if err != nil || !reflect.DeepEqual(gotImplementer, implementer) {
		t.Errorf("implementer round trip = %+v, %v", gotImplementer, err)
	}
	again, err := strictjson.EncodeIndent(gotImplementer)
	if err != nil || string(again) != string(data) {
		t.Errorf("re-encoding differs:\n%s\n%s", again, data)
	}
	// The member names are part of the stored input.
	data, err = strictjson.Encode(PlannerInput{
		SchemaVersion: 1, Request: "r", Workspace: "/w", BaseCommit: testBase, Checks: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"schemaVersion":1,"request":"r","workspace":"/w","baseCommit":"` + string(testBase) + `","checks":[]}`
	if string(data) != want {
		t.Errorf("a planner input is encoded as %s, want %s", data, want)
	}
}

func TestInputDecodeRejects(t *testing.T) {
	data, err := strictjson.Encode(validPlannerInput())
	if err != nil {
		t.Fatal(err)
	}
	valid := string(data)
	with := func(old, repl string) string {
		if !strings.Contains(valid, old) {
			t.Fatalf("the valid input has no %q: %s", old, valid)
		}
		return strings.Replace(valid, old, repl, 1)
	}
	tests := []decodeCase{
		{"valid", valid, nil, ""},
		{"trailing value", valid + valid, strictjson.ErrTrailingData, ""},
		{"unknown member", with(`"request":`, `"model":"x","request":`), strictjson.ErrUnknownMember, "/model"},
		{"duplicate member", with(`"request":`, `"workspace":"/w","request":`), strictjson.ErrDuplicateMember, "/workspace"},
		{"null checks", with(`"checks":["lint","unit-tests"]`, `"checks":null`), strictjson.ErrNull, "/checks"},
		{"missing checks", with(`,"checks":["lint","unit-tests"]`, ``), strictjson.ErrMissingMember, "/checks"},
		{"missing base commit", with(`"baseCommit":"`+string(testBase)+`",`, ``), strictjson.ErrMissingMember, "/baseCommit"},
		{"invalid base commit", with(string(testBase), "nope"), strictjson.ErrInvalidValue, "/baseCommit"},
		{"unsorted checks", with(`["lint","unit-tests"]`, `["unit-tests","lint"]`), strictjson.ErrInvalidValue, "/checks/1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodePlannerInput([]byte(tt.input))
			if tt.want == nil {
				if err != nil {
					t.Fatalf("DecodePlannerInput error = %v", err)
				}
				return
			}
			checkError(t, err, tt.want, tt.pointer)
			if !reflect.DeepEqual(got, PlannerInput{}) {
				t.Errorf("DecodePlannerInput returned a non-zero value on error: %+v", got)
			}
		})
	}

	implementer, err := strictjson.Encode(validImplementerInput())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeImplementerInput(append(implementer, 'x')); err == nil {
		t.Error("DecodeImplementerInput accepted trailing data")
	}
	broken := strings.Replace(string(implementer), `"summary":"Added`, `"summary":"","x":"Added`, 1)
	if _, err := DecodeImplementerInput([]byte(broken)); err == nil {
		t.Error("DecodeImplementerInput accepted an unknown member")
	}
	missing := strings.Replace(string(implementer), `"dependencies":[{"phaseId":"phase-01","summary":"Added the middleware and its tests","integrationCommit":"`+string(testCommit)+`"}],`, ``, 1)
	_, err = DecodeImplementerInput([]byte(missing))
	checkError(t, err, strictjson.ErrMissingMember, "/dependencies")
	badPhase := strings.Replace(string(implementer), `"changeScope":["cmd/**","*.md"]`, `"changeScope":["/abs"]`, 1)
	_, err = DecodeImplementerInput([]byte(badPhase))
	checkError(t, err, strictjson.ErrInvalidValue, "/phase/changeScope/0")
}

func TestInputValidatePlannerRules(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*PlannerInput)
		pointer string // empty means the input stays valid
	}{
		{"the valid input", func(in *PlannerInput) {}, ""},
		{"no checks", func(in *PlannerInput) { in.Checks = nil }, ""},
		{"request at the limit of a task", func(in *PlannerInput) { in.Request = strings.Repeat("r", MaxRequestBytes) }, ""},
		{"request over the limit of a task", func(in *PlannerInput) { in.Request = strings.Repeat("r", MaxRequestBytes+1) }, "/request"},
		{"empty request", func(in *PlannerInput) { in.Request = "" }, "/request"},
		{"blank request", func(in *PlannerInput) { in.Request = " \n\t" }, "/request"},
		{"request that is not UTF-8", func(in *PlannerInput) { in.Request = "a\xffb" }, "/request"},
		{"unsupported schema version", func(in *PlannerInput) { in.SchemaVersion = 2 }, "/schemaVersion"},
		{"empty workspace", func(in *PlannerInput) { in.Workspace = "" }, "/workspace"},
		{"relative workspace", func(in *PlannerInput) { in.Workspace = "worktrees/integration" }, "/workspace"},
		{"unclean workspace", func(in *PlannerInput) { in.Workspace = "/a/./b" }, "/workspace"},
		{"empty base commit", func(in *PlannerInput) { in.BaseCommit = "" }, "/baseCommit"},
		{"abbreviated base commit", func(in *PlannerInput) { in.BaseCommit = testBase[:7] }, "/baseCommit"},
		{"check name with a capital", func(in *PlannerInput) { in.Checks = []string{"Lint"} }, "/checks/0"},
		{"empty check name", func(in *PlannerInput) { in.Checks = []string{"a", ""} }, "/checks/1"},
		{"checks out of order", func(in *PlannerInput) { in.Checks = []string{"unit-tests", "lint"} }, "/checks/1"},
		{"repeated check", func(in *PlannerInput) { in.Checks = []string{"lint", "lint"} }, "/checks/1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := validPlannerInput()
			tt.mutate(&in)
			err := in.Validate()
			if tt.pointer == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			checkError(t, err, strictjson.ErrInvalidValue, tt.pointer)
		})
	}
}

func TestInputValidateImplementerRules(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*ImplementerInput)
		pointer string // empty means the input stays valid
	}{
		{"the valid input", func(in *ImplementerInput) {}, ""},
		{"a Phase with no dependency", func(in *ImplementerInput) {
			in.Phase.DependsOn, in.Dependencies = []domain.PhaseID{}, nil
		}, ""},
		{"unsupported schema version", func(in *ImplementerInput) { in.SchemaVersion = 0 }, "/schemaVersion"},
		{"zero revision", func(in *ImplementerInput) { in.Revision = 0 }, "/revision"},
		{"invalid Phase", func(in *ImplementerInput) { in.Phase.ChangeScope = []string{} }, "/phase/changeScope"},
		{"Phase with an invalid ID", func(in *ImplementerInput) { in.Phase.ID = "x y" }, "/phase/id"},
		{"Phase that depends on itself", func(in *ImplementerInput) { in.Phase.DependsOn = []domain.PhaseID{"phase-02"} }, "/phase/dependsOn/0"},
		{"Phase with a bad step", func(in *ImplementerInput) { in.Phase.Steps[1].Action = "rename" }, "/phase/steps/1/action"},
		{"missing dependency result", func(in *ImplementerInput) { in.Dependencies = nil }, "/dependencies"},
		{"extra dependency result", func(in *ImplementerInput) {
			in.Dependencies = append(in.Dependencies, DependencyResult{PhaseID: "phase-09", Summary: "s", IntegrationCommit: testCommit})
		}, "/dependencies"},
		{"dependency results in the wrong order", func(in *ImplementerInput) {
			in.Phase.DependsOn = []domain.PhaseID{"phase-01", "phase-03"}
			in.Dependencies = []DependencyResult{
				{PhaseID: "phase-03", Summary: "s", IntegrationCommit: testCommit},
				{PhaseID: "phase-01", Summary: "s", IntegrationCommit: testCommit},
			}
		}, "/dependencies/0/phaseId"},
		{"dependency result of another Phase", func(in *ImplementerInput) { in.Dependencies[0].PhaseID = "phase-07" }, "/dependencies/0/phaseId"},
		{"dependency result with an invalid Phase ID", func(in *ImplementerInput) { in.Dependencies[0].PhaseID = "" }, "/dependencies/0/phaseId"},
		{"dependency result with a blank summary", func(in *ImplementerInput) { in.Dependencies[0].Summary = " " }, "/dependencies/0/summary"},
		{"dependency result with a long summary", func(in *ImplementerInput) {
			in.Dependencies[0].Summary = strings.Repeat("s", MaxTextBytes+1)
		}, "/dependencies/0/summary"},
		{"dependency result with an invalid commit", func(in *ImplementerInput) { in.Dependencies[0].IntegrationCommit = "main" }, "/dependencies/0/integrationCommit"},
		{"empty workspace", func(in *ImplementerInput) { in.Workspace = "" }, "/workspace"},
		{"relative workspace", func(in *ImplementerInput) { in.Workspace = "rev-0002/phase-02" }, "/workspace"},
		{"unclean workspace", func(in *ImplementerInput) { in.Workspace = "/a/../b" }, "/workspace"},
		{"invalid base commit", func(in *ImplementerInput) { in.BaseCommit = "HEAD" }, "/baseCommit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := validImplementerInput()
			// A mutation never reaches the shared slices of another case.
			in.Phase.Steps = append([]PlanStep{}, in.Phase.Steps...)
			in.Dependencies = append([]DependencyResult{}, in.Dependencies...)
			tt.mutate(&in)
			err := in.Validate()
			if tt.pointer == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			checkError(t, err, strictjson.ErrInvalidValue, tt.pointer)
		})
	}
}

const wantImplementerInstructions = `You are the Implementer of phase phase-02 (plan revision 2): Wire the middleware

## Workspace
/state/run-01/worktrees/rev-0002/phase-02
The workspace is a Git worktree of the repository, created at commit 0123456789abcdef0123456789abcdef01234567. Make the change in it. You do not need to commit: Bellona collects the changes in the worktree.

## Goal
Install the middleware on the router
and keep the old route

## Change scope
Change only paths that match these patterns:
- cmd/**
- *.md

## Steps
1. modify cmd/server/main.go
Use the middleware
before the handlers
2. create docs/routes.md
Describe the routes

## Constraints
- Do not rename a route
and keep the log format
- Keep the binary small

## Context files
Read these files first:
- cmd/server/main.go
- docs/routes.md

## Acceptance criteria
- AC-01: A request without permission receives HTTP 403
- AC-02: The routes document lists every route
in the router

## Results of the phases this phase depends on
- phase-01 (integrated as commit 0123456789abcdef0123456789abcdef01234567): Added the middleware and its tests

## Result
When you are done, answer with the structured result of the output schema. List in reportedChangedFiles every file that you changed.
`

const wantPlannerInstructions = `You are the Planner of this work. Investigate the repository and answer with a plan for the request below.

## Request
Add a flag that prints more.
Keep the exit codes.

## Workspace
/state/run-01/worktrees/integration
The workspace is a Git worktree of the repository, at commit fedcba9876543210fedcba9876543210fedcba98.

## Checks
These checks are defined in trusted configuration. A phase names the checks that verify it in verificationRefs. A plan cannot define a command of its own.
- lint
- unit-tests

## Answer
Answer with a plan of the output schema: the phases in dispatch order, each with a unique ID, its dependencies, a change scope, steps and acceptance criteria.
`

func TestInstructionsImplementerGolden(t *testing.T) {
	in := validImplementerInput()
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := in.Instructions(); got != wantImplementerInstructions {
		t.Errorf("Instructions =\n%s\nwant\n%s", got, wantImplementerInstructions)
	}
}

func TestInstructionsPlannerGolden(t *testing.T) {
	in := validPlannerInput()
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := in.Instructions(); got != wantPlannerInstructions {
		t.Errorf("Instructions =\n%s\nwant\n%s", got, wantPlannerInstructions)
	}
}

func TestInstructionsAreDeterministic(t *testing.T) {
	planner, implementer := validPlannerInput(), validImplementerInput()
	for i := range 20 {
		if got := planner.Instructions(); got != wantPlannerInstructions {
			t.Fatalf("rendering %d of the planner input differs", i)
		}
		if got := implementer.Instructions(); got != wantImplementerInstructions {
			t.Fatalf("rendering %d of the implementer input differs", i)
		}
	}
	// A decoded copy renders the same bytes as the original.
	data, err := strictjson.Encode(implementer)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeImplementerInput(data)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Instructions() != implementer.Instructions() {
		t.Error("a decoded input renders differently from the original")
	}
	if !strings.HasSuffix(planner.Instructions(), "\n") || !strings.HasSuffix(implementer.Instructions(), "\n") ||
		strings.HasSuffix(planner.Instructions(), "\n\n") || strings.HasSuffix(implementer.Instructions(), "\n\n") {
		t.Error("an instruction text ends with exactly one newline")
	}
}

func TestInstructionsLeaveOutEmptySections(t *testing.T) {
	in := validImplementerInput()
	in.Phase.DependsOn, in.Dependencies = []domain.PhaseID{}, nil
	in.Phase.Steps, in.Phase.Constraints, in.Phase.ContextFiles, in.Phase.AcceptanceCriteria = nil, nil, nil, nil
	got := in.Instructions()
	for _, heading := range []string{"## Steps", "## Constraints", "## Context files", "## Acceptance criteria", "## Results of the phases this phase depends on"} {
		if strings.Contains(got, heading) {
			t.Errorf("the text has the empty section %q:\n%s", heading, got)
		}
	}
	for _, heading := range []string{"## Workspace", "## Goal", "## Change scope", "## Result"} {
		if !strings.Contains(got, heading) {
			t.Errorf("the text lacks the section %q:\n%s", heading, got)
		}
	}
	want := `You are the Implementer of phase phase-02 (plan revision 2): Wire the middleware

## Workspace
/state/run-01/worktrees/rev-0002/phase-02
The workspace is a Git worktree of the repository, created at commit 0123456789abcdef0123456789abcdef01234567. Make the change in it. You do not need to commit: Bellona collects the changes in the worktree.

## Goal
Install the middleware on the router
and keep the old route

## Change scope
Change only paths that match these patterns:
- cmd/**
- *.md

## Result
When you are done, answer with the structured result of the output schema. List in reportedChangedFiles every file that you changed.
`
	if got != want {
		t.Errorf("Instructions =\n%s\nwant\n%s", got, want)
	}

	planner := validPlannerInput()
	planner.Checks = nil
	if got := planner.Instructions(); strings.Contains(got, "## Checks") || strings.Contains(got, "verificationRefs") {
		t.Errorf("a planner input without checks renders a checks section:\n%s", got)
	}
}

func TestInstructionsKeepEveryLineOfThePlan(t *testing.T) {
	in := validImplementerInput()
	got := in.Instructions()
	ph := in.Phase
	// Every multi-line text of the plan appears unchanged: whole lines for the goal
	// and a step detail, and after the marker of the item for a constraint and a
	// criterion.
	for _, want := range []string{
		"\n" + ph.Goal + "\n",
		"\n" + ph.Steps[0].Detail + "\n",
		"\n- " + ph.Constraints[0] + "\n",
		"\n- AC-02: " + ph.AcceptanceCriteria[1].Description + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the instructions do not hold %q verbatim:\n%s", want, got)
		}
	}
	// A line that starts like a list item or a heading is kept as it is.
	in.Phase.Goal = "# Not a heading\n- not an item\n    indented\n\ttabbed"
	got = in.Instructions()
	if !strings.Contains(got, "## Goal\n# Not a heading\n- not an item\n    indented\n\ttabbed\n\n## Change scope") {
		t.Errorf("a goal with unusual lines was changed:\n%s", got)
	}
	// A text that ends with a newline does not gain a blank line, and one that does
	// not gains the newline.
	in.Phase.Goal = "ends here\n"
	if !strings.Contains(in.Instructions(), "## Goal\nends here\n\n## Change scope") {
		t.Errorf("a goal that ends with a newline was rendered as:\n%s", in.Instructions())
	}
	// The request of a planner input is kept the same way.
	planner := validPlannerInput()
	planner.Request = "first\n\nthird after a blank line"
	if !strings.Contains(planner.Instructions(), "## Request\nfirst\n\nthird after a blank line\n\n## Workspace") {
		t.Errorf("a request was changed:\n%s", planner.Instructions())
	}
}

func TestInstructionsGiveTheImplementerNoCheck(t *testing.T) {
	in := validImplementerInput()
	got := in.Instructions()
	// The fixture's check names, effort, rationale and resource appear nowhere in
	// the text: passing the commands of the Phase's checks is M2 (R-VER-06).
	forbidden := append([]string{}, in.Phase.VerificationRefs...)
	forbidden = append(forbidden, "evaluator", "verificationRefs", "verifiedBy", "port:8080", "Touches the startup path", "effort", "resources")
	for _, ac := range in.Phase.AcceptanceCriteria {
		forbidden = append(forbidden, ac.VerifiedBy...)
	}
	for _, word := range forbidden {
		if strings.Contains(got, word) {
			t.Errorf("the implementer's instructions contain %q:\n%s", word, got)
		}
	}
}

func TestInstructionsHaveNoLineThatLooksLikeAnOption(t *testing.T) {
	for name, text := range map[string]string{
		"implementer": validImplementerInput().Instructions(),
		"planner":     validPlannerInput().Instructions(),
	} {
		for i, line := range strings.Split(text, "\n") {
			if len(line) >= 3 && strings.HasPrefix(line, "--") && (line[2] >= 'a' && line[2] <= 'z' || line[2] >= 'A' && line[2] <= 'Z') {
				t.Errorf("%s: line %d starts like a long option: %q", name, i+1, line)
			}
		}
	}
}

func TestInstructionsDoNotValidate(t *testing.T) {
	// The engine validates an input before it stores it. Rendering is a pure
	// function of the value and must not panic on an empty one.
	_ = PlannerInput{}.Instructions()
	_ = ImplementerInput{}.Instructions()
}
