package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/runtime/planfile"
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
}

// newPipeline makes a pipeline whose engine has rt as its runtime (nil means
// none), GitPath "git" with the isolated Git environment of gitrepo, one fake
// clock for Clock and After, and the plannerHook as PlannerRuntime. mods change
// the Options last, so a test removes GitPath or PlannerRuntime that way.
func newPipeline(t *testing.T, rt *fake.Runtime, mods ...func(*Options)) *pipeline {
	t.Helper()
	fc := fakeclock.New(pipelineStart)
	hook := &plannerHook{}
	opts := []func(*Options){func(o *Options) {
		o.Clock, o.After = fc.Now, fc.After
		o.GitPath, o.GitEnv = "git", gitrepo.Env(t)
		o.PlannerRuntime = hook.build
	}}
	v := newEnv(t, rt, append(opts, mods...)...)
	v.cfg = pipelineConfig(t)
	return &pipeline{env: v, fc: fc, repo: gitrepo.New(t), planner: hook}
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
	return run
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
