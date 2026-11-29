package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/engine"
	"github.com/shutx-net/bellona/internal/fsm"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/testutil/claudestub"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
	"github.com/shutx-net/bellona/internal/version"
)

// TestMain makes the test binary serve as the stand-in for the Claude Code CLI
// (internal/testutil/claudestub), as the engine's tests do: the Claude Code
// adapter starts the symbolic link that claudestub.Install creates, the call
// arrives here with the program name claude, runs the stub and ends. Every other
// call is an ordinary test run. No test runs the real CLI.
func TestMain(m *testing.M) {
	if code, ok := claudestub.Run(os.Args[0], os.Args[1:], os.Stdin, os.Stdout, os.Stderr); ok {
		syscall.Exit(code)
	}
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// The world of one test
// ---------------------------------------------------------------------------

// world is everything that a command takes from outside the process, made of
// directories under t.TempDir(): the environment (an isolated Git environment, a
// home directory, the state home and the configuration home), the working
// directory, the signals, and the executables. The injected lookPath returns the
// stub for claude and never anything else, so no test can reach a real claude.
type world struct {
	t       *testing.T
	env     []string
	cwd     string
	claude  string
	signals chan os.Signal
}

func newWorld(t *testing.T) *world {
	t.Helper()
	env := gitrepo.Env(t) // skips the test without Git; HOME is a fresh directory
	env = append(env,
		"XDG_STATE_HOME="+t.TempDir(),
		"XDG_CONFIG_HOME="+t.TempDir(),
	)
	return &world{
		t:       t,
		env:     env,
		cwd:     t.TempDir(),
		claude:  claudestub.Install(t),
		signals: make(chan os.Signal, 1),
	}
}

// setenv adds or replaces an environment variable of the world.
func (w *world) setenv(name, value string) {
	w.env = slices.DeleteFunc(w.env, func(e string) bool { return strings.HasPrefix(e, name+"=") })
	w.env = append(w.env, name+"="+value)
}

func (w *world) get(name string) string {
	v, _ := lookupIn(w.env)(name)
	return v
}

// stateRoot is where the Runs of the world live.
func (w *world) stateRoot() string { return filepath.Join(w.get("XDG_STATE_HOME"), "bellona") }

func (w *world) lookPath(name string) (string, error) {
	switch name {
	case "claude":
		return w.claude, nil
	case "git":
		return exec.LookPath("git")
	}
	return "", fmt.Errorf("the test looked up %q, which no command may do", name)
}

func (w *world) deps(stdout, stderr io.Writer) deps {
	return deps{
		stdout:   stdout,
		stderr:   stderr,
		getenv:   w.get,
		environ:  func() []string { return slices.Clone(w.env) },
		getwd:    func() (string, error) { return w.cwd, nil },
		lookPath: w.lookPath,
		notify:   func(...os.Signal) (<-chan os.Signal, func()) { return w.signals, func() {} },
	}
}

// result is the outcome of one command.
type result struct {
	code           int
	stdout, stderr string
}

// cli runs the command line and waits for it.
func (w *world) cli(args ...string) result {
	w.t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, w.deps(&stdout, &stderr))
	return result{code, stdout.String(), stderr.String()}
}

// start runs the command line in a goroutine and returns the channel that
// receives its outcome.
func (w *world) start(args ...string) <-chan result {
	out := make(chan result, 1)
	var stdout, stderr bytes.Buffer
	d := w.deps(&stdout, &stderr)
	go func() {
		code := run(args, d)
		out <- result{code, stdout.String(), stderr.String()}
	}()
	return out
}

// fact returns the value of the line "key: value" of an output, and fails the
// test when there is no such line.
func fact(t *testing.T, out, key string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, key+": "); ok {
			return v
		}
	}
	t.Fatalf("the output has no line %q:\n%s", key+": ...", out)
	return ""
}

// hasFact reports whether the output has a line that starts with "key: ".
func hasFact(out, key string) bool {
	return slices.ContainsFunc(strings.Split(out, "\n"), func(line string) bool {
		return strings.HasPrefix(line, key+": ")
	})
}

// ---------------------------------------------------------------------------
// The repository, the configuration and the plan
// ---------------------------------------------------------------------------

// projectConfig is a committed bellona.json that opts out of what M1b cannot do
// (no plan approval, no independent review) and defines three commands:
// unit-tests always passes, marker passes only when the file that
// BELLONA_TEST_MARKER names exists, and no-alpha passes only while alpha/file.txt
// does not exist. The commands run in the worktrees; the marker is outside every
// repository.
func projectConfig(requiredChecks ...string) string {
	quoted := make([]string, len(requiredChecks))
	for i, c := range requiredChecks {
		quoted[i] = strconv.Quote(c)
	}
	return `{
  "schemaVersion": 2,
  "execution": {"requirePlanApproval": false},
  "commands": {
    "unit-tests": {"argv": ["sh", "-c", "exit 0"]},
    "marker": {"argv": ["sh", "-c", "test -f \"$BELLONA_TEST_MARKER\""]},
    "no-alpha": {"argv": ["sh", "-c", "test ! -e alpha/file.txt"]}
  },
  "verification": {"independentReview": "none", "requiredChecks": [` + strings.Join(quoted, ", ") + `]}
}
`
}

// repoWith returns a Git repository with one commit that holds a README and, when
// config is not empty, a bellona.json with that content.
func repoWith(t *testing.T, config string) string {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("# fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if config != "" {
		if err := os.WriteFile(filepath.Join(src, "bellona.json"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return gitrepo.FromDir(t, src)
}

// writeFiles is the scenario of an Implementer that writes the given files.
func writeFiles(files map[string]string) claudestub.Scenario {
	return claudestub.Scenario{WriteFiles: files}
}

// planFile writes a plan of one Phase, phase-01, whose goal is the stub's
// directive for scenario (the instructions of an Implementer render the goal line
// by line, so the stub finds the directive line), into a directory outside every
// repository, and returns its path.
func planFile(t *testing.T, scenario claudestub.Scenario, refs ...string) string {
	t.Helper()
	if refs == nil {
		refs = []string{"unit-tests"}
	}
	plan := artifact.Plan{
		SchemaVersion: artifact.PlanSchemaVersion,
		Phases: []artifact.PlanPhase{{
			ID: "phase-01", Title: "Add alpha", Goal: claudestub.Directive(scenario),
			DependsOn:    []domain.PhaseID{},
			ChangeScope:  []string{"alpha/**"},
			ContextFiles: []string{"README.md"},
			Steps:        []artifact.PlanStep{{File: "alpha/file.txt", Action: artifact.StepCreate, Detail: "Write the file"}},
			Constraints:  []string{},
			AcceptanceCriteria: []artifact.AcceptanceCriterion{
				{ID: "AC-01", Description: "The file exists", VerifiedBy: []string{"unit-tests"}},
			},
			VerificationRefs: refs,
		}},
	}
	data, err := strictjson.Encode(plan)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// alpha is the scenario of the Implementer that does what the plan asks.
var alpha = writeFiles(map[string]string{"alpha/file.txt": "alpha\n"})

// requireCompleted checks the exit status and state of a finished Run and
// returns its ID.
func requireState(t *testing.T, r result, code int, state string) domain.RunID {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit status = %d, want %d\nstdout:\n%s\nstderr:\n%s", r.code, code, r.stdout, r.stderr)
	}
	if got := fact(t, r.stdout, "state"); got != state {
		t.Fatalf("state = %q, want %q\nstdout:\n%s\nstderr:\n%s", got, state, r.stdout, r.stderr)
	}
	return domain.RunID(fact(t, r.stdout, "run"))
}

// refs lists the refs of the repository under refs/bellona/.
func bellonaRefs(t *testing.T, repo string) string {
	t.Helper()
	return gitrepo.Git(t, repo, "for-each-ref", "refs/bellona/", "--format=%(refname) %(objectname)")
}

// ---------------------------------------------------------------------------
// version and usage
// ---------------------------------------------------------------------------

func TestVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, deps{stdout: &stdout, stderr: &stderr}); code != 0 {
		t.Fatalf("status = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want nothing", stderr.String())
	}
	want := fmt.Sprintf("bellona %s\nworkflow %s %d\nevent schema %d\n",
		version.Engine, fsm.WorkflowID, fsm.WorkflowVersion, domain.EventSchemaVersion)
	if got := stdout.String(); got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("version printed %d lines, want 3: %q", len(lines), lines)
	}
	for i, prefix := range []string{"bellona ", "workflow ", "event schema "} {
		if !strings.HasPrefix(lines[i], prefix) {
			t.Errorf("line %d = %q, want prefix %q", i+1, lines[i], prefix)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestVersionWriteFailure(t *testing.T) {
	var stderr bytes.Buffer
	if code := run([]string{"version"}, deps{stdout: failingWriter{}, stderr: &stderr}); code != 1 {
		t.Errorf("status = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "disk full") {
		t.Errorf("stderr = %q, want the write error", stderr.String())
	}
}

func TestHelpListsEveryCommand(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{arg}, deps{stdout: &stdout, stderr: &stderr}); code != 0 {
			t.Errorf("%s: status = %d, want 0", arg, code)
		}
		if stderr.Len() != 0 {
			t.Errorf("%s: stderr = %q, want nothing", arg, stderr.String())
		}
		for _, command := range []string{"run", "status", "inspect", "logs", "resume", "cancel", "version"} {
			if !strings.Contains(stdout.String(), "\n  "+command+" ") {
				t.Errorf("%s: the usage does not list %q:\n%s", arg, command, stdout.String())
			}
		}
	}
}

func TestUsageErrors(t *testing.T) {
	var id domain.RunID
	id, err := domain.NewRunID(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		args []string
		want string // a substring of the first line of standard error
	}{
		{"no arguments", nil, ""},
		{"empty arguments", []string{}, ""},
		{"unknown command", []string{"frobnicate"}, `unknown command "frobnicate"`},
		{"empty command", []string{""}, `unknown command ""`},
		{"upper-case command", []string{"Version"}, `unknown command "Version"`},
		{"version flag", []string{"--version"}, `unknown command "--version"`},
		{"version with an argument", []string{"version", "x"}, "version takes no argument"},
		{"run without a plan", []string{"run", "request"}, "needs --plan <file>"},
		{"run without a plan names M2", []string{"run", "request"}, "arrives in M2"},
		{"run without a request", []string{"run", "--plan", "p.json"}, "exactly one argument, the request"},
		{"run with two requests", []string{"run", "--plan", "p.json", "one", "two"}, "exactly one argument, the request"},
		{"run with a blank request", []string{"run", "--plan", "p.json", "  "}, "the request is empty"},
		{"run with an unknown flag", []string{"run", "--bogus"}, "flag provided but not defined"},
		{"run with a flag that has no value", []string{"run", "--plan"}, "flag needs an argument"},
		{"run with a number that is none", []string{"run", "--plan", "p.json", "--max-concurrency", "many", "request"}, "invalid value"},
		{"run with a concurrency of zero", []string{"run", "--plan", "p.json", "--max-concurrency", "0", "request"}, "a command-line setting is not valid"},
		{"run with an unknown review", []string{"run", "--plan", "p.json", "--review", "always", "request"}, "a command-line setting is not valid"},
		{"run with an unknown strategy", []string{"run", "--plan", "p.json", "--strategy", "wild", "request"}, "a command-line setting is not valid"},
		{"run with an empty review", []string{"run", "--plan", "p.json", "--review", "", "request"}, "--review needs a value"},
		{"run with an empty executable", []string{"run", "--plan", "p.json", "--claude=", "request"}, "--claude needs a value"},
		{"run with a boolean that is none", []string{"run", "--plan", "p.json", "--plan-approval=maybe", "request"}, "invalid boolean value"},
		{"resume without an ID", []string{"resume"}, "exactly one argument, the run ID"},
		{"resume with a malformed ID", []string{"resume", "not-an-id"}, `"not-an-id" is not a run ID`},
		{"resume with an unknown flag", []string{"resume", string(id), "--plan", "p.json"}, "flag provided but not defined"},
		{"resume with an empty git", []string{"resume", string(id), "--git="}, "--git needs a value"},
		{"status without an ID", []string{"status"}, "exactly one argument, the run ID"},
		{"status with two IDs", []string{"status", string(id), string(id)}, "exactly one argument, the run ID"},
		{"status with a malformed ID", []string{"status", "../x"}, `"../x" is not a run ID`},
		{"inspect without an ID", []string{"inspect"}, "exactly one argument, the run ID"},
		{"inspect with a malformed ID", []string{"inspect", "x"}, `"x" is not a run ID`},
		{"logs without an ID", []string{"logs"}, "logs needs the run ID"},
		{"logs with three arguments", []string{"logs", string(id), "a", "b"}, "logs needs the run ID"},
		{"logs with a malformed ID", []string{"logs", "x"}, `"x" is not a run ID`},
		{"cancel without an ID", []string{"cancel"}, "exactly one argument, the run ID"},
		{"cancel with a malformed ID", []string{"cancel", "x"}, `"x" is not a run ID`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			r := w.cli(tt.args...)
			if r.code != 2 {
				t.Errorf("status = %d, want 2\nstderr:\n%s", r.code, r.stderr)
			}
			if r.stdout != "" {
				t.Errorf("stdout = %q, want nothing", r.stdout)
			}
			if !strings.Contains(r.stderr, "usage: bellona <command>") && !strings.Contains(r.stderr, "Usage of bellona") {
				t.Errorf("stderr does not show the usage:\n%s", r.stderr)
			}
			if !strings.Contains(r.stderr, tt.want) {
				t.Errorf("stderr does not mention %q:\n%s", tt.want, r.stderr)
			}
		})
	}
}

// A request for help of one command is not an error.
func TestCommandHelpIsNotAnError(t *testing.T) {
	w := newWorld(t)
	for _, command := range []string{"run", "resume", "status", "inspect", "logs", "cancel"} {
		if r := w.cli(command, "-h"); r.code != 0 {
			t.Errorf("%s -h: status = %d, want 0\nstderr:\n%s", command, r.code, r.stderr)
		}
	}
}

func TestParseFlagsAllowsFlagsAfterTheArguments(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		positional []string
		claude     string
	}{
		{"flags first", []string{"--claude", "c", "id"}, []string{"id"}, "c"},
		{"flags last", []string{"id", "--claude", "c"}, []string{"id"}, "c"},
		{"flags between", []string{"a", "--claude=c", "b"}, []string{"a", "b"}, "c"},
		{"no flags", []string{"a", "b"}, []string{"a", "b"}, ""},
		{"nothing", nil, nil, ""},
		{"the terminator ends the flags", []string{"a", "--", "--claude", "c"}, []string{"a", "--claude", "c"}, ""},
		{"the terminator first", []string{"--", "--claude"}, []string{"--claude"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flags := newFlagSet("test", deps{stderr: io.Discard})
			claude := flags.String("claude", "", "")
			got, err := parseFlags(flags, tt.args)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.positional) {
				t.Errorf("positional = %q, want %q", got, tt.positional)
			}
			if *claude != tt.claude {
				t.Errorf("claude = %q, want %q", *claude, tt.claude)
			}
		})
	}
}

func TestExitForState(t *testing.T) {
	want := map[domain.RunState]int{
		domain.RunStateCompleted:        0,
		domain.RunStateBlocked:          3,
		domain.RunStateRecoveryRequired: 3,
		domain.RunStateWaitingForUser:   3,
		domain.RunStateCancelled:        4,
	}
	for _, s := range domain.RunStates() {
		w, ok := want[s]
		if !ok {
			w = 1 // a Run that stopped anywhere else did not settle
		}
		if got := exitForState(s); got != w {
			t.Errorf("exitForState(%q) = %d, want %d", s, got, w)
		}
	}
	if got := exitForState(""); got != 1 {
		t.Errorf("exitForState(\"\") = %d, want 1", got)
	}
}

// ---------------------------------------------------------------------------
// Configuration layers and executables
// ---------------------------------------------------------------------------

func TestUserConfigPath(t *testing.T) {
	tests := []struct {
		name   string
		env    map[string]string
		want   string
		wantOK bool
	}{
		{"xdg", map[string]string{"XDG_CONFIG_HOME": "/xdg", "HOME": "/home/u"}, "/xdg/bellona/bellona.json", true},
		{"home", map[string]string{"HOME": "/home/u"}, "/home/u/.config/bellona/bellona.json", true},
		{"a relative xdg is not used", map[string]string{"XDG_CONFIG_HOME": "rel", "HOME": "/home/u"}, "/home/u/.config/bellona/bellona.json", true},
		{"a relative home is not used", map[string]string{"HOME": "rel"}, "", false},
		{"nothing", map[string]string{}, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := userConfigPath(func(n string) string { return tt.env[n] })
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("userConfigPath = %q, %v, want %q, %v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

// The CLI layer holds only what the command line set: an explicit CLI value wins
// over the user and the project files, so a default in it would override them.
func TestCLILayerHoldsOnlyTheExplicitFlags(t *testing.T) {
	none := cliLayer(runOptions{planApproval: true, maxConcurrency: 7, strategy: "x", review: "x"}, map[string]bool{})
	if none.Agents.Planner == nil || none.Agents.Planner.Runtime != "plan-file" {
		t.Errorf("Planner = %+v, want the plan-file runtime", none.Agents.Planner)
	}
	if e := none.Execution; e.Strategy != "" || e.MaxConcurrency != nil || e.RequirePlanApproval != nil {
		t.Errorf("an unset flag reached the layer: %+v", e)
	}
	if none.Verification.IndependentReview != "" {
		t.Errorf("an unset --review reached the layer: %q", none.Verification.IndependentReview)
	}
	if err := none.Validate(); err != nil {
		t.Errorf("the empty layer is not valid: %v", err)
	}

	set := cliLayer(runOptions{planApproval: false, maxConcurrency: 1, strategy: "phased", review: "none"},
		map[string]bool{"plan-approval": true, "max-concurrency": true, "strategy": true, "review": true})
	e := set.Execution
	if e.Strategy != "phased" || e.MaxConcurrency == nil || *e.MaxConcurrency != 1 ||
		e.RequirePlanApproval == nil || *e.RequirePlanApproval || set.Verification.IndependentReview != "none" {
		t.Errorf("the explicit flags are not all in the layer: %+v, review %q", e, set.Verification.IndependentReview)
	}
	if err := set.Validate(); err != nil {
		t.Errorf("the layer is not valid: %v", err)
	}
}

// resolve runs resolveConfig for a repository top level with the given user and
// project files.
func resolve(t *testing.T, w *world, userFile, projectFile string, cli config.Config, trust bool) (config.Config, error) {
	t.Helper()
	if userFile != "" {
		path, _ := userConfigPath(w.get)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(userFile), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	top := t.TempDir()
	if projectFile != "" {
		if err := os.WriteFile(filepath.Join(top, "bellona.json"), []byte(projectFile), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	return resolveConfig(w.deps(&stdout, &stderr), top, cli, trust)
}

func TestConfigurationLayers(t *testing.T) {
	const (
		user    = `{"schemaVersion": 2, "execution": {"maxConcurrency": 3, "requirePlanApproval": false}, "verification": {"independentReview": "none"}}`
		project = `{"schemaVersion": 2, "execution": {"maxConcurrency": 1, "strategy": "phased"}, "agents": {"planner": {"runtime": "claude-code"}}}`
	)
	cliNone := cliLayer(runOptions{}, map[string]bool{})

	t.Run("the defaults when nothing else is set", func(t *testing.T) {
		cfg, err := resolve(t, newWorld(t), "", "", cliNone, false)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Execution.MaxConcurrency == nil || *cfg.Execution.MaxConcurrency != 2 {
			t.Errorf("maxConcurrency = %v, want the default 2", cfg.Execution.MaxConcurrency)
		}
		if cfg.Agents.Planner == nil || cfg.Agents.Planner.Runtime != "plan-file" {
			t.Errorf("the Planner is not served by plan-file: %+v", cfg.Agents.Planner)
		}
	})
	t.Run("the user file applies without a project file", func(t *testing.T) {
		cfg, err := resolve(t, newWorld(t), user, "", cliNone, false)
		if err != nil {
			t.Fatal(err)
		}
		if *cfg.Execution.MaxConcurrency != 3 || *cfg.Execution.RequirePlanApproval || cfg.Verification.IndependentReview != "none" {
			t.Errorf("the user file did not apply: %+v", cfg)
		}
	})
	t.Run("the project file is refused without the trust flag and the message names both", func(t *testing.T) {
		w := newWorld(t)
		_, err := resolve(t, w, user, project, cliNone, false)
		if !errors.Is(err, config.ErrUntrustedProject) {
			t.Fatalf("error = %v, want config.ErrUntrustedProject", err)
		}
		for _, want := range []string{"bellona.json", "--trust-project"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the message does not mention %q: %v", want, err)
			}
		}
	})
	t.Run("a trusted project file applies below the user file for a restriction", func(t *testing.T) {
		cfg, err := resolve(t, newWorld(t), user, project, cliNone, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := *cfg.Execution.MaxConcurrency; got != 1 {
			t.Errorf("maxConcurrency = %d, want 1: the stricter of the user's 3 and the project's 1", got)
		}
	})
	t.Run("the command line wins, and the plan-file runtime wins over the project", func(t *testing.T) {
		cli := cliLayer(runOptions{maxConcurrency: 5, planApproval: true},
			map[string]bool{"max-concurrency": true, "plan-approval": true})
		cfg, err := resolve(t, newWorld(t), user, project, cli, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := *cfg.Execution.MaxConcurrency; got != 5 {
			t.Errorf("maxConcurrency = %d, want the explicit 5", got)
		}
		if !*cfg.Execution.RequirePlanApproval {
			t.Error("the explicit --plan-approval=true did not win over the user file")
		}
		if cfg.Agents.Planner.Runtime != "plan-file" {
			t.Errorf("the Planner's runtime = %q, want plan-file", cfg.Agents.Planner.Runtime)
		}
	})
	t.Run("a file that does not decode names itself", func(t *testing.T) {
		w := newWorld(t)
		_, err := resolve(t, w, `{"schemaVersion": 2, "bogus": 1}`, "", cliNone, false)
		path, _ := userConfigPath(w.get)
		if err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("error = %v, want one that names %s", err, path)
		}
	})
}

func TestExecutableResolution(t *testing.T) {
	var asked []string
	d := deps{lookPath: func(name string) (string, error) {
		asked = append(asked, name)
		if name == "missing" {
			return "", exec.ErrNotFound
		}
		return "/bin/" + name, nil
	}}
	wd := "/work"
	tests := []struct {
		name, flagValue, program string
		want                     string
		asked                    []string
		wantErr                  string
	}{
		{"default through the search", "", "claude", "/bin/claude", []string{"claude"}, ""},
		{"a bare name is searched", "other", "claude", "/bin/other", []string{"other"}, ""},
		{"an absolute path is used as given", "/opt/claude", "claude", "/opt/claude", nil, ""},
		{"a relative path is resolved against the working directory", "tools/claude", "claude", "/work/tools/claude", nil, ""},
		{"a dot path is resolved too", "./claude", "claude", "/work/claude", nil, ""},
		{"a missing program names its flag", "missing", "git", "", []string{"missing"}, "pass --git <path>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			asked = nil
			got, err := executable(d, wd, tt.program, tt.flagValue)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want one that holds %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("path = %q, want %q", got, tt.want)
			}
			if !slices.Equal(asked, tt.asked) {
				t.Errorf("lookPath was asked for %q, want %q", asked, tt.asked)
			}
		})
	}
}

func TestLookupInTakesTheLastEntry(t *testing.T) {
	look := lookupIn([]string{"A=1", "B=2", "A=3", "C=", "=x", "noequals"})
	for name, want := range map[string]string{"A": "3", "B": "2", "C": ""} {
		if got, ok := look(name); !ok || got != want {
			t.Errorf("lookup(%q) = %q, %v, want %q, true", name, got, ok, want)
		}
	}
	for _, name := range []string{"D", "", "noequals"} {
		if _, ok := look(name); ok {
			t.Errorf("lookup(%q) found a value", name)
		}
	}
}

// ---------------------------------------------------------------------------
// run
// ---------------------------------------------------------------------------

func TestRunNeedsAPlanBeforeAnythingHappens(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("unit-tests"))
	r := w.cli("run", "--repo", repo, "--trust-project", "do it")
	if r.code != 2 || !strings.Contains(r.stderr, "arrives in M2") {
		t.Fatalf("status = %d, stderr:\n%s", r.code, r.stderr)
	}
	if _, err := os.Stat(w.stateRoot()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a state directory was created: %v", err)
	}
	if refs := bellonaRefs(t, repo); refs != "" {
		t.Errorf("refs were created: %s", refs)
	}
}

func TestRunCompletes(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("unit-tests"))
	base := gitrepo.Git(t, repo, "rev-parse", "HEAD")
	plan := planFile(t, alpha)
	r := w.cli("run", "--plan", plan, "--repo", repo, "--trust-project", "Add the alpha file")
	id := requireState(t, r, 0, "Completed")
	t.Logf("the summary of run:\n%s", r.stdout)

	t.Run("the summary names the commit and the ref and shows the Git command", func(t *testing.T) {
		ref := "refs/bellona/runs/" + string(id) + "/integration"
		if got := fact(t, r.stdout, "integration ref"); got != ref {
			t.Errorf("integration ref = %q, want %q", got, ref)
		}
		commit := fact(t, r.stdout, "final commit")
		if got := gitrepo.Git(t, repo, "rev-parse", ref); got != commit {
			t.Errorf("the ref names %s, the summary says %s", got, commit)
		}
		if commit == base {
			t.Error("the final commit is the base commit: nothing was integrated")
		}
		if got := fact(t, r.stdout, "apply"); got != "git merge "+ref {
			t.Errorf("apply = %q, want %q", got, "git merge "+ref)
		}
		if got := fact(t, r.stdout, "phase phase-01"); got != "Accepted" {
			t.Errorf("phase-01 = %q, want Accepted", got)
		}
		if got := fact(t, r.stdout, "repository"); evalPath(got) != evalPath(repo) {
			t.Errorf("repository = %q, want %q", got, repo)
		}
	})
	t.Run("progress goes to standard error", func(t *testing.T) {
		if !strings.Contains(r.stderr, "bellona: created run "+string(id)) {
			t.Errorf("stderr does not announce the run:\n%s", r.stderr)
		}
		for _, typ := range []string{"RunPrepared", "AttemptFinished", "PhaseAccepted", "RunCompleted"} {
			if !strings.Contains(r.stderr, "type="+typ) {
				t.Errorf("stderr shows no committed %s:\n%s", typ, r.stderr)
			}
		}
	})
	t.Run("the branch of the user did not move and the work applies with git merge", func(t *testing.T) {
		if got := gitrepo.Git(t, repo, "rev-parse", "HEAD"); got != base {
			t.Errorf("HEAD = %s, want the base %s: Bellona moved a branch of the user", got, base)
		}
		if _, err := os.Stat(filepath.Join(repo, "alpha", "file.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the file is in the user's working tree before the merge: %v", err)
		}
		gitrepo.Git(t, repo, "merge", "--ff-only", fact(t, r.stdout, "integration ref"))
		data, err := os.ReadFile(filepath.Join(repo, "alpha", "file.txt"))
		if err != nil || string(data) != "alpha\n" {
			t.Errorf("after the merge the file is %q, %v", data, err)
		}
	})
	t.Run("the Run lives under the state root of the environment", func(t *testing.T) {
		if _, err := os.Stat(filepath.Join(w.stateRoot(), "runs", string(id), "events.jsonl")); err != nil {
			t.Error(err)
		}
	})
	t.Run("status shows the Run", func(t *testing.T) {
		s := w.cli("status", string(id))
		if s.code != 0 || s.stderr != "" {
			t.Fatalf("status = %d, stderr %q", s.code, s.stderr)
		}
		for key, want := range map[string]string{
			"run": string(id), "state": "Completed", "phase phase-01": "Accepted",
			"final commit": fact(t, r.stdout, "final commit"), "integration ref": fact(t, r.stdout, "integration ref"),
		} {
			if got := fact(t, s.stdout, key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
		if hasFact(s.stdout, "reason") {
			t.Errorf("a Completed Run shows a suspension reason:\n%s", s.stdout)
		}
	})
	t.Run("inspect shows the record, the Attempts, the evidence and the worktrees", func(t *testing.T) {
		s := w.cli("inspect", string(id))
		if s.code != 0 {
			t.Fatalf("inspect = %d, stderr %q", s.code, s.stderr)
		}
		out := s.stdout
		t.Logf("inspect:\n%s", out)
		for _, want := range []string{
			"base commit: " + base,
			"base ref: refs/heads/main",
			"workspace root: " + filepath.Join(w.stateRoot(), "runs", string(id), "worktrees"),
			"attempt ", "role=planner phase=-", "role=implementer phase=phase-01 state=Finished",
			"integrated phase-01: commit=" + fact(t, r.stdout, "final commit"),
			"candidate phase-01: commit=",
			"kind=baseline command=unit-tests", "kind=candidate command=unit-tests", "kind=final command=unit-tests",
			"result=passed", "exit=0",
			"worktree integration/0001:", "worktree rev-0001/phase-01/0001:", "worktree verify/rev-0001/phase-01/0001:",
			"worktree final/0001:",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("inspect does not show %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "result=failed") || strings.Contains(out, "unpreserved=yes") || strings.Contains(out, "head-preserved=no") {
			t.Errorf("inspect reports a failure or unpreserved work in a clean Run:\n%s", out)
		}
		if got := strings.Count(out, "head-preserved=yes"); got != 4 {
			t.Errorf("inspect shows %d worktrees whose HEAD is preserved, want 4 (integration, Phase, verification, final):\n%s", got, out)
		}
	})
	t.Run("logs lists every log with its size and prints one", func(t *testing.T) {
		list := w.cli("logs", string(id))
		if list.code != 0 || list.stderr != "" {
			t.Fatalf("logs = %d, stderr %q", list.code, list.stderr)
		}
		lines := strings.Split(strings.TrimSpace(list.stdout), "\n")
		if len(lines) < 4 {
			t.Fatalf("logs lists %d logs, want a Turn's logs and the checks' logs:\n%s", len(lines), list.stdout)
		}
		var turnLog string
		for _, line := range lines {
			path, size, ok := strings.Cut(line, ": ")
			if !ok || !strings.HasSuffix(size, " bytes") {
				t.Errorf("a line of the list is not \"path: N bytes\": %q", line)
				continue
			}
			// The plan-file runtime of the Planner writes no output, so only the
			// Implementer's stdout log is not empty.
			if strings.HasPrefix(path, "attempts/") && strings.HasSuffix(path, "/stdout.log") && size != "0 bytes" {
				turnLog = path
			}
			onDisk, err := os.Stat(filepath.Join(w.stateRoot(), "runs", string(id), filepath.FromSlash(path)))
			if err != nil {
				t.Errorf("the listed log %s: %v", path, err)
			} else if want := strconv.FormatInt(onDisk.Size(), 10) + " bytes"; size != want {
				t.Errorf("%s: size %q, want %q", path, size, want)
			}
		}
		if turnLog == "" {
			t.Fatalf("the list holds no stdout log of a Turn:\n%s", list.stdout)
		}
		one := w.cli("logs", string(id), turnLog)
		want, err := os.ReadFile(filepath.Join(w.stateRoot(), "runs", string(id), filepath.FromSlash(turnLog)))
		if err != nil {
			t.Fatal(err)
		}
		if one.code != 0 || one.stdout != string(want) || len(want) == 0 {
			t.Errorf("logs <id> %s = %d, %d bytes, want exit 0 and the %d bytes of the file", turnLog, one.code, len(one.stdout), len(want))
		}
		if !strings.Contains(one.stdout, `"subtype":"init"`) {
			t.Errorf("the stdout log of the Turn does not hold the host's init event:\n%s", one.stdout)
		}
	})
	t.Run("logs refuses a path that the list does not hold", func(t *testing.T) {
		for _, p := range []string{"../manifest.json", "manifest.json", "events.jsonl", "/etc/passwd", "attempts", "logs/../events.jsonl"} {
			one := w.cli("logs", string(id), p)
			if one.code != 1 || one.stdout != "" || !strings.Contains(one.stderr, "has no log") {
				t.Errorf("logs %s: status %d, stdout %q, stderr %q, want 1, nothing and the refusal", p, one.code, one.stdout, one.stderr)
			}
		}
	})
	t.Run("resume of a Completed Run is refused", func(t *testing.T) {
		s := w.cli("resume", string(id))
		if s.code != 1 || !strings.Contains(s.stderr, "nothing to resume") {
			t.Errorf("resume = %d, stderr %q", s.code, s.stderr)
		}
	})
	t.Run("cancel of a Completed Run is refused", func(t *testing.T) {
		s := w.cli("cancel", string(id))
		if s.code != 1 || !strings.Contains(s.stderr, "already finished") {
			t.Errorf("cancel = %d, stderr %q", s.code, s.stderr)
		}
	})
}

// The working directory is the repository when --repo is not given, and the user
// file supplies the configuration when the repository has none.
func TestRunUsesTheWorkingDirectoryAndTheUserFile(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, "") // no bellona.json at all
	w.cwd = filepath.Join(repo, "docs")
	if err := os.MkdirAll(w.cwd, 0o750); err != nil {
		t.Fatal(err)
	}
	userFile, _ := userConfigPath(w.get)
	if err := os.MkdirAll(filepath.Dir(userFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userFile, []byte(projectConfig("unit-tests")), 0o600); err != nil {
		t.Fatal(err)
	}
	// A relative --plan is resolved against the working directory too. The plan
	// itself stays outside the repository: a dirty tree is refused.
	plan := planFile(t, alpha)
	rel, err := filepath.Rel(w.cwd, plan)
	if err != nil {
		t.Fatal(err)
	}
	r := w.cli("run", "--plan", rel, "Add the alpha file")
	requireState(t, r, 0, "Completed")
}

func TestRunRefusesAnUntrustedProjectConfiguration(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("unit-tests"))
	r := w.cli("run", "--plan", planFile(t, alpha), "--repo", repo, "Add the alpha file")
	if r.code != 1 || r.stdout != "" {
		t.Fatalf("status = %d, stdout %q, want 1 and nothing", r.code, r.stdout)
	}
	for _, want := range []string{filepath.Join(repo, "bellona.json"), "--trust-project"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr does not mention %q:\n%s", want, r.stderr)
		}
	}
	if _, err := os.Stat(w.stateRoot()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a Run was created: %v", err)
	}
	if refs := bellonaRefs(t, repo); refs != "" {
		t.Errorf("refs were created: %s", refs)
	}
}

// A project file that does not say no to plan approval and review is refused by
// the engine with its own message, and the flags opt out for the Run.
func TestRunRefusesWhatM1bCannotHonourAndTheFlagsOptOut(t *testing.T) {
	// requirePlanApproval and independentReview are not set: the defaults apply.
	const stricter = `{
  "schemaVersion": 2,
  "commands": {"unit-tests": {"argv": ["sh", "-c", "exit 0"]}},
  "verification": {"requiredChecks": ["unit-tests"]}
}
`
	w := newWorld(t)
	repo := repoWith(t, stricter)
	plan := planFile(t, alpha)
	r := w.cli("run", "--plan", plan, "--repo", repo, "--trust-project", "Add the alpha file")
	if r.code != 1 || r.stdout != "" {
		t.Fatalf("status = %d, stdout %q, want 1 and nothing\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	for _, want := range []string{"execution.requirePlanApproval", "verification.independentReview", "--plan-approval=false", "--review none"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr does not mention %q:\n%s", want, r.stderr)
		}
	}
	if _, err := os.Stat(w.stateRoot()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a Run was created: %v", err)
	}

	// With the flags the Run is created and executed.
	r = w.cli("run", "--plan", plan, "--repo", repo, "--trust-project", "--plan-approval=false", "--review", "none", "Add the alpha file")
	requireState(t, r, 0, "Completed")
}

// readmeBlocks returns the fenced blocks of README.md that start with the fence "```lang".
func readmeBlocks(t *testing.T, lang string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	var blocks []string
	var cur []string
	inside := false
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case !inside && line == "```"+lang:
			inside, cur = true, nil
		case inside && line == "```":
			inside = false
			blocks = append(blocks, strings.Join(cur, "\n")+"\n")
		case inside:
			cur = append(cur, line)
		}
	}
	return blocks
}

// The two JSON examples of README.md, the configuration file and the plan, are what a user
// copies, so they must be accepted: the configuration decodes and resolves with the gates that
// M1b needs, the plan decodes and names commands that the configuration defines, and a Run that
// uses both completes through the adapter on the stub (with the commands replaced by ones that
// pass here, and a directive in the goal that makes the stub write the files of the steps).
func TestReadmeExamplesAreAccepted(t *testing.T) {
	blocks := readmeBlocks(t, "json")
	if len(blocks) != 2 {
		t.Fatalf("README.md has %d JSON blocks, want the configuration and the plan", len(blocks))
	}
	layer, err := config.Decode([]byte(blocks[0]))
	if err != nil {
		t.Fatalf("the configuration example does not decode: %v", err)
	}
	plan, err := artifact.DecodePlan([]byte(blocks[1]))
	if err != nil {
		t.Fatalf("the plan example does not decode: %v", err)
	}
	cfg, err := config.Resolve(config.Inputs{User: &layer})
	if err != nil {
		t.Fatalf("the configuration example does not resolve: %v", err)
	}
	if a := cfg.Execution.RequirePlanApproval; a == nil || *a || cfg.Verification.IndependentReview != "none" || cfg.Execution.Strategy != "phased" {
		t.Errorf("the example does not set the three gates that M1b needs: requirePlanApproval %v, independentReview %q, strategy %q",
			cfg.Execution.RequirePlanApproval, cfg.Verification.IndependentReview, cfg.Execution.Strategy)
	}
	defined := func(name string) bool { _, ok := cfg.Commands[name]; return ok }
	for _, name := range append(slices.Clone(cfg.Workspace.Setup), cfg.Verification.RequiredChecks...) {
		if !defined(name) {
			t.Errorf("the configuration example names the command %q and does not define it", name)
		}
	}
	for _, ph := range plan.Phases {
		for _, name := range ph.VerificationRefs {
			if !defined(name) {
				t.Errorf("%s names the check %q, which the configuration example does not define", ph.ID, name)
			}
		}
	}

	// The commands of the example run Go; the test replaces them by commands that pass, and
	// keeps every other setting of the example.
	for name := range layer.Commands {
		layer.Commands[name] = config.Command{Argv: []string{"sh", "-c", "exit 0"}}
	}
	files := map[string]string{}
	for _, ph := range plan.Phases {
		for _, step := range ph.Steps {
			files[step.File] = "// " + step.Detail + "\n"
		}
	}
	plan.Phases[0].Goal += "\n" + claudestub.Directive(writeFiles(files))
	w := newWorld(t)
	configJSON, err := strictjson.Encode(layer)
	if err != nil {
		t.Fatal(err)
	}
	planJSON, err := strictjson.Encode(plan)
	if err != nil {
		t.Fatal(err)
	}
	planPath := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(planPath, planJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	repo := repoWith(t, string(configJSON))
	r := w.cli("run", "--plan", planPath, "--repo", repo, "--trust-project", "Add the greeting")
	requireState(t, r, 0, "Completed")
}

func TestRunWithAnUnreadablePlan(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("unit-tests"))
	dir := t.TempDir()
	notJSON := filepath.Join(dir, "plan.json")
	if err := os.WriteFile(notJSON, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, p := range map[string]string{"missing": filepath.Join(dir, "none.json"), "not a plan": notJSON} {
		r := w.cli("run", "--plan", p, "--repo", repo, "--trust-project", "request")
		if r.code != 1 || r.stdout != "" {
			t.Errorf("%s: status = %d, stdout %q, want 1 and nothing\nstderr:\n%s", name, r.code, r.stdout, r.stderr)
		}
	}
	if _, err := os.Stat(w.stateRoot()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a Run was created: %v", err)
	}
}

func TestRunOutsideARepository(t *testing.T) {
	w := newWorld(t)
	r := w.cli("run", "--plan", planFile(t, alpha), "--repo", t.TempDir(), "request")
	if r.code != 1 || !strings.Contains(r.stderr, "not inside a Git repository") {
		t.Errorf("status = %d, stderr:\n%s", r.code, r.stderr)
	}
}

// A required check that fails on the candidate gives status 3 and no completion:
// the Phase waits in Recovering, the candidate is preserved with its failed
// evidence, and nothing reaches the integration ref.
func TestRunWithAFailingRequiredCheckSuspends(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("no-alpha"))
	base := gitrepo.Git(t, repo, "rev-parse", "HEAD")
	r := w.cli("run", "--plan", planFile(t, alpha), "--repo", repo, "--trust-project", "Add the alpha file")
	id := requireState(t, r, 3, "Blocked")
	if got := fact(t, r.stdout, "reason"); got != "no_progress" {
		t.Errorf("reason = %q, want no_progress", got)
	}
	if got := fact(t, r.stdout, "phase phase-01"); got != "Recovering (checks_failed)" {
		t.Errorf("phase-01 = %q, want Recovering (checks_failed)", got)
	}
	if got := fact(t, r.stdout, "next"); !strings.Contains(got, "bellona cancel "+string(id)) || strings.Contains(got, "bellona resume") {
		t.Errorf("next = %q, want the way out that exists in M1b: cancel, and no resume", got)
	}
	if hasFact(r.stdout, "final commit") || hasFact(r.stdout, "apply") {
		t.Errorf("a Run that did not complete shows a final commit:\n%s", r.stdout)
	}
	if got := gitrepo.Git(t, repo, "rev-parse", "refs/bellona/runs/"+string(id)+"/integration"); got != base {
		t.Errorf("the integration ref = %s, want the base %s", got, base)
	}
	in := w.cli("inspect", string(id))
	if in.code != 0 {
		t.Fatalf("inspect = %d, stderr %q", in.code, in.stderr)
	}
	for _, want := range []string{"kind=baseline command=no-alpha", "kind=candidate command=no-alpha", "outcome=exited exit=1 result=failed", "candidate phase-01: commit="} {
		if !strings.Contains(in.stdout, want) {
			t.Errorf("inspect does not show %q:\n%s", want, in.stdout)
		}
	}
	if !strings.Contains(bellonaRefs(t, repo), "/candidates/") {
		t.Errorf("the candidate is not anchored by a ref:\n%s", bellonaRefs(t, repo))
	}
}

// A scope violation leaves the changes in the worktree and snapshots nothing, so
// inspect marks the worktree: removing it by hand would lose them.
func TestInspectMarksUnpreservedChanges(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("unit-tests"))
	scenario := writeFiles(map[string]string{"alpha/file.txt": "alpha\n", "outside/file.txt": "outside the scope\n"})
	r := w.cli("run", "--plan", planFile(t, scenario), "--repo", repo, "--trust-project", "Add the alpha file")
	id := requireState(t, r, 3, "Blocked")
	if got := fact(t, r.stdout, "phase phase-01"); got != "Recovering (scope_violation)" {
		t.Errorf("phase-01 = %q, want Recovering (scope_violation)", got)
	}
	in := w.cli("inspect", string(id))
	if in.code != 0 {
		t.Fatalf("inspect = %d, stderr %q", in.code, in.stderr)
	}
	var line string
	for _, l := range strings.Split(in.stdout, "\n") {
		if strings.HasPrefix(l, "worktree rev-0001/phase-01/0001: ") {
			line = l
		}
	}
	// The HEAD is the base commit, which the integration ref reaches: only the two paths
	// are unpreserved.
	for _, want := range []string{"unpreserved=yes", "changes=2", "head-preserved=yes"} {
		if !strings.Contains(line, want) {
			t.Errorf("the Phase worktree line does not hold %q:\n%s", want, in.stdout)
		}
	}
	for _, want := range []string{
		"  change: added alpha/file.txt", "  change: added outside/file.txt",
		"  unpreserved: alpha/file.txt", "  unpreserved: outside/file.txt",
		"  warning: this worktree holds changes that no candidate preserves",
	} {
		if !strings.Contains(in.stdout, want) {
			t.Errorf("inspect does not show %q:\n%s", want, in.stdout)
		}
	}
	if strings.Contains(in.stdout, "reachable from no ref of Bellona") {
		t.Errorf("inspect says a commit is lost, but the HEAD is the base commit:\n%s", in.stdout)
	}
	if strings.Contains(bellonaRefs(t, repo), "/candidates/") {
		t.Errorf("a scope violation was snapshotted:\n%s", bellonaRefs(t, repo))
	}
}

// A commit that was made in a worktree, with the changes committed, leaves the worktree
// clean and its HEAD on a commit that no ref of Bellona reaches: removing the worktree
// loses the commit, although there is no changed path to list. inspect says so, and does not
// say that there are changes that no candidate preserves.
func TestInspectMarksACommitThatNoRefReaches(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("unit-tests"))
	scenario := writeFiles(map[string]string{"alpha/file.txt": "alpha\n", "outside/file.txt": "outside the scope\n"})
	r := w.cli("run", "--plan", planFile(t, scenario), "--repo", repo, "--trust-project", "Add the alpha file")
	id := requireState(t, r, 3, "Blocked")
	phaseWorktree := filepath.Join(w.stateRoot(), "runs", string(id), "worktrees", "rev-0001", "phase-01", "0001")
	gitrepo.Git(t, phaseWorktree, "add", "-A")
	gitrepo.Git(t, phaseWorktree, "-c", "commit.gpgsign=false", "commit", "--no-verify", "-q", "-m", "the Implementer's own commit")
	head := gitrepo.Git(t, phaseWorktree, "rev-parse", "HEAD")

	in := w.cli("inspect", string(id))
	if in.code != 0 {
		t.Fatalf("inspect = %d, stderr %q", in.code, in.stderr)
	}
	var line string
	for _, l := range strings.Split(in.stdout, "\n") {
		if strings.HasPrefix(l, "worktree rev-0001/phase-01/0001: ") {
			line = l
		}
	}
	for _, want := range []string{"exists=yes", "head=" + head, "head-preserved=no", "changes=0", "unpreserved=yes"} {
		if !strings.Contains(line, want) {
			t.Errorf("the Phase worktree line does not hold %q:\n%s", want, in.stdout)
		}
	}
	if want := "  warning: the commit " + head + " that this worktree's HEAD names is reachable from no ref of Bellona"; !strings.Contains(in.stdout, want) {
		t.Errorf("inspect does not warn about the commit (%q):\n%s", want, in.stdout)
	}
	for _, unwanted := range []string{"holds changes that no candidate preserves", "  unpreserved: ", "  change: "} {
		if strings.Contains(in.stdout, unwanted) {
			t.Errorf("inspect shows %q for a worktree with no changed path:\n%s", unwanted, in.stdout)
		}
	}
}

// The worktree lines of inspect for each way that work can be lost or can not be judged: the
// head-preserved field says yes, no or unknown ("-" for a worktree that is gone), the paths
// that no candidate holds are listed, and each cause has its own warning.
func TestWriteInspectionWorktreeFields(t *testing.T) {
	const head = "0123456789abcdef0123456789abcdef01234567"
	tests := []struct {
		name string
		w    engine.WorktreeInfo
		// field is the head-preserved value that the line must hold.
		field string
		// has and lacks are parts that the lines of the worktree must and must not hold.
		has, lacks []string
	}{
		{
			name:  "everything is preserved",
			w:     engine.WorktreeInfo{Exists: true, Head: head, HeadPreserved: true},
			field: "yes",
			lacks: []string{"warning:", "unpreserved:", "error:"},
		},
		{
			name:  "a commit that no ref reaches, nothing changed",
			w:     engine.WorktreeInfo{Exists: true, Head: head, Unpreserved: true},
			field: "no",
			has:   []string{"unpreserved=yes", "warning: the commit " + head + " that this worktree's HEAD names is reachable from no ref of Bellona"},
			lacks: []string{"holds changes", "  unpreserved: ", "could not be determined"},
		},
		{
			name: "changed paths that no candidate holds, the HEAD is preserved",
			w: engine.WorktreeInfo{
				Exists: true, Head: head, HeadPreserved: true, Unpreserved: true,
				Changes:          []engine.WorktreeChange{{Path: "a.txt", Status: "modified"}, {Path: "b.txt", Status: "added"}},
				UnpreservedPaths: []string{"b.txt"},
			},
			field: "yes",
			has:   []string{"changes=2", "  change: modified a.txt", "  change: added b.txt", "  unpreserved: b.txt", "warning: this worktree holds changes that no candidate preserves; removing it loses them"},
			lacks: []string{"  unpreserved: a.txt", "reachable from no ref"},
		},
		{
			name: "both a commit and changed paths",
			w: engine.WorktreeInfo{
				Exists: true, Head: head, Unpreserved: true,
				Changes:          []engine.WorktreeChange{{Path: "a.txt", Status: "added"}},
				UnpreservedPaths: []string{"a.txt"},
			},
			field: "no",
			has:   []string{"  unpreserved: a.txt", "reachable from no ref of Bellona", "holds changes that no candidate preserves"},
		},
		{
			name: "Git could not judge the worktree",
			w: engine.WorktreeInfo{
				Exists: true, Head: head, Unpreserved: true,
				Err: "the preservation of the worktree could not be judged: git failed",
			},
			field: "unknown",
			has:   []string{"unpreserved=yes", "warning: whether this worktree holds work that nothing preserves could not be determined", "  error: the preservation of the worktree could not be judged: git failed"},
			lacks: []string{"reachable from no ref", "holds changes"},
		},
		{
			name:  "the engine has no Git",
			w:     engine.WorktreeInfo{Exists: true, Err: "the engine has no Git (Options.GitPath is empty), so the worktree was not examined"},
			field: "unknown",
			has:   []string{"unpreserved=no", "  error: the engine has no Git"},
			lacks: []string{"warning:"},
		},
		{
			name:  "the worktree is gone",
			w:     engine.WorktreeInfo{Exists: false},
			field: "-",
			has:   []string{"exists=no", "head=-", "unpreserved=no"},
			lacks: []string{"warning:", "error:"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.w.Name, tt.w.Round, tt.w.Path = "integration", 1, "/state/worktrees/integration/0001"
			var out strings.Builder
			p := &printer{w: &out}
			writeInspection(p, engine.Inspection{Worktrees: []engine.WorktreeInfo{tt.w}})
			if p.err != nil {
				t.Fatal(p.err)
			}
			text := out.String()
			var line string
			for _, l := range strings.Split(text, "\n") {
				if strings.HasPrefix(l, "worktree integration/0001: ") {
					line = l
				}
			}
			if !strings.Contains(line, " head-preserved="+tt.field+" ") {
				t.Errorf("the worktree line does not hold head-preserved=%s:\n%s", tt.field, text)
			}
			for _, want := range tt.has {
				if !strings.Contains(text, want) {
					t.Errorf("the output does not hold %q:\n%s", want, text)
				}
			}
			for _, unwanted := range tt.lacks {
				if strings.Contains(text, unwanted) {
					t.Errorf("the output holds %q:\n%s", unwanted, text)
				}
			}
		})
	}
}

// A Run that is Blocked by its baseline resumes after the cause is fixed, and the
// plan file is not read again: the test removes it first.
func TestResumeAfterTheCauseWasFixedNeverReadsThePlanFile(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("marker"))
	marker := filepath.Join(t.TempDir(), "marker")
	w.setenv("BELLONA_TEST_MARKER", marker)
	plan := planFile(t, alpha, "unit-tests")
	r := w.cli("run", "--plan", plan, "--repo", repo, "--trust-project", "Add the alpha file")
	id := requireState(t, r, 3, "Blocked")
	if got := fact(t, r.stdout, "reason"); got != "baseline_failed" {
		t.Errorf("reason = %q, want baseline_failed", got)
	}
	if got := fact(t, r.stdout, "detail"); !strings.Contains(got, "marker") {
		t.Errorf("detail = %q, want it to name the failed check", got)
	}
	if got := fact(t, r.stdout, "next"); got != "fix the cause, then run: bellona resume "+string(id) {
		t.Errorf("next = %q", got)
	}

	// The cause persists: the Run blocks again, with the same reason.
	again := w.cli("resume", string(id))
	if requireState(t, again, 3, "Blocked") != id || fact(t, again.stdout, "reason") != "baseline_failed" {
		t.Errorf("a resume with the cause in place did not block again:\n%s", again.stdout)
	}

	if err := os.Remove(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("fixed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := w.cli("resume", string(id))
	requireState(t, done, 0, "Completed")
	ref := fact(t, done.stdout, "integration ref")
	if got := gitrepo.Git(t, repo, "rev-parse", ref); got != fact(t, done.stdout, "final commit") {
		t.Errorf("the ref names %s, the summary says %s", got, fact(t, done.stdout, "final commit"))
	}
	if strings.Contains(done.stderr, "no such file") {
		t.Errorf("resume looked for the plan file:\n%s", done.stderr)
	}
	if !strings.Contains(done.stderr, "type=RunResumed") {
		t.Errorf("stderr shows no RunResumed:\n%s", done.stderr)
	}
}

// The flags opt out of what M1b cannot honour for one Run, and a flag that is not
// given leaves the project file's value alone.
func TestFlagsDoNotOverrideWhatTheyWereNotGiven(t *testing.T) {
	w := newWorld(t)
	// The project asks for one Phase at a time and no review; the baseline fails
	// before any agent starts, which is enough to read the frozen policy.
	repo := repoWith(t, strings.Replace(projectConfig("marker"), `"execution": {"requirePlanApproval": false}`,
		`"execution": {"requirePlanApproval": false, "maxConcurrency": 1}`, 1))
	w.setenv("BELLONA_TEST_MARKER", filepath.Join(t.TempDir(), "absent"))
	r := w.cli("run", "--plan", planFile(t, alpha), "--repo", repo, "--trust-project", "request")
	id := requireState(t, r, 3, "Blocked")
	policy, err := os.ReadFile(filepath.Join(w.stateRoot(), "runs", string(id), "policy.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Decode(policy)
	if err != nil {
		t.Fatal(err)
	}
	if got := *cfg.Execution.MaxConcurrency; got != 1 {
		t.Errorf("maxConcurrency = %d, want the project's 1", got)
	}

	// An explicit flag wins.
	r = w.cli("run", "--plan", planFile(t, alpha), "--repo", repo, "--trust-project", "--max-concurrency", "2", "request")
	id = requireState(t, r, 3, "Blocked")
	policy, err = os.ReadFile(filepath.Join(w.stateRoot(), "runs", string(id), "policy.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err = config.Decode(policy); err != nil {
		t.Fatal(err)
	}
	if got := *cfg.Execution.MaxConcurrency; got != 2 {
		t.Errorf("maxConcurrency = %d, want the explicit 2", got)
	}
	if got := cfg.Agents.Planner.Runtime; got != "plan-file" {
		t.Errorf("the Planner's runtime = %q, want plan-file", got)
	}
}

// ---------------------------------------------------------------------------
// cancel, signals and reading a Run that executes
// ---------------------------------------------------------------------------

func TestCancelOfASuspendedRunIsRecordedDirectly(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("marker"))
	w.setenv("BELLONA_TEST_MARKER", filepath.Join(t.TempDir(), "absent"))
	r := w.cli("run", "--plan", planFile(t, alpha), "--repo", repo, "--trust-project", "request")
	id := requireState(t, r, 3, "Blocked")

	// status shows the suspension of a Blocked Run: the reason and the detail.
	st := w.cli("status", string(id))
	if st.code != 0 {
		t.Fatalf("status = %d, stderr:\n%s", st.code, st.stderr)
	}
	if got := fact(t, st.stdout, "state"); got != "Blocked" {
		t.Errorf("state = %q, want Blocked", got)
	}
	if got := fact(t, st.stdout, "reason"); got != "baseline_failed" {
		t.Errorf("reason = %q, want baseline_failed", got)
	}
	if got := fact(t, st.stdout, "detail"); !strings.Contains(got, "marker") {
		t.Errorf("detail = %q, want it to name the failed check, marker", got)
	}

	c := w.cli("cancel", string(id))
	if c.code != 0 {
		t.Fatalf("cancel = %d, stderr:\n%s", c.code, c.stderr)
	}
	if got := fact(t, c.stdout, "cancel"); !strings.HasPrefix(got, "recorded:") {
		t.Errorf("cancel = %q, want it to say the cancellation was recorded directly", got)
	}
	s := w.cli("status", string(id))
	if got := fact(t, s.stdout, "state"); got != "Cancelled" {
		t.Errorf("state = %q, want Cancelled", got)
	}
	if got := fact(t, s.stdout, "cancel reason"); got != "user_request" {
		t.Errorf("cancel reason = %q, want user_request", got)
	}
	// Cancelled is final: a second cancel and a resume are refused.
	if again := w.cli("cancel", string(id)); again.code != 1 || !strings.Contains(again.stderr, "already finished") {
		t.Errorf("a second cancel = %d, stderr %q", again.code, again.stderr)
	}
	if res := w.cli("resume", string(id)); res.code != 1 {
		t.Errorf("resume of a Cancelled Run = %d, want 1", res.code)
	}
}

func TestStatusOfARunThatDoesNotExist(t *testing.T) {
	w := newWorld(t)
	id, err := domain.NewRunID(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"status", string(id)}, {"inspect", string(id)}, {"logs", string(id)}, {"cancel", string(id)}, {"resume", string(id)}} {
		r := w.cli(args...)
		if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, string(id)) {
			t.Errorf("%v: status %d, stdout %q, stderr %q, want 1, nothing and the ID", args, r.code, r.stdout, r.stderr)
		}
	}
}

// held starts run with a plan whose Implementer waits at a barrier, waits until it
// is there, and returns the channel of the command's outcome, the run ID and the
// barrier. The Run is executing: the Implementer is Running.
func held(t *testing.T, w *world) (<-chan result, domain.RunID, *claudestub.Barrier) {
	t.Helper()
	repo := repoWith(t, projectConfig("unit-tests"))
	barrier := claudestub.NewBarrier(t, 1)
	scenario := alpha
	scenario.Barrier = barrier.Name()
	out := w.start("run", "--plan", planFile(t, scenario), "--repo", repo, "--trust-project", "Add the alpha file")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := barrier.Arrived(ctx); err != nil {
		t.Fatalf("the Implementer never reached the barrier: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(w.stateRoot(), "runs"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("the runs directory holds %d entries, %v, want 1", len(entries), err)
	}
	return out, domain.RunID(entries[0].Name()), barrier
}

// awaitExit waits for the outcome of a command that was started with start.
func awaitExit(t *testing.T, out <-chan result) result {
	t.Helper()
	select {
	case r := <-out:
		return r
	case <-time.After(2 * time.Minute):
		t.Fatal("the command did not end")
		return result{}
	}
}

// status, inspect and logs take no lock and work while run executes; SIGINT
// during run cancels the Run, which ends in state Cancelled and status 4.
func TestSignalCancelsTheRunWhileItIsReadable(t *testing.T) {
	w := newWorld(t)
	out, id, _ := held(t, w)

	s := w.cli("status", string(id))
	if s.code != 0 {
		t.Fatalf("status of a running Run = %d, stderr %q", s.code, s.stderr)
	}
	if got := fact(t, s.stdout, "state"); got != "Executing" {
		t.Errorf("state = %q, want Executing", got)
	}
	if got := fact(t, s.stdout, "phase phase-01"); got != "Running" {
		t.Errorf("phase-01 = %q, want Running", got)
	}
	in := w.cli("inspect", string(id))
	if in.code != 0 {
		t.Fatalf("inspect of a running Run = %d, stderr %q", in.code, in.stderr)
	}
	// The barrier can be reached before the loop has committed AttemptStarted, so
	// the Attempt is Scheduled or Running; its Phase and its worktree are committed
	// and created before the stub starts.
	var attempt string
	for _, line := range strings.Split(in.stdout, "\n") {
		if strings.HasPrefix(line, "attempt ") && strings.Contains(line, "role=implementer") {
			attempt = line
		}
	}
	if !strings.Contains(attempt, "phase=phase-01 state=Running") && !strings.Contains(attempt, "phase=phase-01 state=Scheduled") {
		t.Errorf("inspect of a running Run shows no Scheduled or Running Implementer of phase-01:\n%s", in.stdout)
	}
	if want := "worktree rev-0001/phase-01/0001:"; !strings.Contains(in.stdout, want) {
		t.Errorf("inspect of a running Run does not show %q:\n%s", want, in.stdout)
	}
	if l := w.cli("logs", string(id)); l.code != 0 || !strings.Contains(l.stdout, "stdout.log") {
		t.Errorf("logs of a running Run = %d:\n%s%s", l.code, l.stdout, l.stderr)
	}

	// Another process cannot resume, or take, a Run that is executing.
	if res := w.cli("resume", string(id)); res.code != 1 || !strings.Contains(res.stderr, "locked") {
		t.Errorf("resume of an executing Run = %d, stderr %q, want 1 and the lock", res.code, res.stderr)
	}

	w.signals <- syscall.SIGINT
	r := awaitExit(t, out)
	requireState(t, r, 4, "Cancelled")
	if !strings.Contains(r.stderr, "received interrupt: cancelling the Run") {
		t.Errorf("stderr does not report the signal:\n%s", r.stderr)
	}
	if got := fact(t, r.stdout, "cancel reason"); got != "user_request" {
		t.Errorf("cancel reason = %q, want user_request", got)
	}
	if hasFact(r.stdout, "final commit") {
		t.Errorf("a cancelled Run shows a final commit:\n%s", r.stdout)
	}
}

func TestSIGTERMCancelsTheRunToo(t *testing.T) {
	w := newWorld(t)
	out, _, _ := held(t, w)
	w.signals <- syscall.SIGTERM
	r := awaitExit(t, out)
	requireState(t, r, 4, "Cancelled")
	if !strings.Contains(r.stderr, "received terminated: cancelling the Run") {
		t.Errorf("stderr does not report the signal:\n%s", r.stderr)
	}
}

// cancel from another process: the request file reaches the control loop of the
// process that executes the Run, which cancels it (R-CLI-08).
func TestCancelReachesARunThatAnotherProcessExecutes(t *testing.T) {
	w := newWorld(t)
	out, id, _ := held(t, w)

	c := w.cli("cancel", string(id))
	if c.code != 0 {
		t.Fatalf("cancel = %d, stderr:\n%s", c.code, c.stderr)
	}
	if got := fact(t, c.stdout, "cancel"); !strings.HasPrefix(got, "requested:") {
		t.Errorf("cancel = %q, want it to say the request was written", got)
	}
	if _, err := os.Stat(filepath.Join(w.stateRoot(), "runs", string(id), "cancel-request.json")); err != nil {
		t.Errorf("no request file: %v", err)
	}
	r := awaitExit(t, out)
	requireState(t, r, 4, "Cancelled")
	if !strings.Contains(r.stderr, "a cancellation request was found") {
		t.Errorf("the running process did not report the request:\n%s", r.stderr)
	}
}

// A second signal while the Run is being cancelled does not start a second
// cancellation; the command still ends with status 4. The channel holds one
// signal, so neither send blocks; whether the watcher takes the second one before
// the command ends is not decided, and only the number of cancellations is.
func TestASecondSignalStartsNoSecondCancellation(t *testing.T) {
	w := newWorld(t)
	out, _, _ := held(t, w)
	w.signals <- syscall.SIGINT
	w.signals <- syscall.SIGINT
	r := awaitExit(t, out)
	requireState(t, r, 4, "Cancelled")
	if n := strings.Count(r.stderr, "bellona: received interrupt: cancelling the Run"); n != 1 {
		t.Errorf("the command started %d cancellations, want 1:\n%s", n, r.stderr)
	}
	if n := strings.Count(r.stderr, `msg="cancelling the Run"`); n != 1 {
		t.Errorf("the engine started %d cancellations, want 1:\n%s", n, r.stderr)
	}
}
