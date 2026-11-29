// Package verification runs one trusted named command in a worktree: a
// workspace.setup command or a check (SPEC §9, §13; R-VER-02, R-VER-03, R-WS-03).
//
// The command is an argument array that comes from the trusted configuration
// (or from a Plan that names checks defined there): it is never a shell string,
// and nothing here hands it to a shell, so no text that a model wrote is ever
// executed (R-VER-02). Run starts it through internal/runtime/process, in the
// directory that the caller names, with the environment that the caller names
// minus the variables that tell Git which repository to use, and bounds it by a
// command timeout, by an optional deadline (the Phase or Run time limit) and by
// the caller's context. The result says how the command ended, in the terms of
// the evidence that the engine records (R-VER-03); the engine builds the
// evidence and the log files from it.
//
// In M1b the engine is the only caller. It runs the workspace.setup commands of
// every new worktree, the required checks on the base commit (the baseline), on each
// candidate and on the final integration commit, and the checks that a plan names in
// verificationRefs, one command at a time on its command lane. It gives each command
// the Turn timeout and the grace period of the frozen policy, and for a candidate
// check or a final check the deadline that the Phase or Run time limit leaves. A
// command that did not pass, whatever the reason (an exit code other than 0, a
// signal, a timeout, a cut, a cancellation, or a command that never started), is a
// failed command: Result.Passed is the only test of success (SPEC §9; R-VER-01).
//
// This is not security isolation. The command is trusted: it runs with Bellona's
// own privileges, and a worktree is a place to work in, not a sandbox (SPEC §13).
package verification

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/runtime/process"
)

// Clock is the source of time for the timestamps, the timeout and the grace
// periods of the staged stop. Tests inject a fake one.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Outcome says how a run of a command ended. The values are the strings of
// artifact.CheckOutcome, so that the engine converts one into the other
// directly; this package does not import internal/artifact.
type Outcome string

// The outcomes of Run. Only OutcomeExited with the exit code 0 is a success.
const (
	// OutcomeExited: the command ended by itself with an exit code.
	OutcomeExited Outcome = "exited"
	// OutcomeSignaled: a signal that Bellona did not send ended the command.
	OutcomeSignaled Outcome = "signaled"
	// OutcomeTimedOut: Spec.Timeout elapsed first and the command was stopped.
	OutcomeTimedOut Outcome = "timed_out"
	// OutcomeCut: Spec.Deadline fired first and the command was stopped.
	OutcomeCut Outcome = "cut"
	// OutcomeCancelled: the context ended first and the command was stopped.
	OutcomeCancelled Outcome = "cancelled"
	// OutcomeNotStarted: the command was not started, because the Spec is invalid,
	// the context was done or the deadline had been reached before the start, or
	// the system could not start it.
	OutcomeNotStarted Outcome = "not_started"
)

// Spec describes one run of a command. Every member except Stdout, Stderr and
// Clock is required.
type Spec struct {
	// Argv is the argument vector, never a shell string: Argv[0] is the executable
	// and the other elements are its arguments, passed as they are. An executable
	// without a slash is looked up on the PATH of Bellona's own process, not of
	// Env; one with a relative path is evaluated relative to Dir.
	Argv []string
	// Dir is the working directory of the command: an absolute path, the worktree
	// that the command works on.
	Dir string
	// Env is the whole environment of the command as NAME=value entries. It is
	// never inherited: nil gives the command an empty environment. Run removes the
	// variables of FilterEnv from it.
	Env []string
	// Timeout is the longest that the command may run; it must be positive. It
	// counts from the start of the command on Clock.
	Timeout time.Duration
	// Deadline, when it is not nil, ends the command when a value arrives or the
	// channel is closed: the Phase or Run time limit, as a channel on the same
	// clock. A value that is available when Run begins means that the limit has
	// been reached: the command is not started. A value that arrives is consumed by
	// the Run that sees it, so a deadline cannot be shared by two commands through
	// one channel that carries a single value; a closed channel can.
	Deadline <-chan time.Time
	// Grace is how long each stage of a stop waits for the command to end, and how
	// long Run waits for output that a descendant outside the process group keeps
	// open; it must be positive. A stop sends SIGINT to the command, SIGTERM to
	// its process group after Grace and SIGKILL to the group after another Grace.
	Grace time.Duration
	// Stdout and Stderr receive the output of the command, each from a goroutine
	// of the supervisor; nil discards. They are never written to once Run has
	// returned: Run waits for the output to end, or for Grace when a descendant
	// outside the process group keeps it open (PipesHeldOpen), and the output that
	// such a descendant writes later is lost. See process.Spec for what a sink must
	// do.
	Stdout, Stderr io.Writer
	// Clock times the command; nil means the real clock.
	Clock Clock
}

// maxDetailBytes bounds Result.Detail.
const maxDetailBytes = 1024

// validate checks a Spec before anything starts.
func (s Spec) validate() error {
	switch {
	case len(s.Argv) == 0:
		return errors.New("the argument vector is empty")
	case s.Argv[0] == "":
		return errors.New("the executable (the first element of the argument vector) is empty")
	case s.Dir == "":
		return errors.New("the working directory is empty")
	case !filepath.IsAbs(s.Dir):
		return fmt.Errorf("the working directory %q is not an absolute path", s.Dir)
	case s.Timeout <= 0:
		return fmt.Errorf("the timeout must be positive, got %s", s.Timeout)
	case s.Grace <= 0:
		return fmt.Errorf("the grace period must be positive, got %s", s.Grace)
	}
	for i, arg := range s.Argv {
		if strings.IndexByte(arg, 0) >= 0 {
			return fmt.Errorf("element %d of the argument vector holds a NUL byte", i)
		}
	}
	return nil
}

// Result is how a run of a command ended.
type Result struct {
	Outcome Outcome
	// ExitCode is the exit status of a command that exited, also when it exited
	// while it was being stopped (an outcome other than OutcomeExited). It is -1
	// when a signal ended the command and when the command was not started; the
	// engine then records no exit code.
	ExitCode int
	// Signal is the name of the signal that ended the command, such as SIGKILL, or
	// empty when the command exited. It is set for OutcomeSignaled and also when a
	// signal of a stop ended the command. The runner names the signals that it
	// knows (signalNames) and numbers the others ("signal 10").
	Signal string
	// StartedAt and EndedAt are the times on Spec.Clock at which the command
	// started and at which it had been reaped. Both are zero for OutcomeNotStarted
	// and set for every other outcome, and EndedAt is not before StartedAt.
	StartedAt, EndedAt time.Time
	// Detail is a short note: always for OutcomeNotStarted (why the command was
	// not started: an invalid Spec, a context that was done or a deadline that had
	// been reached before the start, or a start that failed), and when
	// PipesHeldOpen is set. It is at most 1 KiB of valid UTF-8.
	Detail string
	// PipesHeldOpen reports that a process outside the process group of the
	// command kept its output open for the whole grace period after the command
	// ended, so that output written later is not in the sinks.
	PipesHeldOpen bool
}

// Passed reports whether the command succeeded: it ended by itself with exit
// code 0. A timeout, a cut, a cancellation, a signal, a command that did not
// start, and a command that exited 0 while it was being stopped all fail
// (SPEC §9: never treat a failed or unexecuted mandatory check as a success).
func (r Result) Passed() bool { return r.Outcome == OutcomeExited && r.ExitCode == 0 }

// notStarted is the result of a command that was not started.
func notStarted(detail string) Result {
	return Result{Outcome: OutcomeNotStarted, ExitCode: -1, Detail: limitText(detail, maxDetailBytes)}
}

// Run runs the command of s and returns when it has ended and been reaped, and
// its output has been delivered to the sinks.
//
// Nothing is started when a stop is already due: a context that is done, or a
// Deadline that has a value available or is closed, gives OutcomeNotStarted with
// a Detail that names the cause, and no times. A passing Result therefore means
// that the command ran to completion, and that no stop was due when it started.
// A value that Run takes from Deadline for this check is consumed. A stop that
// becomes due after the start is handled as below. The check and the start are
// not atomic, so a stop can become due between them; it then stops the command
// at once, and a command that ends before the first signal is sent is still
// exited or signaled.
//
// A command that ends by itself gives OutcomeExited or OutcomeSignaled. The
// first of the context (OutcomeCancelled), the deadline (OutcomeCut) and the
// timeout (OutcomeTimedOut) to end stops the command in stages, and that cause
// is the outcome. When several are ready at the moment Run looks, the order is
// cancelled, cut, timed out, so that the outcome does not depend on a random
// choice. A cause that comes after the command ended by itself has no effect: it
// counts only when the stop sent a signal. A command that exits 0 on the signal
// of a stop is still stopped, and does not pass.
func Run(ctx context.Context, s Spec) Result {
	if err := s.validate(); err != nil {
		return notStarted("invalid spec: " + err.Error())
	}
	if detail := dueBeforeStart(ctx, s.Deadline); detail != "" {
		return notStarted(detail)
	}
	var clock Clock = realClock{}
	if s.Clock != nil {
		clock = s.Clock
	}
	proc, err := process.Start(process.Spec{
		Path:      s.Argv[0],
		Args:      s.Argv[1:],
		Dir:       s.Dir,
		Env:       FilterEnv(s.Env),
		Stdout:    s.Stdout,
		Stderr:    s.Stderr,
		Interrupt: syscall.SIGINT,
		Grace:     s.Grace,
		Clock:     clock,
	})
	if err != nil {
		return notStarted(startDetail(err))
	}
	startedAt := clock.Now()
	timeout := clock.After(s.Timeout)

	var cause Outcome // empty: the command ended by itself
	select {
	case <-proc.Done():
	case <-ctx.Done():
		cause = stopCause(ctx, s.Deadline, timeout, OutcomeCancelled)
	case <-s.Deadline:
		cause = stopCause(ctx, s.Deadline, timeout, OutcomeCut)
	case <-timeout:
		cause = stopCause(ctx, s.Deadline, timeout, OutcomeTimedOut)
	}
	if cause != "" {
		proc.Stop()
	}
	exit := proc.Wait() // blocks until the leader has been reaped and the output is delivered
	endedAt := clock.Now()
	if endedAt.Before(startedAt) {
		endedAt = startedAt
	}

	r := Result{
		Outcome:       outcomeOf(cause, exit),
		ExitCode:      exit.Code,
		StartedAt:     startedAt,
		EndedAt:       endedAt,
		PipesHeldOpen: exit.PipesHeldOpen,
	}
	var notes []string
	switch {
	case exit.Signal != 0:
		r.Signal = signalName(exit.Signal)
	case exit.Code < 0:
		// The supervisor could not read the exit status. Nothing about the command
		// is known, so it cannot have passed.
		r.Signal = "unknown"
		notes = append(notes, "the exit status of the command could not be read")
	}
	if exit.PipesHeldOpen {
		notes = append(notes, "a process outside the process group kept the output open, so output written after the command ended is missing")
	}
	r.Detail = limitText(strings.Join(notes, "; "), maxDetailBytes)
	return r
}

// dueBeforeStart says why the command must not be started because a stop is
// already due, or returns "" when none is. The context comes first, as in
// stopCause. For a context that was cancelled with a cause, the cause is named
// too. A value that is available from the deadline is consumed.
func dueBeforeStart(ctx context.Context, deadline <-chan time.Time) string {
	if err := ctx.Err(); err != nil {
		detail := "the context ended before the command started: " + err.Error()
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, err) {
			detail += " (" + cause.Error() + ")"
		}
		return detail
	}
	if ready(deadline) {
		return "the deadline was reached before the command started"
	}
	return ""
}

// stopCause names the cause of a stop. The select that noticed the first cause
// picks at random among the causes that are ready, so the others are looked at
// again: the context wins over the deadline, and the deadline over the timeout,
// which is the cause that says the most about who ended the command.
func stopCause(ctx context.Context, deadline, timeout <-chan time.Time, noticed Outcome) Outcome {
	switch {
	case noticed == OutcomeCancelled || ctx.Err() != nil:
		return OutcomeCancelled
	case noticed == OutcomeCut || ready(deadline):
		return OutcomeCut
	}
	return OutcomeTimedOut
}

// ready reports whether a value can be received from ch at once. A nil channel
// is never ready. A value that is received is consumed, which is only done for
// a channel that has already fired.
func ready(ch <-chan time.Time) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// outcomeOf classifies the end of the command. A stop cause counts only when the
// supervisor sent a signal of a stop: a command that ended by itself before the
// stop began gets no signal and so no stage (the cleanup of what remained of the
// process group is not a stage of a stop), and it ended on its own.
func outcomeOf(cause Outcome, exit process.Exit) Outcome {
	if cause != "" && stopped(exit.Stages) {
		return cause
	}
	if exit.Signal != 0 || exit.Code < 0 {
		return OutcomeSignaled
	}
	return OutcomeExited
}

// stopped reports whether any stage belongs to a stop.
func stopped(stages []process.Stage) bool {
	for _, s := range stages {
		if s.Action != process.ActionCleanup {
			return true
		}
	}
	return false
}

// startDetail describes why a command could not be started, without the
// prefixes that the supervisor adds.
func startDetail(err error) string {
	msg := err.Error()
	if inner := errors.Unwrap(err); inner != nil {
		msg = inner.Error()
	}
	return "the command could not be started: " + msg
}

// signalNames are the signals that Run names; any other is numbered.
var signalNames = map[syscall.Signal]string{
	syscall.SIGINT:  "SIGINT",
	syscall.SIGTERM: "SIGTERM",
	syscall.SIGKILL: "SIGKILL",
	syscall.SIGHUP:  "SIGHUP",
	syscall.SIGQUIT: "SIGQUIT",
	syscall.SIGABRT: "SIGABRT",
	syscall.SIGSEGV: "SIGSEGV",
	syscall.SIGPIPE: "SIGPIPE",
}

// signalName is the name of a signal for the evidence.
func signalName(sig syscall.Signal) string {
	if name, ok := signalNames[sig]; ok {
		return name
	}
	return "signal " + strconv.Itoa(int(sig))
}

// gitLocationVars are the variables with which Git is told which repository,
// working tree, index or object store to use. A command that runs in a worktree
// must find its repository through the worktree, so none of them reaches it.
var gitLocationVars = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_PREFIX",
}

// FilterEnv returns env without the variables that tell Git where its repository
// is: GIT_DIR, GIT_WORK_TREE, GIT_INDEX_FILE, GIT_OBJECT_DIRECTORY,
// GIT_ALTERNATE_OBJECT_DIRECTORIES, GIT_COMMON_DIR, GIT_NAMESPACE and GIT_PREFIX.
// The name is matched exactly, up to the first "="; every other entry stays as it
// is and in its order, the other GIT_ variables among them. The result is a new
// slice, never nil, and env is not changed.
func FilterEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if !isGitLocationVar(name) {
			out = append(out, entry)
		}
	}
	return out
}

func isGitLocationVar(name string) bool {
	for _, v := range gitLocationVars {
		if name == v {
			return true
		}
	}
	return false
}

// limitText makes s valid UTF-8 and cuts it to at most limit bytes, at a
// character boundary.
func limitText(s string, limit int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= limit {
		return s
	}
	n := limit
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
