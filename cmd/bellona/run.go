package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/engine"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/claudecode"
	"github.com/shutx-net/bellona/internal/runtime/planfile"
)

// maxFileBytes bounds the plan file and each configuration file. The engine
// bounds a plan again (the output contract of the Planner), so this only keeps
// the command from reading a file of any size into memory.
const maxFileBytes = 4 << 20

// projectConfigName is the project configuration file, at the top level of the
// repository. It is applied only with --trust-project (SPEC §14, decision OQ4).
const projectConfigName = "bellona.json"

// runOptions are the flags of run.
type runOptions struct {
	plan           string
	repo           string
	strategy       string
	maxConcurrency int
	review         string
	planApproval   bool
	trustProject   bool
	claude         string
	git            string
}

// visited returns the names of the flags that the command line set. A flag that
// it did not set must not reach the CLI configuration layer: an explicit CLI
// value always wins over the user and project files (SPEC §14), so a default
// would override them.
func visited(flags *flag.FlagSet) map[string]bool {
	set := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

// cmdRun is bellona run: it creates a Run for the request in the repository,
// with the hand-written plan as the Planner's output, executes it in the
// foreground and prints the summary.
func cmdRun(args []string, d deps) int {
	flags := newFlagSet("run", d)
	var o runOptions
	flags.StringVar(&o.plan, "plan", "", "the hand-written plan (JSON file)")
	flags.StringVar(&o.repo, "repo", "", "a directory inside the repository (default: the working directory)")
	flags.StringVar(&o.strategy, "strategy", "", "the execution strategy")
	flags.IntVar(&o.maxConcurrency, "max-concurrency", 0, "the number of Phases that run at the same time")
	flags.StringVar(&o.review, "review", "", "verification.independentReview")
	flags.BoolVar(&o.planApproval, "plan-approval", true, "execution.requirePlanApproval")
	flags.BoolVar(&o.trustProject, "trust-project", false, "apply the project configuration file of the repository")
	flags.StringVar(&o.claude, "claude", "", "the Claude Code executable (default: claude on PATH)")
	flags.StringVar(&o.git, "git", "", "the Git executable (default: git on PATH)")
	positional, status, done := parsed(flags, args)
	if done {
		return status
	}
	set := visited(flags)
	switch {
	case o.plan == "":
		return usageError(d, "run needs --plan <file>: in this milestone the plan is written by hand, and the Planner that writes one arrives in M2")
	case len(positional) != 1:
		return usageError(d, "run needs exactly one argument, the request; quote it when it has several words")
	case strings.TrimSpace(positional[0]) == "":
		return usageError(d, "the request is empty")
	}
	for _, name := range []string{"plan", "repo", "strategy", "review", "claude", "git"} {
		if set[name] && flags.Lookup(name).Value.String() == "" {
			return usageError(d, "--"+name+" needs a value")
		}
	}
	cli := cliLayer(o, set)
	if err := cli.Validate(); err != nil {
		return usageError(d, fmt.Sprintf("a command-line setting is not valid: %v", err))
	}
	wd, err := d.getwd()
	if err != nil {
		return failf(d, "the working directory: %w", err)
	}
	repoDir := resolvePath(wd, o.repo)
	top, err := repositoryTop(repoDir)
	if err != nil {
		return fail(d, err)
	}
	planBytes, err := readFile(resolvePath(wd, o.plan), maxFileBytes)
	if err != nil {
		return failf(d, "the plan: %w", err)
	}
	cfg, err := resolveConfig(d, top, cli, o.trustProject)
	if err != nil {
		return fail(d, err)
	}
	env := d.environ()
	claude, git, err := executables(d, wd, o.claude, o.git)
	if err != nil {
		return fail(d, err)
	}
	eng, err := newEngine(d, env, claude, git)
	if err != nil {
		return fail(d, err)
	}
	ctx := context.Background()
	run, err := eng.Create(ctx, engine.CreateParams{
		Request: positional[0], Config: cfg, Repository: repoDir, Plan: planBytes,
	})
	if err != nil {
		fail(d, err)
		if hint := notAvailableHint(err, cfg); hint != "" {
			note(d, "hint: %s", hint)
		}
		return exitError
	}
	note(d, "created run %s", run.ID())
	// The project configuration was read from the top level that the command
	// found by itself. The Run records the top level that Git reports; when the
	// two differ, a bellona.json may have been missed, and the Run must not
	// execute under a configuration that the user did not mean.
	if err := checkTopLevel(ctx, eng, run.ID(), top); err != nil {
		return report(d, eng, run.ID(), err, run.Close(ctx))
	}
	runErr, closeErr := drive(d, run, false)
	return report(d, eng, run.ID(), runErr, closeErr)
}

// cmdResume is bellona resume: it opens the Run, which takes its lock, commits
// RunResumed for a Blocked Run, executes it and prints the same summary as run.
// It never reads the plan file again: the engine serves the Planner from the
// copy that the Run froze.
func cmdResume(args []string, d deps) int {
	flags := newFlagSet("resume", d)
	var o runOptions
	flags.StringVar(&o.claude, "claude", "", "the Claude Code executable (default: claude on PATH)")
	flags.StringVar(&o.git, "git", "", "the Git executable (default: git on PATH)")
	positional, status, done := parsed(flags, args)
	if done {
		return status
	}
	set := visited(flags)
	if len(positional) != 1 {
		return usageError(d, "resume needs exactly one argument, the run ID")
	}
	id := domain.RunID(positional[0])
	if err := id.Validate(); err != nil {
		return usageError(d, fmt.Sprintf("%q is not a run ID: %v", positional[0], err))
	}
	for _, name := range []string{"claude", "git"} {
		if set[name] && flags.Lookup(name).Value.String() == "" {
			return usageError(d, "--"+name+" needs a value")
		}
	}
	wd, err := d.getwd()
	if err != nil {
		return failf(d, "the working directory: %w", err)
	}
	env := d.environ()
	claude, git, err := executables(d, wd, o.claude, o.git)
	if err != nil {
		return fail(d, err)
	}
	eng, err := newEngine(d, env, claude, git)
	if err != nil {
		return fail(d, err)
	}
	ctx := context.Background()
	run, rep, err := eng.Open(ctx, id, engine.OpenParams{})
	if err != nil {
		return failf(d, "open run %s: %w", id, err)
	}
	if t := rep.RecoveredTail; t != nil {
		note(d, "the journal of run %s ended with an incomplete record (%d bytes at offset %d), which was cut off; its bytes are kept under logs/ in the Run directory, as %s, and bellona logs does not list them (it lists the Turn and command logs only)",
			id, t.Length, t.Offset, t.PreservedAs)
	}
	if rep.SnapshotRebuilt {
		note(d, "state.json was %s and was written again from the journal", rep.SnapshotIssue)
	}
	if len(rep.UncertainAttempts) > 0 {
		note(d, "Attempts with an uncertain outcome: %v; they are never run again", rep.UncertainAttempts)
	}
	runErr, closeErr := drive(d, run, true)
	return report(d, eng, id, runErr, closeErr)
}

// runner is the part of engine.Run that drive uses. A test puts a Run behind it
// that ends Execute with an error while an Attempt still runs, which the real Run
// does not do on request.
type runner interface {
	Resume(ctx context.Context) error
	Execute(ctx context.Context) (projection.State, error)
	Cancel(ctx context.Context) error
	Close(ctx context.Context) error
}

// errWaitAbandoned is part of the error that drive returns for Close when a signal
// ended the wait for the Attempts that were still running (see drive).
var errWaitAbandoned = errors.New("stopped waiting for the running Attempts to end")

// drive executes the Run until it is settled and then closes it. With resume it
// first commits RunResumed (a Blocked Run continues from the state that its
// suspension recorded). A signal that cancels a Run (cancelSignals) cancels it
// through Run.Cancel: the running Attempts are stopped in stages, and Execute
// returns once the Run is Cancelled. It returns the error that ended the
// execution, nil when the Run settled, and the error of Close, which releases the
// Run lock.
//
// The signals are watched until Close has returned, because Close can take long:
// Execute can end with an error of the driver while Attempts still run, and Close
// waits for them, up to their time limit. A Run that is closing cannot be
// cancelled any more (Run.Cancel returns engine.ErrClosed), so a signal that
// arrives then is answered in two steps. The first says so and that the Attempts
// are waited for; the second gives up the wait: it ends the context of Close, the
// engine stops its workers at once and the lock is released, and the Attempts that
// had not ended stay Scheduled or Running in the journal, which a later Open
// reports as uncertain (closeErr then wraps errWaitAbandoned). Giving up is the
// second step, not the first, because the Attempts that are waited for commit
// their outcomes and leave a Run that resume can continue, while an Attempt whose
// outcome is unknown makes the Run need the reconciliation of M3.
func drive(d deps, run runner, resume bool) (runErr, closeErr error) {
	ctx := context.Background()
	signals, stop := d.notify(cancelSignals(d.hupIgnored)...)
	// closeCtx bounds the wait of Close; abandon ends it.
	closeCtx, abandon := context.WithCancel(ctx)
	defer abandon()
	closed := make(chan struct{}) // closed when Close has returned
	quit := make(chan struct{})   // closed when the watcher is not needed any more
	refused := make(chan struct{}, 1)
	var gaveUp atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		const (
			idle       = iota // no signal yet
			cancelling        // Run.Cancel was called
			closing           // Run.Cancel was refused: the Run is closing, and Close waits for Attempts
			abandoned         // the wait of Close was given up
		)
		state := idle
		for {
			select {
			case s := <-signals:
				switch state {
				case idle:
					state = cancelling
					note(d, "received %v: cancelling the Run; the agents are stopped in stages", s)
					wg.Add(1)
					go func() {
						defer wg.Done()
						err := run.Cancel(ctx)
						switch {
						case err == nil:
						case errors.Is(err, engine.ErrClosed):
							// Close has been asked for, or has returned already, in which
							// case there is nothing left to say.
							select {
							case <-closed:
							default:
								refused <- struct{}{}
							}
						default:
							note(d, "the Run was not cancelled: %v", err)
						}
					}()
				case cancelling:
					note(d, "received %v again; the Run is already being cancelled, and the agents are stopped in stages", s)
				case closing:
					state = abandoned
					gaveUp.Store(true)
					note(d, "received %v again: not waiting any longer for the running Attempts; their outcome stays unknown", s)
					abandon()
				default:
					note(d, "received %v again; the wait for the running Attempts was given up already", s)
				}
			case <-refused:
				state = closing
				note(d, "the Run is closing, and a Run that is closing cannot be cancelled: the Attempts that still run are waited for, up to their time limit. Send the signal again to stop waiting for them; their outcome is then unknown, and the Run needs the reconciliation that M3 brings")
			case <-quit:
				return
			}
		}
	}()
	runErr = executeRun(ctx, run, resume)
	closeErr = run.Close(closeCtx)
	if gaveUp.Load() && errors.Is(closeErr, context.Canceled) {
		closeErr = fmt.Errorf("%w: %w", errWaitAbandoned, closeErr)
	}
	close(closed)
	stop()
	close(quit)
	// A Cancel that is still waiting returns when the loop ends, which Close waited
	// for, so the group is joined here.
	wg.Wait()
	return runErr, closeErr
}

// executeRun is the part of drive that talks to the Run.
func executeRun(ctx context.Context, run runner, resume bool) error {
	if resume {
		if err := run.Resume(ctx); err != nil {
			return err
		}
	}
	_, err := run.Execute(ctx)
	return err
}

// report reads the final state of the Run without a lock, prints the summary and
// returns the exit status. runErr is what drive returned and closeErr what Close
// returned: either one that is not nil is reported and gives status 1, whatever the state is.
func report(d deps, eng *engine.Engine, id domain.RunID, runErr, closeErr error) int {
	status := exitOK
	if runErr != nil {
		status = exitError
		if errors.Is(runErr, engine.ErrTerminal) {
			note(d, "run %s is already finished, so there is nothing to resume: %v", id, runErr)
		} else {
			fail(d, runErr)
		}
	}
	if closeErr != nil {
		status = exitError
		if errors.Is(closeErr, errWaitAbandoned) {
			note(d, "run %s was closed without waiting for its running Attempts to end; their outcome is unknown, and the Run needs the reconciliation that M3 brings (resume suspends it as RecoveryRequired)", id)
		} else {
			note(d, "releasing run %s failed: %v", id, closeErr)
		}
	}
	view, err := eng.Read(context.Background(), id)
	if err != nil {
		fail(d, fmt.Errorf("read run %s: %w", id, err))
		return exitError
	}
	out := &printer{w: d.stdout}
	writeSummary(out, view)
	if out.err != nil {
		fail(d, out.err)
		return exitError
	}
	if status != exitOK {
		return status
	}
	code := exitForState(view.State.Run.State)
	if code == exitError {
		note(d, "run %s stopped in state %s, which is neither final nor a suspension", id, view.State.Run.State)
	}
	return code
}

// exitForState is the exit status of a Run that has settled in state s: 0 for
// Completed, 3 for a suspended Run, 4 for Cancelled, and 1 for anything else, a
// Run that stopped in a state that is neither final nor a suspension.
func exitForState(s domain.RunState) int {
	switch {
	case s == domain.RunStateCompleted:
		return exitOK
	case s.Suspended():
		return exitSuspended
	case s == domain.RunStateCancelled:
		return exitCancelled
	}
	return exitError
}

// notAvailableHint says how to opt out of what M1b cannot honour, for an error that
// the engine refused with engine.ErrNotAvailable, and names only the settings that
// the effective configuration cfg has. Its conditions are those of the engine's
// gates (checkAvailable in internal/engine): the plan approval is required (true,
// or unset, which is the default), the independent review is not "none", the
// strategy is not "phased", and the effort of the Implementer is decided by the
// Planner. The gate for the effort of the Planner is not a condition here: the
// engine exempts a Planner that a hand-written plan serves, and run always has
// one. It returns "" for any other error, and for a refusal that none of these
// explains, so that no hint is better than a wrong one.
func notAvailableHint(err error, cfg config.Config) string {
	if !errors.Is(err, engine.ErrNotAvailable) {
		return ""
	}
	var flags, settings []string
	if a := cfg.Execution.RequirePlanApproval; a == nil || *a {
		flags = append(flags, "--plan-approval=false")
		settings = append(settings, "execution.requirePlanApproval to false")
	}
	if cfg.Verification.IndependentReview != "none" {
		flags = append(flags, "--review none")
		settings = append(settings, `verification.independentReview to "none"`)
	}
	if cfg.Execution.Strategy != "phased" {
		flags = append(flags, "--strategy phased")
		settings = append(settings, `execution.strategy to "phased"`)
	}
	var parts []string
	if len(flags) > 0 {
		parts = append(parts, fmt.Sprintf("opt out for this Run with %s, or set %s in a configuration file",
			joinAnd(flags), joinAnd(settings)))
	}
	if a := cfg.Agents.Implementer; a != nil && a.Effort != nil && a.Effort.DecidedBy == string(domain.RolePlanner) {
		parts = append(parts, "give agents.implementer.effort a fixed effort in a configuration file (no flag sets it)")
	}
	return strings.Join(parts, "; ")
}

// joinAnd joins items as "a", "a and b" or "a, b and c".
func joinAnd(items []string) string {
	switch n := len(items); n {
	case 0:
		return ""
	case 1:
		return items[0]
	default:
		return strings.Join(items[:n-1], ", ") + " and " + items[n-1]
	}
}

// checkTopLevel compares the repository top level that the command used to find
// the project configuration with the one that the Run recorded.
func checkTopLevel(ctx context.Context, eng *engine.Engine, id domain.RunID, top string) error {
	view, err := eng.Read(ctx, id)
	if err != nil {
		return fmt.Errorf("read run %s: %w", id, err)
	}
	want := evalPath(view.Manifest.Repository.Root)
	if got := evalPath(top); got != want {
		return fmt.Errorf("the project configuration was looked for in %s, but Git reports the repository top level %s; run %s was created and not started: set --repo to the top level, or use a configuration file of your own",
			top, want, id)
	}
	return nil
}

// evalPath resolves the symbolic links of path when it can.
func evalPath(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	return filepath.Clean(path)
}

// resolvePath makes path absolute against the working directory wd; an empty
// path is wd itself.
func resolvePath(wd, path string) string {
	if path == "" {
		return filepath.Clean(wd)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(wd, path)
	}
	return filepath.Clean(path)
}

// repositoryTop returns the top level of the working tree that holds dir: the
// nearest directory, dir included, that has a .git entry (a directory, or a file
// in a linked worktree or a submodule). The command needs it before the engine
// exists, to find the project configuration; the engine asks Git for the
// authoritative top level when it creates the Run, and the command compares the
// two (checkTopLevel).
func repositoryTop(dir string) (string, error) {
	info, err := os.Stat(dir)
	switch {
	case err != nil:
		return "", fmt.Errorf("the repository directory: %w", err)
	case !info.IsDir():
		return "", fmt.Errorf("the repository directory %s is not a directory", dir)
	}
	for p := dir; ; p = filepath.Dir(p) {
		if _, err := os.Lstat(filepath.Join(p, ".git")); err == nil {
			return p, nil
		}
		if filepath.Dir(p) == p {
			return "", fmt.Errorf("%s is not inside a Git repository", dir)
		}
	}
}

// readFile reads a file of at most max bytes. The path is cleaned first: it is a
// path that the user gave.
func readFile(path string, max int64) ([]byte, error) {
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return nil, fmt.Errorf("%s: %w", path, err)
	case int64(len(data)) > max:
		return nil, fmt.Errorf("%s is larger than %d bytes", path, max)
	}
	return data, nil
}

// userConfigPath is the user's configuration file: bellona/bellona.json below
// $XDG_CONFIG_HOME when that is an absolute path, and below $HOME/.config
// otherwise (SPEC §14, decision OQ4). It reports false when neither variable
// gives an absolute directory.
func userConfigPath(getenv func(string) string) (string, bool) {
	if dir := getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "bellona", "bellona.json"), true
	}
	if home := getenv("HOME"); filepath.IsAbs(home) {
		return filepath.Join(home, ".config", "bellona", "bellona.json"), true
	}
	return "", false
}

// readLayer decodes one configuration file. A file that does not exist is an
// absent layer; every other failure names the file.
func readLayer(path string) (*config.Config, error) {
	data, err := readFile(path, maxFileBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cfg, err := config.Decode(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

// cliLayer is the configuration layer of the command line: what the flags set
// explicitly, and the Planner's runtime. A hand-written plan is served by the
// plan-file runtime, so the Run selects it whatever a configuration file says
// (decision OQ1); the other settings are there only when their flag was given.
func cliLayer(o runOptions, set map[string]bool) config.Config {
	c := config.Config{SchemaVersion: config.SchemaVersion}
	c.Agents.Planner = &config.Agent{Runtime: planfile.Name}
	if set["strategy"] {
		c.Execution.Strategy = o.strategy
	}
	if set["max-concurrency"] {
		n := o.maxConcurrency
		c.Execution.MaxConcurrency = &n
	}
	if set["plan-approval"] {
		b := o.planApproval
		c.Execution.RequirePlanApproval = &b
	}
	if set["review"] {
		c.Verification.IndependentReview = o.review
	}
	return c
}

// resolveConfig reads the configuration layers and merges them (SPEC §14): the
// command line, the user file, the project file at the top level of the
// repository, and the built-in defaults, in that order. The project file is
// applied only with --trust-project, because its commands run on the user's
// machine; without the flag the Run is refused and the message names the file
// and the flag, so that the file is never dropped silently (decision OQ4).
func resolveConfig(d deps, top string, cli config.Config, trustProject bool) (config.Config, error) {
	in := config.Inputs{CLI: &cli, ProjectTrusted: trustProject}
	var err error
	if path, ok := userConfigPath(d.getenv); ok {
		if in.User, err = readLayer(path); err != nil {
			return config.Config{}, err
		}
	}
	projectPath := filepath.Join(top, projectConfigName)
	if in.Project, err = readLayer(projectPath); err != nil {
		return config.Config{}, err
	}
	cfg, err := config.Resolve(in)
	if errors.Is(err, config.ErrUntrustedProject) {
		return config.Config{}, fmt.Errorf("the repository has a project configuration, %s, which is not trusted: it can define commands that Bellona runs on this machine, so it is applied only when you pass --trust-project for this Run (%w)",
			projectPath, err)
	}
	return cfg, err
}

// executables returns the absolute paths of the Claude Code and Git executables:
// the flag's value when it was given, else the one that lookPath finds by the
// bare name. A bare name that a flag gives is looked up as well. The adapter runs
// only an absolute path and never searches PATH itself, so the command resolves
// the name here (SPEC §11).
func executables(d deps, wd, claudeFlag, gitFlag string) (claude, git string, err error) {
	if claude, err = executable(d, wd, "claude", claudeFlag); err != nil {
		return "", "", err
	}
	if git, err = executable(d, wd, "git", gitFlag); err != nil {
		return "", "", err
	}
	return claude, git, nil
}

// executable resolves one executable; name is its bare name and the name of its
// flag.
func executable(d deps, wd, name, given string) (string, error) {
	path := given
	if path == "" {
		path = name
	}
	if !strings.ContainsRune(path, filepath.Separator) {
		found, err := d.lookPath(path)
		if err != nil {
			return "", fmt.Errorf("cannot find the %s executable %q: %w; pass --%s <path>", name, path, err, name)
		}
		path = found
	}
	return resolvePath(wd, path), nil
}

// lookupIn returns a lookup of the variables in environ, as os.LookupEnv does for
// the process: the last entry of a name wins.
func lookupIn(environ []string) func(string) (string, bool) {
	values := make(map[string]string, len(environ))
	for _, entry := range environ {
		if name, value, ok := strings.Cut(entry, "="); ok && name != "" {
			values[name] = value
		}
	}
	return func(name string) (string, bool) {
		v, ok := values[name]
		return v, ok
	}
}

// newLogger returns the logger that shows the progress of a Run: a text handler
// on standard error at Info level, which prints every event that the engine
// commits.
func newLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

// plannerRuntime builds the Planner-only runtime that serves the hand-written
// plan. The engine calls it with the plan as the Run froze it, at Create and
// after Open.
func plannerRuntime(plan []byte) (agent.Runtime, error) {
	rt, err := planfile.New(plan)
	if err != nil {
		return nil, err
	}
	return rt, nil
}

// newEngine builds the engine of run and resume: the Claude Code adapter for
// every role but the Planner, the plan-file runtime for the Planner of a Run with
// a plan, the Git executable, and the environment that the process was started
// with for Git, the setup commands, the checks and the agent host. Every input
// comes from d, so a test fixes all of them.
func newEngine(d deps, env []string, claude, git string) (*engine.Engine, error) {
	stateRoot, err := engine.StateRoot(d.getenv)
	if err != nil {
		return nil, err
	}
	rt, err := claudecode.New(claudecode.Options{Executable: claude, LookupEnv: lookupIn(env)})
	if err != nil {
		return nil, err
	}
	return engine.New(engine.Options{
		StateRoot:      stateRoot,
		Runtime:        rt,
		Logger:         newLogger(d.stderr),
		GitPath:        git,
		GitEnv:         env,
		PlannerRuntime: plannerRuntime,
		CommandEnv:     env,
	})
}
