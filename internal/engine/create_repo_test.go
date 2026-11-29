package engine

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/manifest"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/runtime/planfile"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
	"github.com/shutx-net/bellona/internal/workspace"
)

// Create for a Git repository and a hand-written plan (M1b): the gates, the
// repository and plan records of the manifest, and the Planner-only plan runtime
// (SPEC §8, §12.4, §13, §14, §18; R-WS-01, R-WS-02, R-CFG-02).

// resolvedPath returns the path with its symbolic links resolved, which is how
// Git reports the top level of a repository.
func resolvedPath(t testing.TB, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// headOf returns the commit that HEAD names in the repository.
func headOf(t testing.TB, repo string) domain.CommitID {
	t.Helper()
	return domain.CommitID(gitrepo.Git(t, repo, "rev-parse", "HEAD"))
}

// withoutPlanRuntime removes the Planner's runtime setting of the configuration,
// for a Run whose Planner the engine's runtime serves.
func (p *pipeline) withoutPlanRuntime() { p.cfg.Agents.Planner = nil }

func TestCreateRepositoryRecordsTheRepository(t *testing.T) {
	t.Run("the manifest records the repository and Create writes nothing into it", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		before := markRepo(t, p.repo)

		run := p.create(nil)

		before.requireUnchanged(t, p.repo)
		requireNoBellonaRef(t, p.repo)
		runDir := p.runDir(run.ID())
		m := readManifest(t, runDir)
		want := manifest.RepositoryRecord{
			Root:           resolvedPath(t, p.repo),
			BaseCommit:     headOf(t, p.repo),
			BaseRef:        "refs/heads/main",
			IntegrationRef: "refs/bellona/runs/" + string(run.ID()) + "/integration",
			WorkspaceRoot:  filepath.Join(runDir, "worktrees"),
		}
		if m.Repository != want {
			t.Errorf("the manifest records the repository as %+v, want %+v", m.Repository, want)
		}
		if m.Repository.IntegrationRef != domain.IntegrationRef(run.ID()) {
			t.Errorf("the integration ref is %q, want domain.IntegrationRef", m.Repository.IntegrationRef)
		}
		if !m.Plan.IsZero() || len(m.Runtimes) != 1 || m.Runtimes[0].Name != "fake" {
			t.Errorf("a Run without a plan records the plan %+v and the runtimes %+v", m.Plan, m.Runtimes)
		}
		// Create makes no worktree: the workspace root does not exist yet.
		if _, err := os.Stat(want.WorkspaceRoot); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the workspace root exists after Create: %v", err)
		}
		if p.rt.Starts() != 0 {
			t.Errorf("the runtime was started %d times", p.rt.Starts())
		}
	})

	t.Run("a directory inside the repository names it, and a detached HEAD has no base ref", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		sub := filepath.Join(p.repo, "docs", "deep")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		gitrepo.Git(t, p.repo, "checkout", "-q", "--detach")
		p.repo = sub
		run := p.create(nil)
		m := readManifest(t, p.runDir(run.ID()))
		if m.Repository.Root != resolvedPath(t, filepath.Dir(filepath.Dir(sub))) {
			t.Errorf("the repository root is %q, want the top level of the working tree", m.Repository.Root)
		}
		if m.Repository.BaseRef != "" || m.Repository.BaseCommit != headOf(t, sub) {
			t.Errorf("a detached HEAD records the base ref %q and the base commit %q", m.Repository.BaseRef, m.Repository.BaseCommit)
		}
	})

	t.Run("a Run without a runtime may name a repository", func(t *testing.T) {
		p := newPipeline(t, nil)
		p.withoutPlanRuntime()
		run := p.create(nil)
		m := readManifest(t, p.runDir(run.ID()))
		if m.Repository.Root == "" || len(m.Runtimes) != 0 || len(m.Agents) != 0 {
			t.Errorf("the manifest records %+v, runtimes %+v, agents %+v", m.Repository, m.Runtimes, m.Agents)
		}
	})

	t.Run("a Run without a repository has none, and no gate applies to it", func(t *testing.T) {
		v := newEnv(t, completing(t)) // the default configuration needs plan approval and a review: M1b gates
		run := v.create()
		m := readManifest(t, v.runDir(run.ID()))
		if m.Repository != (manifest.RepositoryRecord{}) || !m.Plan.IsZero() {
			t.Errorf("a Run created as in M1a records the repository %+v and the plan %+v", m.Repository, m.Plan)
		}
	})
}

func TestCreateRepositoryRefusals(t *testing.T) {
	t.Run("an engine without Git", func(t *testing.T) {
		p := newPipeline(t, completing(t), func(o *Options) { o.GitPath, o.GitEnv = "", nil })
		p.withoutPlanRuntime()
		p.refuse(p.params(nil), ErrNoRepository)
	})

	t.Run("a directory that is not absolute", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		params := p.params(nil)
		params.Repository = "relative/dir"
		p.refuse(params, ErrNoRepository)
	})

	t.Run("a directory that is not a repository", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		params := p.params(nil)
		params.Repository = t.TempDir()
		p.refuse(params, ErrNoRepository, workspace.ErrGit)
	})

	t.Run("a directory that does not exist", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		params := p.params(nil)
		params.Repository = filepath.Join(t.TempDir(), "missing")
		p.refuse(params)
	})

	t.Run("a repository without a commit", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		empty := t.TempDir()
		gitrepo.Git(t, empty, "init", "-q", "-b", "main")
		params := p.params(nil)
		params.Repository = empty
		p.refuse(params, ErrNoRepository, workspace.ErrNoCommit).mentions("no commit")
	})

	t.Run("a Git executable that cannot start", func(t *testing.T) {
		p := newPipeline(t, completing(t), func(o *Options) { o.GitPath = filepath.Join(t.TempDir(), "no-such-git") })
		p.withoutPlanRuntime()
		if r := p.refuse(p.params(nil)); errors.Is(r.err, ErrNoRepository) {
			t.Errorf("a Git that cannot start is no missing repository: %v", r.err)
		}
	})

	t.Run("an Options.GitPath that is neither absolute nor a bare name", func(t *testing.T) {
		if _, err := New(Options{StateRoot: t.TempDir(), GitPath: "relative/git"}); err == nil {
			t.Error("New accepted a relative Git path")
		}
		if e, err := New(Options{StateRoot: t.TempDir()}); err != nil || e.git != nil {
			t.Errorf("an engine without GitPath has a workspace manager: %v, %v", e.git, err)
		}
		if e, err := New(Options{StateRoot: t.TempDir(), GitPath: "git", GitEnv: gitrepo.Env(t)}); err != nil || e.git == nil {
			t.Errorf("an engine with GitPath has no workspace manager: %v", err)
		}
	})
}

// R-WS-01: a dirty working tree is refused by default; ignored files do not
// count; the configuration can allow it, and then the manifest records it.
func TestCreateRefusesADirtyRepository(t *testing.T) {
	dirtiers := []struct {
		name  string
		dirty func(t *testing.T, repo string)
	}{
		{"a modified tracked file", func(t *testing.T, repo string) {
			writeFile(t, filepath.Join(repo, "README.md"), "changed\n")
		}},
		{"an untracked file", func(t *testing.T, repo string) {
			writeFile(t, filepath.Join(repo, "notes.txt"), "scratch\n")
		}},
		{"a staged new file", func(t *testing.T, repo string) {
			writeFile(t, filepath.Join(repo, "staged.txt"), "staged\n")
			gitrepo.Git(t, repo, "add", "staged.txt")
		}},
		{"a deleted tracked file", func(t *testing.T, repo string) {
			if err := os.Remove(filepath.Join(repo, "README.md")); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range dirtiers {
		t.Run(tc.name, func(t *testing.T) {
			p := newPipeline(t, completing(t))
			p.withoutPlanRuntime()
			tc.dirty(t, p.repo)
			before := markRepo(t, p.repo)
			p.refuse(p.params(nil), ErrDirtyRepository).mentions("requireCleanRepository")
			before.requireUnchanged(t, p.repo)
		})
	}

	t.Run("ignored files do not count", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		writeFile(t, filepath.Join(p.repo, ".gitignore"), "*.log\nbuild/\n")
		gitrepo.Git(t, p.repo, "add", ".gitignore")
		gitrepo.Git(t, p.repo, "commit", "-q", "-m", "Ignore logs")
		writeFile(t, filepath.Join(p.repo, "debug.log"), "noise\n")
		if err := os.MkdirAll(filepath.Join(p.repo, "build"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(p.repo, "build", "out.bin"), "binary\n")
		run := p.create(nil)
		if m := readManifest(t, p.runDir(run.ID())); m.Repository.Dirty {
			t.Error("the manifest records a dirty repository for a clean one with ignored files")
		}
	})

	t.Run("requireCleanRepository false allows it and the manifest records it", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		no := false
		p.cfg.Workspace.RequireCleanRepository = &no
		writeFile(t, filepath.Join(p.repo, "README.md"), "uncommitted\n")
		writeFile(t, filepath.Join(p.repo, "notes.txt"), "scratch\n")
		before := markRepo(t, p.repo)
		run := p.create(nil)
		m := readManifest(t, p.runDir(run.ID()))
		if !m.Repository.Dirty || m.Repository.BaseCommit != headOf(t, p.repo) {
			t.Errorf("the manifest records dirty %v and the base %s, want true and HEAD", m.Repository.Dirty, m.Repository.BaseCommit)
		}
		before.requireUnchanged(t, p.repo) // the uncommitted work is never overwritten or discarded
	})

	t.Run("a clean repository passes with the default", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		if clean := p.cfg.Workspace.RequireCleanRepository; clean == nil || !*clean {
			t.Fatal("the pipeline configuration does not require a clean repository")
		}
		run := p.create(nil)
		if m := readManifest(t, p.runDir(run.ID())); m.Repository.Dirty {
			t.Error("the manifest records a dirty repository for a clean one")
		}
	})
}

func writeFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// R-WS-02: worktrees are never created inside the user's working tree, nor in its
// Git directory.
func TestCreateWorkspaceRoot(t *testing.T) {
	t.Run("the default is the worktrees directory of the Run", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		run := p.create(nil)
		want := filepath.Join(p.root, "runs", string(run.ID()), "worktrees")
		if got := readManifest(t, p.runDir(run.ID())).Repository.WorkspaceRoot; got != want {
			t.Errorf("the workspace root is %q, want %q", got, want)
		}
	})

	t.Run("a configured root holds a directory for each Run", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		root := t.TempDir()
		p.cfg.Workspace.Root = root
		run := p.create(nil)
		want := filepath.Join(root, string(run.ID()))
		if got := readManifest(t, p.runDir(run.ID())).Repository.WorkspaceRoot; got != want {
			t.Errorf("the workspace root is %q, want %q", got, want)
		}
		if _, err := os.Stat(want); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Create made the workspace root: %v", err)
		}
	})

	t.Run("a configured root inside the working tree is refused", func(t *testing.T) {
		for _, inside := range []string{"", "scratch", filepath.Join("scratch", "deep")} {
			p := newPipeline(t, completing(t))
			p.withoutPlanRuntime()
			p.cfg.Workspace.Root = filepath.Join(p.repo, inside)
			before := markRepo(t, p.repo)
			p.refuse(p.params(nil), ErrInvalidWorkspaceRoot)
			before.requireUnchanged(t, p.repo)
		}
	})

	t.Run("a default root inside the working tree is refused", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		eng := p.another(func(o *Options) {
			o.StateRoot = filepath.Join(p.repo, ".bellona-state")
			o.GitPath, o.GitEnv = "git", gitrepo.Env(t)
		})
		before := markRepo(t, p.repo)
		if _, err := eng.Create(testCtx(t), p.params(nil)); !errors.Is(err, ErrInvalidWorkspaceRoot) {
			t.Fatalf("Create with the state root inside the repository: %v", err)
		}
		before.requireUnchanged(t, p.repo) // not even the state root was made
	})

	t.Run("a link that leads into the working tree is followed", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		if err := os.Mkdir(filepath.Join(p.repo, "inside"), 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(filepath.Join(p.repo, "inside"), link); err != nil {
			t.Fatal(err)
		}
		p.cfg.Workspace.Root = link
		p.refuse(p.params(nil), ErrInvalidWorkspaceRoot)
	})

	t.Run("a repository that is reached through a link is compared by its real path", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(p.repo, alias); err != nil {
			t.Fatal(err)
		}
		p.cfg.Workspace.Root = filepath.Join(alias, "worktrees")
		params := p.params(nil)
		params.Repository = alias
		p.refuse(params, ErrInvalidWorkspaceRoot)
	})

	t.Run("a root inside the Git directory of a repository whose Git directory lies elsewhere", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		work, gitDir := t.TempDir(), filepath.Join(t.TempDir(), "separate.git")
		gitrepo.Git(t, work, "init", "-q", "-b", "main", "--separate-git-dir", gitDir)
		writeFile(t, filepath.Join(work, "README.md"), "# separate\n")
		gitrepo.Git(t, work, "add", "-A")
		gitrepo.Git(t, work, "commit", "-q", "-m", "Initial commit")
		params := p.params(nil)
		params.Repository = work
		p.cfg.Workspace.Root = filepath.Join(gitDir, "worktrees")
		params.Config = p.cfg
		p.refuse(params, ErrInvalidWorkspaceRoot).mentions("Git directory")
		// Outside both, the same repository is fine.
		p.cfg.Workspace.Root = t.TempDir()
		params.Config = p.cfg
		run, err := p.eng.Create(testCtx(t), params)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		closeAtEnd(t, run)
	})
}

// The M1b gates (decision OQ6): a configuration that the engine cannot honour is
// refused when a Run with a repository is created, naming every offending setting
// and the milestone that brings it.
func TestCreateRepositoryGateNotAvailable(t *testing.T) {
	yes := true
	adaptive := func(by domain.Role) *config.Effort {
		return &config.Effort{Mode: "adaptive", DecidedBy: string(by)}
	}
	cases := []struct {
		name string
		mod  func(*config.Config)
		want []string // every one of these is in the error
	}{
		{"plan approval", func(c *config.Config) { c.Execution.RequirePlanApproval = &yes },
			[]string{"execution.requirePlanApproval", "M2"}},
		{"a final review", func(c *config.Config) { c.Verification.IndependentReview = "final" },
			[]string{"verification.independentReview", `"final"`, "M3"}},
		{"a review of every Phase", func(c *config.Config) { c.Verification.IndependentReview = "phase" },
			[]string{"verification.independentReview", `"phase"`, "M3"}},
		{"the standard strategy", func(c *config.Config) { c.Execution.Strategy = "standard" },
			[]string{"execution.strategy", `"standard"`, "M2"}},
		{"the strict strategy", func(c *config.Config) { c.Execution.Strategy = "strict" },
			[]string{"execution.strategy", `"strict"`, "M3"}},
		{"a Planner effort that the Coordinator decides", func(c *config.Config) { c.Agents.Planner = &config.Agent{Effort: adaptive(domain.RoleCoordinator)} },
			[]string{"agents.planner.effort", "coordinator", "M2"}},
		{"an Implementer effort that the Planner decides", func(c *config.Config) { c.Agents.Implementer = &config.Agent{Effort: adaptive(domain.RolePlanner)} },
			[]string{"agents.implementer.effort", "planner", "M2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPipeline(t, completing(t))
			p.withoutPlanRuntime()
			tc.mod(&p.cfg)
			p.refuse(p.params(nil), ErrNotAvailable).mentions(tc.want...)
		})
	}

	t.Run("every offending setting is named in one error", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		p.cfg = configWith(t, `"agents": {"planner": {"effort": {"mode": "adaptive", "decidedBy": "coordinator"}},
			"implementer": {"effort": {"mode": "adaptive", "decidedBy": "planner"}}},
			"execution": {"strategy": "strict"}, "verification": {"independentReview": "final"}`)
		p.refuse(p.params(nil), ErrNotAvailable).mentions(
			"execution.requirePlanApproval", "verification.independentReview", "execution.strategy",
			"agents.planner.effort", "agents.implementer.effort")
	})

	t.Run("the gates come before the inspection of the repository", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.withoutPlanRuntime()
		p.cfg.Execution.RequirePlanApproval = &yes
		writeFile(t, filepath.Join(p.repo, "notes.txt"), "dirty\n")
		if r := p.refuse(p.params(nil), ErrNotAvailable); errors.Is(r.err, ErrDirtyRepository) {
			t.Errorf("a dirty repository is reported before the gates: %v", r.err)
		}
	})

	t.Run("a Planner effort that the Coordinator decides is fine when the plan runtime serves the Planner", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.cfg.Agents.Planner = &config.Agent{Runtime: planfile.Name, Effort: adaptive(domain.RoleCoordinator)}
		p.create(planBytes(t, samplePlan()))
	})

	t.Run("a Planner whose effort is fixed passes", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.cfg.Agents.Planner = &config.Agent{Effort: &config.Effort{Mode: "fixed", Value: "high"}}
		p.create(nil)
	})
}

// checkAvailable is reused by the workflow driver for the frozen policy of a Run.
func TestGateCheckAvailable(t *testing.T) {
	if err := checkAvailable(pipelineConfig(t), false); err != nil {
		t.Errorf("the configuration of the pipeline tests is refused: %v", err)
	}
	t.Run("an unset requirePlanApproval is the default, true", func(t *testing.T) {
		cfg := pipelineConfig(t)
		cfg.Execution.RequirePlanApproval = nil
		err := checkAvailable(cfg, false)
		if !errors.Is(err, ErrNotAvailable) || !strings.Contains(err.Error(), "execution.requirePlanApproval") {
			t.Errorf("checkAvailable: %v", err)
		}
	})
	t.Run("the Planner served by the plan runtime has no effort to decide", func(t *testing.T) {
		cfg := pipelineConfig(t)
		cfg.Agents.Planner = &config.Agent{Effort: &config.Effort{Mode: "adaptive", DecidedBy: "coordinator"}}
		if err := checkAvailable(cfg, true); err != nil {
			t.Errorf("checkAvailable with the plan runtime: %v", err)
		}
		if err := checkAvailable(cfg, false); !errors.Is(err, ErrNotAvailable) {
			t.Errorf("checkAvailable without it: %v", err)
		}
	})
	t.Run("the error holds one message for each setting", func(t *testing.T) {
		cfg := config.Defaults() // plan approval true, review final
		err := checkAvailable(cfg, false)
		joined, ok := err.(interface{ Unwrap() []error })
		if !ok || len(joined.Unwrap()) != 2 {
			t.Fatalf("checkAvailable of the defaults: %v", err)
		}
		inner, ok := joined.Unwrap()[1].(interface{ Unwrap() []error })
		if !ok || len(inner.Unwrap()) != 2 {
			t.Errorf("the settings are not joined one by one: %v", joined.Unwrap()[1])
		}
	})
}

// The refusals of a plan (R-CFG-02) and of the runtime settings that disagree with
// it. Every refusal happens before anything is written.
func TestCreatePlanRefusals(t *testing.T) {
	good := planBytes(t, samplePlan())

	t.Run("an engine without a runtime or without the plan runtime", func(t *testing.T) {
		noRuntime := newPipeline(t, nil)
		noRuntime.refuse(noRuntime.params(good), ErrNoRuntime)
		noPlanner := newPipeline(t, completing(t), func(o *Options) { o.PlannerRuntime = nil })
		noPlanner.refuse(noPlanner.params(good), ErrNoRuntime)
		if got := noRuntime.planner.received(); len(got) != 0 {
			t.Errorf("the plan runtime was built %d times", len(got))
		}
	})

	invalid := []struct {
		name string
		plan func() []byte
		want string // a text in the error, empty for none
	}{
		{"an empty plan", func() []byte { return []byte{} }, ""},
		{"text that is no JSON", func() []byte { return []byte("not a plan") }, ""},
		{"a plan with a member that the contract does not have", func() []byte {
			return bytes.Replace(good, []byte(`"phases"`), []byte(`"extra":1,"phases"`), 1)
		}, "extra"},
		{"two plans in a row", func() []byte { return append(bytes.Clone(good), good...) }, ""},
		{"a plan that is too long", func() []byte { return append(bytes.Clone(good), bytes.Repeat([]byte(" "), maxOutputBytes)...) }, "limit"},
		{"a plan of another schema version", func() []byte {
			return planBytes(t, samplePlan(func(pl *artifact.Plan) { pl.SchemaVersion = 7 }))
		}, "/schemaVersion"},
		{"a dependency cycle", func() []byte {
			return planBytes(t, samplePlan(func(pl *artifact.Plan) { pl.Phases[0].DependsOn = []domain.PhaseID{phase2} }))
		}, "phase-0"},
		{"a dependency on an unknown Phase", func() []byte {
			return planBytes(t, samplePlan(func(pl *artifact.Plan) { pl.Phases[1].DependsOn = []domain.PhaseID{"phase-09"} }))
		}, "phase-09"},
		{"a change scope outside the repository", func() []byte {
			return planBytes(t, samplePlan(func(pl *artifact.Plan) { pl.Phases[0].ChangeScope = []string{"../outside/**"} }))
		}, "changeScope"},
		{"a verification reference that names no command", func() []byte {
			return planBytes(t, samplePlan(func(pl *artifact.Plan) { pl.Phases[1].VerificationRefs = []string{"unit-tests", "benchmarks"} }))
		}, "benchmarks"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			p := newPipeline(t, completing(t))
			r := p.refuse(p.params(tc.plan()), ErrInvalidPlan)
			if tc.want != "" {
				r.mentions(tc.want)
			}
			if got := p.planner.received(); len(got) != 0 {
				t.Errorf("the plan runtime was built for an invalid plan %d times", len(got))
			}
		})
	}

	t.Run("every unresolved verification reference is named", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		plan := planBytes(t, samplePlan(func(pl *artifact.Plan) {
			pl.Phases[0].VerificationRefs = []string{"coverage"}
			pl.Phases[1].VerificationRefs = []string{"unit-tests", "benchmarks"}
		}))
		p.refuse(p.params(plan), ErrInvalidPlan).mentions(
			"coverage", "benchmarks", "/phases/0/verificationRefs/0", "/phases/1/verificationRefs/1", "phase-01", "phase-02")
	})

	t.Run("a plan runtime that cannot be built", func(t *testing.T) {
		p := newPipeline(t, completing(t))
		p.planner.err = errors.New("the plan runtime is broken")
		r := p.refuse(p.params(good))
		r.mentions("the plan runtime is broken")
		if errors.Is(r.err, ErrInvalidPlan) {
			t.Errorf("a plan runtime that cannot be built is no invalid plan: %v", r.err)
		}
		p = newPipeline(t, completing(t))
		p.planner.wrap = func(agent.Runtime) agent.Runtime { return nil }
		p.refuse(p.params(good))
	})

	settings := []struct {
		name string
		mod  func(*pipeline)
		want []error
		text string
	}{
		{"no runtime setting for the Planner", func(p *pipeline) { p.cfg.Agents.Planner = nil },
			[]error{config.ErrInvalidConfig, agent.ErrInvalidRoleSettings, agent.ErrRuntimeUnavailable}, "agents.planner.runtime"},
		{"a Planner that names the engine's runtime", func(p *pipeline) { p.cfg.Agents.Planner = &config.Agent{Runtime: "fake"} },
			[]error{config.ErrInvalidConfig, agent.ErrRuntimeUnavailable}, `"fake"`},
		{"a Planner that names a runtime that nobody has", func(p *pipeline) { p.cfg.Agents.Planner = &config.Agent{Runtime: "codex"} },
			[]error{config.ErrInvalidConfig, agent.ErrRuntimeUnavailable}, `"codex"`},
		{"a plan runtime that describes another name", func(p *pipeline) {
			p.planner.wrap = func(rt agent.Runtime) agent.Runtime { return renamedRuntime{Runtime: rt, name: "other-plan"} }
		}, []error{config.ErrInvalidConfig, agent.ErrRuntimeUnavailable}, "other-plan"},
		{"another role that names the plan runtime", func(p *pipeline) {
			p.cfg.Agents.Implementer = &config.Agent{Runtime: planfile.Name}
		}, []error{config.ErrInvalidConfig, agent.ErrRuntimeUnavailable}, "agents.implementer.runtime"},
		{"a Planner that asks for isolation, which the plan runtime cannot give", func(p *pipeline) {
			p.cfg.Agents.Planner = &config.Agent{Runtime: planfile.Name, HostCustomization: "isolated"}
		}, []error{config.ErrInvalidConfig, agent.ErrCapabilityMissing}, "agents.planner.hostCustomization"},
	}
	for _, tc := range settings {
		t.Run(tc.name, func(t *testing.T) {
			p := newPipeline(t, completing(t))
			tc.mod(p)
			p.refuse(p.params(good), tc.want...).mentions(tc.text)
		})
	}

	t.Run("a plan runtime that has the name of the engine's runtime", func(t *testing.T) {
		d := fakeDescription()
		d.Name = planfile.Name
		p := newPipeline(t, fakeRuntimeFor(d, nil))
		p.refuse(p.params(good), ErrRuntimeMismatch)
	})

	t.Run("without a plan the plan runtime cannot be selected", func(t *testing.T) {
		p := newPipeline(t, completing(t)) // the configuration names plan-file for the Planner
		p.refuse(p.params(nil), config.ErrInvalidConfig, agent.ErrRuntimeUnavailable)
		if got := p.planner.received(); len(got) != 0 {
			t.Errorf("the plan runtime was built without a plan %d times", len(got))
		}
	})
}

// The engine freezes the plan in its canonical encoding and builds the plan
// runtime from exactly those bytes.
func TestCreatePlanFreezesTheCanonicalPlan(t *testing.T) {
	p := newPipeline(t, completing(t))
	user := planBytes(t, samplePlan())
	canonical := canonicalPlan(t, user)
	if bytes.Equal(user, canonical) {
		t.Fatal("the user's plan is already canonical; the test would prove nothing")
	}
	run := p.create(user)
	for i := range user {
		user[i] = 0 // the engine kept no alias of the caller's bytes
	}

	frozen, err := os.ReadFile(filepath.Join(p.runDir(run.ID()), filepath.FromSlash(domain.PlanInputPath)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(frozen, canonical) {
		t.Errorf("definitions/plan.json holds\n%s\nwant the canonical plan\n%s", frozen, canonical)
	}
	m := readManifest(t, p.runDir(run.ID()))
	if want := refOf(t, newFile{Path: domain.PlanInputPath, Data: canonical}); m.Plan != want {
		t.Errorf("the manifest refers to the plan as %+v, want %+v", m.Plan, want)
	}
	received := p.planner.received()
	if len(received) != 1 || !bytes.Equal(received[0], canonical) {
		t.Fatalf("the plan runtime was built %d times, from %q", len(received), received)
	}
	// The canonical encoding is a fixed point: decoding and encoding it again
	// changes nothing, so the Planner's output equals the frozen plan.
	again, err := validatePlan(canonical)
	if err != nil || !bytes.Equal(again, canonical) {
		t.Errorf("the output contract changes the canonical plan: %v", err)
	}
	// A Run opened later checks the frozen plan with the other frozen files.
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	reopened, _ := p.open(p.eng, run.ID(), OpenParams{})
	if err := reopened.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
}

// A plan does not need a repository: the Run freezes it all the same.
func TestCreatePlanWithoutARepository(t *testing.T) {
	p := newPipeline(t, completing(t))
	params := p.params(planBytes(t, samplePlan()))
	params.Repository = ""
	run, err := p.eng.Create(testCtx(t), params)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	closeAtEnd(t, run)
	m := readManifest(t, p.runDir(run.ID()))
	if m.Repository != (manifest.RepositoryRecord{}) || m.Plan.IsZero() || len(m.Runtimes) != 2 {
		t.Errorf("the manifest records the repository %+v, the plan %+v and %d runtimes", m.Repository, m.Plan, len(m.Runtimes))
	}
}

// SPEC §12.4: the manifest lists both runtimes sorted by name, each as its
// Describe reported it, and records what the plan runtime can apply for the
// Planner.
func TestCreatePlanRuntimeRecords(t *testing.T) {
	for _, tc := range []struct {
		name   string
		engine string
		order  []string
	}{
		{"the engine's runtime sorts first", "fake", []string{"fake", "plan-file"}},
		{"the engine's runtime sorts last", "zeta", []string{"plan-file", "zeta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := fakeDescription()
			d.Name = tc.engine
			p := newPipeline(t, fakeRuntimeFor(d, nil))
			run := p.create(planBytes(t, samplePlan()))
			m := readManifest(t, p.runDir(run.ID()))

			var names []string
			for _, r := range m.Runtimes {
				names = append(names, r.Name)
			}
			if strings.Join(names, ",") != strings.Join(tc.order, ",") {
				t.Fatalf("the manifest lists the runtimes %v, want %v", names, tc.order)
			}
			for _, r := range m.Runtimes {
				switch r.Name {
				case planfile.Name:
					if r.Version != "" || len(r.Environment) != 0 {
						t.Errorf("the plan runtime is recorded with the version %q and the environment %v, want neither", r.Version, r.Environment)
					}
				default:
					if r.Version != "1.0.0" || len(r.Environment) == 0 {
						t.Errorf("the engine's runtime is recorded as %+v", r)
					}
				}
			}

			planner := agentRecord(t, m, domain.RolePlanner)
			wantPlanner := manifest.AgentRecord{
				Role: domain.RolePlanner, Runtime: planfile.Name, HostCustomization: domain.CustomizationInherit,
				IsolationUnavailable: false, DelegationEnforced: false, StepCap: false, CostCap: false,
			}
			if planner != wantPlanner {
				t.Errorf("the Planner is recorded as %+v, want %+v", planner, wantPlanner)
			}
			for _, role := range []domain.Role{domain.RoleCoordinator, domain.RoleImplementer, domain.RoleEvaluator} {
				a := agentRecord(t, m, role)
				custom := domain.CustomizationInherit
				if role == domain.RoleEvaluator {
					custom = domain.CustomizationIsolated
				}
				want := manifest.AgentRecord{
					Role: role, Runtime: tc.engine, HostCustomization: custom,
					DelegationEnforced: true, StepCap: true, CostCap: true,
				}
				if a != want {
					t.Errorf("the %s is recorded as %+v, want %+v", role, a, want)
				}
			}
			if p.rt.Describes() != 1 {
				t.Errorf("the engine's runtime was described %d times, want once", p.rt.Describes())
			}
		})
	}
}

// startPlanner launches a Planner Attempt of the Run in a caller-given directory,
// as the tests of M1a launch an Implementer, and waits for it.
func startPlanner(t *testing.T, run *Run, base domain.CommitID) (domain.AttemptID, launched) {
	t.Helper()
	id, err := run.StartAttempt(testCtx(t), AttemptSpec{
		Role: domain.RolePlanner, Instructions: "Plan the change.", Workspace: t.TempDir(), BaseCommit: base,
	})
	if err != nil {
		return "", launched{err: err}
	}
	a, err := run.AwaitAttempt(testCtx(t), id)
	if err != nil {
		t.Fatalf("AwaitAttempt: %v", err)
	}
	return id, launched{Attempt: a}
}

// requirePlanServed fails the test unless the Planner Attempt id ended Finished
// with the frozen plan as its validated output, served by the plan runtime: the
// binding and the Turn record name plan-file.
func requirePlanServed(t *testing.T, runDir string, id domain.AttemptID, a launched, frozen []byte) {
	t.Helper()
	if a.err != nil || a.State != domain.AttemptStateFinished {
		t.Fatalf("the Planner Attempt is %s (%v), want Finished", a.State, a.err)
	}
	output, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.AttemptOutputPath(id, 1))))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(output, frozen) {
		t.Errorf("the output of the Planner Attempt is\n%s\nwant the frozen plan\n%s", output, frozen)
	}
	if want := refOf(t, newFile{Path: domain.AttemptOutputPath(id, 1), Data: frozen}); a.Output != want {
		t.Errorf("the Attempt refers to its output as %+v, want %+v", a.Output, want)
	}
	if _, err := artifact.DecodePlan(output); err != nil {
		t.Errorf("the output does not decode as a plan: %v", err)
	}
	binding := readBinding(t, runDir, id)
	if binding.Runtime != planfile.Name || binding.Role != domain.RolePlanner || binding.SessionID != "" {
		t.Errorf("the binding is %+v, want the Planner on %s without a session", binding, planfile.Name)
	}
	turn := readTurnRecord(t, runDir, id)
	if turn.Runtime != planfile.Name || turn.Outcome != domain.OutcomeCompleted || turn.SessionID != "" {
		t.Errorf("the Turn record is %+v, want the Planner on %s", turn, planfile.Name)
	}
	if a.SessionID != "" {
		t.Errorf("the Attempt has the session %q; the plan runtime has none", a.SessionID)
	}
}

// launched is an Attempt that startPlanner reports, or the error of the launch.
type launched struct {
	projection.Attempt
	err error
}

// R-RUN-01, SPEC §18: the Planner Attempt of a Run with a hand-written plan is
// served by the plan runtime. The engine's own runtime is never started for it.
func TestPlannerAttemptIsServedByThePlanRuntime(t *testing.T) {
	rt := completing(t)
	p := newPipeline(t, rt)
	run := p.create(planBytes(t, samplePlan()))
	frozen := canonicalPlan(t, planBytes(t, samplePlan()))
	base := headOf(t, p.repo)
	moveToPlanning(t, run, base)
	runDir := p.runDir(run.ID())

	id, a := startPlanner(t, run, base)
	requirePlanServed(t, runDir, id, a, frozen)

	if rt.Starts() != 0 || rt.Resumes() != 0 || len(rt.Calls()) != 0 {
		t.Errorf("the engine's runtime was started %d times for the Planner", rt.Starts())
	}
	if rt.Describes() != 1 {
		t.Errorf("the engine's runtime was described %d times, want the one of Create", rt.Describes())
	}
	if got := p.planner.received(); len(got) != 1 {
		t.Errorf("the handle that Create returned built the plan runtime %d times, want once", len(got))
	}
	if b := readBinding(t, runDir, id); b.BaseCommit != base || b.Workspace == "" {
		t.Errorf("the binding is %+v", b)
	}
	equalStates(t, "Replay against the live state", replayed(t, runDir), stateOf(t, run))
}

// The other roles of a Run with a plan are served by the engine's runtime, and the
// Run's record says so.
func TestPlannerOnlyPlanRuntimeLeavesTheOtherRolesToTheEngine(t *testing.T) {
	rt := completing(t)
	p := newPipeline(t, rt)
	run := p.create(planBytes(t, samplePlan()))
	driveToExecuting(t, run, phase1)
	readyPhase(t, run, phase1)
	id, err := run.StartAttempt(testCtx(t), implementerSpec(t, phase1))
	if err != nil {
		t.Fatal(err)
	}
	a, err := run.AwaitAttempt(testCtx(t), id)
	if err != nil || a.State != domain.AttemptStateFinished {
		t.Fatalf("the Implementer Attempt: %v, %+v", err, a)
	}
	if rt.Starts() != 1 {
		t.Errorf("the engine's runtime was started %d times for the Implementer, want once", rt.Starts())
	}
	if b := readBinding(t, p.runDir(run.ID()), id); b.Runtime != "fake" {
		t.Errorf("the binding of the Implementer names the runtime %q", b.Runtime)
	}
	// Roles without an output contract are still refused, whatever serves them.
	spec := implementerSpec(t, phase1)
	spec.Role = domain.RoleEvaluator
	if _, err := run.StartAttempt(testCtx(t), spec); !errors.Is(err, ErrNoOutputContract) {
		t.Errorf("an Evaluator Attempt: %v", err)
	}
}

// After Open the engine builds the plan runtime again, from the bytes of
// definitions/plan.json that it read through the store and verified, and never
// from the user's file.
func TestPlannerAttemptAfterOpenRebuildsThePlanRuntime(t *testing.T) {
	rt := completing(t)
	p := newPipeline(t, rt)
	user := planBytes(t, samplePlan())
	frozen := canonicalPlan(t, user)
	run := p.create(user)
	id := run.ID()
	base := headOf(t, p.repo)
	moveToPlanning(t, run, base)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	for i := range user {
		user[i] = 'x' // the user's file is gone or changed: the engine has no way to read it
	}
	runDir := p.runDir(id)
	onDisk, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.PlanInputPath)))
	if err != nil || !bytes.Equal(onDisk, frozen) {
		t.Fatalf("definitions/plan.json: %v", err)
	}

	hook := &plannerHook{}
	eng := p.another(func(o *Options) { o.PlannerRuntime = hook.build })
	reopened, _ := p.open(eng, id, OpenParams{})
	if got := hook.received(); len(got) != 0 {
		t.Fatalf("Open built the plan runtime: it must not call anything (%d calls)", len(got))
	}
	planner, a := startPlanner(t, reopened, base)
	requirePlanServed(t, runDir, planner, a, frozen)

	got := hook.received()
	if len(got) != 1 || !bytes.Equal(got[0], frozen) {
		t.Fatalf("the constructor received %d calls, %q; want exactly the frozen bytes once", len(got), got)
	}
	if rt.Starts() != 0 {
		t.Errorf("the engine's runtime was started %d times", rt.Starts())
	}
	equalStates(t, "Replay against the live state", replayed(t, runDir), stateOf(t, reopened))
}

// A resumed Run that cannot build its plan runtime, or whose plan runtime is not
// the one that the Run recorded, launches no Planner (ErrRuntimeMismatch), and the
// refusal commits nothing.
func TestPlannerAttemptRefusedWithoutTheRecordedPlanRuntime(t *testing.T) {
	setup := func(t *testing.T) (*pipeline, domain.RunID, domain.CommitID) {
		t.Helper()
		p := newPipeline(t, completing(t))
		run := p.create(planBytes(t, samplePlan()))
		base := headOf(t, p.repo)
		moveToPlanning(t, run, base)
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		return p, run.ID(), base
	}
	refused := func(t *testing.T, p *pipeline, eng *Engine, id domain.RunID, base domain.CommitID) error {
		t.Helper()
		reopened, _ := p.open(eng, id, OpenParams{})
		before := fileSet(t, p.runDir(id))
		_, err := reopened.StartAttempt(testCtx(t), AttemptSpec{
			Role: domain.RolePlanner, Instructions: "Plan.", Workspace: t.TempDir(), BaseCommit: base,
		})
		if err == nil {
			t.Fatal("the Planner Attempt was launched")
		}
		sameFiles(t, "the refused launch", before, fileSet(t, p.runDir(id)))
		if p.rt.Starts() != 0 {
			t.Errorf("the engine's runtime was started %d times", p.rt.Starts())
		}
		return err
	}

	t.Run("an engine without PlannerRuntime", func(t *testing.T) {
		p, id, base := setup(t)
		err := refused(t, p, p.another(), id, base)
		requireIs(t, err, ErrRuntimeMismatch)
	})

	t.Run("a plan runtime that describes another name", func(t *testing.T) {
		p, id, base := setup(t)
		hook := &plannerHook{wrap: func(rt agent.Runtime) agent.Runtime { return renamedRuntime{Runtime: rt, name: "other-plan"} }}
		err := refused(t, p, p.another(func(o *Options) { o.PlannerRuntime = hook.build }), id, base)
		requireIs(t, err, ErrRuntimeMismatch)
		if !strings.Contains(err.Error(), "other-plan") || !strings.Contains(err.Error(), planfile.Name) {
			t.Errorf("the error does not name both runtimes: %v", err)
		}
	})

	t.Run("a constructor that fails, and then works", func(t *testing.T) {
		p, id, base := setup(t)
		hook := &plannerHook{err: errors.New("no plan runtime today")}
		eng := p.another(func(o *Options) { o.PlannerRuntime = hook.build })
		reopened, _ := p.open(eng, id, OpenParams{})
		spec := AttemptSpec{Role: domain.RolePlanner, Instructions: "Plan.", Workspace: t.TempDir(), BaseCommit: base}
		before := fileSet(t, p.runDir(id))
		if _, err := reopened.StartAttempt(testCtx(t), spec); err == nil || !strings.Contains(err.Error(), "no plan runtime today") {
			t.Fatalf("StartAttempt with a failing constructor: %v", err)
		}
		sameFiles(t, "the refused launch", before, fileSet(t, p.runDir(id)))
		// A failed construction is not kept: the same handle builds it again.
		hook.mu.Lock()
		hook.err = nil
		hook.mu.Unlock()
		id2, err := reopened.StartAttempt(testCtx(t), spec)
		if err != nil {
			t.Fatalf("StartAttempt after the constructor works: %v", err)
		}
		if a, err := reopened.AwaitAttempt(testCtx(t), id2); err != nil || a.State != domain.AttemptStateFinished {
			t.Fatalf("the Planner Attempt: %v, %+v", err, a)
		}
		if got := hook.received(); len(got) != 2 {
			t.Errorf("the constructor was called %d times, want 2", len(got))
		}
	})
}

// The engine's own runtime serves the Planner of a Run without a plan (SPEC §18:
// the fake runtime returns the plan), and the output goes through the contract
// of the Planner, artifact.PlanSchema and artifact.DecodePlan.
func TestPlannerOutputContract(t *testing.T) {
	plan := planBytes(t, samplePlan())
	script := func(output []byte) *fake.Runtime {
		return fakeRuntime(func(c fake.Call) fake.Behavior {
			if c.Request.Role != domain.RolePlanner {
				return fake.Behavior{Outcome: domain.OutcomeFailed}
			}
			return fake.Behavior{Output: output}
		})
	}
	launch := func(t *testing.T, rt *fake.Runtime) (runDir string, id domain.AttemptID, a launched) {
		t.Helper()
		p := newPipeline(t, rt)
		p.withoutPlanRuntime()
		run := p.create(nil)
		base := headOf(t, p.repo)
		moveToPlanning(t, run, base)
		id, a = startPlanner(t, run, base)
		return p.runDir(run.ID()), id, a
	}

	t.Run("a valid plan is stored in its canonical encoding", func(t *testing.T) {
		rt := script(plan)
		runDir, id, a := launch(t, rt)
		if a.err != nil || a.State != domain.AttemptStateFinished {
			t.Fatalf("the Planner Attempt: %v, %+v", a.err, a.Attempt)
		}
		output, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.AttemptOutputPath(id, 1))))
		if err != nil || !bytes.Equal(output, canonicalPlan(t, plan)) {
			t.Errorf("output.json holds %q (%v), want the canonical plan", output, err)
		}
		calls := rt.Calls()
		if len(calls) != 1 || calls[0].Request.OutputSchema != artifact.PlanSchema || calls[0].Request.Role != domain.RolePlanner {
			t.Fatalf("the runtime was called with %+v", calls)
		}
	})

	for _, bad := range []struct {
		name   string
		output []byte
	}{
		{"an empty object", []byte(`{}`)},
		{"a plan with an unknown member", bytes.Replace(plan, []byte(`"phases"`), []byte(`"surprise":true,"phases"`), 1)},
		{"an implementation result", validOutput(t)},
		{"text", []byte("Here is the plan: do the work.")},
		{"a plan that is too long", append(bytes.Clone(plan), bytes.Repeat([]byte(" "), maxOutputBytes)...)},
	} {
		t.Run(bad.name+" fails the Attempt", func(t *testing.T) {
			runDir, id, a := launch(t, script(bad.output))
			if a.err != nil || a.State != domain.AttemptStateFailed || a.Outcome != domain.OutcomeOutputInvalid || a.ErrorClass != domain.ErrorClassInvalidAgentOutput {
				t.Fatalf("the Planner Attempt: %v, %+v", a.err, a.Attempt)
			}
			if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.AttemptOutputPath(id, 1)))); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("an invalid plan has an output file: %v", err)
			}
		})
	}
}

// R-INT-01, R-PER-10: Create runs Git, and Git must change nothing in the user's
// repository and run none of its hooks.
func TestCreateRepositoryRunsNoHookAndChangesNothing(t *testing.T) {
	p := newPipeline(t, completing(t))
	repo, marks := repoWithHooks(t)
	p.repo = repo
	before := markRepo(t, repo)

	run := p.create(planBytes(t, samplePlan()))
	base := headOf(t, repo)
	moveToPlanning(t, run, base)
	if _, a := startPlanner(t, run, base); a.State != domain.AttemptStateFinished {
		t.Fatalf("the Planner Attempt: %+v", a)
	}

	before.requireUnchanged(t, repo)
	requireNoBellonaRef(t, repo)
	if got := hookMarks(t, marks); got != "" {
		t.Errorf("a hook of the user's repository ran:\n%s", got)
	}
	// Control: the hooks do fire for an ordinary commit, so the silence above means
	// something.
	gitrepo.Git(t, repo, "commit", "-q", "--allow-empty", "-m", "control")
	if got := hookMarks(t, marks); !strings.Contains(got, "pre-commit") {
		t.Errorf("the hooks of the control repository do not fire: %q", got)
	}
}
