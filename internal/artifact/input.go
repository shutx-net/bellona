package artifact

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// RoleInputSchemaVersion is the schema version of the fixed role inputs.
const RoleInputSchemaVersion = 1

// PlannerInput is the fixed input of the Planner (SPEC §12.3, R-CTX-02): the
// original request, the workspace that the Attempt runs in, the commit that the
// workspace is at, and the names of the checks that a plan may reference. The
// engine stores it with the launch intent at domain.AttemptInputPath and renders
// the instructions of the Turn from it (Instructions).
type PlannerInput struct {
	SchemaVersion int `json:"schemaVersion"`
	// Request is the user's request, as in task.json.
	Request string `json:"request"`
	// Workspace is the absolute, clean path of the worktree.
	Workspace  string          `json:"workspace"`
	BaseCommit domain.CommitID `json:"baseCommit"`
	// Checks are the names of the configured commands, sorted and unique: the
	// names that verificationRefs may use.
	Checks []string `json:"checks"`
}

// Validate checks the input: the schema version; the request (valid UTF-8, not
// blank, at most MaxRequestBytes bytes, as for a task); an absolute workspace in
// clean form; a valid commit; and sorted, unique command names.
func (in PlannerInput) Validate() error {
	if in.SchemaVersion != RoleInputSchemaVersion {
		return invalid("/schemaVersion", "schema version %d is not supported, want %d", in.SchemaVersion, RoleInputSchemaVersion)
	}
	switch {
	case !utf8.ValidString(in.Request):
		return invalid("/request", "not valid UTF-8")
	case strings.TrimSpace(in.Request) == "":
		return invalid("/request", "the request is empty")
	case len(in.Request) > MaxRequestBytes:
		return invalid("/request", "%d bytes exceed the limit of %d", len(in.Request), MaxRequestBytes)
	}
	if err := checkRoleWorkspace(in.Workspace, in.BaseCommit); err != nil {
		return err
	}
	for i, name := range in.Checks {
		at := fmt.Sprintf("/checks/%d", i)
		if err := domain.ValidateCommandName(name); err != nil {
			return invalidCause(at, err)
		}
		if i > 0 && in.Checks[i-1] >= name {
			return invalid(at, "%q does not come after %q: the names are sorted and unique", name, in.Checks[i-1])
		}
	}
	return nil
}

// checkRoleWorkspace checks the workspace and the base commit that both inputs
// carry: an absolute path in clean form, and a valid commit.
func checkRoleWorkspace(workspace string, base domain.CommitID) error {
	if workspace == "" {
		return invalid("/workspace", "the workspace is empty")
	}
	if err := checkWorkspace("/workspace", workspace); err != nil {
		return err
	}
	if err := base.Validate(); err != nil {
		return invalidCause("/baseCommit", err)
	}
	return nil
}

// DecodePlannerInput strictly decodes and validates a Planner input.
func DecodePlannerInput(data []byte) (PlannerInput, error) {
	return strictjson.Decode[PlannerInput](data)
}

// DependencyResult is what an Implementer receives about a Phase that its Phase
// depends on: the summary that the earlier Implementer reported and the commit
// that integrated the Phase.
type DependencyResult struct {
	PhaseID           domain.PhaseID  `json:"phaseId"`
	Summary           string          `json:"summary"`
	IntegrationCommit domain.CommitID `json:"integrationCommit"`
}

func (d DependencyResult) validate() error {
	if err := d.PhaseID.Validate(); err != nil {
		return invalidCause("/phaseId", err)
	}
	if err := checkPlanText("/summary", d.Summary); err != nil {
		return err
	}
	if err := d.IntegrationCommit.Validate(); err != nil {
		return invalidCause("/integrationCommit", err)
	}
	return nil
}

// ImplementerInput is the fixed input of an Implementer (SPEC §12.3, R-CTX-02):
// its Phase from the accepted plan, the results of the Phases it depends on, the
// workspace and the commit that the workspace is at. It holds no check command:
// the Implementer receives the commands of its Phase's checks only from M2
// (R-VER-06). The engine stores it with the launch intent at
// domain.AttemptInputPath and renders the instructions of the Turn from it
// (Instructions).
type ImplementerInput struct {
	SchemaVersion int `json:"schemaVersion"`
	// Revision is the Plan Revision of the Attempt, 1 or more.
	Revision int       `json:"revision"`
	Phase    PlanPhase `json:"phase"`
	// Dependencies holds one result per entry of Phase.DependsOn, in that order.
	Dependencies []DependencyResult `json:"dependencies"`
	// Workspace is the absolute, clean path of the Phase worktree.
	Workspace  string          `json:"workspace"`
	BaseCommit domain.CommitID `json:"baseCommit"`
}

// Validate checks the input: the schema version, a Plan Revision of 1 or more,
// the Phase (PlanPhase.Validate), one valid dependency result per dependency of
// the Phase in the order of Phase.DependsOn, an absolute workspace in clean form
// and a valid commit.
func (in ImplementerInput) Validate() error {
	if in.SchemaVersion != RoleInputSchemaVersion {
		return invalid("/schemaVersion", "schema version %d is not supported, want %d", in.SchemaVersion, RoleInputSchemaVersion)
	}
	if in.Revision < 1 {
		return invalid("/revision", "revision %d, want 1 or more", in.Revision)
	}
	if err := nest("/phase", in.Phase.Validate()); err != nil {
		return err
	}
	if got, want := len(in.Dependencies), len(in.Phase.DependsOn); got != want {
		return invalid("/dependencies", "%d results, want one for each of the %d dependencies of the Phase", got, want)
	}
	for i, d := range in.Dependencies {
		at := fmt.Sprintf("/dependencies/%d", i)
		if err := nest(at, d.validate()); err != nil {
			return err
		}
		if want := in.Phase.DependsOn[i]; d.PhaseID != want {
			return invalid(at+"/phaseId", "phase %q, want %q: the results follow the order of dependsOn", string(d.PhaseID), string(want))
		}
	}
	return checkRoleWorkspace(in.Workspace, in.BaseCommit)
}

// DecodeImplementerInput strictly decodes and validates an Implementer input.
func DecodeImplementerInput(data []byte) (ImplementerInput, error) {
	return strictjson.Decode[ImplementerInput](data)
}

// instructionWriter renders the headed sections of an instruction text. A text
// that the plan or the request wrote goes in verbatim, line by line and without
// indentation, so that every line reaches the agent unchanged.
type instructionWriter struct {
	b strings.Builder
}

// heading starts a section: a blank line, unless it is the first thing written,
// and the heading line.
func (w *instructionWriter) heading(h string) {
	if w.b.Len() > 0 {
		w.b.WriteByte('\n')
	}
	w.b.WriteString("## ")
	w.b.WriteString(h)
	w.b.WriteByte('\n')
}

// line writes one line of text that Bellona wrote.
func (w *instructionWriter) line(s string) {
	w.b.WriteString(s)
	w.b.WriteByte('\n')
}

// verbatim writes a text of the plan or the request, and ends the last line.
func (w *instructionWriter) verbatim(s string) {
	w.b.WriteString(s)
	if !strings.HasSuffix(s, "\n") {
		w.b.WriteByte('\n')
	}
}

// item writes a list item: the marker, then the text of the item verbatim.
func (w *instructionWriter) item(marker, s string) {
	w.b.WriteString(marker)
	w.verbatim(s)
}

func (w *instructionWriter) String() string { return w.b.String() }

// Instructions renders the text that the Planner receives as the user message
// of its Turn. The rendering is a pure function of the input, so that the same
// input gives the same bytes every time, and it does not validate the input: the
// engine validates it before it stores it. Sections that would be empty are left
// out.
func (in PlannerInput) Instructions() string {
	var w instructionWriter
	w.line("You are the Planner of this work. Investigate the repository and answer with a plan for the request below.")
	w.heading("Request")
	w.verbatim(in.Request)
	w.heading("Workspace")
	w.line(in.Workspace)
	w.line("The workspace is a Git worktree of the repository, at commit " + string(in.BaseCommit) + ".")
	if len(in.Checks) > 0 {
		w.heading("Checks")
		w.line("These checks are defined in trusted configuration. A phase names the checks that verify it in verificationRefs. A plan cannot define a command of its own.")
		for _, name := range in.Checks {
			w.item("- ", name)
		}
	}
	w.heading("Answer")
	w.line("Answer with a plan of the output schema: the phases in dispatch order, each with a unique ID, its dependencies, a change scope, steps and acceptance criteria.")
	return w.String()
}

// Instructions renders the text that an Implementer receives as the user message
// of its Turn: the Phase ID, the revision and the title; the workspace and the
// commit it is at; the goal; the change scope; the steps; the constraints; the
// context files; the acceptance criteria; the results of the Phases it depends
// on; and a closing request for the structured result. It names no check, no
// verification reference, no effort and no resource: the Implementer receives the
// commands of its checks only from M2 (R-VER-06). The rendering is a pure function
// of the input and does not validate it. Sections that would be empty are left
// out.
func (in ImplementerInput) Instructions() string {
	var w instructionWriter
	ph := in.Phase
	w.line(fmt.Sprintf("You are the Implementer of phase %s (plan revision %d): %s", ph.ID, in.Revision, ph.Title))
	w.heading("Workspace")
	w.line(in.Workspace)
	w.line("The workspace is a Git worktree of the repository, created at commit " + string(in.BaseCommit) + ". Make the change in it. You do not need to commit: Bellona collects the changes in the worktree.")
	w.heading("Goal")
	w.verbatim(ph.Goal)
	if len(ph.ChangeScope) > 0 {
		w.heading("Change scope")
		w.line("Change only paths that match these patterns:")
		for _, pattern := range ph.ChangeScope {
			w.item("- ", pattern)
		}
	}
	if len(ph.Steps) > 0 {
		w.heading("Steps")
		for i, s := range ph.Steps {
			w.line(fmt.Sprintf("%d. %s %s", i+1, s.Action, s.File))
			w.verbatim(s.Detail)
		}
	}
	if len(ph.Constraints) > 0 {
		w.heading("Constraints")
		for _, c := range ph.Constraints {
			w.item("- ", c)
		}
	}
	if len(ph.ContextFiles) > 0 {
		w.heading("Context files")
		w.line("Read these files first:")
		for _, f := range ph.ContextFiles {
			w.item("- ", f)
		}
	}
	if len(ph.AcceptanceCriteria) > 0 {
		w.heading("Acceptance criteria")
		for _, c := range ph.AcceptanceCriteria {
			w.item("- "+c.ID+": ", c.Description)
		}
	}
	if len(in.Dependencies) > 0 {
		w.heading("Results of the phases this phase depends on")
		for _, d := range in.Dependencies {
			w.item(fmt.Sprintf("- %s (integrated as commit %s): ", d.PhaseID, d.IntegrationCommit), d.Summary)
		}
	}
	w.heading("Result")
	w.line("When you are done, answer with the structured result of the output schema. List in reportedChangedFiles every file that you changed.")
	return w.String()
}
