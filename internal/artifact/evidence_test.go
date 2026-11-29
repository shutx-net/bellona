package artifact

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/strictjson"
)

const (
	testCommit domain.CommitID = "0123456789abcdef0123456789abcdef01234567"
	testBase   domain.CommitID = "fedcba9876543210fedcba9876543210fedcba98"
	testTree   domain.TreeID   = "89abcdef0123456789abcdef0123456789abcdef"
)

var evidenceStart = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// validEvidence returns passing evidence of the given kind, with the logs in the
// directory that the layout gives that kind.
func validEvidence(kind CheckKind) CheckEvidence {
	e := CheckEvidence{
		SchemaVersion: CheckEvidenceSchemaVersion,
		Kind:          kind,
		Command:       "unit-tests",
		Argv:          []string{"go", "test", "./..."},
		Workspace:     "/state/run-01/worktrees/integration",
		Target:        CheckTarget{Commit: testCommit},
		Timeout:       "10m0s",
		Outcome:       CheckOutcomeExited,
		ExitCode:      ptr(0),
		StartedAt:     evidenceStart,
		EndedAt:       evidenceStart.Add(3 * time.Second),
	}
	var dir string
	switch kind {
	case CheckKindSetup:
		dir = domain.SetupDir(domain.IntegrationWorktree, 1, e.Command)
	case CheckKindBaseline:
		dir = domain.BaselineCheckDir(1, e.Command)
	case CheckKindCandidate:
		e.Target = CheckTarget{Commit: testCommit, Tree: testTree, Revision: 1, PhaseID: "phase-01", AttemptID: testAttempt}
		dir = domain.CandidateCheckDir(testAttempt, 1, e.Command)
	case CheckKindFinal:
		e.Target = CheckTarget{Commit: testCommit, Tree: testTree, Revision: 2}
		dir = domain.FinalCheckDir(1, e.Command)
	}
	e.Logs = CheckLogs{
		Stdout: LogRecord{Path: domain.CheckLogPath(dir, domain.LogStdout), Bytes: 120},
		Stderr: LogRecord{Path: domain.CheckLogPath(dir, domain.LogStderr), Bytes: 4, Dropped: 1},
	}
	return e
}

func TestEvidenceTypesFollowTheContractConvention(t *testing.T) {
	for _, typ := range []reflect.Type{
		reflect.TypeFor[CheckEvidence](), reflect.TypeFor[ScopeReport](),
		reflect.TypeFor[PlannerInput](), reflect.TypeFor[ImplementerInput](),
	} {
		if err := strictjson.CheckContractType(typ); err != nil {
			t.Errorf("CheckContractType(%s) = %v", typ, err)
		}
	}
}

func TestEvidenceValidForEveryKind(t *testing.T) {
	for _, kind := range CheckKinds() {
		if err := validEvidence(kind).Validate(); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
}

func TestEvidenceRoundTrip(t *testing.T) {
	notStarted := validEvidence(CheckKindBaseline)
	notStarted.Outcome = CheckOutcomeNotStarted
	notStarted.ExitCode, notStarted.StartedAt, notStarted.EndedAt = nil, time.Time{}, time.Time{}
	notStarted.Detail = "fork/exec /bin/missing: no such file or directory"
	cut := validEvidence(CheckKindCandidate)
	cut.Outcome, cut.ExitCode, cut.CutBy = CheckOutcomeCut, nil, "phase_time_limit"
	cases := map[string]CheckEvidence{
		"setup": validEvidence(CheckKindSetup), "baseline": validEvidence(CheckKindBaseline),
		"candidate": validEvidence(CheckKindCandidate), "final": validEvidence(CheckKindFinal),
		"not started": notStarted, "cut": cut,
	}
	for name, e := range cases {
		data, err := strictjson.EncodeIndent(e)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := DecodeCheckEvidence(data)
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, data)
		}
		if !reflect.DeepEqual(got, e) {
			t.Errorf("%s: round trip = %+v, want %+v", name, got, e)
		}
		again, err := strictjson.EncodeIndent(got)
		if err != nil || string(again) != string(data) {
			t.Errorf("%s: re-encoding differs:\n%s\n%s", name, again, data)
		}
	}
	// A reported exit code 0 is present, and a member that does not apply is
	// absent, never null and never zero.
	data, err := strictjson.Encode(validEvidence(CheckKindBaseline))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"exitCode":0`, `"startedAt":"2026-11-29T12:00:00Z"`, `"kind":"baseline"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the evidence lacks %s: %s", want, data)
		}
	}
	data, err = strictjson.Encode(notStarted)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"exitCode", "signal", "cutBy", "startedAt", "endedAt", "tree", "revision", "phaseId", "attemptId"} {
		if strings.Contains(string(data), `"`+name+`"`) {
			t.Errorf("the evidence of a command that did not start has %q: %s", name, data)
		}
	}
}

func TestEvidenceDecodeRejects(t *testing.T) {
	good, err := strictjson.Encode(validEvidence(CheckKindCandidate))
	if err != nil {
		t.Fatal(err)
	}
	valid := string(good)
	with := func(old, repl string) string {
		if !strings.Contains(valid, old) {
			t.Fatalf("the valid evidence has no %q: %s", old, valid)
		}
		return strings.Replace(valid, old, repl, 1)
	}
	tests := []decodeCase{
		{"valid", valid, nil, ""},
		{"empty input", ``, strictjson.ErrInvalidJSON, ""},
		{"trailing value", valid + valid, strictjson.ErrTrailingData, ""},
		{"unknown member", with(`"command":`, `"shell":"x","command":`), strictjson.ErrUnknownMember, "/shell"},
		{"unknown target member", with(`"commit":`, `"branch":"x","commit":`), strictjson.ErrUnknownMember, "/target/branch"},
		{"duplicate member", with(`"command":`, `"kind":"final","command":`), strictjson.ErrDuplicateMember, "/kind"},
		{"null exit code", with(`"exitCode":0`, `"exitCode":null`), strictjson.ErrNull, "/exitCode"},
		{"missing timeout", with(`"timeout":"10m0s",`, ``), strictjson.ErrMissingMember, "/timeout"},
		{"missing target commit", with(`"commit":"`+string(testCommit)+`",`, ``), strictjson.ErrMissingMember, "/target/commit"},
		{"missing log record member", with(`"bytes":120,`, ``), strictjson.ErrMissingMember, "/logs/stdout/bytes"},
		{"unknown kind", with(`"kind":"candidate"`, `"kind":"nightly"`), strictjson.ErrInvalidValue, "/kind"},
		{"empty outcome", with(`"outcome":"exited"`, `"outcome":""`), strictjson.ErrInvalidValue, "/outcome"},
		{"invalid phase ID", with(`"phase-01"`, `"phase 01"`), strictjson.ErrInvalidValue, "/target/phaseId"},
		{"time that is not RFC 3339", with(`"startedAt":"2026-11-29T12:00:00Z"`, `"startedAt":"yesterday"`), strictjson.ErrInvalidValue, "/startedAt"},
		{"non-canonical timeout", with(`"10m0s"`, `"600s"`), strictjson.ErrInvalidValue, "/timeout"},
		{"commit that is too short", with(string(testCommit), `abc`), strictjson.ErrInvalidValue, "/target/commit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodeCheckEvidence([]byte(tt.input))
			if tt.want == nil {
				if err != nil {
					t.Fatalf("DecodeCheckEvidence error = %v", err)
				}
				return
			}
			checkError(t, err, tt.want, tt.pointer)
			if !reflect.DeepEqual(got, CheckEvidence{}) {
				t.Errorf("DecodeCheckEvidence returned a non-zero value on error: %+v", got)
			}
		})
	}
}

func TestEvidenceValidateRules(t *testing.T) {
	logFor := func(dir string, name domain.LogName) LogRecord {
		return LogRecord{Path: domain.CheckLogPath(dir, name)}
	}
	signaled := func(e *CheckEvidence) { e.Outcome, e.ExitCode, e.Signal = CheckOutcomeSignaled, nil, "SIGSEGV" }
	notStarted := func(e *CheckEvidence) {
		e.Outcome, e.ExitCode, e.StartedAt, e.EndedAt = CheckOutcomeNotStarted, nil, time.Time{}, time.Time{}
		e.Detail = "no such file"
	}
	tests := []struct {
		name    string
		kind    CheckKind
		mutate  func(*CheckEvidence)
		pointer string // empty means the evidence stays valid
		cause   error
	}{
		// The header.
		{"unsupported schema version", CheckKindBaseline, func(e *CheckEvidence) { e.SchemaVersion = 2 }, "/schemaVersion", nil},
		{"unknown kind", CheckKindBaseline, func(e *CheckEvidence) { e.Kind = "nightly" }, "/kind", nil},
		{"empty kind", CheckKindBaseline, func(e *CheckEvidence) { e.Kind = "" }, "/kind", nil},
		{"command name with a capital", CheckKindBaseline, func(e *CheckEvidence) { e.Command = "Unit" }, "/command", domain.ErrInvalidCommandName},
		{"empty command name", CheckKindBaseline, func(e *CheckEvidence) { e.Command = "" }, "/command", domain.ErrInvalidCommandName},
		{"command that is a shell string", CheckKindBaseline, func(e *CheckEvidence) { e.Command = "go test" }, "/command", domain.ErrInvalidCommandName},
		{"no argv", CheckKindBaseline, func(e *CheckEvidence) { e.Argv = nil }, "/argv", nil},
		{"empty argv", CheckKindBaseline, func(e *CheckEvidence) { e.Argv = []string{} }, "/argv", nil},
		{"257 argv elements", CheckKindBaseline, func(e *CheckEvidence) { e.Argv = make([]string, 257); e.Argv[0] = "go" }, "/argv", nil},
		{"256 argv elements", CheckKindBaseline, func(e *CheckEvidence) { e.Argv = make([]string, 256); e.Argv[0] = "go" }, "", nil},
		{"empty program", CheckKindBaseline, func(e *CheckEvidence) { e.Argv = []string{"", "x"} }, "/argv/0", nil},
		{"empty argument", CheckKindBaseline, func(e *CheckEvidence) { e.Argv = []string{"go", ""} }, "", nil},
		{"argument that is not UTF-8", CheckKindBaseline, func(e *CheckEvidence) { e.Argv = []string{"go", "\xff"} }, "/argv/1", nil},
		{"argument with a NUL byte", CheckKindBaseline, func(e *CheckEvidence) { e.Argv = []string{"go", "a\x00b"} }, "/argv/1", nil},
		{"empty workspace", CheckKindBaseline, func(e *CheckEvidence) { e.Workspace = "" }, "/workspace", nil},
		{"relative workspace", CheckKindBaseline, func(e *CheckEvidence) { e.Workspace = "worktrees/integration" }, "/workspace", nil},
		{"unclean workspace", CheckKindBaseline, func(e *CheckEvidence) { e.Workspace = "/a/../b" }, "/workspace", nil},
		{"workspace with a trailing slash", CheckKindBaseline, func(e *CheckEvidence) { e.Workspace = "/a/" }, "/workspace", nil},

		// The target.
		{"commit that is not an object name", CheckKindBaseline, func(e *CheckEvidence) { e.Target.Commit = "main" }, "/target/commit", domain.ErrInvalidID},
		{"empty commit", CheckKindBaseline, func(e *CheckEvidence) { e.Target.Commit = "" }, "/target/commit", domain.ErrInvalidID},
		{"uppercase commit", CheckKindBaseline, func(e *CheckEvidence) {
			e.Target.Commit = domain.CommitID(strings.ToUpper(string(testCommit)))
		}, "/target/commit", domain.ErrInvalidID},
		{"SHA-256 commit", CheckKindBaseline, func(e *CheckEvidence) { e.Target.Commit = domain.CommitID(strings.Repeat("ab", 32)) }, "", nil},
		{"tree that is not an object name", CheckKindBaseline, func(e *CheckEvidence) { e.Target.Tree = "HEAD^{tree}" }, "/target/tree", domain.ErrInvalidID},
		{"baseline with a tree", CheckKindBaseline, func(e *CheckEvidence) { e.Target.Tree = testTree }, "", nil},
		{"negative revision", CheckKindBaseline, func(e *CheckEvidence) { e.Target.Revision = -1 }, "/target/revision", nil},
		{"candidate without a tree", CheckKindCandidate, func(e *CheckEvidence) { e.Target.Tree = "" }, "/target/tree", nil},
		{"candidate without a revision", CheckKindCandidate, func(e *CheckEvidence) { e.Target.Revision = 0 }, "/target/revision", nil},
		{"candidate without a Phase", CheckKindCandidate, func(e *CheckEvidence) { e.Target.PhaseID = "" }, "/target/phaseId", nil},
		{"candidate without an Attempt", CheckKindCandidate, func(e *CheckEvidence) { e.Target.AttemptID = "" }, "/target/attemptId", nil},
		{"candidate with an invalid Attempt", CheckKindCandidate, func(e *CheckEvidence) { e.Target.AttemptID = "attempt 1" }, "/target/attemptId", domain.ErrInvalidID},
		{"final without a tree", CheckKindFinal, func(e *CheckEvidence) { e.Target.Tree = "" }, "/target/tree", nil},
		{"final with a Phase", CheckKindFinal, func(e *CheckEvidence) { e.Target.PhaseID = "phase-01" }, "/target/phaseId", nil},
		{"final with an Attempt", CheckKindFinal, func(e *CheckEvidence) { e.Target.AttemptID = testAttempt }, "/target/attemptId", nil},
		{"final without a revision", CheckKindFinal, func(e *CheckEvidence) { e.Target.Revision = 0 }, "", nil},
		{"baseline with a Phase", CheckKindBaseline, func(e *CheckEvidence) { e.Target.PhaseID = "phase-01"; e.Target.Revision = 1 }, "/target/phaseId", nil},
		{"baseline with an Attempt", CheckKindBaseline, func(e *CheckEvidence) { e.Target.AttemptID = testAttempt }, "/target/attemptId", nil},
		{"setup of an integration worktree", CheckKindSetup, func(e *CheckEvidence) {}, "", nil},
		{"setup of a Phase worktree", CheckKindSetup, func(e *CheckEvidence) {
			e.Target.Revision, e.Target.PhaseID = 1, "phase-01"
			dir := domain.SetupDir(domain.PhaseWorktree(1, "phase-01"), 1, e.Command)
			e.Logs = CheckLogs{Stdout: logFor(dir, domain.LogStdout), Stderr: logFor(dir, domain.LogStderr)}
		}, "", nil},
		{"setup with a revision and no Phase", CheckKindSetup, func(e *CheckEvidence) { e.Target.Revision = 1 }, "/target", nil},
		{"setup with a Phase and no revision", CheckKindSetup, func(e *CheckEvidence) { e.Target.PhaseID = "phase-01" }, "/target", nil},
		{"setup with an Attempt", CheckKindSetup, func(e *CheckEvidence) { e.Target.AttemptID = testAttempt }, "/target/attemptId", nil},

		// The timeout.
		{"empty timeout", CheckKindBaseline, func(e *CheckEvidence) { e.Timeout = "" }, "/timeout", nil},
		{"timeout that is not a duration", CheckKindBaseline, func(e *CheckEvidence) { e.Timeout = "soon" }, "/timeout", nil},
		{"zero timeout", CheckKindBaseline, func(e *CheckEvidence) { e.Timeout = "0s" }, "/timeout", nil},
		{"negative timeout", CheckKindBaseline, func(e *CheckEvidence) { e.Timeout = "-1s" }, "/timeout", nil},
		{"non-canonical timeout", CheckKindBaseline, func(e *CheckEvidence) { e.Timeout = "90s" }, "/timeout", nil},
		{"canonical timeout", CheckKindBaseline, func(e *CheckEvidence) { e.Timeout = "1m30s" }, "", nil},

		// The outcome.
		{"unknown outcome", CheckKindBaseline, func(e *CheckEvidence) { e.Outcome = "ok" }, "/outcome", nil},
		{"empty outcome", CheckKindBaseline, func(e *CheckEvidence) { e.Outcome = "" }, "/outcome", nil},
		{"exited without an exit code", CheckKindBaseline, func(e *CheckEvidence) { e.ExitCode = nil }, "/exitCode", nil},
		{"exited with exit code 255", CheckKindBaseline, func(e *CheckEvidence) { e.ExitCode = ptr(255) }, "", nil},
		{"exited with exit code 256", CheckKindBaseline, func(e *CheckEvidence) { e.ExitCode = ptr(256) }, "/exitCode", nil},
		{"exited with a negative exit code", CheckKindBaseline, func(e *CheckEvidence) { e.ExitCode = ptr(-1) }, "/exitCode", nil},
		{"exited with a signal", CheckKindBaseline, func(e *CheckEvidence) { e.Signal = "SIGKILL" }, "/signal", nil},
		{"signaled", CheckKindBaseline, signaled, "", nil},
		{"signaled without a signal", CheckKindBaseline, func(e *CheckEvidence) { signaled(e); e.Signal = "" }, "/signal", nil},
		{"signaled with an exit code", CheckKindBaseline, func(e *CheckEvidence) { signaled(e); e.ExitCode = ptr(139) }, "/exitCode", nil},
		{"signal named by the runner for an unknown number", CheckKindBaseline, func(e *CheckEvidence) { signaled(e); e.Signal = "signal 34" }, "", nil},
		{"signal by number", CheckKindBaseline, func(e *CheckEvidence) { signaled(e); e.Signal = "SIG34" }, "", nil},
		{"signal that is not UTF-8", CheckKindBaseline, func(e *CheckEvidence) { signaled(e); e.Signal = "\xff" }, "/signal", nil},
		{"signal over 256 bytes", CheckKindBaseline, func(e *CheckEvidence) { signaled(e); e.Signal = strings.Repeat("S", 257) }, "/signal", nil},
		{"signal of 256 bytes", CheckKindBaseline, func(e *CheckEvidence) { signaled(e); e.Signal = strings.Repeat("S", 256) }, "", nil},
		{"timed out without an exit code", CheckKindBaseline, func(e *CheckEvidence) { e.Outcome, e.ExitCode = CheckOutcomeTimedOut, nil }, "", nil},
		{"timed out with an exit code", CheckKindBaseline, func(e *CheckEvidence) { e.Outcome, e.ExitCode = CheckOutcomeTimedOut, ptr(1) }, "", nil},
		{"timed out with a signal", CheckKindBaseline, func(e *CheckEvidence) {
			e.Outcome, e.ExitCode, e.Signal = CheckOutcomeTimedOut, nil, "SIGKILL"
		}, "", nil},
		{"cancelled", CheckKindBaseline, func(e *CheckEvidence) { e.Outcome, e.ExitCode = CheckOutcomeCancelled, nil }, "", nil},
		{"cut by the Phase limit", CheckKindBaseline, func(e *CheckEvidence) {
			e.Outcome, e.ExitCode, e.CutBy = CheckOutcomeCut, nil, "phase_time_limit"
		}, "", nil},
		{"cut by the Run limit", CheckKindBaseline, func(e *CheckEvidence) {
			e.Outcome, e.ExitCode, e.CutBy = CheckOutcomeCut, nil, "run_time_limit"
		}, "", nil},
		{"cut without a cause", CheckKindBaseline, func(e *CheckEvidence) { e.Outcome, e.ExitCode = CheckOutcomeCut, nil }, "/cutBy", nil},
		{"cut by a request", CheckKindBaseline, func(e *CheckEvidence) {
			e.Outcome, e.ExitCode, e.CutBy = CheckOutcomeCut, nil, "requested"
		}, "/cutBy", nil},
		{"cut by an unknown cause", CheckKindBaseline, func(e *CheckEvidence) {
			e.Outcome, e.ExitCode, e.CutBy = CheckOutcomeCut, nil, "boredom"
		}, "/cutBy", nil},

		// The detail and the times.
		{"not started", CheckKindBaseline, notStarted, "", nil},
		{"not started without a detail", CheckKindBaseline, func(e *CheckEvidence) { notStarted(e); e.Detail = "" }, "/detail", nil},
		{"not started with a blank detail", CheckKindBaseline, func(e *CheckEvidence) { notStarted(e); e.Detail = " \n" }, "/detail", nil},
		{"not started with a start time", CheckKindBaseline, func(e *CheckEvidence) { notStarted(e); e.StartedAt = evidenceStart }, "/startedAt", nil},
		{"not started with an end time", CheckKindBaseline, func(e *CheckEvidence) { notStarted(e); e.EndedAt = evidenceStart }, "/endedAt", nil},
		{"no start time", CheckKindBaseline, func(e *CheckEvidence) { e.StartedAt = time.Time{} }, "/startedAt", nil},
		{"no end time", CheckKindBaseline, func(e *CheckEvidence) { e.EndedAt = time.Time{} }, "/endedAt", nil},
		{"ended before it started", CheckKindBaseline, func(e *CheckEvidence) { e.EndedAt = e.StartedAt.Add(-time.Nanosecond) }, "/endedAt", nil},
		{"ended when it started", CheckKindBaseline, func(e *CheckEvidence) { e.EndedAt = e.StartedAt }, "", nil},
		{"a detail on a failed command", CheckKindBaseline, func(e *CheckEvidence) { e.ExitCode = ptr(1); e.Detail = "go: command not found" }, "", nil},
		{"detail at the limit", CheckKindBaseline, func(e *CheckEvidence) { e.Detail = strings.Repeat("d", 4096) }, "", nil},
		{"detail over the limit", CheckKindBaseline, func(e *CheckEvidence) { e.Detail = strings.Repeat("d", 4097) }, "/detail", nil},
		{"detail that is not UTF-8", CheckKindBaseline, func(e *CheckEvidence) { e.Detail = "\xff" }, "/detail", nil},

		// The logs.
		{"empty stdout path", CheckKindBaseline, func(e *CheckEvidence) { e.Logs.Stdout.Path = "" }, "/logs/stdout/path", nil},
		{"stdout path outside the check directories", CheckKindBaseline, func(e *CheckEvidence) {
			e.Logs.Stdout.Path = domain.TurnLogPath(testAttempt, 1, domain.LogStdout)
		}, "/logs/stdout/path", nil},
		{"stdout record with the stderr log", CheckKindBaseline, func(e *CheckEvidence) { e.Logs.Stdout.Path = e.Logs.Stderr.Path }, "/logs/stdout/path", nil},
		{"stderr record with the stdout log", CheckKindBaseline, func(e *CheckEvidence) { e.Logs.Stderr.Path = e.Logs.Stdout.Path }, "/logs/stderr/path", nil},
		{"stderr path that is the evidence file", CheckKindBaseline, func(e *CheckEvidence) {
			e.Logs.Stderr.Path = domain.CheckEvidencePath(domain.BaselineCheckDir(1, e.Command))
		}, "/logs/stderr/path", nil},
		{"events log in place of a check log", CheckKindBaseline, func(e *CheckEvidence) {
			e.Logs.Stderr.Path = domain.CheckLogPath(domain.BaselineCheckDir(1, e.Command), domain.LogEvents)
		}, "/logs/stderr/path", nil},
		{"negative stdout bytes", CheckKindBaseline, func(e *CheckEvidence) { e.Logs.Stdout.Bytes = -1 }, "/logs/stdout/bytes", nil},
		{"negative stderr dropped bytes", CheckKindBaseline, func(e *CheckEvidence) { e.Logs.Stderr.Dropped = -1 }, "/logs/stderr/dropped", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := validEvidence(tt.kind)
			tt.mutate(&e)
			err := e.Validate()
			if tt.pointer == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			checkError(t, err, strictjson.ErrInvalidValue, tt.pointer)
			if tt.cause != nil && !errors.Is(err, tt.cause) {
				t.Errorf("error %v does not match %v", err, tt.cause)
			}
		})
	}
}

func TestEvidencePassed(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*CheckEvidence)
		want   bool
	}{
		{"exit code 0", func(e *CheckEvidence) {}, true},
		{"exit code 1", func(e *CheckEvidence) { e.ExitCode = ptr(1) }, false},
		{"exit code 255", func(e *CheckEvidence) { e.ExitCode = ptr(255) }, false},
		{"exited without a code", func(e *CheckEvidence) { e.ExitCode = nil }, false},
		{"signaled", func(e *CheckEvidence) { e.Outcome, e.ExitCode, e.Signal = CheckOutcomeSignaled, nil, "SIGSEGV" }, false},
		{"timed out", func(e *CheckEvidence) { e.Outcome = CheckOutcomeTimedOut }, false},
		{"timed out with exit code 0", func(e *CheckEvidence) { e.Outcome, e.ExitCode = CheckOutcomeTimedOut, ptr(0) }, false},
		{"cut with exit code 0", func(e *CheckEvidence) { e.Outcome, e.ExitCode, e.CutBy = CheckOutcomeCut, ptr(0), "run_time_limit" }, false},
		{"cancelled with exit code 0", func(e *CheckEvidence) { e.Outcome = CheckOutcomeCancelled }, false},
		{"not started", func(e *CheckEvidence) { e.Outcome, e.ExitCode = CheckOutcomeNotStarted, nil }, false},
		{"unknown outcome with exit code 0", func(e *CheckEvidence) { e.Outcome = "ok" }, false},
		{"zero value", func(e *CheckEvidence) { *e = CheckEvidence{} }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := validEvidence(CheckKindFinal)
			tt.mutate(&e)
			if got := e.Passed(); got != tt.want {
				t.Errorf("Passed() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestEvidenceEnumText(t *testing.T) {
	kinds := map[CheckKind]string{
		CheckKindSetup: "setup", CheckKindBaseline: "baseline", CheckKindCandidate: "candidate", CheckKindFinal: "final",
	}
	if len(CheckKinds()) != len(kinds) {
		t.Errorf("CheckKinds has %d entries, want %d", len(CheckKinds()), len(kinds))
	}
	for k, text := range kinds {
		got, err := k.MarshalText()
		if err != nil || string(got) != text || k.String() != text || !k.Valid() {
			t.Errorf("kind %q: MarshalText = %q, %v", k, got, err)
		}
		var back CheckKind
		if err := back.UnmarshalText([]byte(text)); err != nil || back != k {
			t.Errorf("UnmarshalText(%q) = %q, %v", text, back, err)
		}
	}
	outcomes := map[CheckOutcome]string{
		CheckOutcomeExited: "exited", CheckOutcomeSignaled: "signaled", CheckOutcomeTimedOut: "timed_out",
		CheckOutcomeCut: "cut", CheckOutcomeCancelled: "cancelled", CheckOutcomeNotStarted: "not_started",
	}
	if len(CheckOutcomes()) != len(outcomes) {
		t.Errorf("CheckOutcomes has %d entries, want %d", len(CheckOutcomes()), len(outcomes))
	}
	for o, text := range outcomes {
		got, err := o.MarshalText()
		if err != nil || string(got) != text || o.String() != text || !o.Valid() {
			t.Errorf("outcome %q: MarshalText = %q, %v", o, got, err)
		}
		var back CheckOutcome
		if err := back.UnmarshalText([]byte(text)); err != nil || back != o {
			t.Errorf("UnmarshalText(%q) = %q, %v", text, back, err)
		}
	}
	for _, bad := range []string{"", "Setup", "setup ", "nightly", "timed-out", "TimedOut"} {
		var k CheckKind
		var o CheckOutcome
		if err := k.UnmarshalText([]byte(bad)); !errors.Is(err, domain.ErrInvalidEnum) || k != "" {
			t.Errorf("CheckKind.UnmarshalText(%q) = %v, %q", bad, err, k)
		}
		if err := o.UnmarshalText([]byte(bad)); !errors.Is(err, domain.ErrInvalidEnum) || o != "" {
			t.Errorf("CheckOutcome.UnmarshalText(%q) = %v, %q", bad, err, o)
		}
		if _, err := CheckKind(bad).MarshalText(); !errors.Is(err, domain.ErrInvalidEnum) {
			t.Errorf("CheckKind.MarshalText(%q) = %v", bad, err)
		}
		if _, err := CheckOutcome(bad).MarshalText(); !errors.Is(err, domain.ErrInvalidEnum) {
			t.Errorf("CheckOutcome.MarshalText(%q) = %v", bad, err)
		}
	}
	ks := CheckKinds()
	ks[0] = "x"
	outs := CheckOutcomes()
	outs[0] = "x"
	if CheckKinds()[0] == "x" || CheckOutcomes()[0] == "x" {
		t.Error("CheckKinds or CheckOutcomes returns its internal slice")
	}
}

// ---------------------------------------------------------------------------
// The scope report
// ---------------------------------------------------------------------------

func validScopeReport() ScopeReport {
	return ScopeReport{
		SchemaVersion:        ScopeReportSchemaVersion,
		AttemptID:            testAttempt,
		Revision:             1,
		PhaseID:              "phase-01",
		Base:                 testBase,
		Head:                 testBase,
		HeadDescendsFromBase: true,
		Changes: []FileChange{
			{Path: "internal/auth/middleware.go", Status: ChangeAdded},
			{Path: "internal/auth/middleware_test.go", Status: ChangeAdded},
			{Path: "internal/auth/session.go", Status: ChangeModified},
			{Path: "old.go", Status: ChangeDeleted},
			{Path: "run.sh", Status: ChangeTypeChanged},
		},
		OutOfScope:        []string{"old.go", "run.sh"},
		Protected:         []string{"old.go"},
		Unreported:        []string{"internal/auth/session.go"},
		ReportedUnchanged: []string{"internal/auth/other.go"},
	}
}

func TestScopeReportRoundTrip(t *testing.T) {
	empty := ScopeReport{
		SchemaVersion: 1, AttemptID: testAttempt, Revision: 1, PhaseID: "phase-01", Base: testBase, Head: testBase,
		HeadDescendsFromBase: true, Changes: []FileChange{}, OutOfScope: []string{}, Protected: []string{},
		Unreported: []string{}, ReportedUnchanged: []string{},
	}
	truncated := validScopeReport()
	truncated.Truncated = true
	for name, r := range map[string]ScopeReport{"full": validScopeReport(), "empty": empty, "truncated": truncated} {
		if err := r.Validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		data, err := strictjson.EncodeIndent(r)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := DecodeScopeReport(data)
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, data)
		}
		if !reflect.DeepEqual(got, r) {
			t.Errorf("%s: round trip = %+v, want %+v", name, got, r)
		}
	}
	// truncated is absent unless set; the lists are present even when empty.
	data, err := strictjson.Encode(empty)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "truncated") || !strings.Contains(string(data), `"changes":[]`) || !strings.Contains(string(data), `"outOfScope":[]`) {
		t.Errorf("the empty report is encoded as %s", data)
	}
	data, err = strictjson.Encode(truncated)
	if err != nil || !strings.Contains(string(data), `"truncated":true`) {
		t.Errorf("the truncated report is encoded as %s, %v", data, err)
	}
}

func TestScopeReportDecodeRejects(t *testing.T) {
	good, err := strictjson.Encode(validScopeReport())
	if err != nil {
		t.Fatal(err)
	}
	valid := string(good)
	with := func(old, repl string) string {
		if !strings.Contains(valid, old) {
			t.Fatalf("the valid report has no %q: %s", old, valid)
		}
		return strings.Replace(valid, old, repl, 1)
	}
	tests := []decodeCase{
		{"valid", valid, nil, ""},
		{"trailing value", valid + valid, strictjson.ErrTrailingData, ""},
		{"unknown member", with(`"base":`, `"mode":1,"base":`), strictjson.ErrUnknownMember, "/mode"},
		{"duplicate member", with(`"base":`, `"revision":2,"base":`), strictjson.ErrDuplicateMember, "/revision"},
		{"null list", with(`"protected":["old.go"]`, `"protected":null`), strictjson.ErrNull, "/protected"},
		{"missing list", with(`"unreported":["internal/auth/session.go"],`, ``), strictjson.ErrMissingMember, "/unreported"},
		{"missing headDescendsFromBase", with(`"headDescendsFromBase":true,`, ``), strictjson.ErrMissingMember, "/headDescendsFromBase"},
		{"unknown status", with(`"status":"added"`, `"status":"renamed"`), strictjson.ErrInvalidValue, "/changes/0/status"},
		{"validation failure", with(`"revision":1`, `"revision":0`), strictjson.ErrInvalidValue, "/revision"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := DecodeScopeReport([]byte(tt.input))
			if tt.want == nil {
				if err != nil {
					t.Fatalf("DecodeScopeReport error = %v", err)
				}
				return
			}
			checkError(t, err, tt.want, tt.pointer)
			if !reflect.DeepEqual(got, ScopeReport{}) {
				t.Errorf("DecodeScopeReport returned a non-zero value on error: %+v", got)
			}
		})
	}
}

func TestScopeReportValidateRules(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*ScopeReport)
		pointer string // empty means the report stays valid
	}{
		{"the valid report", func(r *ScopeReport) {}, ""},
		{"head that left the base lineage", func(r *ScopeReport) { r.HeadDescendsFromBase = false; r.Head = testCommit }, ""},
		{"no changes at all", func(r *ScopeReport) {
			r.Changes, r.OutOfScope, r.Protected, r.Unreported = nil, nil, nil, nil
		}, ""},
		{"unsupported schema version", func(r *ScopeReport) { r.SchemaVersion = 2 }, "/schemaVersion"},
		{"invalid Attempt ID", func(r *ScopeReport) { r.AttemptID = "" }, "/attemptId"},
		{"zero revision", func(r *ScopeReport) { r.Revision = 0 }, "/revision"},
		{"negative revision", func(r *ScopeReport) { r.Revision = -1 }, "/revision"},
		{"invalid Phase ID", func(r *ScopeReport) { r.PhaseID = "phase 1" }, "/phaseId"},
		{"empty Phase ID", func(r *ScopeReport) { r.PhaseID = "" }, "/phaseId"},
		{"invalid base", func(r *ScopeReport) { r.Base = "main" }, "/base"},
		{"invalid head", func(r *ScopeReport) { r.Head = "" }, "/head"},

		{"absolute path in the changes", func(r *ScopeReport) { r.Changes[0].Path = "/etc/passwd" }, "/changes/0/path"},
		{"path with a parent segment", func(r *ScopeReport) { r.Changes[0].Path = "../x" }, "/changes/0/path"},
		{"unclean path", func(r *ScopeReport) { r.Changes[2].Path = "internal//x" }, "/changes/2/path"},
		{"empty path", func(r *ScopeReport) { r.Changes[0].Path = "" }, "/changes/0/path"},
		{"unknown status", func(r *ScopeReport) { r.Changes[1].Status = "renamed" }, "/changes/1/status"},
		{"empty status", func(r *ScopeReport) { r.Changes[1].Status = "" }, "/changes/1/status"},
		{"changes out of order", func(r *ScopeReport) { r.Changes[0], r.Changes[1] = r.Changes[1], r.Changes[0] }, "/changes/1/path"},
		{"repeated change", func(r *ScopeReport) { r.Changes[1].Path = r.Changes[0].Path }, "/changes/1/path"},
		{"dotfile change", func(r *ScopeReport) {
			r.Changes = []FileChange{{Path: ".github/ci.yml", Status: ChangeModified}, {Path: "a", Status: ChangeAdded}}
			r.OutOfScope, r.Protected, r.Unreported = nil, nil, nil
		}, ""},

		{"out-of-scope path that did not change", func(r *ScopeReport) { r.OutOfScope = []string{"nothing.go", "old.go"} }, "/outOfScope/0"},
		{"out-of-scope paths out of order", func(r *ScopeReport) { r.OutOfScope = []string{"run.sh", "old.go"} }, "/outOfScope/1"},
		{"repeated out-of-scope path", func(r *ScopeReport) { r.OutOfScope = []string{"old.go", "old.go"} }, "/outOfScope/1"},
		{"invalid out-of-scope path", func(r *ScopeReport) { r.OutOfScope = []string{"/old.go"} }, "/outOfScope/0"},
		{"protected path that did not change", func(r *ScopeReport) { r.Protected = []string{"tests/x_test.go"} }, "/protected/0"},
		{"protected paths out of order", func(r *ScopeReport) { r.Protected = []string{"run.sh", "old.go"} }, "/protected/1"},
		{"unreported path that did not change", func(r *ScopeReport) { r.Unreported = []string{"zzz"} }, "/unreported/0"},
		{"unreported paths out of order", func(r *ScopeReport) {
			r.Unreported = []string{"old.go", "internal/auth/session.go"}
		}, "/unreported/1"},
		{"reported-unchanged path that did change", func(r *ScopeReport) { r.ReportedUnchanged = []string{"old.go"} }, "/reportedUnchanged/0"},
		{"reported-unchanged paths out of order", func(r *ScopeReport) { r.ReportedUnchanged = []string{"b.go", "a.go"} }, "/reportedUnchanged/1"},
		{"repeated reported-unchanged path", func(r *ScopeReport) { r.ReportedUnchanged = []string{"a.go", "a.go"} }, "/reportedUnchanged/1"},
		{"invalid reported-unchanged path", func(r *ScopeReport) { r.ReportedUnchanged = []string{"a/../b"} }, "/reportedUnchanged/0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := validScopeReport()
			tt.mutate(&r)
			err := r.Validate()
			if tt.pointer == "" {
				if err != nil {
					t.Fatalf("Validate = %v, want nil", err)
				}
				return
			}
			checkError(t, err, strictjson.ErrInvalidValue, tt.pointer)
		})
	}
}

func TestScopeReportChangeBound(t *testing.T) {
	changes := func(n int) []FileChange {
		out := make([]FileChange, n)
		for i := range out {
			out[i] = FileChange{Path: fmt.Sprintf("f/%06d.go", i), Status: ChangeAdded}
		}
		return out
	}
	r := validScopeReport()
	r.OutOfScope, r.Protected, r.Unreported, r.ReportedUnchanged = []string{}, []string{}, []string{}, []string{}
	r.Changes = changes(MaxScopeReportChanges)
	if MaxScopeReportChanges != 65536 {
		t.Errorf("MaxScopeReportChanges = %d, want 65536", MaxScopeReportChanges)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("a report with %d changes: %v", MaxScopeReportChanges, err)
	}
	r.Changes = changes(MaxScopeReportChanges + 1)
	checkError(t, r.Validate(), strictjson.ErrInvalidValue, "/changes")
}

func TestScopeReportViolation(t *testing.T) {
	clean := validScopeReport()
	clean.OutOfScope, clean.Protected = []string{}, []string{}
	if clean.Violation() {
		t.Error("a report with nothing out of scope, nothing protected and a head on the lineage is a violation")
	}
	for _, tt := range []struct {
		name   string
		mutate func(*ScopeReport)
		want   bool
	}{
		{"head left the base lineage", func(r *ScopeReport) { r.HeadDescendsFromBase = false }, true},
		{"a path out of scope", func(r *ScopeReport) { r.OutOfScope = []string{"run.sh"} }, true},
		{"a protected file changed without a step", func(r *ScopeReport) { r.Protected = []string{"old.go"} }, true},
		{"a truncated change set", func(r *ScopeReport) { r.Truncated = true }, true},
		{"unreported files", func(r *ScopeReport) { r.Unreported = []string{"old.go"} }, false},
		{"reported files that did not change", func(r *ScopeReport) { r.ReportedUnchanged = []string{"x.go"} }, false},
		{"no changes", func(r *ScopeReport) { r.Changes = nil }, false},
		{"every cause at once", func(r *ScopeReport) {
			r.HeadDescendsFromBase, r.OutOfScope, r.Protected, r.Truncated = false, []string{"a"}, []string{"b"}, true
		}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := clean
			tt.mutate(&r)
			if got := r.Violation(); got != tt.want {
				t.Errorf("Violation() = %v, want %v", got, tt.want)
			}
		})
	}
	if !(ScopeReport{}).Violation() {
		t.Error("the zero report has no head on the lineage: it is a violation")
	}
}

func TestScopeReportChangeStatusText(t *testing.T) {
	statuses := map[ChangeStatus]string{
		ChangeAdded: "added", ChangeModified: "modified", ChangeDeleted: "deleted", ChangeTypeChanged: "type_changed",
	}
	if len(ChangeStatuses()) != len(statuses) {
		t.Errorf("ChangeStatuses has %d entries, want %d", len(ChangeStatuses()), len(statuses))
	}
	for s, text := range statuses {
		got, err := s.MarshalText()
		if err != nil || string(got) != text || s.String() != text || !s.Valid() {
			t.Errorf("status %q: MarshalText = %q, %v", s, got, err)
		}
		var back ChangeStatus
		if err := back.UnmarshalText([]byte(text)); err != nil || back != s {
			t.Errorf("UnmarshalText(%q) = %q, %v", text, back, err)
		}
	}
	for _, bad := range []string{"", "Added", "added ", "renamed", "type-changed", "A"} {
		var s ChangeStatus
		if err := s.UnmarshalText([]byte(bad)); !errors.Is(err, domain.ErrInvalidEnum) || s != "" {
			t.Errorf("UnmarshalText(%q) = %v, %q", bad, err, s)
		}
		if _, err := ChangeStatus(bad).MarshalText(); !errors.Is(err, domain.ErrInvalidEnum) {
			t.Errorf("MarshalText(%q) = %v", bad, err)
		}
	}
	ss := ChangeStatuses()
	ss[0] = "x"
	if ChangeStatuses()[0] == "x" {
		t.Error("ChangeStatuses returns its internal slice")
	}
}
