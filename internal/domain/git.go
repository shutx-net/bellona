package domain

import "regexp"

// gitObjectIDPattern matches a Git object name in full: 40 lowercase hex digits
// in a SHA-1 repository, 64 in a SHA-256 repository.
var gitObjectIDPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// CommitID is the full object name of a Git commit: 40 or 64 lowercase
// hexadecimal digits (SHA-1 and SHA-256 repositories). Validate checks it; it
// does not check on decode, so a contract that holds one calls Validate.
type CommitID string

// Validate reports whether id is a well-formed CommitID. The error wraps
// ErrInvalidID.
func (id CommitID) Validate() error {
	return checkID("commit ID", string(id), gitObjectIDPattern)
}

// String returns the object name.
func (id CommitID) String() string { return string(id) }

// TreeID is the full object name of a Git tree: 40 or 64 lowercase hexadecimal
// digits (SHA-1 and SHA-256 repositories). Validate checks it; it does not check
// on decode, so a contract that holds one calls Validate.
type TreeID string

// Validate reports whether id is a well-formed TreeID. The error wraps
// ErrInvalidID.
func (id TreeID) Validate() error {
	return checkID("tree ID", string(id), gitObjectIDPattern)
}

// String returns the object name.
func (id TreeID) String() string { return string(id) }

// BellonaRefPrefix is the prefix of every Git ref that Bellona creates. The
// workspace layer refuses to touch a ref outside it, so that a user branch can
// never be moved (SPEC §10.2, R-INT-01).
const BellonaRefPrefix = "refs/bellona/runs/"

// IntegrationRef returns the integration ref of a Run:
// refs/bellona/runs/<run-id>/integration. It names the line of accepted work
// (SPEC §10.2). The caller passes a valid RunID: the name is built by
// concatenation.
//
// Retention (decision of M1b): Bellona creates the refs of this file, moves the
// integration ref only forward, by fast-forward, and never deletes or rewrites
// any of them. The user applies the result to a branch with ordinary Git
// operations (SPEC §10.2).
func IntegrationRef(run RunID) string {
	return BellonaRefPrefix + string(run) + "/integration"
}

// CandidateRef returns the ref that anchors the candidate commit of one
// Implementer Attempt: refs/bellona/runs/<run-id>/candidates/<attempt-id>. The
// ref keeps the candidate reachable from the moment it is snapshotted, before any
// check runs, and stays when the candidate is not integrated. The caller passes
// valid IDs. The retention rule of IntegrationRef applies: Bellona never deletes
// or rewrites a candidate ref.
func CandidateRef(run RunID, attempt AttemptID) string {
	return BellonaRefPrefix + string(run) + "/candidates/" + string(attempt)
}
