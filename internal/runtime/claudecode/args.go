package claudecode

import (
	"strconv"
	"strings"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
)

// ownedArgs are the options that this adapter owns: it sets them itself, or it
// must not let a role change them. A role's args must contain none of them
// (R-RUN-09). Every spelling of an option is listed, so that agent.OwnsArgument
// recognises the long form, the short form and the name=value form.
//
// --disallowedTools is deliberately not owned. The adapter emits it to remove
// the tools that start other agents, and a user may use it too, to remove more
// tools (R-WS-08, SPEC §11.1). Under scope enforcement, which is post-MVP, the
// permission-mode option and the allow and deny rule options would join this
// list (SPEC §11.3, Adapter-owned arguments).
var ownedArgs = []string{
	"-p", "--print",
	"--output-format", "--input-format", "--json-schema",
	"--session-id", "-r", "--resume", "-c", "--continue", "--fork-session", "--no-session-persistence",
	"--model", "--effort", "--max-turns", "--max-budget-usd",
	"--verbose", "--append-system-prompt",
	"--safe-mode", "--bare",
}

// delegationTools are the tools that reach other agents (SPEC §11.1, §11.3,
// Subagents): the delegation tool, the one that orchestrates subagents, the one
// that runs scheduled tasks in the cloud, and the one that delivers messages to
// agents that are already running. The list follows the decision of
// 2026-11-28 on SendMessage. ListAgents, CronCreate and ScheduleWakeup are not
// in it: they start no other agent.
var delegationTools = []string{"Task", "Workflow", "RemoteTrigger", "SendMessage"}

// buildArgs returns the argument vector of one Turn, without the program name.
// The prompt is never part of it: it goes to standard input (R-RUN-09).
//
// The order is fixed. The mode and the output format come first. Then each
// option appears only when the request sets it: the session ID, the model, the
// effort, the step cap, the cost cap, the output schema and the role definition.
// --safe-mode follows for the isolated customization, then the removal of the
// delegation tools for a role that may not delegate, and the role's own
// arguments come last, so that they cannot be mistaken for the value of an
// option of the adapter. A tool list that follows --disallowedTools would absorb
// a value argument of a role, so a role's args hold options only.
//
// No permission-granting and no sandbox argument is ever added: the adapter
// leaves the host's permission handling and sandbox alone (SPEC §11.3).
//
// The values are separate elements, as in the host's own documentation. A role
// definition that begins with a hyphen would be read as an option by a host that
// does not treat the next element as the value; the definitions that Bellona
// ships begin with a heading.
func buildArgs(req agent.Request) []string {
	args := []string{"-p", "--output-format", "stream-json", "--verbose"}
	if req.SessionID != "" {
		args = append(args, "--session-id", string(req.SessionID))
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.Effort != "" {
		args = append(args, "--effort", req.Effort)
	}
	if req.Limits.MaxAgentSteps > 0 {
		args = append(args, "--max-turns", strconv.Itoa(req.Limits.MaxAgentSteps))
	}
	if req.Limits.MaxTurnCostUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(req.Limits.MaxTurnCostUSD, 'f', -1, 64))
	}
	if req.OutputSchema != "" {
		args = append(args, "--json-schema", req.OutputSchema)
	}
	if len(req.RoleDefinition) > 0 {
		args = append(args, "--append-system-prompt", string(req.RoleDefinition))
	}
	if req.Customization == domain.CustomizationIsolated {
		args = append(args, "--safe-mode")
	}
	if !req.MayDelegate {
		args = append(args, "--disallowedTools", strings.Join(delegationTools, ","))
	}
	return append(args, req.ExtraArgs...)
}
