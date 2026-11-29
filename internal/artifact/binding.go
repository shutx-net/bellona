package artifact

import (
	"errors"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// AttemptBindingSchemaVersion is the schema version of an Attempt binding.
// Version 2 added baseCommit (SPEC §8, M1b); the subject member arrives in M3
// under a later version.
const AttemptBindingSchemaVersion = 2

const (
	// maxBindingTextBytes is the longest runtime, model or effort text of an
	// Attempt binding.
	maxBindingTextBytes = 256
	// maxWorkspaceBytes is the longest workspace path of an Attempt binding.
	maxWorkspaceBytes = 4096
)

// causedInvalid is the strictjson.ErrInvalidValue sentinel that also matches
// the error that caused it, for example domain.ErrInvalidID. Its text is the
// text of the sentinel.
type causedInvalid struct{ cause error }

func (c causedInvalid) Error() string   { return strictjson.ErrInvalidValue.Error() }
func (c causedInvalid) Unwrap() []error { return []error{strictjson.ErrInvalidValue, c.cause} }

// invalidCause returns a strictjson error for the member at pointer that stays
// matchable with the error that caused it.
func invalidCause(pointer string, err error) error {
	return &strictjson.Error{Pointer: pointer, Err: causedInvalid{err}, Detail: err.Error()}
}

// nest places the JSON Pointer of the error of a nested value under prefix. An
// error that is not a strictjson error becomes an error at prefix itself.
func nest(prefix string, err error) error {
	if err == nil {
		return nil
	}
	var se *strictjson.Error
	if !errors.As(err, &se) {
		return invalidCause(prefix, err)
	}
	c := *se
	c.Pointer = prefix + se.Pointer
	return &c
}

// checkLimitedText checks a text that may be empty: valid UTF-8 of at most
// limit bytes.
func checkLimitedText(pointer, s string, limit int) error {
	switch {
	case !utf8.ValidString(s):
		return invalid(pointer, "not valid UTF-8")
	case len(s) > limit:
		return invalid(pointer, "%d bytes exceed the limit of %d", len(s), limit)
	}
	return nil
}

// AttemptBinding is the Attempt binding of SPEC §8: the identifiers that the
// engine assigns to an Attempt and that an agent could only echo. The engine
// writes it with the launch intent, stored at attempts/<attempt-id>/attempt.json
// (domain.AttemptBindingPath), and associates each output with the Attempt whose
// process produced it (invariant 4, R-PER-09).
//
// The M1a members are the Attempt ID, the role, the Plan Revision and Phase of a
// phase-bound Attempt, the session, the adapter name, the requested model and
// effort, and the workspace. Schema version 2 (M1b) adds the base commit, the
// commit that the worktree of the Attempt starts from; every Attempt has one.
// The subject (the Implementer Attempt and the candidate commit that an
// Evaluator reviews) arrives in M3 under a new binding schema version.
//
// A member that is unset is absent, never zero.
type AttemptBinding struct {
	SchemaVersion int              `json:"schemaVersion"`
	AttemptID     domain.AttemptID `json:"attemptId"`
	Role          domain.Role      `json:"role"`
	PlanRevision  int              `json:"planRevision,omitzero"`
	PhaseID       domain.PhaseID   `json:"phaseId,omitzero"`
	SessionID     domain.SessionID `json:"sessionId,omitzero"`
	// Runtime is the name of the adapter that runs the Attempt.
	Runtime string `json:"runtime,omitzero"`
	Model   string `json:"model,omitzero"`
	Effort  string `json:"effort,omitzero"`
	// Workspace is the absolute, clean working directory of the Attempt.
	Workspace string `json:"workspace,omitzero"`
	// BaseCommit is the commit that the worktree of the Attempt starts from. It
	// is required.
	BaseCommit domain.CommitID `json:"baseCommit"`
}

// Validate checks the schema version, the identifiers and the role, and the
// rules that domain.AttemptScheduled has for the Phase and the revision: an
// Implementer has both, an Evaluator has both (a phase review) or neither (the
// final evaluation), and any other role has no Phase. The runtime, model and
// effort are valid UTF-8 of at most 256 bytes. The workspace is valid UTF-8 of at
// most 4096 bytes, absolute and in clean form. The base commit is required and a
// valid domain.CommitID.
func (b AttemptBinding) Validate() error {
	if b.SchemaVersion != AttemptBindingSchemaVersion {
		return invalid("/schemaVersion", "schema version %d is not supported, want %d", b.SchemaVersion, AttemptBindingSchemaVersion)
	}
	if err := b.AttemptID.Validate(); err != nil {
		return invalidCause("/attemptId", err)
	}
	if err := b.Role.Validate(); err != nil {
		return invalidCause("/role", err)
	}
	if b.PlanRevision < 0 {
		return invalid("/planRevision", "revision %d, want 1 or more or absent", b.PlanRevision)
	}
	if b.PhaseID != "" {
		if err := b.PhaseID.Validate(); err != nil {
			return invalidCause("/phaseId", err)
		}
	}
	if b.SessionID != "" {
		if err := b.SessionID.Validate(); err != nil {
			return invalidCause("/sessionId", err)
		}
	}
	switch b.Role {
	case domain.RoleImplementer:
		if b.PhaseID == "" || b.PlanRevision == 0 {
			return invalid("", "an implementer Attempt requires phaseId and planRevision")
		}
	case domain.RoleEvaluator:
		if (b.PhaseID == "") != (b.PlanRevision == 0) {
			return invalid("", "an evaluator Attempt has both phaseId and planRevision (a phase review) or neither (the final evaluation)")
		}
	default:
		if b.PhaseID != "" {
			return invalid("/phaseId", "a %s Attempt belongs to no Phase", b.Role)
		}
	}
	for _, c := range []struct{ pointer, value string }{
		{"/runtime", b.Runtime}, {"/model", b.Model}, {"/effort", b.Effort},
	} {
		if err := checkLimitedText(c.pointer, c.value, maxBindingTextBytes); err != nil {
			return err
		}
		if strings.IndexByte(c.value, 0) >= 0 {
			// The runtime's command line carries these values, and it cannot
			// carry a NUL byte.
			return invalid(c.pointer, "contains a NUL byte")
		}
	}
	if err := checkWorkspace("/workspace", b.Workspace); err != nil {
		return err
	}
	if err := b.BaseCommit.Validate(); err != nil {
		return invalidCause("/baseCommit", err)
	}
	return nil
}

// checkWorkspace checks a workspace path that may be absent: valid UTF-8 of at
// most 4096 bytes, absolute and in clean form.
func checkWorkspace(pointer, s string) error {
	if err := checkLimitedText(pointer, s, maxWorkspaceBytes); err != nil {
		return err
	}
	switch {
	case s == "":
		return nil
	case !path.IsAbs(s):
		return invalid(pointer, "%q is not an absolute path", s)
	case path.Clean(s) != s:
		return invalid(pointer, "%q is not in clean form", s)
	}
	return nil
}

// DecodeAttemptBinding strictly decodes and validates an Attempt binding.
func DecodeAttemptBinding(data []byte) (AttemptBinding, error) {
	return strictjson.Decode[AttemptBinding](data)
}
