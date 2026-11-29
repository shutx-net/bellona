package artifact

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// PlanSchemaVersion is the schema version of a plan.
const PlanSchemaVersion = 1

// Limits of a plan. The lists keep a plan small enough to read whole. The
// number of Phases is bounded by domain.ValidatePhaseGraph.
const (
	maxPlanPhases     = 256
	maxPlanListLen    = 256
	maxPlanRefs       = 64
	maxExclusiveCount = 64
	maxExclusiveBytes = 256
)

var (
	criterionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	effortPattern      = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
)

// StepAction is what a step of a Phase does to its file (SPEC §8).
type StepAction string

// The step actions.
const (
	StepCreate StepAction = "create"
	StepModify StepAction = "modify"
	StepDelete StepAction = "delete"
)

var stepActions = []StepAction{StepCreate, StepModify, StepDelete}

// StepActions returns every step action in declaration order. The caller may
// modify the returned slice.
func StepActions() []StepAction { return slices.Clone(stepActions) }

// Valid reports whether a is one of the three actions.
func (a StepAction) Valid() bool { return slices.Contains(stepActions, a) }

// String returns the action name.
func (a StepAction) String() string { return string(a) }

// MarshalText implements encoding.TextMarshaler and refuses an unknown action.
func (a StepAction) MarshalText() ([]byte, error) {
	return enumText(a, stepActions, "a step action")
}

// UnmarshalText implements encoding.TextUnmarshaler and refuses an unknown
// action, including the empty string.
func (a *StepAction) UnmarshalText(b []byte) error {
	v, err := parseEnum(b, stepActions, "a step action")
	if err != nil {
		return err
	}
	*a = v
	return nil
}

// enumText is the MarshalText of a string enumeration: it refuses a value that
// is not among values with an error that wraps domain.ErrInvalidEnum.
func enumText[T ~string](v T, values []T, what string) ([]byte, error) {
	if !slices.Contains(values, v) {
		return nil, fmt.Errorf("%w: %q is not %s", domain.ErrInvalidEnum, string(v), what)
	}
	return []byte(v), nil
}

// parseEnum is the UnmarshalText of a string enumeration.
func parseEnum[T ~string](b []byte, values []T, what string) (T, error) {
	v := T(b)
	if !slices.Contains(values, v) {
		return "", fmt.Errorf("%w: %q is not %s", domain.ErrInvalidEnum, string(b), what)
	}
	return v, nil
}

// Plan is the plan of a Run (SPEC §8, "Plan"): the Planner's output, which the
// engine validates and, once it accepts it, stores at domain.PlanPath with a
// revision number that the engine assigns. A hand-written plan has the same form.
//
// The contract is provisional (SPEC §21 leaves its formal fields to the
// implementation). M1b validates the subset that Validate lists; M2 completes
// the checks of R-ART-03 to R-ART-05, such as the means of verification of each
// criterion and the steps within the change scope. M1b accepts and validates the
// format of execution, evaluation, resources and finalEvaluation but uses none of
// them.
type Plan struct {
	SchemaVersion int         `json:"schemaVersion"`
	Phases        []PlanPhase `json:"phases"`
	// FinalEvaluation is the Planner's proposal for the final evaluation.
	FinalEvaluation *EvaluationProposal `json:"finalEvaluation,omitzero"`
}

// PlanPhase is one Phase of a plan. Goal, Steps, Constraints and ContextFiles
// carry the Planner's investigation and design to the Implementer.
type PlanPhase struct {
	ID    domain.PhaseID `json:"id"`
	Title string         `json:"title"`
	Goal  string         `json:"goal"`
	// DependsOn lists the Phases that must be accepted before this one starts.
	DependsOn []domain.PhaseID `json:"dependsOn"`
	// ChangeScope lists the patterns of the change-scope grammar (SPEC §8,
	// domain.ParseScopePattern) that bound what the Phase may change.
	ChangeScope  []string   `json:"changeScope"`
	ContextFiles []string   `json:"contextFiles"`
	Steps        []PlanStep `json:"steps"`
	Constraints  []string   `json:"constraints"`
	// Resources, Execution and Evaluation are proposals that M1b validates and
	// does not use.
	Resources          *PhaseResources       `json:"resources,omitzero"`
	Execution          *ExecutionProposal    `json:"execution,omitzero"`
	Evaluation         *EvaluationProposal   `json:"evaluation,omitzero"`
	AcceptanceCriteria []AcceptanceCriterion `json:"acceptanceCriteria"`
	// VerificationRefs name checks defined in trusted configuration. The engine
	// checks them against the frozen policy; a plan cannot introduce a command.
	VerificationRefs []string `json:"verificationRefs"`
}

// PlanStep is one step of a Phase: an action on a repository file.
type PlanStep struct {
	File   string     `json:"file"`
	Action StepAction `json:"action"`
	Detail string     `json:"detail"`
}

// PhaseResources lists the logical IDs of the shared resources that a Phase
// needs exclusively (SPEC §10.1).
type PhaseResources struct {
	Exclusive []string `json:"exclusive"`
}

// ExecutionProposal is the Planner's proposal for the effort of the Implementer.
type ExecutionProposal struct {
	Effort    string `json:"effort"`
	Rationale string `json:"rationale,omitzero"`
}

// EvaluationProposal is the Planner's proposal for the effort of an Evaluator.
type EvaluationProposal struct {
	Effort string `json:"effort"`
}

// AcceptanceCriterion is one acceptance criterion of a Phase. VerifiedBy names
// the checks, or the reserved value "evaluator", that verify it (SPEC §8).
type AcceptanceCriterion struct {
	ID          string   `json:"id"`
	Description string   `json:"description"`
	VerifiedBy  []string `json:"verifiedBy"`
}

// DecodePlan strictly decodes and validates a plan.
func DecodePlan(data []byte) (Plan, error) {
	return strictjson.Decode[Plan](data)
}

// Validate checks the M1b subset of the plan rules. The pointers of its errors
// are JSON Pointers into the plan, for example /phases/1/changeScope/0.
//
//   - The schema version is PlanSchemaVersion.
//   - There are 1 to 256 Phases, and their definitions pass
//     domain.ValidatePhaseGraph: distinct valid IDs, dependencies that name another
//     Phase of the plan without repeats, and no cycle.
//   - Each Phase passes PlanPhase.Validate.
//   - A finalEvaluation proposal has an effort of the permitted form.
//
// Whether a verification reference names a configured command is not checked
// here: the engine checks it against the frozen policy (R-CFG-02). The means of
// verification of a criterion and the permitted effort values are M2.
func (p Plan) Validate() error {
	if p.SchemaVersion != PlanSchemaVersion {
		return invalid("/schemaVersion", "schema version %d is not supported, want %d", p.SchemaVersion, PlanSchemaVersion)
	}
	if err := domain.ValidatePhaseGraph(p.PhaseDefinitions()); err != nil {
		return err
	}
	for i, ph := range p.Phases {
		if err := nest(fmt.Sprintf("/phases/%d", i), ph.Validate()); err != nil {
			return err
		}
	}
	if p.FinalEvaluation != nil {
		return nest("/finalEvaluation", p.FinalEvaluation.validate())
	}
	return nil
}

// PhaseDefinitions returns the Phases of the plan in plan order as the
// definitions that PlanAccepted records: the ID and the dependencies. The
// returned slices are copies.
func (p Plan) PhaseDefinitions() []domain.PhaseDefinition {
	out := make([]domain.PhaseDefinition, len(p.Phases))
	for i, ph := range p.Phases {
		out[i] = domain.PhaseDefinition{ID: ph.ID, DependsOn: append([]domain.PhaseID{}, ph.DependsOn...)}
	}
	return out
}

// Phase returns the Phase with the given ID. The slices of the result are shared
// with the plan.
func (p Plan) Phase(id domain.PhaseID) (PlanPhase, bool) {
	for _, ph := range p.Phases {
		if ph.ID == id {
			return ph, true
		}
	}
	return PlanPhase{}, false
}

// Validate checks one Phase on its own, without the plan around it. The pointers
// of its errors are relative to the Phase, for example /changeScope/0.
//
//   - The ID is valid. Each dependency is a valid ID, not repeated and not the
//     Phase itself.
//   - The title and the goal are valid UTF-8 text that is not blank, of at most
//     MaxTextBytes bytes.
//   - The change scope has 1 to 256 distinct patterns that
//     domain.ParseScopePattern accepts (R-ART-06).
//   - The context files are at most 256 distinct repository-relative paths.
//   - There are at most 256 steps, each with a repository-relative path, a valid
//     action and a detail that is not blank.
//   - There are at most 256 constraints, each a text that is not blank.
//   - Resources.Exclusive has at most 64 entries that are not blank, of at most 256
//     bytes.
//   - An effort matches [a-z][a-z0-9_-]*, and a rationale is valid UTF-8 of at most
//     MaxTextBytes bytes.
//   - There are at most 256 acceptance criteria with distinct IDs of the form
//     [A-Za-z0-9][A-Za-z0-9._-]{0,63}, a description that is not blank, and
//     distinct verifiedBy entries that are command names (the reserved value
//     "evaluator" has that form). A criterion with no entry is accepted:
//     rejecting it is M2 (R-ART-04).
//   - There are at most 64 distinct verification references, each a command name.
//
// The graph rules (a dependency on an unknown Phase, a cycle) belong to the plan
// and are checked by Plan.Validate.
func (p PlanPhase) Validate() error {
	if err := p.ID.Validate(); err != nil {
		return invalidCause("/id", err)
	}
	if err := checkDependsOn(p.ID, p.DependsOn); err != nil {
		return err
	}
	if err := checkPlanText("/title", p.Title); err != nil {
		return err
	}
	if err := checkPlanText("/goal", p.Goal); err != nil {
		return err
	}
	if err := p.checkScopeAndFiles(); err != nil {
		return err
	}
	if n := len(p.Steps); n > maxPlanListLen {
		return invalid("/steps", "%d steps exceed the limit of %d", n, maxPlanListLen)
	}
	for i, s := range p.Steps {
		if err := nest(fmt.Sprintf("/steps/%d", i), s.validate()); err != nil {
			return err
		}
	}
	if err := checkPlanTexts("/constraints", "constraints", p.Constraints); err != nil {
		return err
	}
	if p.Resources != nil {
		if err := nest("/resources", p.Resources.validate()); err != nil {
			return err
		}
	}
	if p.Execution != nil {
		if err := nest("/execution", p.Execution.validate()); err != nil {
			return err
		}
	}
	if p.Evaluation != nil {
		if err := nest("/evaluation", p.Evaluation.validate()); err != nil {
			return err
		}
	}
	if err := p.checkCriteria(); err != nil {
		return err
	}
	return checkNames("/verificationRefs", "verification references", p.VerificationRefs)
}

// checkDependsOn checks the dependencies of the Phase id on their own: valid,
// not repeated and not the Phase itself.
func checkDependsOn(id domain.PhaseID, deps []domain.PhaseID) error {
	if n := len(deps); n > maxPlanPhases {
		return invalid("/dependsOn", "%d dependencies exceed the limit of %d", n, maxPlanPhases)
	}
	seen := make(map[domain.PhaseID]bool, len(deps))
	for j, dep := range deps {
		at := fmt.Sprintf("/dependsOn/%d", j)
		if err := dep.Validate(); err != nil {
			return invalidCause(at, err)
		}
		switch {
		case dep == id:
			return invalid(at, "phase %q depends on itself", string(dep))
		case seen[dep]:
			return invalid(at, "phase %q lists %q twice", string(id), string(dep))
		}
		seen[dep] = true
	}
	return nil
}

// checkScopeAndFiles checks the change scope and the context files.
func (p PlanPhase) checkScopeAndFiles() error {
	if n := len(p.ChangeScope); n < 1 || n > maxPlanListLen {
		return invalid("/changeScope", "%d patterns, want 1 to %d", n, maxPlanListLen)
	}
	patterns := make(map[string]int, len(p.ChangeScope))
	for j, pattern := range p.ChangeScope {
		at := fmt.Sprintf("/changeScope/%d", j)
		if _, err := domain.ParseScopePattern(pattern); err != nil {
			return invalidCause(at, err)
		}
		if first, dup := patterns[pattern]; dup {
			return invalid(at, "%q is already listed at index %d", pattern, first)
		}
		patterns[pattern] = j
	}
	if n := len(p.ContextFiles); n > maxPlanListLen {
		return invalid("/contextFiles", "%d files exceed the limit of %d", n, maxPlanListLen)
	}
	files := make(map[string]int, len(p.ContextFiles))
	for j, file := range p.ContextFiles {
		at := fmt.Sprintf("/contextFiles/%d", j)
		if err := validateRepoPath(file); err != nil {
			return invalid(at, "%v", err)
		}
		if first, dup := files[file]; dup {
			return invalid(at, "%q is already listed at index %d", file, first)
		}
		files[file] = j
	}
	return nil
}

// checkCriteria checks the acceptance criteria.
func (p PlanPhase) checkCriteria() error {
	if n := len(p.AcceptanceCriteria); n > maxPlanListLen {
		return invalid("/acceptanceCriteria", "%d criteria exceed the limit of %d", n, maxPlanListLen)
	}
	ids := make(map[string]int, len(p.AcceptanceCriteria))
	for i, c := range p.AcceptanceCriteria {
		at := fmt.Sprintf("/acceptanceCriteria/%d", i)
		if err := nest(at, c.validate()); err != nil {
			return err
		}
		if first, dup := ids[c.ID]; dup {
			return invalid(at+"/id", "criterion %q is already defined at index %d", c.ID, first)
		}
		ids[c.ID] = i
	}
	return nil
}

func (s PlanStep) validate() error {
	if err := validateRepoPath(s.File); err != nil {
		return invalid("/file", "%v", err)
	}
	if !s.Action.Valid() {
		return invalid("/action", "%q is not a step action", string(s.Action))
	}
	return checkPlanText("/detail", s.Detail)
}

func (r PhaseResources) validate() error {
	if n := len(r.Exclusive); n > maxExclusiveCount {
		return invalid("/exclusive", "%d resources exceed the limit of %d", n, maxExclusiveCount)
	}
	for i, id := range r.Exclusive {
		at := fmt.Sprintf("/exclusive/%d", i)
		switch {
		case !utf8.ValidString(id):
			return invalid(at, "not valid UTF-8")
		case strings.TrimSpace(id) == "":
			return invalid(at, "the resource ID is empty")
		case len(id) > maxExclusiveBytes:
			return invalid(at, "%d bytes exceed the limit of %d", len(id), maxExclusiveBytes)
		}
	}
	return nil
}

func (e ExecutionProposal) validate() error {
	if err := checkEffort("/effort", e.Effort); err != nil {
		return err
	}
	return checkLimitedText("/rationale", e.Rationale, MaxTextBytes)
}

func (e EvaluationProposal) validate() error { return checkEffort("/effort", e.Effort) }

func (c AcceptanceCriterion) validate() error {
	if !criterionIDPattern.MatchString(c.ID) {
		return invalid("/id", "%q does not match %s", c.ID, criterionIDPattern)
	}
	if err := checkPlanText("/description", c.Description); err != nil {
		return err
	}
	return checkNames("/verifiedBy", "verifiedBy entries", c.VerifiedBy)
}

// checkEffort checks the form of an effort value. Which values are permitted is
// M2 (R-ART-03).
func checkEffort(pointer, effort string) error {
	if !effortPattern.MatchString(effort) {
		return invalid(pointer, "%q does not match %s", effort, effortPattern)
	}
	return nil
}

// checkPlanText checks a title, goal, detail or description: valid UTF-8, not
// blank, and at most MaxTextBytes bytes.
func checkPlanText(pointer, s string) error {
	if err := checkText(s); err != nil {
		return invalid(pointer, "%v", err)
	}
	return nil
}

// checkPlanTexts checks a list of at most maxPlanListLen texts that are not
// blank.
func checkPlanTexts(pointer, what string, list []string) error {
	if n := len(list); n > maxPlanListLen {
		return invalid(pointer, "%d %s exceed the limit of %d", n, what, maxPlanListLen)
	}
	for i, s := range list {
		if err := checkPlanText(fmt.Sprintf("%s/%d", pointer, i), s); err != nil {
			return err
		}
	}
	return nil
}

// checkNames checks a list of at most maxPlanRefs distinct command names.
func checkNames(pointer, what string, list []string) error {
	if n := len(list); n > maxPlanRefs {
		return invalid(pointer, "%d %s exceed the limit of %d", n, what, maxPlanRefs)
	}
	seen := make(map[string]int, len(list))
	for i, name := range list {
		at := fmt.Sprintf("%s/%d", pointer, i)
		if err := domain.ValidateCommandName(name); err != nil {
			return invalidCause(at, err)
		}
		if first, dup := seen[name]; dup {
			return invalid(at, "%q is already listed at index %d", name, first)
		}
		seen[name] = i
	}
	return nil
}

// PlanSchema is the JSON Schema, as text, of the Planner's output contract: the
// engine passes it to the runtime as agent.Request.OutputSchema so that a host
// that validates structured output holds the agent to the contract (SPEC §8,
// §11.3). It describes the members of Plan and their text limits, with the checks
// that a schema cannot express (the grammar of a change-scope pattern, the
// repository-relative paths, distinct entries, the dependency graph, the
// limits on the length of a list) left to Plan.Validate, which the engine always
// applies. The descriptions state those rules for the model. As for
// ImplementationResultSchema, the maxLength of a text is the byte limit divided
// by 4 (schemaMaxTextLength).
//
// The top level is one object, and the schema uses only the keywords that
// ImplementationResultSchema uses, plus description.
const PlanSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["schemaVersion", "phases"],
  "properties": {
    "schemaVersion": {"type": "integer", "const": 1},
    "phases": {
      "type": "array",
      "description": "The phases of the plan in dispatch order: 1 to 256 phases. A phase starts only after every phase it depends on has been accepted.",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["id", "title", "goal", "dependsOn", "changeScope", "contextFiles", "steps", "constraints", "acceptanceCriteria", "verificationRefs"],
        "properties": {
          "id": {"type": "string", "minLength": 1, "description": "Unique phase ID: a letter or digit, then up to 63 letters, digits, dots, underscores or hyphens."},
          "title": {"type": "string", "minLength": 1, "maxLength": 1024, "description": "Short title of the phase."},
          "goal": {"type": "string", "minLength": 1, "maxLength": 1024, "description": "What the phase achieves and why. The Implementer reads it as its main instruction."},
          "dependsOn": {"type": "array", "items": {"type": "string", "minLength": 1}, "description": "IDs of other phases of this plan that must be accepted before this phase starts. Empty when there is none. No cycles."},
          "changeScope": {"type": "array", "items": {"type": "string", "minLength": 1, "maxLength": 256}, "description": "1 to 256 repository-relative path patterns that bound what the phase may change. A star matches within one path segment and a double star segment matches zero or more segments. No absolute paths, no .. segments, no negation."},
          "contextFiles": {"type": "array", "items": {"type": "string", "minLength": 1}, "description": "Repository-relative paths of files that the Implementer should read first."},
          "steps": {
            "type": "array",
            "description": "The steps of the phase in order. Every step file lies within the change scope.",
            "items": {
              "type": "object",
              "additionalProperties": false,
              "required": ["file", "action", "detail"],
              "properties": {
                "file": {"type": "string", "minLength": 1, "description": "Repository-relative path of the file."},
                "action": {"type": "string", "enum": ["create", "modify", "delete"], "description": "What the step does to the file."},
                "detail": {"type": "string", "minLength": 1, "maxLength": 1024, "description": "What to do."}
              }
            }
          },
          "constraints": {"type": "array", "items": {"type": "string", "minLength": 1, "maxLength": 1024}, "description": "Rules that the change must not break."},
          "resources": {
            "type": "object",
            "additionalProperties": false,
            "required": ["exclusive"],
            "description": "Shared resources that the phase needs exclusively.",
            "properties": {
              "exclusive": {"type": "array", "items": {"type": "string", "minLength": 1, "maxLength": 64}, "description": "Logical resource IDs such as database:integration-test or port:8080."}
            }
          },
          "execution": {
            "type": "object",
            "additionalProperties": false,
            "required": ["effort"],
            "description": "The planner's proposal for the implementer.",
            "properties": {
              "effort": {"type": "string", "minLength": 1, "description": "Proposed effort level: lowercase letters, digits, underscores or hyphens, starting with a letter."},
              "rationale": {"type": "string", "minLength": 1, "maxLength": 1024, "description": "Why this effort."}
            }
          },
          "evaluation": {
            "type": "object",
            "additionalProperties": false,
            "required": ["effort"],
            "description": "The planner's proposal for a review of the phase.",
            "properties": {
              "effort": {"type": "string", "minLength": 1, "description": "Proposed effort level."}
            }
          },
          "acceptanceCriteria": {
            "type": "array",
            "description": "The criteria that decide whether the phase is done.",
            "items": {
              "type": "object",
              "additionalProperties": false,
              "required": ["id", "description", "verifiedBy"],
              "properties": {
                "id": {"type": "string", "minLength": 1, "description": "Criterion ID, unique within the phase: a letter or digit, then up to 63 letters, digits, dots, underscores or hyphens."},
                "description": {"type": "string", "minLength": 1, "maxLength": 1024, "description": "The observable condition."},
                "verifiedBy": {"type": "array", "items": {"type": "string", "minLength": 1}, "description": "Names of checks from verificationRefs, or the reserved value evaluator."}
              }
            }
          },
          "verificationRefs": {"type": "array", "items": {"type": "string", "minLength": 1}, "description": "Names of the checks that verify the phase. They must be defined in the trusted configuration: a plan cannot define a command of its own."}
        }
      }
    },
    "finalEvaluation": {
      "type": "object",
      "additionalProperties": false,
      "required": ["effort"],
      "description": "The planner's proposal for the final evaluation.",
      "properties": {
        "effort": {"type": "string", "minLength": 1, "description": "Proposed effort level."}
      }
    }
  }
}`
