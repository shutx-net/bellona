package domain

import (
	"fmt"
	"strconv"
	"strings"
)

// Run-relative layout of SPEC §12. Storage, the manifest and the engine share
// it so that no package other than storage needs to import storage.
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
)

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

// IsReservedPath reports whether p names a file or directory that the engine
// owns and that is never an artifact: the journal, the snapshot, the lock
// file, everything under logs and worktrees, and the three logs of a Turn (see
// IsTurnLogPath). The Turn logs live in the Turn directory beside output.json
// and turn.json, but the log writers of the engine fill them while the Turn
// runs, so no event can refer to them and storage never finalizes an artifact
// there.
func IsReservedPath(p string) bool {
	switch p {
	case EventsPath, SnapshotPath, LockPath:
		return true
	}
	if IsTurnLogPath(p) {
		return true
	}
	first, _, _ := strings.Cut(p, "/")
	return first == LogsDir || first == WorktreesDir
}
