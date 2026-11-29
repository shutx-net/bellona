package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/verification"
)

// The command lane: how the engine runs the trusted named commands of the frozen
// policy, the workspace.setup commands and the checks (SPEC §9, §13; R-VER-02,
// R-VER-03, R-WS-03). A command is run only by name, from the policy's commands:
// the engine never builds a shell string. Each run of a command has a directory
// below verification/ or below the evidence of an Attempt, with a four-digit run
// number, and in it two logs, stdout.log and stderr.log, which the control loop
// creates through the store, and the evidence record, evidence.json, an artifact
// that the control loop finalizes with the event that refers to it. The job that
// runs the commands (jobs.go) fills the logs and reports how each command ended;
// it never touches the store.

// maxCommandArgv is the longest argument vector that a run of a command can
// record. It repeats the limit of artifact.CheckEvidence, whose Validate has the
// last word.
const maxCommandArgv = 256

// maxCheckRun is the highest run number of a command: the number has four digits
// (domain.CheckLogPath and the directories of domain).
const maxCheckRun = 9999

// namedCommand is a command of the frozen policy: its name and a copy of its
// argument vector.
type namedCommand struct {
	name string
	argv []string
}

// commandsFor resolves command names against the commands of the frozen policy.
// It copies the argument vectors, so that nothing a job does can reach the
// policy. A name that the policy does not define, or a command that cannot be
// recorded as evidence (more than 256 elements, an element that is not valid
// UTF-8 or that holds a NUL byte), is an error that names every offender; the
// commands of the policy are checked only when they are used, so that a command
// that nothing uses never blocks a Run.
func (l *loop) commandsFor(names []string) ([]namedCommand, error) {
	out := make([]namedCommand, 0, len(names))
	var errs []error
	for _, name := range names {
		cmd, ok := l.policy.Commands[name]
		if !ok {
			errs = append(errs, fmt.Errorf("the frozen policy defines no command %q", name))
			continue
		}
		if err := checkRecordable(cmd.Argv); err != nil {
			errs = append(errs, fmt.Errorf("the command %q cannot be run: %w", name, err))
			continue
		}
		out = append(out, namedCommand{name: name, argv: slices.Clone(cmd.Argv)})
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}

// checkRecordable checks that an argument vector can be recorded in the evidence
// of a run.
func checkRecordable(argv []string) error {
	if len(argv) > maxCommandArgv {
		return fmt.Errorf("its argument vector has %d elements, and the evidence holds %d", len(argv), maxCommandArgv)
	}
	for i, arg := range argv {
		switch {
		case !utf8.ValidString(arg):
			return fmt.Errorf("element %d of its argument vector is not valid UTF-8", i)
		case strings.IndexByte(arg, 0) >= 0:
			return fmt.Errorf("element %d of its argument vector holds a NUL byte", i)
		}
	}
	return nil
}

// checkLogs are the two logs of one run of a command, created by the control
// loop and filled by the job, which closes them when the command has ended.
type checkLogs struct {
	// dir is the Run-relative directory of the run: the logs and the evidence
	// record lie in it.
	dir            string
	stdout, stderr *storage.LogFile
}

// close closes both logs and returns what they hold. It is idempotent.
func (c checkLogs) close() (stdout, stderr storage.LogStats) {
	_ = c.stdout.Close()
	_ = c.stderr.Close()
	return c.stdout.Stats(), c.stderr.Stats()
}

// createLog creates one log through the store, after the test hook, if any, has
// been asked.
func (l *loop) createLog(rel string) (*storage.LogFile, error) {
	if hook := l.eng.createLogErr; hook != nil {
		if err := hook(rel); err != nil {
			return nil, fmt.Errorf("create %s: %w", rel, err)
		}
	}
	return l.store.CreateLog(rel, l.eng.maxLog)
}

// createCheckLogs creates the logs of one round of commands at one run number.
// dirs has one function for each run to make; it returns the Run-relative
// directory of the run, given the run number, for example
// domain.SetupDir(domain.IntegrationWorktree, run, name). The run number is the
// smallest from 1 to 9999 for which the first stdout.log can be created: logs are
// created exclusively and never replaced, so a run that was cut short, or an
// earlier round, leaves its number taken, and the new round gets the next one. A
// storage error that matches fs.ErrExist moves to the next number; any other
// error is returned. The rest of the logs of the round are then created at that
// number, so every directory of the round shares it.
//
// It returns the logs in the order of dirs. With no directory it creates nothing
// and returns run number 1. When a log cannot be created, the logs that were
// created are closed, and the error is returned: the caller stops the Run handle,
// like createLogs.
func (l *loop) createCheckLogs(dirs []func(run int) string) (int, []checkLogs, error) {
	return l.createRoundLogs(dirs, nil)
}

// createRoundLogs is createCheckLogs for a round that writes more than logs. taken, when
// it is not nil, says whether the run number is taken by something else that the round
// writes (the scope report of a verification), and a number for which it reports true is
// skipped, so that the number is free for every file of the round, also when the round
// has no log at all (no mandatory check): then it returns the smallest number that is
// not taken, with no log. An error of taken is returned, and creates nothing.
func (l *loop) createRoundLogs(dirs []func(run int) string, taken func(run int) (bool, error)) (int, []checkLogs, error) {
	for run := 1; run <= maxCheckRun; run++ {
		if taken != nil {
			used, err := taken(run)
			if err != nil {
				return 0, nil, err
			}
			if used {
				continue
			}
		}
		if len(dirs) == 0 {
			return run, nil, nil
		}
		logs := make([]checkLogs, 0, len(dirs))
		var created []*storage.LogFile
		fail := func(err error) (int, []checkLogs, error) {
			for _, f := range created {
				_ = f.Close()
			}
			return 0, nil, err
		}
		for i, dirOf := range dirs {
			dir := dirOf(run)
			stdout, err := l.createLog(domain.CheckLogPath(dir, domain.LogStdout))
			if i == 0 && errors.Is(err, fs.ErrExist) {
				break // the number is taken: try the next one
			}
			if err != nil {
				return fail(err)
			}
			created = append(created, stdout)
			stderr, err := l.createLog(domain.CheckLogPath(dir, domain.LogStderr))
			if err != nil {
				return fail(err)
			}
			created = append(created, stderr)
			logs = append(logs, checkLogs{dir: dir, stdout: stdout, stderr: stderr})
		}
		if len(logs) == len(dirs) {
			return run, logs, nil
		}
	}
	return 0, nil, fmt.Errorf("every run number from 1 to %d is taken", maxCheckRun)
}

// checkSpec builds the verification.Spec of one command: the argument vector of
// the command, the worktree as its directory, the environment of the engine's
// command lane (Options.CommandEnv, which verification filters), the Turn timeout
// and the grace period of the frozen policy (decision OQ7a), the clock of the
// engine, and the two log writers as the sinks. deadline is the channel that ends
// the command when the Phase or Run limit is reached; nil means that no limit
// applies, as for the preparation of the Run.
func (l *loop) checkSpec(tl config.TimeLimits, cmd namedCommand, workspace string, logs checkLogs, deadline <-chan time.Time) verification.Spec {
	return verification.Spec{
		Argv:     slices.Clone(cmd.argv),
		Dir:      workspace,
		Env:      slices.Clone(l.eng.commandEnv),
		Timeout:  tl.Turn,
		Deadline: deadline,
		Grace:    tl.Grace,
		Stdout:   logs.stdout,
		Stderr:   logs.stderr,
		Clock:    clockAdapter{now: l.eng.clock, after: l.eng.after},
	}
}

// commandRun is one run of a named command as the job reports it: the command,
// where its logs are, the timeout that applied, how it ended and what the logs
// hold. It has everything that the evidence record needs.
type commandRun struct {
	name           string
	argv           []string
	dir            string
	timeout        time.Duration
	result         verification.Result
	stdout, stderr storage.LogStats
}

// evidenceInput is what evidenceFile needs besides the run.
type evidenceInput struct {
	kind      artifact.CheckKind
	workspace string
	target    artifact.CheckTarget
	run       commandRun
	// cutBy is the limit that cut the command; it matters for the outcome cut only.
	cutBy artifact.CancelCause
}

// evidenceFile builds the evidence record of one run of a command (R-VER-03),
// validates it and encodes it canonically at domain.CheckEvidencePath of the
// directory of the run. The outcome is the string of the verification outcome.
// The exit code is recorded when the command had one, the signal when a signal
// ended it, the times when the command started, and cutBy only for the outcome
// cut. An error means that the record does not validate, which the caller turns
// into a Run that cannot continue: a run that cannot be recorded is never
// dropped silently.
func evidenceFile(in evidenceInput) (newFile, error) {
	r := in.run.result
	ev := artifact.CheckEvidence{
		SchemaVersion: artifact.CheckEvidenceSchemaVersion,
		Kind:          in.kind,
		Command:       in.run.name,
		Argv:          slices.Clone(in.run.argv),
		Workspace:     in.workspace,
		Target:        in.target,
		Timeout:       in.run.timeout.String(),
		Outcome:       artifact.CheckOutcome(r.Outcome),
		Signal:        r.Signal,
		Detail:        r.Detail,
		Logs: artifact.CheckLogs{
			Stdout: logRecordOf(in.run.dir, domain.LogStdout, in.run.stdout),
			Stderr: logRecordOf(in.run.dir, domain.LogStderr, in.run.stderr),
		},
	}
	if r.ExitCode >= 0 {
		code := r.ExitCode
		ev.ExitCode = &code
	}
	if !r.StartedAt.IsZero() {
		ev.StartedAt = r.StartedAt.UTC().Round(0)
	}
	if !r.EndedAt.IsZero() {
		ev.EndedAt = r.EndedAt.UTC().Round(0)
	}
	if r.Outcome == verification.OutcomeCut {
		ev.CutBy = string(in.cutBy)
	}
	if err := ev.Validate(); err != nil {
		return newFile{}, fmt.Errorf("the evidence of the command %q does not validate: %w", in.run.name, err)
	}
	data, err := strictjson.EncodeIndent(ev)
	if err != nil {
		return newFile{}, fmt.Errorf("encode the evidence of the command %q: %w", in.run.name, err)
	}
	return newFile{Path: domain.CheckEvidencePath(in.run.dir), Data: data}, nil
}

// logRecordOf describes one log of a run of a command in its evidence record.
func logRecordOf(dir string, name domain.LogName, s storage.LogStats) artifact.LogRecord {
	return artifact.LogRecord{Path: domain.CheckLogPath(dir, name), Bytes: s.Bytes, Dropped: s.Dropped}
}

// describeRun says in a few words how a run of a command ended, for the detail of
// a suspension.
func describeRun(r commandRun) string {
	res := r.result
	switch res.Outcome {
	case verification.OutcomeExited:
		return fmt.Sprintf("exited with code %d", res.ExitCode)
	case verification.OutcomeSignaled:
		return "was ended by " + res.Signal
	case verification.OutcomeTimedOut:
		return "timed out after " + r.timeout.String()
	case verification.OutcomeCut:
		return "was cut by a time limit"
	case verification.OutcomeCancelled:
		return "was cancelled"
	case verification.OutcomeNotStarted:
		return "was not started: " + res.Detail
	}
	return "ended as " + string(res.Outcome)
}
