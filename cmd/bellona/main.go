// Command bellona is the command-line entry point of Bellona (SPEC §15, R-CLI-01).
// M1b makes it the foreground CLI with text output: run executes a hand-written
// plan in the current repository, status, inspect and logs read a Run without
// taking its lock, resume continues a suspended Run, cancel delivers a
// cancellation from another process (R-CLI-08), and version prints the
// versions that a Run manifest records. The commands that belong to later
// milestones (init, approve, questions, answer, resume --amend) do not exist
// yet.
//
// This package is the only place that does terminal I/O (R-CLI-04). Every
// dependency on the outside world arrives in a deps value, which main fills
// with the real streams, environment, working directory, executable search and
// signals: the core packages under internal/ take writers and never read the
// process environment, and the tests run a command with a deps of their own, so
// that no test reaches the real home directory, state, Git configuration or
// Claude Code CLI.
//
// The exit status is 0 for success and for a Run that is Completed, 1 for an
// error, 2 for a usage error, 3 for a Run that is suspended (Blocked or
// RecoveryRequired, with the reason and the detail on standard output) and 4 for
// a Run that is Cancelled.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/fsm"
	"github.com/shutx-net/bellona/internal/version"
)

// The exit statuses of the commands.
const (
	exitOK        = 0
	exitError     = 1
	exitUsage     = 2
	exitSuspended = 3
	exitCancelled = 4
)

const usageText = `usage: bellona <command> [arguments]

commands:
  run --plan <file> [flags] <request>   execute a hand-written plan in the repository
  status <run-id>                       the state, the suspension and the Phases of a Run
  inspect <run-id> [--git <path>]       also the Attempts, candidates, evidence and worktrees
  logs <run-id> [<path>]                list the logs of a Run, or print one of them
  resume <run-id> [flags]               continue a Blocked Run
  cancel <run-id>                       cancel a Run, also one that another process executes
  version                               print the engine and contract versions

flags of run:
  --plan <file>            the hand-written plan (JSON); the Planner that writes one arrives in M2
  --repo <dir>             a directory inside the repository (default: the working directory)
  --strategy <s>           the execution strategy (this milestone has phased)
  --max-concurrency <n>    the number of Phases that run at the same time
  --review <mode>          verification.independentReview (this milestone has none)
  --plan-approval=<bool>   execution.requirePlanApproval (this milestone has false)
  --trust-project          apply <repository>/bellona.json, which can define commands that run
  --claude <path>          the Claude Code executable (default: claude on PATH)
  --git <path>             the Git executable (default: git on PATH)

flags of resume:
  --claude <path>, --git <path>   as for run; resume never reads the plan file again
`

// deps is everything that a command takes from outside the process. main fills
// it with the real values and the tests with their own.
type deps struct {
	stdout, stderr io.Writer
	// getenv looks up one environment variable. The state root and the
	// configuration directory come from it.
	getenv func(string) string
	// environ lists the environment as NAME=value entries. It is the environment
	// that Git, the setup commands, the checks and the lookup of the agent host
	// start from.
	environ func() []string
	// getwd returns the working directory, against which the relative paths of
	// the flags are resolved.
	getwd func() (string, error)
	// lookPath finds an executable by its bare name (exec.LookPath in main). It
	// is asked for claude and git, and never for anything else.
	lookPath func(file string) (string, error)
	// notify starts the delivery of the interrupt and termination signals and
	// returns the channel that receives them and the function that stops the
	// delivery. Only run and resume call it, so that a read command still ends
	// on Ctrl-C.
	notify func() (signals <-chan os.Signal, stop func())
}

func main() {
	os.Exit(run(os.Args[1:], deps{
		stdout:   os.Stdout,
		stderr:   os.Stderr,
		getenv:   os.Getenv,
		environ:  os.Environ,
		getwd:    os.Getwd,
		lookPath: exec.LookPath,
		notify: func() (<-chan os.Signal, func()) {
			ch := make(chan os.Signal, 1)
			signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
			return ch, func() { signal.Stop(ch) }
		},
	}))
}

// run executes the command line args (without the program name) and returns the
// exit status.
func run(args []string, d deps) int {
	// The engine logs from its own goroutines to the same stream as the messages
	// of the command, so every write to standard error is serialized.
	d.stderr = &lockedWriter{w: d.stderr}
	if len(args) == 0 {
		return usageError(d, "")
	}
	rest := args[1:]
	switch args[0] {
	case "version":
		return cmdVersion(rest, d)
	case "run":
		return cmdRun(rest, d)
	case "resume":
		return cmdResume(rest, d)
	case "status":
		return cmdStatus(rest, d)
	case "inspect":
		return cmdInspect(rest, d)
	case "logs":
		return cmdLogs(rest, d)
	case "cancel":
		return cmdCancel(rest, d)
	case "help", "-h", "-help", "--help":
		if _, err := io.WriteString(d.stdout, usageText); err != nil {
			return fail(d, err)
		}
		return exitOK
	}
	return usageError(d, fmt.Sprintf("unknown command %q", args[0]))
}

// cmdVersion prints the versions that a Run manifest records.
func cmdVersion(args []string, d deps) int {
	if len(args) != 0 {
		return usageError(d, "version takes no argument")
	}
	_, err := fmt.Fprintf(d.stdout, "bellona %s\nworkflow %s %d\nevent schema %d\n",
		version.Engine, fsm.WorkflowID, fsm.WorkflowVersion, domain.EventSchemaVersion)
	if err != nil {
		return fail(d, err)
	}
	return exitOK
}

// usageError prints what was wrong, when anything was, and the usage to standard
// error, and returns the usage status.
func usageError(d deps, problem string) int {
	if problem != "" {
		note(d, "%s", problem)
	}
	fmt.Fprint(d.stderr, usageText) //nolint:errcheck // nothing more can be done when writing to stderr fails; the exit status reports the usage error
	return exitUsage
}

// note writes one line to standard error, prefixed with the program name. A write
// that fails cannot be reported anywhere else, so its error is dropped here, once,
// for every message of the command; the exit status carries the outcome.
func note(d deps, format string, args ...any) {
	fmt.Fprintf(d.stderr, "bellona: "+format+"\n", args...) //nolint:errcheck // nothing more can be done when writing to stderr fails; the exit status reports the outcome
}

// fail prints the error to standard error and returns the error status.
func fail(d deps, err error) int {
	note(d, "%v", err)
	return exitError
}

// failf is fail for a message that is not an error value yet.
func failf(d deps, format string, args ...any) int {
	return fail(d, fmt.Errorf(format, args...))
}

// lockedWriter serializes the writes to one stream.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// printer writes lines and remembers the first error, so that a command that
// prints many lines checks the stream once, at the end.
type printer struct {
	w   io.Writer
	err error
}

// f writes one formatted piece of output; the format ends the line.
func (p *printer) f(format string, args ...any) {
	if p.err == nil {
		_, p.err = fmt.Fprintf(p.w, format, args...)
	}
}

// kv writes a "key: value" line. A value of several lines continues on lines
// that start with two spaces, so that every fact still begins at the start of a
// line.
func (p *printer) kv(key, value string) {
	lines := strings.Split(strings.TrimRight(value, "\n"), "\n")
	p.f("%s: %s\n", key, lines[0])
	for _, l := range lines[1:] {
		p.f("  %s\n", l)
	}
}

// parseFlags parses args with fs and returns the arguments that are not flags,
// in order. Flags may come after a positional argument (bellona resume <run-id>
// --claude <path>), which the flag package alone does not allow; an argument "--"
// ends the flags, and everything after it is positional.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		consumed := len(args) - len(rest)
		if consumed > 0 && args[consumed-1] == "--" {
			return append(positional, rest...), nil
		}
		if len(rest) == 0 {
			return positional, nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

// newFlagSet returns a flag set that reports a parse error on standard error and
// leaves the decision to the caller, which returns the usage status.
func newFlagSet(name string, d deps) *flag.FlagSet {
	fs := flag.NewFlagSet("bellona "+name, flag.ContinueOnError)
	fs.SetOutput(d.stderr)
	return fs
}

// parsed is the outcome of parseFlags for a command: either the positional
// arguments, or the status that the command must return at once (done is true):
// 0 for a request for help, and the usage status for a flag that does not parse,
// which the flag set has already reported on standard error.
func parsed(fs *flag.FlagSet, args []string) (positional []string, status int, done bool) {
	positional, err := parseFlags(fs, args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return nil, exitOK, true
	case err != nil:
		return nil, exitUsage, true
	}
	return positional, 0, false
}
