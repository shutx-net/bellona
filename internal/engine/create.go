package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/manifest"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/workspace"
	"github.com/shutx-net/bellona/roles"
)

// CreateParams is the input of Create.
type CreateParams struct {
	// Request is the user's request, stored as task.json.
	Request string
	// Config is the effective configuration, the result of config.Resolve. It
	// is frozen as policy.json.
	Config config.Config
	// Roles are the role definitions to freeze, one per role in the order of
	// domain.Roles. Nil means the embedded definitions, roles.Definitions().
	Roles []domain.RoleDefinition
	// Repository names the user's repository as an absolute path of a directory
	// inside its working tree. When it is set, Create inspects the repository,
	// refuses the Run unless M1b can work on it with this configuration, and
	// freezes the repository in the manifest (see Create). Empty means a Run
	// without a repository, which is what the M1a tests create.
	Repository string
	// ProjectRoot, when it is set, is the directory that the caller read the project's
	// configuration from (the bellona.json of the repository, SPEC §14). Create refuses
	// the Run with ErrProjectRootMismatch, before it writes anything, unless it is
	// exactly the top level of the repository that Git reports for Repository, which
	// RepositoryRoot returns: a caller that finds the top level in another way (for
	// example by walking up to a .git entry, which Git does not accept as a repository
	// everywhere, and which a symbolic link leads to another place) would otherwise
	// freeze the configuration of one directory for a Run in another. The comparison is
	// of the cleaned paths, with no link resolved, because Git's answer has them
	// resolved already. A Run without a repository has no top level, so setting
	// ProjectRoot without Repository is refused too. Empty means that the caller makes
	// no claim.
	ProjectRoot string
	// Plan holds the bytes of the hand-written plan, which becomes the output of
	// the Planner (SPEC §18). When it is not nil, Create validates it, freezes it
	// in its canonical encoding as definitions/plan.json and serves the Planner
	// with the Planner-only runtime that Options.PlannerRuntime builds from the
	// frozen bytes (see Create). Nil means a Run whose Planner the engine's runtime
	// serves.
	Plan []byte
}

// Create makes a new Run: it validates the input, creates the Run directory
// under the state root, takes the Run lock, and commits RunCreated and
// ManifestFrozen. The second event freezes the effective configuration (as
// policy.json), the role definitions (as copies under definitions/roles/) and
// the contract versions (in manifest.json) by content (R-MAN-01, invariant
// 12): from then on the Run uses those copies, whatever the configuration and
// the embedded definitions become. The Run is in Created when Create returns.
//
// When the engine has a runtime, Create describes it once, before anything is
// written, and checks the settings of all four roles against the description
// (agent.ValidateRole): a runtime other than the engine's, an adapter-owned
// argument or variable, a setting that needs an absent capability, and a role
// definition that is too long. Every violation is reported in one error that
// matches config.ErrInvalidConfig and the agent sentinels. The manifest then
// records the runtime, with its host version and environment names, and the
// resolved launch settings of every role (R-MAN-04).
//
// With Repository set, Create also checks, in this order and before anything is
// written: that the engine has a workspace manager (ErrNoRepository); that the
// configuration asks for nothing that M1b cannot honour (checkAvailable, one error
// for all offending settings that matches ErrNotAvailable); that the directory is
// inside a Git repository with a commit (workspace.Inspect, ErrNoRepository); that
// the repository has no grafts file (workspace.CheckGrafts, an error that matches
// workspace.ErrGrafts and names the file: Git lets .git/info/grafts rewrite the history that
// the scope check and the integration judge); and that the working tree is clean when
// workspace.requireCleanRepository is true (ErrDirtyRepository, R-WS-01: untracked files that
// Git ignores do not count).
// After the Run ID is drawn it resolves the workspace root, which is
// <workspace.root>/<run-id> when the configuration sets a root and the worktrees/
// directory of the Run otherwise, and refuses a root that is the repository's top
// level or Git directory or lies inside one of them, after the links of its
// deepest existing ancestor are resolved (ErrInvalidWorkspaceRoot, R-WS-02). The
// manifest then records the repository: its top level, the commit that HEAD names
// as the base commit, the ref HEAD points at, whether the working tree was dirty,
// the integration ref and the workspace root. Create writes nothing into the
// repository.
//
// With ProjectRoot set, Create also refuses the Run unless ProjectRoot is the top level of
// that repository (ErrProjectRootMismatch), right after the repository was inspected, and
// refuses a ProjectRoot for a Run without a repository.
//
// With Plan set, Create also checks that the engine has a Runtime and a
// PlannerRuntime (ErrNoRuntime), that the plan decodes and validates
// (artifact.DecodePlan) and that every verificationRef of every Phase names a
// command of the configuration (R-CFG-02), all as ErrInvalidPlan, and that the
// effective agents.planner.runtime is the name that the plan runtime describes.
// The plan is frozen in its canonical encoding, the strictjson.EncodeIndent of the
// decoded plan, as definitions/plan.json and referred to by the manifest, and the
// plan runtime is built from exactly those bytes. The engine freezes the plan and
// builds the runtime from the frozen copy, at Create and after Open, so that a
// resumed Run never depends on the user's file still existing or still holding
// the same plan, and the Run's record of what the Planner produced cannot drift
// from what it froze. The manifest lists the engine's runtime and the plan runtime
// sorted by name, and the Planner's agent record names the plan runtime with what
// that runtime can apply (SPEC §12.4).
//
// Invalid input is refused before anything is written. When a commit fails
// after the Run directory exists, Create releases the lock and returns the
// error; the partial Run directory stays in place, since nothing is deleted
// automatically, and a later Open reports ErrIncompleteRun for it.
//
// ctx is checked once, before anything is written: a context that is already
// done makes Create fail and creates nothing. From the first write on, the
// cancellation of ctx is ignored, because Create is short and a Run that has
// RunCreated but not ManifestFrozen is an incomplete Run. So a cancellation
// that arrives later cannot make Create return an error for a Run whose two
// initial events were committed.
func (e *Engine) Create(ctx context.Context, p CreateParams) (*Run, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	task := artifact.Task{SchemaVersion: artifact.TaskSchemaVersion, Request: p.Request}
	if err := task.Validate(); err != nil {
		return nil, fmt.Errorf("engine: the request is invalid: %w", err)
	}
	if err := p.Config.ValidateEffective(); err != nil {
		return nil, err
	}
	defs := p.Roles
	if defs == nil {
		defs = roles.Definitions()
	}
	if err := domain.ValidateRoleDefinitions(defs); err != nil {
		return nil, err
	}
	limits, err := p.Config.Limits()
	if err != nil {
		return nil, err
	}
	// The repository comes first: a Run that M1b cannot work on is refused before
	// the runtime is asked anything.
	var repo *workspace.Repository
	if p.Repository != "" {
		r, err := e.inspectRepository(ctx, p)
		if err != nil {
			return nil, err
		}
		repo = &r
	} else if p.ProjectRoot != "" {
		return nil, fmt.Errorf("%w: the project root %q was given for a Run without a repository, which has no top level", ErrProjectRootMismatch, p.ProjectRoot)
	}
	// The plan is validated, frozen and given to the plan runtime before the
	// engine's own runtime is described.
	var plan *frozenPlan
	if p.Plan != nil {
		fp, err := e.freezePlan(ctx, p.Plan, p.Config)
		if err != nil {
			return nil, err
		}
		plan = &fp
	}
	// The runtime is described and the roles are checked before anything is
	// drawn or written. Without a runtime the records are empty lists.
	var desc *agent.Description
	runtimes, agents := []manifest.RuntimeRecord{}, []manifest.AgentRecord{}
	if e.runtime != nil {
		d, err := e.runtime.Describe(ctx)
		if err != nil {
			return nil, fmt.Errorf("engine: describe the runtime: %w", err)
		}
		var planner *agent.Description
		if plan != nil {
			if plan.desc.Name == d.Name {
				return nil, fmt.Errorf("%w: the plan runtime and the runtime of the engine are both named %q, so the manifest could not tell them apart",
					ErrRuntimeMismatch, d.Name)
			}
			planner = &plan.desc
		}
		if runtimes, agents, err = runtimeRecords(d, planner, p.Config, defs); err != nil {
			return nil, err
		}
		desc = &d
	}
	id, err := domain.NewRunID(e.rand)
	if err != nil {
		return nil, fmt.Errorf("engine: draw a Run ID: %w", err)
	}
	var record *manifest.RepositoryRecord
	if repo != nil {
		root, err := e.workspaceRoot(p.Config, id, *repo)
		if err != nil {
			return nil, err
		}
		record = &manifest.RepositoryRecord{
			Root:           repo.Root,
			BaseCommit:     domain.CommitID(repo.Head),
			BaseRef:        repo.HeadRef,
			Dirty:          repo.Dirty,
			IntegrationRef: domain.IntegrationRef(id),
			WorkspaceRoot:  root,
		}
	}
	var versions manifest.Versions // the zero value means manifest.Current()
	if e.recordVersions != nil {
		versions = *e.recordVersions
	}
	in := manifest.BuildInput{
		RunID: id, Effective: p.Config, Roles: defs, Versions: versions,
		Runtimes: runtimes, Agents: agents, Repository: record,
	}
	if plan != nil {
		in.Plan = plan.data
	}
	frozen, err := manifest.Build(in)
	if err != nil {
		return nil, err
	}
	taskData, err := strictjson.EncodeIndent(task)
	if err != nil {
		return nil, fmt.Errorf("engine: encode the task: %w", err)
	}
	taskRef, err := domain.NewArtifactRef(domain.TaskPath, taskData)
	if err != nil {
		return nil, err
	}
	manifestFile := frozen.Files[len(frozen.Files)-1] // manifest.json comes last
	manifestRef, err := domain.NewArtifactRef(manifestFile.Path, manifestFile.Data)
	if err != nil {
		return nil, err
	}
	files := make([]newFile, len(frozen.Files))
	for i, f := range frozen.Files {
		files[i] = newFile{Path: f.Path, Data: f.Data}
	}

	// The first write follows. Past it, a cancellation of the caller must not stop
	// the two initial commits halfway: run.call returns ctx.Err() as soon as ctx
	// is done, even for a request that the control loop goes on to commit.
	ctx = context.WithoutCancel(ctx)
	store, err := storage.CreateRun(storage.RunDir(e.stateRoot, id), storage.Options{Faults: e.faults})
	if err != nil {
		return nil, err
	}
	var serving *planServing
	if plan != nil {
		serving = &planServing{rt: plan.runtime, desc: plan.desc}
	}
	run := e.startRunWithPlan(id, store, projection.State{}, frozen.Manifest, p.Config.Clone(), desc, serving)
	if _, err := run.propose(ctx, domain.RunCreated{Task: taskRef}, newFile{Path: domain.TaskPath, Data: taskData}); err != nil {
		return nil, e.abandonCreate(run, err)
	}
	if _, err := run.propose(ctx, domain.ManifestFrozen{Manifest: manifestRef, Policy: frozen.Manifest.Policy, Limits: limits}, files...); err != nil {
		return nil, e.abandonCreate(run, err)
	}
	return run, nil
}

// abandonCreate releases the lock of a Run whose creation failed and returns
// the failure.
func (e *Engine) abandonCreate(run *Run, cause error) error {
	if err := run.Close(context.Background()); err != nil {
		e.logger.Error("releasing a Run whose creation failed", "run", string(run.ID()), "error", err)
	}
	return cause
}

// runtimeRecords validates the settings of every role against the runtime that
// serves it and builds the runtime and agent records of the manifest. d is the
// description of the engine's runtime, and planner, when it is not nil, the
// description of the Planner-only plan runtime of a Run with a hand-written plan:
// then the Planner is validated against planner, its agents.planner.runtime must
// be exactly planner.Name (an unset one is refused too, because the plan runtime
// is selected, not defaulted), and every other role against d, so that no other
// role can name the plan runtime. defs holds the role definitions in the order of
// domain.Roles. Every violation of every role is collected; the error matches
// config.ErrInvalidConfig and, through the joined errors,
// agent.ErrInvalidRoleSettings and the specific sentinels.
//
// The runtime records are sorted by name. The environment of a runtime record is
// the sorted union of the variables that the adapter passes from Bellona's
// environment and those that it sets itself; the plan runtime passes none, and
// has no host version. A role has the launch settings of its resolved
// customization (agent.ResolveCustomization); the adapter removes the tools that
// start other agents for every role that may not delegate, which is every role
// unless it is the Planner or the Evaluator with subagents readOnly. A runtime
// without that capability, the plan runtime, enforces nothing: its Planner record
// has delegationEnforced, stepCap and costCap false, which is what the runtime
// can apply (SPEC §12.4).
func runtimeRecords(d agent.Description, planner *agent.Description, cfg config.Config, defs []domain.RoleDefinition) ([]manifest.RuntimeRecord, []manifest.AgentRecord, error) {
	var errs []error
	settings := make([]agent.RoleSettings, len(defs))
	served := make([]agent.Description, len(defs)) // the description of the runtime that serves each role
	for i, def := range defs {
		s := agent.RoleSettings{Definition: def.Content}
		if a := cfg.Agents.Role(def.Role); a != nil {
			s.Runtime = a.Runtime
			s.Customization = domain.Customization(a.HostCustomization)
			s.Subagents = a.Subagents
			s.ScopeEnforcement = a.ScopeEnforcement
			s.Args = a.Args
			s.Env = a.Env
		}
		settings[i] = s
		served[i] = d
		check := s
		if planner != nil && def.Role == domain.RolePlanner {
			served[i] = *planner
			if s.Runtime != planner.Name {
				setting := fmt.Sprintf("is %q", s.Runtime)
				if s.Runtime == "" {
					setting = "is not set"
				}
				errs = append(errs, fmt.Errorf("%w: %w: agents.planner.runtime %s, but a Run with a hand-written plan serves its Planner with the runtime %q: set agents.planner.runtime to %q",
					agent.ErrInvalidRoleSettings, agent.ErrRuntimeUnavailable, setting, planner.Name, planner.Name))
			}
			check.Runtime = planner.Name // the name was checked above, once and with its own message
		}
		if err := agent.ValidateRole(served[i], def.Role, check); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return nil, nil, fmt.Errorf("%w: %w", config.ErrInvalidConfig, errors.Join(errs...))
	}
	env := slices.Concat(d.BaselineEnv, d.OwnedEnv)
	slices.Sort(env)
	runtimes := []manifest.RuntimeRecord{{Name: d.Name, Version: d.HostVersion, Environment: slices.Compact(env)}}
	if planner != nil {
		penv := slices.Concat(planner.BaselineEnv, planner.OwnedEnv)
		slices.Sort(penv)
		runtimes = append(runtimes, manifest.RuntimeRecord{Name: planner.Name, Version: planner.HostVersion, Environment: slices.Compact(penv)})
		slices.SortFunc(runtimes, func(a, b manifest.RuntimeRecord) int { return strings.Compare(a.Name, b.Name) })
	}
	agents := make([]manifest.AgentRecord, len(defs))
	for i, def := range defs {
		s, rd := settings[i], served[i]
		applied, unavailable := agent.ResolveCustomization(rd, def.Role, s.Customization)
		agents[i] = manifest.AgentRecord{
			Role:                 def.Role,
			Runtime:              rd.Name,
			HostCustomization:    applied,
			IsolationUnavailable: unavailable,
			DelegationEnforced:   s.Subagents != agent.SubagentsReadOnly && rd.Capabilities.DelegationRemoval,
			StepCap:              rd.Capabilities.StepCap,
			CostCap:              rd.Capabilities.CostCap,
		}
	}
	return runtimes, agents, nil
}

// RepositoryRoot returns the top level of the repository that contains dir, the way Git
// reports it: the working tree's directory with its symbolic links resolved, which is what
// Create freezes as the Run's repository root. It is the answer to give CreateParams.ProjectRoot
// (and to read the project's configuration from): a caller that finds the top level on its own,
// for example by walking up the path to a .git entry, can disagree with Git, which resolves a
// symbolic link to the directory that it leads to and does not accept a .git entry that is not a
// repository. dir must be an absolute path of a directory inside the working tree.
//
// It runs the inspection that Create runs (workspace.Inspect, with the same errors), so it needs
// the engine's Git and a repository with a commit; it does not apply the configuration checks
// of Create and does not require a clean working tree. It changes nothing: Git runs without
// optional locks. Without Options.GitPath, for a directory that is not absolute or not inside a
// Git repository, and for a repository without a commit it fails with an error that matches
// ErrNoRepository.
func (e *Engine) RepositoryRoot(ctx context.Context, dir string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	repo, err := e.inspectDirectory(ctx, dir)
	if err != nil {
		return "", err
	}
	return repo.Root, nil
}

// inspectDirectory is the inspection of the repository that contains dir, shared by Create and
// RepositoryRoot: the engine has a workspace manager, the directory is absolute and inside a Git
// repository that has a commit. The errors match ErrNoRepository, except that a failure that is
// none of these is returned with the directory named.
func (e *Engine) inspectDirectory(ctx context.Context, dir string) (workspace.Repository, error) {
	if e.git == nil {
		return workspace.Repository{}, fmt.Errorf("%w: the engine has no Git (Options.GitPath is empty), so it cannot work on %q", ErrNoRepository, dir)
	}
	if !filepath.IsAbs(dir) {
		return workspace.Repository{}, fmt.Errorf("%w: the repository directory %q is not an absolute path", ErrNoRepository, dir)
	}
	repo, err := e.git.Inspect(ctx, filepath.Clean(dir))
	switch {
	case errors.Is(err, workspace.ErrNoCommit):
		return workspace.Repository{}, fmt.Errorf("%w: %q has no commit, and a Run needs a base commit: %w", ErrNoRepository, dir, err)
	case errors.Is(err, workspace.ErrGit):
		return workspace.Repository{}, fmt.Errorf("%w: %q is not inside a Git repository that Git can read: %w", ErrNoRepository, dir, err)
	case err != nil:
		return workspace.Repository{}, fmt.Errorf("engine: inspect the repository %q: %w", dir, err)
	}
	return repo, nil
}

// inspectRepository makes the repository checks of Create, in this order: the
// engine has a workspace manager; the configuration can be honoured
// (checkAvailable); the directory is inside a Git repository that has a commit;
// the project root that the caller claims is the top level of that repository;
// the repository has no grafts file (workspace.ErrGrafts, which the workspace
// operations that judge history refuse too); the working tree is clean when the
// configuration requires it. It changes nothing: the inspection runs Git without
// optional locks.
func (e *Engine) inspectRepository(ctx context.Context, p CreateParams) (workspace.Repository, error) {
	if e.git == nil {
		return workspace.Repository{}, fmt.Errorf("%w: the engine has no Git (Options.GitPath is empty), so it cannot work on %q", ErrNoRepository, p.Repository)
	}
	if err := checkAvailable(p.Config, p.Plan != nil); err != nil {
		return workspace.Repository{}, err
	}
	repo, err := e.inspectDirectory(ctx, p.Repository)
	if err != nil {
		return workspace.Repository{}, err
	}
	if p.ProjectRoot != "" && filepath.Clean(p.ProjectRoot) != repo.Root {
		return workspace.Repository{}, fmt.Errorf("%w: the configuration was read from %q, but Git reports %q as the top level of the repository that contains %q; use the top level that Git reports (RepositoryRoot), so that the Run is frozen under the configuration of its own repository",
			ErrProjectRootMismatch, p.ProjectRoot, repo.Root, p.Repository)
	}
	if err := e.git.CheckGrafts(ctx, repo.Root); err != nil {
		if errors.Is(err, workspace.ErrGrafts) {
			return workspace.Repository{}, fmt.Errorf("engine: the repository %q cannot be used for a Run (remove the grafts file, or use a repository without one): %w", repo.Root, err)
		}
		return workspace.Repository{}, fmt.Errorf("engine: check the repository %q for a grafts file: %w", repo.Root, err)
	}
	if clean := p.Config.Workspace.RequireCleanRepository; repo.Dirty && (clean == nil || *clean) {
		return workspace.Repository{}, fmt.Errorf("%w: %s has uncommitted changes or untracked files that Git does not ignore; commit, stash or remove them, or set workspace.requireCleanRepository to false (SPEC §13, R-WS-01)",
			ErrDirtyRepository, repo.Root)
	}
	return repo, nil
}

// checkAvailable returns nil when milestone M1b can honour the configuration of a
// Run with a repository, and otherwise one error that matches ErrNotAvailable and
// holds one message for every offending setting, naming the setting, the value
// and the milestone that brings the feature. The workflow driver checks the
// frozen policy of the Run with it again, so a Run that was created by another
// engine cannot start what this one cannot do.
//
// M1b has no plan approval (M2), no Evaluator (M3), no Standard (M2) or Strict
// (M3) strategy, no Coordinator and no per-Phase effort from the Planner (M2). A
// Planner whose effort the Coordinator would decide is fine when the plan runtime
// serves it (plannerFromPlan), because that runtime starts no agent and has no
// effort. An unset requirePlanApproval is the default, true, and counts as set.
func checkAvailable(cfg config.Config, plannerFromPlan bool) error {
	var problems []error
	add := func(format string, args ...any) { problems = append(problems, fmt.Errorf(format, args...)) }
	if a := cfg.Execution.RequirePlanApproval; a == nil || *a {
		add("execution.requirePlanApproval is true: waiting for the user's approval of the plan arrives with the approval commands in M2; set it to false for this Run")
	}
	if r := cfg.Verification.IndependentReview; r != "none" {
		add("verification.independentReview is %q: the independent Evaluator arrives in M3; set it to \"none\" for this Run", r)
	}
	switch strategy := cfg.Execution.Strategy; strategy {
	case "phased":
	case "standard":
		add("execution.strategy is %q: only \"phased\" is available in M1b, and the Standard strategy arrives in M2", strategy)
	case "strict":
		add("execution.strategy is %q: only \"phased\" is available in M1b, and the Strict strategy arrives in M3", strategy)
	default:
		add("execution.strategy is %q: only \"phased\" is available in M1b", strategy)
	}
	if a := cfg.Agents.Planner; a != nil && a.Effort != nil && a.Effort.DecidedBy == string(domain.RoleCoordinator) && !plannerFromPlan {
		add("agents.planner.effort is decided by the coordinator: the Coordinator and the allocation of effort arrive in M2; give the Planner a fixed effort, or serve it with a hand-written plan")
	}
	if a := cfg.Agents.Implementer; a != nil && a.Effort != nil && a.Effort.DecidedBy == string(domain.RolePlanner) {
		add("agents.implementer.effort is decided by the planner: the effort that the plan proposes for each Phase is used from M2; give the Implementer a fixed effort")
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrNotAvailable, errors.Join(problems...))
}

// frozenPlan is a hand-written plan that Create validated: the canonical bytes
// that the Run freezes, and the plan runtime that was built from exactly those
// bytes with what it described.
type frozenPlan struct {
	data    []byte
	runtime agent.Runtime
	desc    agent.Description
}

// freezePlan validates the hand-written plan and builds the plan runtime from its
// canonical encoding, the strictjson.EncodeIndent of the decoded plan:
//
//  1. the engine has a Runtime and a PlannerRuntime (ErrNoRuntime): the plan
//     serves the Planner only, and the other roles need the engine's runtime;
//  2. the plan decodes and validates (artifact.DecodePlan), and the canonical
//     encoding passes the output contract of the Planner, so that Create cannot
//     freeze a plan that the Planner Attempt would later refuse (ErrInvalidPlan);
//  3. every verificationRef names a command of the configuration
//     (resolveVerificationRefs, ErrInvalidPlan);
//  4. PlannerRuntime builds the runtime from a copy of the canonical bytes, and it
//     describes itself.
//
// It reads nothing but its arguments and writes nothing.
func (e *Engine) freezePlan(ctx context.Context, plan []byte, cfg config.Config) (frozenPlan, error) {
	switch {
	case e.runtime == nil:
		return frozenPlan{}, fmt.Errorf("%w: a Run with a plan needs the runtime of the engine for the roles other than the Planner", ErrNoRuntime)
	case e.plannerRuntime == nil:
		return frozenPlan{}, fmt.Errorf("%w: the engine has no Options.PlannerRuntime to serve the plan", ErrNoRuntime)
	}
	if len(plan) > maxOutputBytes {
		return frozenPlan{}, fmt.Errorf("%w: the plan has %d bytes, the limit is %d", ErrInvalidPlan, len(plan), maxOutputBytes)
	}
	decoded, err := artifact.DecodePlan(plan)
	if err != nil {
		return frozenPlan{}, fmt.Errorf("%w: %w", ErrInvalidPlan, err)
	}
	canonical, err := strictjson.EncodeIndent(decoded)
	if err != nil {
		return frozenPlan{}, fmt.Errorf("%w: encode the plan: %w", ErrInvalidPlan, err)
	}
	// What the plan runtime serves goes through the output contract of the Planner
	// at the Attempt, so it must pass it, unchanged, here.
	stored, err := validatePlan(canonical)
	if err != nil {
		return frozenPlan{}, fmt.Errorf("%w: %w", ErrInvalidPlan, err)
	}
	if !bytes.Equal(stored, canonical) {
		return frozenPlan{}, fmt.Errorf("%w: the canonical encoding of the plan is not stable", ErrInvalidPlan)
	}
	if err := resolveVerificationRefs(decoded, cfg.Commands); err != nil {
		return frozenPlan{}, fmt.Errorf("%w: %w", ErrInvalidPlan, err)
	}
	rt, err := e.plannerRuntime(slices.Clone(canonical))
	switch {
	case err != nil:
		return frozenPlan{}, fmt.Errorf("engine: build the plan runtime: %w", err)
	case rt == nil:
		return frozenPlan{}, errors.New("engine: Options.PlannerRuntime returned no runtime")
	}
	d, err := rt.Describe(ctx)
	if err != nil {
		return frozenPlan{}, fmt.Errorf("engine: describe the plan runtime: %w", err)
	}
	return frozenPlan{data: canonical, runtime: rt, desc: d}, nil
}

// resolveVerificationRefs checks that every verificationRef of every Phase of the
// plan names a command of the configuration (R-CFG-02): a plan cannot introduce a
// command of its own. It reports every unresolved reference, with the JSON Pointer
// of its place in the plan, in one error. The Planner contract does not do this,
// because the contract knows no policy; the engine calls it for a plan that
// arrives at Create and for a plan that a Planner produced, against the frozen
// policy.
func resolveVerificationRefs(plan artifact.Plan, commands map[string]config.Command) error {
	var errs []error
	for i, ph := range plan.Phases {
		for j, ref := range ph.VerificationRefs {
			if _, ok := commands[ref]; !ok {
				errs = append(errs, fmt.Errorf("/phases/%d/verificationRefs/%d: %q (Phase %s) is not a command of the configuration", i, j, ref, ph.ID))
			}
		}
	}
	return errors.Join(errs...)
}

// workspaceRoot returns the directory that holds the worktrees of the Run id and
// refuses one that is the repository's top level or Git directory, or lies inside
// one of them (ErrInvalidWorkspaceRoot, R-WS-02). The root is
// <workspace.root>/<run-id> when the configuration sets workspace.root, and the
// worktrees/ directory of the Run otherwise (SPEC §13). Neither exists yet, so the
// links of the deepest ancestor that exists are resolved before the comparison
// with the repository, which Git reports with its links resolved.
func (e *Engine) workspaceRoot(cfg config.Config, id domain.RunID, repo workspace.Repository) (string, error) {
	root := filepath.Join(storage.RunDir(e.stateRoot, id), domain.WorktreesDir)
	if r := cfg.Workspace.Root; r != "" {
		root = filepath.Join(r, string(id))
	}
	for _, guarded := range []struct{ name, dir string }{{"top level", repo.Root}, {"Git directory", repo.CommonDir}} {
		if guarded.dir == "" {
			continue
		}
		for _, candidate := range []string{root, resolveExisting(root)} {
			for _, dir := range []string{guarded.dir, resolveExisting(guarded.dir)} {
				if inside(candidate, dir) {
					return "", fmt.Errorf("%w: %s is the %s of the repository %s or lies inside it; set workspace.root to a directory outside the repository, or move the state root (SPEC §13, R-WS-02)",
						ErrInvalidWorkspaceRoot, root, guarded.name, repo.Root)
				}
			}
		}
	}
	return root, nil
}

// inside reports whether path is dir or lies below it. Both are absolute and
// clean.
func inside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveExisting resolves the symbolic links of the deepest ancestor of path
// that exists and appends the rest of the path, which may not exist yet. It
// returns path itself when nothing can be resolved.
func resolveExisting(path string) string {
	rest := ""
	for p := path; ; p = filepath.Dir(p) {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, rest)
		}
		if filepath.Dir(p) == p {
			return path
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}
