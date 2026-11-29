package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/runtime/planfile"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/testutil/fakeclock"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// Helpers for the tests of the workspace pipeline (phases 8 to 14 of M1b): a Git
// repository that the user owns, an engine with Git, the fake runtime and the
// plan runtime of a hand-written plan, a configuration that M1b can honour, and
// the checks that the user's repository is left as it was.

// pipelineStart is the time at which the fake clock of the pipeline tests starts.
var pipelineStart = time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)

// pipelineConfig returns the effective configuration of the pipeline tests,
// which M1b can honour: no plan approval, no independent review, the phased
// strategy, a Planner served by the plan runtime, and the named commands
// unit-tests, lint and deps, which are sh scripts (test data). unit-tests is the
// only required check. mods change the resolved configuration.
func pipelineConfig(t testing.TB, mods ...func(*config.Config)) config.Config {
	t.Helper()
	no := false
	layer := config.Config{
		SchemaVersion: config.SchemaVersion,
		Agents:        config.Agents{Planner: &config.Agent{Runtime: planfile.Name}},
		Execution:     config.Execution{RequirePlanApproval: &no},
		Commands: map[string]config.Command{
			"unit-tests": {Argv: []string{"sh", "-c", "exit 0"}},
			"lint":       {Argv: []string{"sh", "-c", "exit 0"}},
			"deps":       {Argv: []string{"sh", "-c", "exit 0"}},
		},
		Verification: config.Verification{IndependentReview: "none", RequiredChecks: []string{"unit-tests"}},
	}
	cfg, err := config.Resolve(config.Inputs{User: &layer})
	if err != nil {
		t.Fatal(err)
	}
	for _, mod := range mods {
		mod(&cfg)
	}
	return cfg
}

// plannerHook is Options.PlannerRuntime for the tests: like the command line it
// builds the runtime with planfile.New, and it records a copy of the bytes of
// every call, so that a test proves which bytes the engine passed. wrap, when set,
// replaces the runtime that planfile.New returned, and err makes the call fail.
type plannerHook struct {
	mu    sync.Mutex
	calls [][]byte
	wrap  func(agent.Runtime) agent.Runtime
	err   error
}

func (h *plannerHook) build(plan []byte) (agent.Runtime, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, slices.Clone(plan))
	if h.err != nil {
		return nil, h.err
	}
	rt, err := planfile.New(plan)
	if err != nil {
		return nil, err
	}
	if h.wrap != nil {
		return h.wrap(rt), nil
	}
	return rt, nil
}

// received returns the bytes of every call so far.
func (h *plannerHook) received() [][]byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.calls)
}

// renamedRuntime is a plan runtime that describes itself with another name.
type renamedRuntime struct {
	agent.Runtime
	name string
}

func (r renamedRuntime) Describe(ctx context.Context) (agent.Description, error) {
	d, err := r.Runtime.Describe(ctx)
	d.Name = r.name
	return d, err
}

// pipeline is an engine on a fake clock, with Git and the plan runtime hook, and
// the user's repository, a temporary Git repository with one commit on main. The
// configuration is pipelineConfig. The embedded env gives the state root, the
// engine, the fake runtime and the helpers of the M1a tests.
type pipeline struct {
	*env
	fc      *fakeclock.Clock
	repo    string // the user's repository, a directory under t.TempDir()
	planner *plannerHook
	// base are the options that every engine of the pipeline gets: the fake clock,
	// Git with its isolated environment, the command environment and the plan
	// runtime hook.
	base func(*Options)
	// hold, when set, is a Run state in which the driver of every Run that create
	// or open returns stops (holdDriverAt), so that a test of an earlier part of the
	// workflow stays valid when a later part is added to the driver.
	hold domain.RunState
}

// newPipeline makes a pipeline whose engine has rt as its runtime (nil means
// none), GitPath "git" with the isolated Git environment of gitrepo, one fake
// clock for Clock and After, and the plannerHook as PlannerRuntime. mods change
// the Options last, so a test removes GitPath or PlannerRuntime that way.
func newPipeline(t *testing.T, rt *fake.Runtime, mods ...func(*Options)) *pipeline {
	t.Helper()
	fc := fakeclock.New(pipelineStart)
	hook := &plannerHook{}
	gitEnv := gitrepo.Env(t)
	commandEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	base := func(o *Options) {
		o.Clock, o.After = fc.Now, fc.After
		o.GitPath, o.GitEnv = "git", gitEnv
		o.CommandEnv = commandEnv
		o.PlannerRuntime = hook.build
	}
	v := newEnv(t, rt, append([]func(*Options){base}, mods...)...)
	v.cfg = pipelineConfig(t)
	return &pipeline{env: v, fc: fc, repo: gitrepo.New(t), planner: hook, base: base}
}

// engine returns another engine on the state root of the pipeline, for a test that
// opens a Run again. It has the options of the pipeline, which the engine of
// env.another lacks (Git, the command environment, the fake clock and the plan
// runtime hook), and mods change them last.
func (p *pipeline) engine(mods ...func(*Options)) *Engine {
	p.t.Helper()
	return p.another(append([]func(*Options){p.base}, mods...)...)
}

// shell is a command that runs the script with sh -c: test data, since the
// commands of a configuration are trusted definitions.
func shell(script string) config.Command {
	return config.Command{Argv: []string{"sh", "-c", script}}
}

// withCommands returns a modification of the configuration that defines the
// commands, replacing a command of the same name, and sets the workspace.setup
// commands and the required checks.
func withCommands(setup, checks []string, commands map[string]config.Command) func(*config.Config) {
	return func(c *config.Config) {
		for name, cmd := range commands {
			c.Commands[name] = cmd
		}
		c.Workspace.Setup = setup
		c.Verification.RequiredChecks = checks
	}
}

// execute drives the Run to the point where it is settled and fails the test on an
// error.
func execute(t testing.TB, run *Run) projection.State {
	t.Helper()
	s, err := run.Execute(testCtx(t))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return s
}

// readEvidence decodes the evidence record that lies in the Run-relative
// directory of one run of a command. It reads the file directly and uses no
// storage code.
func readEvidence(t testing.TB, runDir, dir string) artifact.CheckEvidence {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.CheckEvidencePath(dir))))
	if err != nil {
		t.Fatal(err)
	}
	ev, err := artifact.DecodeCheckEvidence(data)
	if err != nil {
		t.Fatalf("the evidence in %s does not decode: %v\n%s", dir, err, data)
	}
	return ev
}

// readCheckLog returns the bytes of one log of a run of a command, from the
// Run-relative directory of the run.
func readCheckLog(t testing.TB, runDir, dir string, name domain.LogName) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.CheckLogPath(dir, name))))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// evidenceDir returns the Run-relative directory of the run that an evidence
// reference names.
func evidenceDir(ref domain.ArtifactRef) string {
	return strings.TrimSuffix(ref.Path, "/"+domain.CheckEvidenceName)
}

// params returns the parameters of a Create with the repository of the pipeline
// and the plan (nil for a Run whose Planner the engine's runtime serves).
func (p *pipeline) params(plan []byte) CreateParams {
	return CreateParams{Request: testRequest, Config: p.cfg, Repository: p.repo, Plan: plan}
}

// create makes a Run with the repository and the plan, fails the test when
// Create refuses, and closes the Run when the test ends.
func (p *pipeline) create(plan []byte) *Run {
	p.t.Helper()
	run, err := p.eng.Create(testCtx(p.t), p.params(plan))
	if err != nil {
		p.t.Fatalf("Create: %v", err)
	}
	closeAtEnd(p.t, run)
	p.pinDriver(run)
	return run
}

// pinDriver pins the driver of the Run to the state of p.hold, when it is set.
func (p *pipeline) pinDriver(run *Run) {
	p.t.Helper()
	if p.hold == "" {
		return
	}
	if err := run.holdDriverAt(testCtx(p.t), p.hold); err != nil {
		p.t.Fatalf("holdDriverAt(%s): %v", p.hold, err)
	}
}

// open opens a Run with the engine and closes it when the test ends, like env.open,
// and pins its driver to the state of p.hold, when it is set.
func (p *pipeline) open(eng *Engine, id domain.RunID, params OpenParams) (*Run, OpenReport) {
	p.t.Helper()
	run, rep := p.env.open(eng, id, params)
	p.pinDriver(run)
	return run, rep
}

// refusal is a Create that was refused, for the checks on its error.
type refusal struct {
	t   testing.TB
	err error
}

// mentions fails the test unless the message of the error holds every text.
func (r refusal) mentions(texts ...string) {
	r.t.Helper()
	for _, text := range texts {
		if !strings.Contains(r.err.Error(), text) {
			r.t.Errorf("the error does not mention %q: %v", text, r.err)
		}
	}
}

// refuse calls Create with params and fails the test unless it refuses the Run
// with an error that matches every kind in want, before anything was written: the
// state root holds no Run directory. It returns the refusal.
func (p *pipeline) refuse(params CreateParams, want ...error) refusal {
	p.t.Helper()
	run, err := p.eng.Create(testCtx(p.t), params)
	if err == nil {
		closeAtEnd(p.t, run)
		p.t.Fatal("Create succeeded, want a refusal")
	}
	for _, w := range want {
		if !errors.Is(err, w) {
			p.t.Errorf("Create: %v\n does not match %v", err, w)
		}
	}
	requireNoRunDirectory(p.t, p.env)
	p.t.Logf("Create refused: %v", err)
	return refusal{t: p.t, err: err}
}

// workspaceRoot returns the directory that holds the worktrees of the Run, from
// its manifest.
func (p *pipeline) workspaceRoot(run *Run) string {
	p.t.Helper()
	return readManifest(p.t, p.runDir(run.ID())).Repository.WorkspaceRoot
}

// worktreeRound returns the path of round n of the worktree that name names
// (domain.IntegrationWorktree, domain.FinalWorktree or domain.PhaseWorktree) in the
// workspace root of the Run. The worktree need not exist.
func (p *pipeline) worktreeRound(run *Run, name string, n int) string {
	p.t.Helper()
	return filepath.Join(p.workspaceRoot(run), filepath.FromSlash(domain.RoundWorktree(name, n)))
}

// worktreeRounds lists the rounds of the worktree that name names that exist on
// disk as an entry of any kind, in ascending order: the entries of
// <workspace root>/<name> whose names are four-digit round numbers. It is empty
// when the directory does not exist.
func (p *pipeline) worktreeRounds(run *Run, name string) []int {
	p.t.Helper()
	entries, err := os.ReadDir(filepath.Join(p.workspaceRoot(run), filepath.FromSlash(name)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		p.t.Fatal(err)
	}
	rounds := []int{}
	for _, e := range entries {
		if n, err := strconv.Atoi(e.Name()); err == nil && len(e.Name()) == 4 && n >= 1 && fmt.Sprintf("%04d", n) == e.Name() {
			rounds = append(rounds, n)
		}
	}
	slices.Sort(rounds)
	return rounds
}

// loopOf returns a loop over the directory of a Run, for a test of a helper of the
// loop that reads the projected state, the manifest and the store: the Run is
// closed, its store is opened again, and the state is the replay of its journal.
// It is the state that an Open would hand to the control loop. The Run must be
// settled, with no job or worker running.
func (p *pipeline) loopOf(run *Run) *loop {
	p.t.Helper()
	id := run.ID()
	if err := run.Close(testCtx(p.t)); err != nil {
		p.t.Fatalf("Close: %v", err)
	}
	runDir := p.runDir(id)
	store, err := storage.OpenRun(runDir, storage.Options{})
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { _ = store.Close() })
	journal, err := store.LoadJournal()
	if err != nil {
		p.t.Fatal(err)
	}
	state, err := projection.Replay(journal.Events)
	if err != nil {
		p.t.Fatal(err)
	}
	return &loop{eng: p.eng, id: id, store: store, state: state, manifest: readManifest(p.t, runDir)}
}

// integrationWorktree returns the integration worktree of a prepared Run: the
// workspace that the evidence listed by RunPrepared records, and, when RunPrepared
// lists none, the highest-numbered round that exists. It reads the journal and the
// evidence from disk and uses no code of the engine, so a test of the engine's own
// lookup (preparedWorktree) has an oracle. It fails the test for a Run that is not
// prepared or has no integration worktree.
func (p *pipeline) integrationWorktree(run *Run) string {
	p.t.Helper()
	runDir := p.runDir(run.ID())
	for _, ev := range readEvents(p.t, runDir) {
		prepared, ok := ev.Payload.(domain.RunPrepared)
		if !ok {
			continue
		}
		if len(prepared.Evidence) > 0 {
			return readEvidence(p.t, runDir, evidenceDir(prepared.Evidence[0])).Workspace
		}
		rounds := p.worktreeRounds(run, domain.IntegrationWorktree)
		if len(rounds) == 0 {
			p.t.Fatal("the Run is prepared without evidence and has no integration worktree")
		}
		return p.worktreeRound(run, domain.IntegrationWorktree, rounds[len(rounds)-1])
	}
	p.t.Fatal("the Run is not prepared: the journal has no RunPrepared")
	return ""
}

// planBytes encodes the plan in the compact form that a user's file might have;
// the engine freezes the canonical indented form instead.
func planBytes(t testing.TB, plan artifact.Plan) []byte {
	t.Helper()
	data, err := strictjson.Encode(plan)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// canonicalPlan returns the bytes that the engine freezes for a plan: the
// indented encoding of the decoded plan.
func canonicalPlan(t testing.TB, plan []byte) []byte {
	t.Helper()
	decoded, err := artifact.DecodePlan(plan)
	if err != nil {
		t.Fatal(err)
	}
	data, err := strictjson.EncodeIndent(decoded)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// samplePlan returns a valid plan of two Phases, phase-01 and, depending on
// it, phase-02, whose verificationRefs name commands of pipelineConfig. mods
// change it.
func samplePlan(mods ...func(*artifact.Plan)) artifact.Plan {
	phase := func(id domain.PhaseID, dir string, deps ...domain.PhaseID) artifact.PlanPhase {
		return artifact.PlanPhase{
			ID: id, Title: "Add " + dir, Goal: "Add the files of " + dir,
			DependsOn:    append([]domain.PhaseID{}, deps...),
			ChangeScope:  []string{dir + "/**"},
			ContextFiles: []string{"README.md"},
			Steps:        []artifact.PlanStep{{File: dir + "/file.txt", Action: artifact.StepCreate, Detail: "Write the file"}},
			Constraints:  []string{},
			AcceptanceCriteria: []artifact.AcceptanceCriterion{
				{ID: "AC-01", Description: "The file exists", VerifiedBy: []string{"unit-tests"}},
			},
			VerificationRefs: []string{"unit-tests", "lint"},
		}
	}
	plan := artifact.Plan{
		SchemaVersion: artifact.PlanSchemaVersion,
		Phases:        []artifact.PlanPhase{phase(phase1, "alpha"), phase(phase2, "beta", phase1)},
	}
	for _, mod := range mods {
		mod(&plan)
	}
	return plan
}

// moveToPlanning takes a Created Run to Planning through the commit path with the
// events that the workflow driver will commit, RunPrepared at the base commit and
// StrategySelected, and returns the base commit. The M1b tests of the Planner
// reach Planning this way until the driver does it.
func moveToPlanning(t testing.TB, run *Run, base domain.CommitID) {
	t.Helper()
	mustPropose(t, run, domain.RunPrepared{BaseCommit: base, Evidence: []domain.ArtifactRef{}})
	mustPropose(t, run, domain.StrategySelected{})
}

// ---------------------------------------------------------------------------
// The user's repository
// ---------------------------------------------------------------------------

// repoMark is what a test records about a repository to prove, later, that Bellona
// left it as it was: its files, including everything under .git, byte for byte,
// all refs, HEAD and the branch that HEAD points at. Reading the repository
// through Git for the marks must not change it, so the Git commands of
// markRepo are read-only and the files are read last.
type repoMark struct {
	files  map[string][]byte
	refs   string
	head   string
	branch string
}

// markRepo records the repository at dir.
func markRepo(t testing.TB, dir string) repoMark {
	t.Helper()
	return repoMark{
		refs:   gitrepo.Git(t, dir, "for-each-ref"),
		head:   gitrepo.Git(t, dir, "rev-parse", "HEAD"),
		branch: gitrepo.Git(t, dir, "symbolic-ref", "-q", "HEAD"),
		files:  fileSet(t, dir),
	}
}

// requireUnchanged fails the test unless the repository at dir equals the mark:
// no file of the working tree, of the index or of .git was written, created or
// removed, no ref was created or moved, and HEAD and the branch did not move.
func (m repoMark) requireUnchanged(t testing.TB, dir string) {
	t.Helper()
	now := markRepo(t, dir)
	if now.head != m.head || now.branch != m.branch {
		t.Errorf("HEAD moved: %s on %s, was %s on %s", now.head, now.branch, m.head, m.branch)
	}
	if now.refs != m.refs {
		t.Errorf("the refs changed:\n%s\nwere:\n%s", now.refs, m.refs)
	}
	sameFiles(t, "the user's repository", m.files, now.files)
}

// requireCheckoutUntouched fails the test unless the user's checkout at dir is as
// the mark recorded it, apart from what Bellona may write into the repository's
// Git directory: refs below refs/bellona/, the administrative files of its linked
// worktrees (.git/worktrees) and objects. HEAD, the branch, every ref outside
// refs/bellona/, the index, the hooks, the configuration and every working file
// are compared byte for byte, and Git reports no change in the working tree.
func requireCheckoutUntouched(t testing.TB, dir string, m repoMark) {
	t.Helper()
	now := markRepo(t, dir)
	if now.head != m.head || now.branch != m.branch {
		t.Errorf("HEAD moved: %s on %s, was %s on %s", now.head, now.branch, m.head, m.branch)
	}
	outside := func(refs string) []string {
		var kept []string
		for _, line := range strings.Split(refs, "\n") {
			if !strings.Contains(line, "\trefs/bellona/") {
				kept = append(kept, line)
			}
		}
		return kept
	}
	if !slices.Equal(outside(now.refs), outside(m.refs)) {
		t.Errorf("the refs outside refs/bellona/ changed:\n%s\nwere:\n%s", now.refs, m.refs)
	}
	bellonaOnly := func(files map[string][]byte) map[string][]byte {
		kept := make(map[string][]byte, len(files))
		for name, data := range files {
			switch {
			case name == ".git/worktrees/" || strings.HasPrefix(name, ".git/worktrees/"),
				name == ".git/refs/bellona/" || strings.HasPrefix(name, ".git/refs/bellona/"),
				name == ".git/logs/refs/bellona/" || strings.HasPrefix(name, ".git/logs/refs/bellona/"),
				name == ".git/objects/" || strings.HasPrefix(name, ".git/objects/"):
			default:
				kept[name] = data
			}
		}
		return kept
	}
	sameFiles(t, "the user's checkout", bellonaOnly(m.files), bellonaOnly(now.files))
	if status := gitrepo.Git(t, dir, "status", "--porcelain"); status != "" {
		t.Errorf("the user's working tree has changes:\n%s", status)
	}
}

// requireNoBellonaRef fails the test when the repository holds a ref below
// refs/bellona/.
func requireNoBellonaRef(t testing.TB, dir string) {
	t.Helper()
	if refs := gitrepo.Git(t, dir, "for-each-ref", "refs/bellona/"); refs != "" {
		t.Errorf("the repository holds Bellona refs:\n%s", refs)
	}
}

// hookNames are the hooks that repoWithHooks installs: one for every Git
// operation that Bellona's commands could trigger, traditional hooks only (the
// workspace package has its own guard test for the configuration-based ones).
var hookNames = []string{
	"pre-commit", "prepare-commit-msg", "commit-msg", "post-commit", "post-checkout",
	"post-merge", "post-index-change", "reference-transaction",
}

// repoWithHooks makes a repository whose hooks leave a mark: each appends its name
// and arguments to the returned marks file, which lies outside the repository. A
// Git process of Bellona that ran a hook would leave a line. It returns the
// repository and the marks file.
func repoWithHooks(t testing.TB) (repo, marks string) {
	t.Helper()
	repo = gitrepo.New(t)
	marks = filepath.Join(t.TempDir(), "marks")
	for _, name := range hookNames {
		script := "#!/bin/sh\necho \"" + name + " $*\" >> '" + marks + "'\n"
		path := filepath.Join(repo, ".git", "hooks", name)
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return repo, marks
}

// hookMarks returns what the hooks of repoWithHooks wrote: empty when none ran.
func hookMarks(t testing.TB, marks string) string {
	t.Helper()
	data, err := os.ReadFile(marks)
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatal(err)
	}
	return strings.TrimSpace(string(data))
}
