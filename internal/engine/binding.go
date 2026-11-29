package engine

import (
	"errors"
	"fmt"
	"strings"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
)

// errBindingMismatch is wrapped by the error of checkBinding.
var errBindingMismatch = errors.New("the Attempt binding does not describe the Attempt")

// checkBinding checks that the Attempt binding that the engine finalized with the
// launch intent describes the Implementer Attempt whose result is about to be
// accepted: accept only artifacts and evidence that correspond to the current
// Attempt and Plan Revision (invariant 4, R-ART-02). The binding must name
//
//   - the Attempt a, by its ID and its Implementer role;
//   - the current Plan Revision, revision, and the Phase ph;
//   - the workspace and the base commit that the caller expects, which the caller
//     takes from the fixed input of the Attempt and from the projected Attempt and
//     never from the binding itself.
//
// The Attempt must also be the Phase's latest Implementer Attempt: it is one of the
// Attempts of the Phase (a.PhaseID, a.Revision and ph.Attempts agree) and the last
// of them. The check is for the Attempt whose end moves a Running Phase on, and
// every Attempt of a Phase in Running is an Implementer Attempt, so the last of
// ph.Attempts is the latest Implementer Attempt of the Phase then.
//
// The error wraps errBindingMismatch and names every disagreement, so that the
// detail of the Phase's recovery says what did not match. It reads nothing but its
// arguments.
func checkBinding(b artifact.AttemptBinding, a projection.Attempt, ph projection.Phase, workspace string, base domain.CommitID, revision int) error {
	var bad []string
	add := func(format string, args ...any) { bad = append(bad, fmt.Sprintf(format, args...)) }

	switch {
	case a.Role != domain.RoleImplementer:
		add("the Attempt %s is a %s Attempt, not an Implementer Attempt", a.ID, a.Role)
	case b.Role != domain.RoleImplementer:
		add("the binding is for a %s Attempt, not an Implementer Attempt", b.Role)
	}
	if b.AttemptID != a.ID {
		add("the binding names the Attempt %s, not %s", b.AttemptID, a.ID)
	}
	if b.PlanRevision != revision || a.Revision != revision {
		add("the binding names plan revision %d and the Attempt belongs to revision %d, not the current revision %d",
			b.PlanRevision, a.Revision, revision)
	}
	if b.PhaseID != ph.ID || a.PhaseID != ph.ID {
		add("the binding names the phase %q and the Attempt belongs to %q, not to %s", string(b.PhaseID), string(a.PhaseID), ph.ID)
	}
	if n := len(ph.Attempts); n == 0 || ph.Attempts[n-1] != a.ID {
		add("the Attempt %s is not the latest Attempt of the phase %s", a.ID, ph.ID)
	}
	if b.Workspace != workspace {
		add("the binding names the workspace %q, not %q", b.Workspace, workspace)
	}
	if b.BaseCommit != base || a.BaseCommit != base {
		add("the binding names the base commit %s and the Attempt starts from %s, not from %s", b.BaseCommit, a.BaseCommit, base)
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: %s", errBindingMismatch, strings.Join(bad, "; "))
	}
	return nil
}

// checkPlannerBinding checks that the Attempt binding describes the Planner Attempt a
// whose plan is about to be used, as checkBinding does for an Implementer: the binding
// must name
//
//   - the Attempt a, by its ID and its Planner role, and neither a Phase nor a Plan
//     Revision, because the Planner works for neither (the Attempt has none either);
//   - the workspace that the caller expects, the integration worktree of the prepared Run
//     that preparedWorktree returns, and the base commit of the Run, which the caller takes
//     from the projected Run and never from the binding itself.
//
// The Attempt must also be the latest Planner Attempt of the Run, latest. The error wraps
// errBindingMismatch and names every disagreement. It reads nothing but its arguments.
func checkPlannerBinding(b artifact.AttemptBinding, a projection.Attempt, workspace string, base domain.CommitID, latest domain.AttemptID) error {
	var bad []string
	add := func(format string, args ...any) { bad = append(bad, fmt.Sprintf(format, args...)) }

	switch {
	case a.Role != domain.RolePlanner:
		add("the Attempt %s is a %s Attempt, not a Planner Attempt", a.ID, a.Role)
	case b.Role != domain.RolePlanner:
		add("the binding is for a %s Attempt, not a Planner Attempt", b.Role)
	}
	if b.AttemptID != a.ID {
		add("the binding names the Attempt %s, not %s", b.AttemptID, a.ID)
	}
	if b.PhaseID != "" || a.PhaseID != "" {
		add("the binding names the phase %q and the Attempt belongs to %q, but a Planner Attempt belongs to no phase", string(b.PhaseID), string(a.PhaseID))
	}
	if b.PlanRevision != 0 || a.Revision != 0 {
		add("the binding names plan revision %d and the Attempt belongs to revision %d, but a Planner Attempt belongs to no plan revision",
			b.PlanRevision, a.Revision)
	}
	if latest != a.ID {
		add("the Attempt %s is not the latest Planner Attempt, which is %s", a.ID, latest)
	}
	if b.Workspace != workspace {
		add("the binding names the workspace %q, not %q", b.Workspace, workspace)
	}
	if b.BaseCommit != base || a.BaseCommit != base {
		add("the binding names the base commit %s and the Attempt starts from %s, not from %s", b.BaseCommit, a.BaseCommit, base)
	}
	if len(bad) > 0 {
		return fmt.Errorf("%w: %s", errBindingMismatch, strings.Join(bad, "; "))
	}
	return nil
}
