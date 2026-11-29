package artifact

import (
	"fmt"
	"slices"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// ScopeReportSchemaVersion is the schema version of a scope report.
const ScopeReportSchemaVersion = 1

// MaxScopeReportChanges is the largest change set that a scope report records.
// The engine records the first MaxScopeReportChanges changes of a larger change
// set and sets Truncated.
const MaxScopeReportChanges = 65536

// ChangeStatus says how a path differs from the base commit.
type ChangeStatus string

// The change statuses, the ones that Git reports as A, M, D and T.
const (
	ChangeAdded       ChangeStatus = "added"
	ChangeModified    ChangeStatus = "modified"
	ChangeDeleted     ChangeStatus = "deleted"
	ChangeTypeChanged ChangeStatus = "type_changed"
)

var changeStatuses = []ChangeStatus{ChangeAdded, ChangeModified, ChangeDeleted, ChangeTypeChanged}

// ChangeStatuses returns every status in declaration order. The caller may
// modify the returned slice.
func ChangeStatuses() []ChangeStatus { return slices.Clone(changeStatuses) }

// Valid reports whether s is one of the four statuses.
func (s ChangeStatus) Valid() bool { return slices.Contains(changeStatuses, s) }

// String returns the status name.
func (s ChangeStatus) String() string { return string(s) }

// MarshalText implements encoding.TextMarshaler and refuses an unknown status.
func (s ChangeStatus) MarshalText() ([]byte, error) {
	return enumText(s, changeStatuses, "a change status")
}

// UnmarshalText implements encoding.TextUnmarshaler and refuses an unknown
// status, including the empty string.
func (s *ChangeStatus) UnmarshalText(b []byte) error {
	v, err := parseEnum(b, changeStatuses, "a change status")
	if err != nil {
		return err
	}
	*s = v
	return nil
}

// FileChange is one path of the change set and how it differs from the base.
type FileChange struct {
	Path   string       `json:"path"`
	Status ChangeStatus `json:"status"`
}

// ScopeReport is the result of the scope inspection of one Implementer Attempt
// (SPEC §10.2 step 2, R-INT-03, R-ART-07, R-VER-07): the change set that the
// engine computed from the worktree, compared with the change scope, with the
// protected paths and with the files that the Implementer reported. It is stored
// at domain.ScopeReportPath in the evidence of the Attempt, before any candidate
// is snapshotted, so that a violation leaves its record.
//
// The path lists hold repository-relative paths in the form that Git reports
// them: slash-separated, in clean form, sorted in byte order and without
// repeats. Reported and actual changes are compared, never trusted: a difference
// between them is recorded here and is not a failure by itself.
type ScopeReport struct {
	SchemaVersion int              `json:"schemaVersion"`
	AttemptID     domain.AttemptID `json:"attemptId"`
	// Revision is the Plan Revision of the Attempt, 1 or more.
	Revision int            `json:"revision"`
	PhaseID  domain.PhaseID `json:"phaseId"`
	// Base is the commit that the worktree was created at.
	Base domain.CommitID `json:"base"`
	// Head is the commit that the worktree's HEAD names after the Turn.
	Head domain.CommitID `json:"head"`
	// HeadDescendsFromBase is false when HEAD left the lineage of the base commit.
	HeadDescendsFromBase bool `json:"headDescendsFromBase"`
	// Changes is the change set relative to Base: commits made by the agent,
	// uncommitted changes to tracked files and untracked files that are not
	// ignored.
	Changes []FileChange `json:"changes"`
	// OutOfScope lists the changed paths that no change-scope pattern matches.
	OutOfScope []string `json:"outOfScope"`
	// Protected lists the changed paths that match a protected pattern, existed
	// before and are not named by a step of the Phase with the matching action.
	Protected []string `json:"protected"`
	// Unreported lists the changed paths that the Implementer did not report.
	Unreported []string `json:"unreported"`
	// ReportedUnchanged lists the paths that the Implementer reported and that
	// are not in the change set.
	ReportedUnchanged []string `json:"reportedUnchanged"`
	// Truncated is set when the change set exceeded MaxScopeReportChanges and the
	// report holds only the first changes. The inspection is then incomplete.
	Truncated bool `json:"truncated,omitzero"`
}

// Validate checks the report.
//
//   - The schema version, the Attempt ID, the Phase ID and the two commits are
//     valid, and the Plan Revision is 1 or more.
//   - Changes has at most MaxScopeReportChanges entries, each with a
//     repository-relative path (as for an Implementer's reported files) and a
//     valid status, sorted by path and without a repeated path.
//   - OutOfScope, Protected and Unreported are sorted, without repeats, and
//     subsets of the changed paths.
//   - ReportedUnchanged is sorted, without repeats, and disjoint from the changed
//     paths. It is bounded only by the size of the Implementer's report.
func (r ScopeReport) Validate() error {
	if r.SchemaVersion != ScopeReportSchemaVersion {
		return invalid("/schemaVersion", "schema version %d is not supported, want %d", r.SchemaVersion, ScopeReportSchemaVersion)
	}
	if err := r.AttemptID.Validate(); err != nil {
		return invalidCause("/attemptId", err)
	}
	if r.Revision < 1 {
		return invalid("/revision", "revision %d, want 1 or more", r.Revision)
	}
	if err := r.PhaseID.Validate(); err != nil {
		return invalidCause("/phaseId", err)
	}
	if err := r.Base.Validate(); err != nil {
		return invalidCause("/base", err)
	}
	if err := r.Head.Validate(); err != nil {
		return invalidCause("/head", err)
	}
	if n := len(r.Changes); n > MaxScopeReportChanges {
		return invalid("/changes", "%d changes exceed the limit of %d", n, MaxScopeReportChanges)
	}
	changed := make(map[string]struct{}, len(r.Changes))
	for i, c := range r.Changes {
		at := fmt.Sprintf("/changes/%d", i)
		if err := validateRepoPath(c.Path); err != nil {
			return invalid(at+"/path", "%v", err)
		}
		if !c.Status.Valid() {
			return invalid(at+"/status", "%q is not a change status", string(c.Status))
		}
		if i > 0 && r.Changes[i-1].Path >= c.Path {
			return invalid(at+"/path", "%q does not come after %q: the changes are sorted by path and unique", c.Path, r.Changes[i-1].Path)
		}
		changed[c.Path] = struct{}{}
	}
	for _, l := range []struct {
		pointer string
		paths   []string
	}{
		{"/outOfScope", r.OutOfScope}, {"/protected", r.Protected}, {"/unreported", r.Unreported},
	} {
		if err := checkPathList(l.pointer, l.paths, changed, true); err != nil {
			return err
		}
	}
	return checkPathList("/reportedUnchanged", r.ReportedUnchanged, changed, false)
}

// checkPathList checks a sorted list of unique repository paths. With inChanged
// every path must be in the change set; without it no path may be.
func checkPathList(pointer string, paths []string, changed map[string]struct{}, inChanged bool) error {
	for i, p := range paths {
		at := fmt.Sprintf("%s/%d", pointer, i)
		if err := validateRepoPath(p); err != nil {
			return invalid(at, "%v", err)
		}
		if i > 0 && paths[i-1] >= p {
			return invalid(at, "%q does not come after %q: the paths are sorted and unique", p, paths[i-1])
		}
		_, isChanged := changed[p]
		switch {
		case inChanged && !isChanged:
			return invalid(at, "%q is not a changed path", p)
		case !inChanged && isChanged:
			return invalid(at, "%q is a changed path", p)
		}
	}
	return nil
}

// Violation reports whether the inspection is a scope violation (SPEC §14.1,
// R-INT-03, R-VER-07): HEAD left the lineage of the base commit, a changed path
// is outside the change scope, or a protected file was changed without a step
// that names it with the matching action. A truncated report is a violation
// too, because the part of the change set that it does not hold was not
// inspected. The differences between the reported and the actual files are not a
// violation.
func (r ScopeReport) Violation() bool {
	return !r.HeadDescendsFromBase || len(r.OutOfScope) > 0 || len(r.Protected) > 0 || r.Truncated
}

// DecodeScopeReport strictly decodes and validates a scope report.
func DecodeScopeReport(data []byte) (ScopeReport, error) {
	return strictjson.Decode[ScopeReport](data)
}
