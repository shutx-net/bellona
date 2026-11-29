package artifact

import (
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// CheckEvidenceSchemaVersion is the schema version of check evidence.
const CheckEvidenceSchemaVersion = 1

const (
	maxEvidenceArgv   = 256
	maxEvidenceDetail = 4096
)

// CheckKind says what a run of a named command was for.
type CheckKind string

// The kinds of check evidence.
const (
	// CheckKindSetup is a workspace setup command (SPEC §13).
	CheckKindSetup CheckKind = "setup"
	// CheckKindBaseline is a required check on the base commit at Run start.
	CheckKindBaseline CheckKind = "baseline"
	// CheckKindCandidate is a check on the candidate commit of an Implementer
	// Attempt.
	CheckKindCandidate CheckKind = "candidate"
	// CheckKindFinal is a check on the final integration commit.
	CheckKindFinal CheckKind = "final"
)

var checkKinds = []CheckKind{CheckKindSetup, CheckKindBaseline, CheckKindCandidate, CheckKindFinal}

// CheckKinds returns every kind in declaration order. The caller may modify the
// returned slice.
func CheckKinds() []CheckKind { return slices.Clone(checkKinds) }

// Valid reports whether k is one of the four kinds.
func (k CheckKind) Valid() bool { return slices.Contains(checkKinds, k) }

// String returns the kind name.
func (k CheckKind) String() string { return string(k) }

// MarshalText implements encoding.TextMarshaler and refuses an unknown kind.
func (k CheckKind) MarshalText() ([]byte, error) {
	return enumText(k, checkKinds, "a check kind")
}

// UnmarshalText implements encoding.TextUnmarshaler and refuses an unknown kind,
// including the empty string.
func (k *CheckKind) UnmarshalText(b []byte) error {
	v, err := parseEnum(b, checkKinds, "a check kind")
	if err != nil {
		return err
	}
	*k = v
	return nil
}

// CheckOutcome says how a run of a named command ended.
type CheckOutcome string

// The outcomes of a run of a command. Only CheckOutcomeExited with the exit code
// 0 passes (CheckEvidence.Passed); every other outcome is a failed check
// (SPEC §9: never treat a failed or unexecuted mandatory check as a success).
const (
	// CheckOutcomeExited: the process ended by itself with an exit code.
	CheckOutcomeExited CheckOutcome = "exited"
	// CheckOutcomeSignaled: the process died from a signal that Bellona did not
	// send.
	CheckOutcomeSignaled CheckOutcome = "signaled"
	// CheckOutcomeTimedOut: the command timeout stopped the process.
	CheckOutcomeTimedOut CheckOutcome = "timed_out"
	// CheckOutcomeCut: a Phase or Run time limit stopped the process.
	CheckOutcomeCut CheckOutcome = "cut"
	// CheckOutcomeCancelled: the Run or the handle was stopping.
	CheckOutcomeCancelled CheckOutcome = "cancelled"
	// CheckOutcomeNotStarted: the process could not be started.
	CheckOutcomeNotStarted CheckOutcome = "not_started"
)

var checkOutcomes = []CheckOutcome{
	CheckOutcomeExited, CheckOutcomeSignaled, CheckOutcomeTimedOut,
	CheckOutcomeCut, CheckOutcomeCancelled, CheckOutcomeNotStarted,
}

// CheckOutcomes returns every outcome in declaration order. The caller may modify
// the returned slice.
func CheckOutcomes() []CheckOutcome { return slices.Clone(checkOutcomes) }

// Valid reports whether o is one of the six outcomes.
func (o CheckOutcome) Valid() bool { return slices.Contains(checkOutcomes, o) }

// String returns the outcome name.
func (o CheckOutcome) String() string { return string(o) }

// MarshalText implements encoding.TextMarshaler and refuses an unknown outcome.
func (o CheckOutcome) MarshalText() ([]byte, error) {
	return enumText(o, checkOutcomes, "a check outcome")
}

// UnmarshalText implements encoding.TextUnmarshaler and refuses an unknown
// outcome, including the empty string.
func (o *CheckOutcome) UnmarshalText(b []byte) error {
	v, err := parseEnum(b, checkOutcomes, "a check outcome")
	if err != nil {
		return err
	}
	*o = v
	return nil
}

// CheckTarget identifies what a command ran against. The commit is always
// present; the other members apply to some kinds only (CheckEvidence.Validate).
type CheckTarget struct {
	Commit domain.CommitID `json:"commit"`
	Tree   domain.TreeID   `json:"tree,omitzero"`
	// Revision is the Plan Revision, 1 or more, when the command belongs to one.
	Revision  int              `json:"revision,omitzero"`
	PhaseID   domain.PhaseID   `json:"phaseId,omitzero"`
	AttemptID domain.AttemptID `json:"attemptId,omitzero"`
}

// CheckLogs describes the two logs of a run of a command. A command has no events
// log.
type CheckLogs struct {
	Stdout LogRecord `json:"stdout"`
	Stderr LogRecord `json:"stderr"`
}

// CheckEvidence is the verification evidence of SPEC §9 (R-VER-03): one artifact
// per run of one named command, stored as domain.CheckEvidencePath in the
// directory of that run. It records the command identifier, the argument vector
// that ran, the working directory, the target identifiers, the applied timeout,
// how the process ended, when, and where its output is. The raw output stays in
// the two logs, which are never artifacts.
//
// A member that does not apply is absent, never zero. ExitCode is a pointer so
// that a reported exit code 0 stays distinct from no exit code.
type CheckEvidence struct {
	SchemaVersion int       `json:"schemaVersion"`
	Kind          CheckKind `json:"kind"`
	// Command is the name of the command in the configuration (a command name).
	Command string `json:"command"`
	// Argv is the argument vector that ran, copied from the frozen configuration:
	// never a shell string.
	Argv []string `json:"argv"`
	// Workspace is the absolute, clean working directory of the process.
	Workspace string      `json:"workspace"`
	Target    CheckTarget `json:"target"`
	// Timeout is the applied command timeout in the canonical form of
	// time.Duration.String.
	Timeout string       `json:"timeout"`
	Outcome CheckOutcome `json:"outcome"`
	// ExitCode is the exit status of a process that ended by itself.
	ExitCode *int `json:"exitCode,omitzero"`
	// Signal is the name of the signal that ended the process, such as SIGKILL.
	// The runner names the signals that it knows and numbers the others, so the
	// contract takes any text of at most 256 bytes.
	Signal string `json:"signal,omitzero"`
	// CutBy says which limit cut the command: the value of the cancel cause
	// CancelCausePhaseTimeLimit or CancelCauseRunTimeLimit.
	CutBy     string    `json:"cutBy,omitzero"`
	Detail    string    `json:"detail,omitzero"`
	StartedAt time.Time `json:"startedAt,omitzero"`
	EndedAt   time.Time `json:"endedAt,omitzero"`
	Logs      CheckLogs `json:"logs"`
}

// Validate checks the evidence.
//
//   - The schema version, the kind, the outcome and the command name are valid.
//     The argument vector has 1 to 256 elements, the first is not empty and every
//     element is valid UTF-8 without a NUL byte. The workspace is absolute and in
//     clean form.
//   - The commit is a valid Git object name, and so is the tree when it is present.
//     A candidate has a tree, a Plan Revision, a Phase and an Attempt. A final check
//     has a tree and neither a Phase nor an Attempt. A baseline check has neither a
//     Phase nor an Attempt. A setup command has a Plan Revision and a Phase
//     together, or neither, and no Attempt. A Plan Revision is 1 or more when
//     present.
//   - The timeout is a positive duration in canonical form.
//   - An exited process has an exit code from 0 to 255 and no signal; a signaled
//     process has a signal and no exit code. A cut command has a cutBy of
//     CancelCausePhaseTimeLimit or CancelCauseRunTimeLimit. Where the other
//     outcomes allow an exit code, a signal or a cutBy, a value is checked for its
//     form (an exit code from 0 to 255, a signal that is valid UTF-8 of at most 256
//     bytes, a cutBy that names a time limit).
//   - A process that could not be started has a detail and no times. Every other
//     outcome has a start and an end time, and the end is not before the start.
//     A detail is valid UTF-8 of at most 4096 bytes.
//   - Each log record has counts of 0 or more and a path that satisfies
//     domain.IsCheckLogPath, and the stdout log is named stdout.log and the stderr
//     log stderr.log.
func (e CheckEvidence) Validate() error {
	if e.SchemaVersion != CheckEvidenceSchemaVersion {
		return invalid("/schemaVersion", "schema version %d is not supported, want %d", e.SchemaVersion, CheckEvidenceSchemaVersion)
	}
	if !e.Kind.Valid() {
		return invalid("/kind", "%q is not a check kind", string(e.Kind))
	}
	if err := domain.ValidateCommandName(e.Command); err != nil {
		return invalidCause("/command", err)
	}
	if err := checkArgv(e.Argv); err != nil {
		return err
	}
	if e.Workspace == "" {
		return invalid("/workspace", "the workspace is empty")
	}
	if err := checkWorkspace("/workspace", e.Workspace); err != nil {
		return err
	}
	if err := nest("/target", e.Target.validate(e.Kind)); err != nil {
		return err
	}
	if e.Timeout == "" {
		return invalid("/timeout", "the timeout is empty")
	}
	if err := checkDuration("/timeout", e.Timeout, false); err != nil {
		return err
	}
	if !e.Outcome.Valid() {
		return invalid("/outcome", "%q is not a check outcome", string(e.Outcome))
	}
	if err := e.checkOutcome(); err != nil {
		return err
	}
	if err := checkLimitedText("/detail", e.Detail, maxEvidenceDetail); err != nil {
		return err
	}
	if err := e.checkTimes(); err != nil {
		return err
	}
	return e.Logs.validate()
}

func checkArgv(argv []string) error {
	if n := len(argv); n < 1 || n > maxEvidenceArgv {
		return invalid("/argv", "%d elements, want 1 to %d", n, maxEvidenceArgv)
	}
	for i, arg := range argv {
		at := fmt.Sprintf("/argv/%d", i)
		switch {
		case i == 0 && arg == "":
			return invalid(at, "the program is empty")
		case !utf8.ValidString(arg):
			return invalid(at, "not valid UTF-8")
		case strings.IndexByte(arg, 0) >= 0:
			return invalid(at, "contains a NUL byte")
		}
	}
	return nil
}

// validate checks the target of a run of the given kind.
func (t CheckTarget) validate(kind CheckKind) error {
	if err := t.Commit.Validate(); err != nil {
		return invalidCause("/commit", err)
	}
	if t.Tree != "" {
		if err := t.Tree.Validate(); err != nil {
			return invalidCause("/tree", err)
		}
	}
	if t.Revision < 0 {
		return invalid("/revision", "revision %d, want 1 or more or absent", t.Revision)
	}
	if t.PhaseID != "" {
		if err := t.PhaseID.Validate(); err != nil {
			return invalidCause("/phaseId", err)
		}
	}
	if t.AttemptID != "" {
		if err := t.AttemptID.Validate(); err != nil {
			return invalidCause("/attemptId", err)
		}
	}
	switch kind {
	case CheckKindCandidate:
		switch {
		case t.Tree == "":
			return invalid("/tree", "a candidate check has the tree of the candidate")
		case t.Revision == 0:
			return invalid("/revision", "a candidate check has a Plan Revision")
		case t.PhaseID == "":
			return invalid("/phaseId", "a candidate check has a Phase")
		case t.AttemptID == "":
			return invalid("/attemptId", "a candidate check has an Attempt")
		}
	case CheckKindFinal:
		switch {
		case t.Tree == "":
			return invalid("/tree", "a final check has the tree of the final commit")
		case t.PhaseID != "":
			return invalid("/phaseId", "a final check belongs to no Phase")
		case t.AttemptID != "":
			return invalid("/attemptId", "a final check belongs to no Attempt")
		}
	case CheckKindBaseline:
		switch {
		case t.PhaseID != "":
			return invalid("/phaseId", "a baseline check belongs to no Phase")
		case t.AttemptID != "":
			return invalid("/attemptId", "a baseline check belongs to no Attempt")
		}
	case CheckKindSetup:
		switch {
		case (t.Revision == 0) != (t.PhaseID == ""):
			return invalid("", "a setup command has a Plan Revision and a Phase (a Phase worktree) or neither")
		case t.AttemptID != "":
			return invalid("/attemptId", "a setup command belongs to no Attempt")
		}
	}
	return nil
}

// checkOutcome checks the members that depend on the outcome.
func (e CheckEvidence) checkOutcome() error {
	if e.ExitCode != nil && (*e.ExitCode < 0 || *e.ExitCode > 255) {
		return invalid("/exitCode", "exit code %d, want 0 to 255", *e.ExitCode)
	}
	if err := checkLimitedText("/signal", e.Signal, maxBindingTextBytes); err != nil {
		return err
	}
	if e.CutBy != "" && e.CutBy != string(CancelCausePhaseTimeLimit) && e.CutBy != string(CancelCauseRunTimeLimit) {
		return invalid("/cutBy", "%q is not %s or %s", e.CutBy, CancelCausePhaseTimeLimit, CancelCauseRunTimeLimit)
	}
	switch e.Outcome {
	case CheckOutcomeExited:
		switch {
		case e.ExitCode == nil:
			return invalid("/exitCode", "a process that exited has an exit code")
		case e.Signal != "":
			return invalid("/signal", "a process that exited has no signal")
		}
	case CheckOutcomeSignaled:
		switch {
		case e.Signal == "":
			return invalid("/signal", "a process that was signaled has a signal")
		case e.ExitCode != nil:
			return invalid("/exitCode", "a process that was signaled has no exit code")
		}
	case CheckOutcomeCut:
		if e.CutBy == "" {
			return invalid("/cutBy", "a cut command says which limit cut it")
		}
	case CheckOutcomeNotStarted:
		if strings.TrimSpace(e.Detail) == "" {
			return invalid("/detail", "a command that did not start has a detail")
		}
	}
	return nil
}

// checkTimes checks the start and end times.
func (e CheckEvidence) checkTimes() error {
	if e.Outcome == CheckOutcomeNotStarted {
		switch {
		case !e.StartedAt.IsZero():
			return invalid("/startedAt", "a command that did not start has no start time")
		case !e.EndedAt.IsZero():
			return invalid("/endedAt", "a command that did not start has no end time")
		}
		return nil
	}
	switch {
	case e.StartedAt.IsZero():
		return invalid("/startedAt", "the start time is absent")
	case e.EndedAt.IsZero():
		return invalid("/endedAt", "the end time is absent")
	case e.EndedAt.Before(e.StartedAt):
		return invalid("/endedAt", "the command ended before it started")
	}
	return nil
}

func (l CheckLogs) validate() error {
	for _, c := range []struct {
		pointer string
		record  LogRecord
		name    domain.LogName
	}{
		{"/stdout", l.Stdout, domain.LogStdout},
		{"/stderr", l.Stderr, domain.LogStderr},
	} {
		if err := nest("/logs"+c.pointer, c.record.Validate()); err != nil {
			return err
		}
		switch {
		case !domain.IsCheckLogPath(c.record.Path):
			return invalid("/logs"+c.pointer+"/path", "%q is not the path of a check log", c.record.Path)
		case !strings.HasSuffix(c.record.Path, "/"+string(c.name)):
			return invalid("/logs"+c.pointer+"/path", "%q is not a %s", c.record.Path, c.name)
		}
	}
	return nil
}

// Passed reports whether the command passed: it exited by itself with the exit
// code 0. Every other outcome, including a timeout, a cut, a cancellation, a
// signal and a command that did not start, is a failure.
func (e CheckEvidence) Passed() bool {
	return e.Outcome == CheckOutcomeExited && e.ExitCode != nil && *e.ExitCode == 0
}

// DecodeCheckEvidence strictly decodes and validates check evidence.
func DecodeCheckEvidence(data []byte) (CheckEvidence, error) {
	return strictjson.Decode[CheckEvidence](data)
}
