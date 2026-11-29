package domain

import (
	"fmt"
	"strconv"
	"strings"
)

// Run-relative layout of SPEC §12. Storage, the manifest and the engine share
// it so that no package other than storage needs to import storage.
//
// M1b adds the frozen hand-written plan (PlanInputPath), the cancellation
// request that another process writes (CancelRequestPath), the Run-level
// verification evidence under VerificationDir and the evidence of one Attempt
// under attempts/<attempt-id>/evidence. Every run of a command gets a directory
// with a four-digit run number, because storage creates logs exclusively and
// artifacts are immutable: a rerun after a resume, or after a job that Close
// cancelled, never collides with the files of an earlier run. The engine picks
// the smallest free number. Below the run number of an Attempt lie the scope
// report (scope.json), the directory checks/, which holds one directory per
// check, and the directory setup/, which holds one directory per workspace setup
// command of the verification worktree in which the checks ran, so that no
// command name can collide with the scope report or with the other kind of
// command.
const (
	TaskPath       = "task.json"
	ManifestPath   = "manifest.json"
	PolicyPath     = "policy.json"
	EventsPath     = "events.jsonl"
	SnapshotPath   = "state.json"
	LockPath       = "run.lock"
	DefinitionsDir = "definitions"
	LogsDir        = "logs"
	WorktreesDir   = "worktrees"

	// PlanInputPath is the hand-written plan that the engine froze when it
	// created the Run, so that a resumed Run never rereads the user's file.
	PlanInputPath = DefinitionsDir + "/plan.json"
	// CancelRequestPath is the file that another process writes to ask for
	// cancellation (SPEC §15). It is reserved: the request is never an artifact.
	CancelRequestPath = "cancel-request.json"
	// VerificationDir holds the Run-level evidence: baseline checks, final
	// checks and workspace setup.
	VerificationDir = "verification"
)

// The names of the Bellona-managed worktrees, relative to the Run's workspace
// root. They are file system names, never Run-relative artifact paths.
//
// A name is not itself a worktree: it is the directory that holds the rounds of
// that worktree (RoundWorktree). Every worktree that the engine creates is fresh,
// under a round number, and is never reused by a later round, cleaned, reset or
// deleted (R-WS-07, SPEC §9, §13): a setup command or a check can leave files
// that are not ignored in a worktree, and a later round that ran over them could
// have a failure masked by them. The rounds of an earlier preparation, dispatch
// or final verification therefore stay on disk, untouched.
const (
	// IntegrationWorktree names the rounds of the worktree of the integration
	// line: the Planner Attempt, workspace setup and the baseline checks of one
	// preparation of the Run run in <name>/<round>.
	IntegrationWorktree = "integration"
	// FinalWorktree names the rounds of the fresh worktree at the final
	// integration commit, where final verification runs.
	FinalWorktree = "final"
)

// PhaseWorktree returns the name of the worktrees of one Phase of a plan
// revision: rev-<revision, four digits>/<phase-id>. Like IntegrationWorktree and
// FinalWorktree it names the directory that holds the rounds of the worktree, one
// for each dispatch of the Phase (RoundWorktree).
func PhaseWorktree(revision int, id PhaseID) string {
	return fmt.Sprintf("rev-%04d/%s", revision, id)
}

// VerifyWorktree returns the name of the directories that hold the verification
// rounds of the candidate of one Phase of a plan revision:
// verify/rev-<revision, four digits>/<phase-id>. The checks of a candidate run in
// a fresh worktree at the candidate commit, never in the worktree of the
// Implementer, which the agent, an earlier round or a check may have changed
// after the snapshot. Like the other names it is the directory that holds the
// rounds (RoundWorktree), one for each verification round of the Phase, so that a
// round never runs over the files that an earlier round left. Its setup evidence
// lies in the evidence directory of the Attempt (CandidateSetupDir).
func VerifyWorktree(revision int, id PhaseID) string {
	return fmt.Sprintf("verify/rev-%04d/%s", revision, id)
}

// RoundWorktree returns the path, relative to the workspace root, of one round of
// the worktree that name names (IntegrationWorktree, FinalWorktree or
// PhaseWorktree): <name>/<round, four digits>, for example integration/0001,
// final/0002 or rev-0001/phase-01/0001. The round is from 1 to 9999: the number
// has four digits, and the engine, which picks the smallest round whose path does
// not exist, checks the range. The path uses slashes, like the names.
func RoundWorktree(name string, round int) string {
	return fmt.Sprintf("%s/%04d", name, round)
}

// RoleDefinitionPath returns the path of the frozen definition of role r:
// definitions/roles/<role>.md.
func RoleDefinitionPath(r Role) string {
	return DefinitionsDir + "/roles/" + string(r) + ".md"
}

// PlanPath returns the path of the plan of the given revision:
// plans/rev-<revision, four digits>/plan.json.
func PlanPath(revision int) string {
	return fmt.Sprintf("plans/rev-%04d/plan.json", revision)
}

// AttemptDir returns the directory of one Attempt: attempts/<attempt-id>. It
// holds the Attempt binding, the Turn directories and the evidence of the
// Attempt, so that a review is never stored beside the result it reviews.
func AttemptDir(id AttemptID) string {
	return "attempts/" + string(id)
}

// AttemptBindingPath returns the path of the Attempt binding, which the engine
// writes with the launch intent: attempts/<attempt-id>/attempt.json (SPEC §8).
func AttemptBindingPath(id AttemptID) string {
	return AttemptDir(id) + "/attempt.json"
}

// AttemptInputPath returns the path of the fixed input of an Attempt, which the
// engine writes with the launch intent: attempts/<attempt-id>/input.json
// (R-CTX-02).
func AttemptInputPath(id AttemptID) string {
	return AttemptDir(id) + "/input.json"
}

// TurnDir returns the directory of one Turn of an Attempt:
// attempts/<attempt-id>/turns/<turn, four digits>. It holds the validated
// output, the Turn record and the three Turn logs.
func TurnDir(id AttemptID, turn int) string {
	return fmt.Sprintf("%s/turns/%04d", AttemptDir(id), turn)
}

// AttemptOutputPath returns the path of the validated output of one Turn:
// attempts/<attempt-id>/turns/<turn, four digits>/output.json.
func AttemptOutputPath(id AttemptID, turn int) string {
	return TurnDir(id, turn) + "/output.json"
}

// TurnRecordPath returns the path of the Turn record, which the engine writes
// when the Turn ends: attempts/<attempt-id>/turns/<turn, four digits>/turn.json.
func TurnRecordPath(id AttemptID, turn int) string {
	return TurnDir(id, turn) + "/turn.json"
}

// The largest Turn number that a path can name: the number has four digits.
const maxTurnNumber = 9999

// ParseTurnRecordPath reports whether p is exactly TurnRecordPath(id, n) for a
// Turn number n from 1 to 9999, and returns n. A spelling that differs from the
// canonical path, such as an unpadded or signed number, is not accepted.
func ParseTurnRecordPath(id AttemptID, p string) (turn int, ok bool) {
	rest, found := strings.CutPrefix(p, AttemptDir(id)+"/turns/")
	if !found {
		return 0, false
	}
	number, found := strings.CutSuffix(rest, "/turn.json")
	if !found {
		return 0, false
	}
	n, err := strconv.Atoi(number)
	if err != nil || n < 1 || n > maxTurnNumber || TurnRecordPath(id, n) != p {
		return 0, false
	}
	return n, true
}

// LogName is the file name of one of the three logs of a Turn.
type LogName string

// The Turn logs. They live in the Turn directory, next to output.json and
// turn.json, so that everything of one Attempt is in its directory. They are
// reserved paths (see IsReservedPath): the log writers of the engine create and
// fill them, and they never become artifacts.
const (
	// LogStdout is the raw standard output of the host process.
	LogStdout LogName = "stdout.log"
	// LogStderr is the raw standard error of the host process.
	LogStderr LogName = "stderr.log"
	// LogEvents is the normalized host observations, one JSON object per line.
	LogEvents LogName = "events.jsonl"
)

// TurnLogPath returns the path of one log of a Turn:
// attempts/<attempt-id>/turns/<turn, four digits>/<log name>.
func TurnLogPath(id AttemptID, turn int, name LogName) string {
	return TurnDir(id, turn) + "/" + string(name)
}

// IsTurnLogPath reports whether p has the form
// attempts/<segment>/turns/<segment>/<log name>. Only the shape is checked: the
// segments are any non-empty text, so that a path that merely resembles a Turn
// log is reserved as well.
func IsTurnLogPath(p string) bool {
	parts := strings.Split(p, "/")
	if len(parts) != 5 || parts[0] != "attempts" || parts[1] == "" || parts[2] != "turns" || parts[3] == "" {
		return false
	}
	switch LogName(parts[4]) {
	case LogStdout, LogStderr, LogEvents:
		return true
	}
	return false
}

// The largest run number that a check directory can name: the number has four
// digits.
const maxRunNumber = 9999

// candidateChecksDir is the directory, below the run number of an Attempt's
// evidence, that holds one directory per check. It keeps the checks apart from
// scope.json, so that a command with any valid name (scope.json is one) has a
// path of its own. candidateSetupDir does the same for the workspace setup
// commands of the verification worktree, and keeps them apart from the checks.
const (
	candidateChecksDir = "checks"
	candidateSetupDir  = "setup"
)

// ScopeReportPath returns the path of the scope report of the run-th scope
// inspection of an Attempt:
// attempts/<attempt-id>/evidence/<run, four digits>/scope.json.
func ScopeReportPath(id AttemptID, run int) string {
	return fmt.Sprintf("%s/evidence/%04d/scope.json", AttemptDir(id), run)
}

// IsScopeReportPath reports whether p is exactly ScopeReportPath(id, n) for a
// run number n from 1 to 9999. A spelling that differs from the canonical path,
// such as an unpadded or signed number, is not accepted.
func IsScopeReportPath(id AttemptID, p string) bool {
	rest, found := strings.CutPrefix(p, AttemptDir(id)+"/evidence/")
	if !found {
		return false
	}
	number, found := strings.CutSuffix(rest, "/scope.json")
	if !found {
		return false
	}
	n, err := strconv.Atoi(number)
	return err == nil && n >= 1 && n <= maxRunNumber && ScopeReportPath(id, n) == p
}

// CandidateCheckDir returns the directory of the run-th run of a check against
// the candidate of an Attempt:
// attempts/<attempt-id>/evidence/<run, four digits>/checks/<check>. The checks
// lie one level below the run number, so that no check name can equal the scope
// report of the same run (ScopeReportPath), whatever the name is.
func CandidateCheckDir(id AttemptID, run int, check string) string {
	return fmt.Sprintf("%s/evidence/%04d/%s/%s", AttemptDir(id), run, candidateChecksDir, check)
}

// CandidateSetupDir returns the directory of the run-th run of a workspace setup
// command in the verification worktree of the candidate of an Attempt:
// attempts/<attempt-id>/evidence/<run, four digits>/setup/<command>. It lies
// beside the checks (CandidateCheckDir) of the same run, in the evidence
// directory of the Attempt, because the verification worktree (VerifyWorktree)
// belongs to the candidate and not to the Run. The run number is the one of the
// scope inspection and the checks of the same verification round.
func CandidateSetupDir(id AttemptID, run int, command string) string {
	return fmt.Sprintf("%s/evidence/%04d/%s/%s", AttemptDir(id), run, candidateSetupDir, command)
}

// BaselineCheckDir returns the directory of the run-th run of a baseline check:
// verification/baseline/<run, four digits>/<check>.
func BaselineCheckDir(run int, check string) string {
	return fmt.Sprintf("%s/baseline/%04d/%s", VerificationDir, run, check)
}

// FinalCheckDir returns the directory of the run-th run of a final check:
// verification/final/<run, four digits>/<check>.
func FinalCheckDir(run int, check string) string {
	return fmt.Sprintf("%s/final/%04d/%s", VerificationDir, run, check)
}

// SetupDir returns the directory of the run-th run of a workspace setup command
// in a worktree: verification/setup/<worktree>/<run, four digits>/<command>.
// The worktree is one of the worktree names (IntegrationWorktree, FinalWorktree
// or PhaseWorktree), so it may hold a slash. The run number counts the runs of
// the command, not the rounds of the worktree (RoundWorktree): the two numbers are
// chosen independently and can differ.
func SetupDir(worktree string, run int, command string) string {
	return fmt.Sprintf("%s/setup/%s/%04d/%s", VerificationDir, worktree, run, command)
}

// CheckEvidenceName is the file name of the evidence record in a directory of
// one run of a named command.
const CheckEvidenceName = "evidence.json"

// CheckEvidencePath returns the path of the evidence record in the directory
// dir of one run of a command (one of the directories above): dir/evidence.json.
func CheckEvidencePath(dir string) string {
	return dir + "/" + CheckEvidenceName
}

// CheckLogPath returns the path of one log in the directory dir of one run of a
// command: dir/stdout.log or dir/stderr.log. The name is LogStdout or LogStderr:
// a command has no events log.
func CheckLogPath(dir string, name LogName) string {
	return dir + "/" + string(name)
}

// checkFile returns the last segment of p when p names a file in the directory
// of one run of a command: a path with at least one directory segment below
// verification/, or at least one directory segment below
// attempts/<segment>/evidence/<segment>/checks/ or
// attempts/<segment>/evidence/<segment>/setup/, and no empty segment. Only the
// shape is checked, like IsTurnLogPath, so that a path that merely resembles one
// is reserved as well. Neither the evidence directory of an Attempt itself
// (attempts/<segment>/evidence/<file>) nor the scope report
// (attempts/<segment>/evidence/<segment>/scope.json) is such a place.
func checkFile(p string) (name string, ok bool) {
	parts := strings.Split(p, "/")
	for _, part := range parts {
		if part == "" {
			return "", false
		}
	}
	switch {
	case parts[0] == VerificationDir && len(parts) >= 3:
	case parts[0] == "attempts" && len(parts) >= 7 && parts[2] == "evidence" && (parts[4] == candidateChecksDir || parts[4] == candidateSetupDir):
	default:
		return "", false
	}
	return parts[len(parts)-1], true
}

// IsCheckEvidencePath reports whether p names the evidence record of one run of
// a command: its last segment is evidence.json, and it lies under verification/
// or under attempts/<segment>/evidence/<segment>/checks/ or .../setup/. Only the
// shape is checked.
func IsCheckEvidencePath(p string) bool {
	name, ok := checkFile(p)
	return ok && name == CheckEvidenceName
}

// IsCheckLogPath reports whether p names a log of one run of a command: its last
// segment is stdout.log or stderr.log, and it lies under verification/ or under
// attempts/<segment>/evidence/<segment>/checks/ or .../setup/. Only the shape is
// checked. These logs are reserved like the Turn logs: the engine fills them
// while the command runs, so no event refers to them and storage never finalizes
// an artifact there.
func IsCheckLogPath(p string) bool {
	name, ok := checkFile(p)
	return ok && (LogName(name) == LogStdout || LogName(name) == LogStderr)
}

// IsReservedPath reports whether p names a file or directory that the engine
// owns and that is never an artifact: the journal, the snapshot, the lock
// file, the cancellation request, everything under logs and worktrees, the
// three logs of a Turn (see IsTurnLogPath) and the two logs of a run of a
// command (see IsCheckLogPath). The Turn logs live in the Turn directory beside
// output.json and turn.json, but the log writers of the engine fill them while
// the Turn runs, so no event can refer to them and storage never finalizes an
// artifact there. The same holds for the logs of a command. The evidence record
// beside them is an artifact: it is written once, when the command has ended.
func IsReservedPath(p string) bool {
	switch p {
	case EventsPath, SnapshotPath, LockPath, CancelRequestPath:
		return true
	}
	if IsTurnLogPath(p) || IsCheckLogPath(p) {
		return true
	}
	first, _, _ := strings.Cut(p, "/")
	return first == LogsDir || first == WorktreesDir
}
