package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/runtime/planfile"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/strictjson"
)

// Planning and plan validation (SPEC §6 rows run-03 to run-07 and run-22, §8 Plan,
// §12.3, §18; R-CTX-02, R-WS-02, R-FSM-04): Run.Execute takes a prepared Run through
// a Planner Attempt in the integration worktree, validates the plan that it
// produced and accepts it, or blocks the Run before any Implementer is scheduled. No
// transition is added: every event the driver commits is a row of the tables.
//
// The tests pin the driver to Executing (pipeline.hold, holdDriverAt), where the
// planning ends, so that they stay valid when the driver dispatches the Phases.

// planned returns a pipeline for a Run with a hand-written plan (the Planner is
// served by the plan runtime, and rt is the engine's runtime for every other role)
// whose driver stops in Executing. mods change the configuration.
func planned(t *testing.T, rt *fake.Runtime, mods ...func(*config.Config)) *pipeline {
	t.Helper()
	p := newPipeline(t, rt)
	p.cfg = pipelineConfig(t, mods...)
	p.hold = domain.RunStateExecuting
	return p
}

// plannedByTheEngine is planned for a Run without a plan: the engine's runtime, rt,
// serves the Planner too. mods change the configuration after the Planner's
// settings were removed, so that a test can give the Planner a model.
func plannedByTheEngine(t *testing.T, rt *fake.Runtime, mods ...func(*config.Config)) *pipeline {
	t.Helper()
	p := planned(t, rt)
	p.cfg = pipelineConfig(t, append([]func(*config.Config){func(c *config.Config) { c.Agents.Planner = nil }}, mods...)...)
	return p
}

// plannerReturns is a fake runtime whose Planner answers with output, as SPEC §18
// describes (the plan enters as the Planner's output), and whose other roles fail.
// mod changes the behavior of the Planner.
func plannerReturns(output []byte, mod ...func(*fake.Behavior)) *fake.Runtime {
	return fakeRuntime(func(c fake.Call) fake.Behavior {
		if c.Request.Role != domain.RolePlanner {
			return fake.Behavior{Outcome: domain.OutcomeFailed}
		}
		b := fake.Behavior{Output: output}
		for _, m := range mod {
			m(&b)
		}
		return b
	})
}

// recordingRuntime wraps a runtime and records the requests that it is started
// with, so that a test sees what the engine asked the plan runtime, which ignores
// them.
type recordingRuntime struct {
	agent.Runtime
	mu   sync.Mutex
	reqs []agent.Request
}

func (r *recordingRuntime) Start(ctx context.Context, req agent.Request) (agent.Execution, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req)
	r.mu.Unlock()
	return r.Runtime.Start(ctx, req)
}

func (r *recordingRuntime) requests() []agent.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.reqs)
}

// planningEvents are the events of a Run that was prepared and planned, in order.
var planningEvents = []domain.EventType{
	domain.EventRunCreated, domain.EventManifestFrozen, domain.EventRunPrepared, domain.EventStrategySelected,
	domain.EventAttemptScheduled, domain.EventAttemptStarted, domain.EventAttemptFinished,
	domain.EventPlanGenerated, domain.EventPlanAccepted,
}

// eventOf returns the payload of the first event of the type T in the journal.
func eventOf[T domain.Payload](t testing.TB, runDir string) T {
	t.Helper()
	for _, ev := range readEvents(t, runDir) {
		if p, ok := ev.Payload.(T); ok {
			return p
		}
	}
	var zero T
	t.Fatalf("the journal holds no %T", zero)
	return zero
}

// onlyAttempt returns the only Attempt of the role and fails the test when there is
// not exactly one.
func onlyAttempt(t testing.TB, s projection.State, role domain.Role) projection.Attempt {
	t.Helper()
	ids := attemptsOfRole(s, role)
	if len(ids) != 1 {
		t.Fatalf("the Run has %d %s Attempts, want one: %v", len(ids), role, ids)
	}
	a, _ := s.Attempt(ids[0])
	return a
}

// requireNoImplementer fails the test when an Implementer Attempt was scheduled: no
// agent works on the code before an accepted plan exists (R-FSM-04, invariant 1).
func requireNoImplementer(t testing.TB, s projection.State) {
	t.Helper()
	if ids := attemptsOfRole(s, domain.RoleImplementer); len(ids) != 0 {
		t.Errorf("the Run has Implementer Attempts %v", ids)
	}
}

// requirePlannerInput fails the test unless the Planner Attempt has the fixed input
// of R-CTX-02 at attempts/<id>/input.json, in its canonical encoding, with the
// request, the worktree, the base commit and the sorted names of the configured
// commands, and unless AttemptScheduled refers to it. It returns the input.
func requirePlannerInput(t *testing.T, runDir string, a projection.Attempt, worktree string, base domain.CommitID, cfg config.Config) artifact.PlannerInput {
	t.Helper()
	path := domain.AttemptInputPath(a.ID)
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(path)))
	if err != nil {
		t.Fatalf("the Planner Attempt has no input file: %v", err)
	}
	in, err := artifact.DecodePlannerInput(data)
	if err != nil {
		t.Fatalf("the input does not decode: %v\n%s", err, data)
	}
	if canonical, err := strictjson.EncodeIndent(in); err != nil || !bytes.Equal(canonical, data) {
		t.Errorf("the input is not in the canonical encoding:\n%s", data)
	}
	var names []string
	for name := range cfg.Commands {
		names = append(names, name)
	}
	slices.Sort(names)
	if in.Request != testRequest || in.Workspace != worktree || in.BaseCommit != base || !slices.Equal(in.Checks, names) {
		t.Errorf("the input is %+v, want the request %q, the worktree %s, the base %s and the checks %v", in, testRequest, worktree, base, names)
	}
	if want := refOf(t, newFile{Path: path, Data: data}); a.Input != want {
		t.Errorf("the Attempt refers to its input as %+v, want %+v", a.Input, want)
	}
	scheduled := eventOf[domain.AttemptScheduled](t, runDir)
	if scheduled.Input != a.Input || scheduled.BaseCommit != base || scheduled.Role != domain.RolePlanner ||
		scheduled.PhaseID != "" || scheduled.Revision != 0 {
		t.Errorf("AttemptScheduled is %+v, want the Planner with the input %+v at %s and no Phase", scheduled, a.Input, base)
	}
	return in
}

// requireAccepted fails the test unless the Run is in Executing with the plan as
// Plan Revision 1: PlanAccepted names plans/rev-0001/plan.json in the canonical
// bytes, its Phases are those of the plan in plan order, and every Phase is
// Pending.
func requireAccepted(t *testing.T, runDir string, s projection.State, plan artifact.Plan, canonical []byte) {
	t.Helper()
	if s.Run.State != domain.RunStateExecuting || s.Run.PlanRevision != 1 || !s.Run.PendingPlan.IsZero() {
		t.Fatalf("the Run is %s at plan revision %d with the pending plan %+v, want Executing at revision 1 with none (suspensions %+v)",
			s.Run.State, s.Run.PlanRevision, s.Run.PendingPlan, s.Run.Suspensions)
	}
	accepted := eventOf[domain.PlanAccepted](t, runDir)
	stored, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.PlanPath(1))))
	if err != nil {
		t.Fatalf("plans/rev-0001/plan.json: %v", err)
	}
	if accepted.Revision != 1 || accepted.Plan != refOf(t, newFile{Path: domain.PlanPath(1), Data: canonical}) || !bytes.Equal(stored, canonical) {
		t.Errorf("PlanAccepted is %+v and the plan file holds\n%s\nwant revision 1 and the canonical plan\n%s", accepted, stored, canonical)
	}
	want := plan.PhaseDefinitions()
	if len(accepted.Phases) != len(want) {
		t.Fatalf("PlanAccepted lists %d Phases, want %d", len(accepted.Phases), len(want))
	}
	for i, def := range want {
		if got := accepted.Phases[i]; got.ID != def.ID || !slices.Equal(got.DependsOn, def.DependsOn) {
			t.Errorf("Phase %d of PlanAccepted is %+v, want %+v", i, got, def)
		}
	}
	rev, ok := s.CurrentRevision()
	if !ok || len(rev.Phases) != len(want) {
		t.Fatalf("the current revision is %+v", rev)
	}
	for i, ph := range rev.Phases {
		if ph.ID != want[i].ID || ph.State != domain.PhaseStatePending || len(ph.Attempts) != 0 {
			t.Errorf("Phase %d is %s %s with %d Attempts, want %s Pending with none", i, ph.ID, ph.State, len(ph.Attempts), want[i].ID)
		}
	}
	requireNoImplementer(t, s)
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// ---------------------------------------------------------------------------
// The Planner Attempt
// ---------------------------------------------------------------------------

// A Run with a hand-written plan: the Planner Attempt runs on the plan runtime in
// the integration worktree of the prepared Run, with its fixed input, and the plan
// goes through validation to Executing. The engine's runtime is not started.
func TestPlanningRunsThePlannerOnThePlanFileRuntimeInTheIntegrationWorktree(t *testing.T) {
	rt := completing(t)
	p := planned(t, rt)
	seen := &recordingRuntime{}
	p.planner.wrap = func(r agent.Runtime) agent.Runtime { seen.Runtime = r; return seen }
	user := planBytes(t, samplePlan())
	run := p.create(user)
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)
	before := markRepo(t, p.repo)

	s := execute(t, run)

	canonical := canonicalPlan(t, user)
	requireAccepted(t, runDir, s, samplePlan(), canonical)
	if got := eventTypes(t, runDir); !slices.Equal(got, planningEvents) {
		t.Errorf("the events are %v, want %v", got, planningEvents)
	}
	planner := onlyAttempt(t, s, domain.RolePlanner)
	if planner.State != domain.AttemptStateFinished || planner.BaseCommit != base {
		t.Errorf("the Planner Attempt is %s at %s, want Finished at %s", planner.State, planner.BaseCommit, base)
	}
	worktree := p.integrationWorktree(run)
	if want := p.worktreeRound(run, domain.IntegrationWorktree, 1); worktree != want {
		t.Fatalf("the integration worktree is %s, want %s", worktree, want)
	}
	if b := readBinding(t, runDir, planner.ID); b.Runtime != planfile.Name || b.Role != domain.RolePlanner ||
		b.Workspace != worktree || b.BaseCommit != base || b.SessionID != "" {
		t.Errorf("the binding is %+v, want the Planner on %s in %s at %s, without a session", b, planfile.Name, worktree, base)
	}
	in := requirePlannerInput(t, runDir, planner, worktree, base, p.cfg)

	// The request that the plan runtime was started with: the worktree and the
	// instructions that the input renders, under the output contract of the plan.
	reqs := seen.requests()
	if len(reqs) != 1 {
		t.Fatalf("the plan runtime was started %d times, want once", len(reqs))
	}
	if r := reqs[0]; r.Role != domain.RolePlanner || r.Workspace != worktree || r.Instructions != in.Instructions() || r.OutputSchema != artifact.PlanSchema {
		t.Errorf("the plan runtime was asked %+v, want the Planner in %s with the instructions of its input", r, worktree)
	}
	if rt.Starts() != 0 || len(rt.Calls()) != 0 {
		t.Errorf("the engine's runtime was started %d times for the Planner", rt.Starts())
	}
	if got := p.planner.received(); len(got) != 1 || !bytes.Equal(got[0], canonical) {
		t.Errorf("the plan runtime was built from %d byte strings, want the frozen plan once, at Create", len(got))
	}
	// The plan that the Planner produced is the frozen one, byte for byte.
	if output, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.AttemptOutputPath(planner.ID, 1)))); err != nil || !bytes.Equal(output, canonical) {
		t.Errorf("the output of the Planner Attempt is %q (%v), want the frozen plan", output, err)
	}
	generated := eventOf[domain.PlanGenerated](t, runDir)
	if generated.AttemptID != planner.ID || generated.Artifact != planner.Output {
		t.Errorf("PlanGenerated is %+v, want the output of %s, %+v", generated, planner.ID, planner.Output)
	}
	requireCheckoutUntouched(t, p.repo, before)
}

// Without a plan, the engine's runtime serves the Planner (SPEC §18: the fake
// runtime returns the plan), after the check of the runtime that the manifest
// records for the role. The request is built from frozen sources, and the Attempt
// has a session of its own.
func TestPlanningRunsThePlannerOnTheEnginesRuntime(t *testing.T) {
	rt := plannerReturns(planBytes(t, samplePlan()))
	p := plannedByTheEngine(t, rt, func(c *config.Config) {
		c.Agents.Planner = &config.Agent{Model: "planner-model", Effort: &config.Effort{Mode: "fixed", Value: "high"}}
	})
	run := p.create(nil)
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)

	s := execute(t, run)

	requireAccepted(t, runDir, s, samplePlan(), canonicalPlan(t, planBytes(t, samplePlan())))
	if got := eventTypes(t, runDir); !slices.Equal(got, planningEvents) {
		t.Errorf("the events are %v, want %v", got, planningEvents)
	}
	planner := onlyAttempt(t, s, domain.RolePlanner)
	worktree := p.integrationWorktree(run)
	in := requirePlannerInput(t, runDir, planner, worktree, base, p.cfg)
	calls := rt.Calls()
	if rt.Starts() != 1 || len(calls) != 1 {
		t.Fatalf("the engine's runtime was started %d times, want once", rt.Starts())
	}
	r := calls[0].Request
	if r.Role != domain.RolePlanner || r.Workspace != worktree || r.Instructions != in.Instructions() || r.OutputSchema != artifact.PlanSchema {
		t.Errorf("the request is %+v, want the Planner in %s with the instructions of its input and the plan schema", r, worktree)
	}
	if r.Model != "planner-model" || r.Effort != "high" {
		t.Errorf("the request has model %q and effort %q, want those of the policy", r.Model, r.Effort)
	}
	if r.SessionID == "" || r.SessionID != planner.SessionID || calls[0].SessionID != r.SessionID {
		t.Errorf("the request has the session %q, the Attempt %q: the engine draws one before the launch", r.SessionID, planner.SessionID)
	}
	if b := readBinding(t, runDir, planner.ID); b.Runtime != "fake" || b.Model != "planner-model" || b.Effort != "high" ||
		b.Workspace != worktree || b.BaseCommit != base || b.SessionID != r.SessionID {
		t.Errorf("the binding is %+v", b)
	}
	if got := p.planner.received(); len(got) != 0 {
		t.Errorf("a Run without a plan built the plan runtime %d times", len(got))
	}
}

// Every Attempt gets a session ID of its own where the runtime supports it.
func TestPlanningGivesEveryPlannerAttemptAFreshSession(t *testing.T) {
	rt := plannerReturns(planBytes(t, samplePlan()))
	p := plannedByTheEngine(t, rt)
	var sessions []domain.SessionID
	for range 2 {
		s := execute(t, p.create(nil))
		sessions = append(sessions, onlyAttempt(t, s, domain.RolePlanner).SessionID)
	}
	if sessions[0] == "" || sessions[1] == "" || sessions[0] == sessions[1] {
		t.Errorf("the Planner Attempts have the sessions %q: each Attempt needs a fresh one", sessions)
	}
}

// The runtime that the manifest records for the Planner must be the one that
// serves it: a Run that was opened by an engine with another runtime launches no
// Planner, and the Run is blocked with the reason, not left idle.
func TestPlanningChecksTheRuntimeThatTheRunRecordedForThePlanner(t *testing.T) {
	rt := plannerReturns(planBytes(t, samplePlan()))
	p := plannedByTheEngine(t, rt)
	p.hold = domain.RunStatePlanning
	run := p.create(nil)
	id := run.ID()
	if s := execute(t, run); s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s, want Planning", s.Run.State)
	}
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}

	d := fakeDescription()
	d.Name = "other"
	other := fakeRuntimeFor(d, nil)
	p.hold = ""
	reopened, _ := p.open(p.engine(func(o *Options) { o.Runtime = other }), id, OpenParams{})
	s := execute(t, reopened)

	if s.Run.State != domain.RunStateBlocked {
		t.Fatalf("the Run is %s, want Blocked", s.Run.State)
	}
	sus := suspension(t, s)
	if sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStatePlanning ||
		!strings.Contains(sus.Detail, "other") || !strings.Contains(sus.Detail, "fake") {
		t.Errorf("the suspension is %+v, want missing_environment, resume Planning, naming both runtimes", sus)
	}
	if len(s.Attempts) != 0 || rt.Starts() != 0 || other.Starts() != 0 {
		t.Errorf("an agent was started: %d Attempts, %d and %d starts", len(s.Attempts), rt.Starts(), other.Starts())
	}
}

// A Run with a hand-written plan is served by the plan runtime or not at all: an
// engine that cannot build it (no Options.PlannerRuntime) launches no Planner, never
// falls back to its own runtime, and blocks the Run with the reason. An engine that can
// build it later resumes the Run, which then plans from the frozen plan.
func TestPlanningNeedsThePlanRuntimeOfARunWithAPlan(t *testing.T) {
	rt := plannerReturns(planBytes(t, samplePlan()))
	p := planned(t, rt)
	p.hold = domain.RunStatePlanning
	run := p.create(planBytes(t, samplePlan()))
	id := run.ID()
	if s := execute(t, run); s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s, want Planning", s.Run.State)
	}
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}

	p.hold = domain.RunStateExecuting
	without, _ := p.open(p.engine(func(o *Options) { o.PlannerRuntime = nil }), id, OpenParams{})
	s := execute(t, without)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStatePlanning ||
		!strings.Contains(sus.Detail, "PlannerRuntime") {
		t.Fatalf("the Run is %s with the suspension %+v, want Blocked, missing_environment, resume Planning, naming Options.PlannerRuntime", s.Run.State, sus)
	}
	if len(s.Attempts) != 0 || rt.Starts() != 0 {
		t.Errorf("the engine's own runtime served the Planner of a Run with a plan: %d Attempts, %d starts", len(s.Attempts), rt.Starts())
	}
	if err := without.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}

	again, _ := p.open(p.engine(), id, OpenParams{})
	mustPropose(t, again, domain.RunResumed{To: domain.RunStatePlanning})
	s = execute(t, again)
	requireAccepted(t, p.runDir(id), s, samplePlan(), canonicalPlan(t, planBytes(t, samplePlan())))
	if rt.Starts() != 0 {
		t.Errorf("the engine's own runtime was started %d times", rt.Starts())
	}
}

// A Run whose integration worktree is gone cannot start its Planner: it is blocked
// with missing_environment and resumes at Planning (Bellona neither creates the
// worktree again nor chooses another one). Once the user has restored the directory,
// the resumed Run plans.
func TestPlanningWithoutTheIntegrationWorktreeBlocksTheRun(t *testing.T) {
	rt := completing(t)
	p := planned(t, rt)
	p.hold = domain.RunStatePlanning
	run := p.create(planBytes(t, samplePlan()))
	id := run.ID()
	runDir := p.runDir(run.ID())
	if s := execute(t, run); s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s, want Planning", s.Run.State)
	}
	worktree := p.integrationWorktree(run)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatal(err)
	}

	p.hold = domain.RunStateExecuting
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStatePlanning ||
		!strings.Contains(sus.Detail, worktree) {
		t.Fatalf("the Run is %s with the suspension %+v, want Blocked, missing_environment, resume Planning, naming %s", s.Run.State, sus, worktree)
	}
	if len(s.Attempts) != 0 {
		t.Errorf("an Attempt was scheduled: %+v", s.Attempts)
	}
	// Resuming without a change blocks the Run again, with the same cause.
	mustPropose(t, reopened, domain.RunResumed{To: domain.RunStatePlanning})
	if again := stateOf(t, reopened); again.Run.State != domain.RunStateBlocked || len(again.Run.Suspensions) != 1 || suspension(t, again).Detail != sus.Detail {
		t.Errorf("the resumed Run is %s with the suspensions %+v, want Blocked again for the same cause", again.Run.State, again.Run.Suspensions)
	}
	// The user restores the worktree, and the resumed Run plans in it.
	if err := os.MkdirAll(worktree, 0o750); err != nil {
		t.Fatal(err)
	}
	mustPropose(t, reopened, domain.RunResumed{To: domain.RunStatePlanning})
	s = execute(t, reopened)
	requireAccepted(t, runDir, s, samplePlan(), canonicalPlan(t, planBytes(t, samplePlan())))
	if b := readBinding(t, runDir, onlyAttempt(t, s, domain.RolePlanner).ID); b.Workspace != worktree {
		t.Errorf("the Planner ran in %s, want the restored %s", b.Workspace, worktree)
	}
}

// Close before the Planner Attempt, then Open and Execute: the plan runtime is built
// again from the frozen definitions/plan.json, never from the user's file, which
// changed meanwhile.
func TestPlanningAfterOpenServesThePlannerFromTheFrozenPlan(t *testing.T) {
	rt := completing(t)
	p := planned(t, rt)
	p.hold = domain.RunStatePlanning
	file := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(file, planBytes(t, samplePlan()), 0o600); err != nil {
		t.Fatal(err)
	}
	user, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	frozen := canonicalPlan(t, user)
	run := p.create(user)
	id := run.ID()
	runDir := p.runDir(id)
	if s := execute(t, run); s.Run.State != domain.RunStatePlanning || len(s.Attempts) != 0 {
		t.Fatalf("the Run is %s with %d Attempts, want Planning with none", s.Run.State, len(s.Attempts))
	}
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	// The user's file changes: one Phase fewer. Nothing may read it again.
	other := samplePlan(func(pl *artifact.Plan) { pl.Phases = pl.Phases[:1] })
	if err := os.WriteFile(file, planBytes(t, other), 0o600); err != nil {
		t.Fatal(err)
	}

	hook := &plannerHook{}
	p.hold = domain.RunStateExecuting
	reopened, _ := p.open(p.engine(func(o *Options) { o.PlannerRuntime = hook.build }), id, OpenParams{})
	if got := hook.received(); len(got) != 0 {
		t.Fatalf("Open built the plan runtime (%d calls): it must not call anything", len(got))
	}
	s := execute(t, reopened)

	got := hook.received()
	if len(got) != 1 || !bytes.Equal(got[0], frozen) {
		t.Fatalf("the plan runtime was built from %d byte strings %q, want the frozen plan once", len(got), got)
	}
	requireAccepted(t, runDir, s, samplePlan(), frozen)
	if rt.Starts() != 0 {
		t.Errorf("the engine's runtime was started %d times", rt.Starts())
	}
	if changed, _ := os.ReadFile(file); bytes.Equal(changed, user) {
		t.Fatal("the test did not change the user's file")
	}
}

// The test seam: holdDriverAt pins the driver to a state, Execute returns there with
// nothing launched, and moving the hold on lets the driver go on at once.
func TestPlanningHoldDriverAt(t *testing.T) {
	rt := plannerReturns(planBytes(t, samplePlan()))
	p := plannedByTheEngine(t, rt)
	p.hold = domain.RunStatePlanning
	run := p.create(nil)

	if s := execute(t, run); s.Run.State != domain.RunStatePlanning || len(s.Attempts) != 0 {
		t.Fatalf("the Run is %s with %d Attempts, want Planning with none", s.Run.State, len(s.Attempts))
	}
	if err := run.holdDriverAt(testCtx(t), domain.RunState("Elsewhere")); err == nil {
		t.Error("holdDriverAt accepted a state that is not a Run state")
	}
	if s := execute(t, run); s.Run.State != domain.RunStatePlanning || rt.Starts() != 0 {
		t.Errorf("a refused hold changed the Run: %s after %d starts", s.Run.State, rt.Starts())
	}
	// Moving the hold on lets the driver go through the planning at once. It holds at
	// Executing, where the planning ends, because the driver dispatches the Phases from
	// there and the runtime of this test fails every role but the Planner.
	if err := run.holdDriverAt(testCtx(t), domain.RunStateExecuting); err != nil {
		t.Fatal(err)
	}
	s := execute(t, run)
	if s.Run.State != domain.RunStateExecuting || rt.Starts() != 1 {
		t.Errorf("the Run is %s after %d starts once the hold was lifted, want Executing after one", s.Run.State, rt.Starts())
	}
}

// A Planner Attempt that a crash left Scheduled or Running is never launched again
// (invariant 11): Open and Execute find an Attempt without a worker, Execute marks it
// Unknown (row attempt-10) and the Run is suspended to RecoveryRequired with the reason
// unknown_outcome (row run-24), resume Planning, which M1b cannot resume.
func TestPlanningDoesNotLaunchThePlannerAgainAfterACrash(t *testing.T) {
	started := make(chan fake.Call, 1)
	gate := make(chan struct{})
	rt := plannerReturns(planBytes(t, samplePlan()), func(b *fake.Behavior) { b.Gate, b.Started = gate, started })
	p := plannedByTheEngine(t, rt)
	run := p.create(nil)
	id := run.ID()
	runDir := p.runDir(id)

	waiting := make(chan error, 1)
	go func() {
		_, err := run.Execute(testCtx(t))
		waiting <- err
	}()
	select {
	case <-started:
	case <-testCtx(t).Done():
		t.Fatal("the Planner was not started")
	}
	// A crash: the handle stops at once, with the Planner still running.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = run.Close(ctx)
	close(gate)
	if err := <-waiting; !errors.Is(err, ErrClosed) {
		t.Fatalf("the Execute that waited returned %v, want ErrClosed", err)
	}
	crashed := replayed(t, runDir)
	planner := onlyAttempt(t, crashed, domain.RolePlanner)
	if planner.State != domain.AttemptStateScheduled && planner.State != domain.AttemptStateRunning {
		t.Fatalf("the crash left the Planner Attempt %s", planner.State)
	}
	events := len(readEvents(t, runDir))

	reopened, rep := p.open(p.engine(), id, OpenParams{})
	if !slices.Equal(rep.UncertainAttempts, []domain.AttemptID{planner.ID}) {
		t.Errorf("Open reports the uncertain Attempts %v, want %s", rep.UncertainAttempts, planner.ID)
	}
	s := execute(t, reopened)

	if rt.Starts() != 1 {
		t.Errorf("the Planner was started %d times, want only the first", rt.Starts())
	}
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateRecoveryRequired || sus.Reason != domain.SuspendReasonUnknownOutcome || sus.ResumeState != domain.RunStatePlanning ||
		len(s.Attempts) != 1 || len(readEvents(t, runDir)) != events+2 {
		t.Errorf("the Run is %s with %+v and %d Attempts after %d events (were %d): want RecoveryRequired, unknown_outcome, resume Planning and two events more",
			s.Run.State, sus, len(s.Attempts), len(readEvents(t, runDir)), events)
	}
	if got, _ := s.Attempt(planner.ID); got.State != domain.AttemptStateUnknown {
		t.Errorf("the Planner Attempt is %s, want Unknown", got.State)
	}
}

// ---------------------------------------------------------------------------
// The end of the Planner Attempt
// ---------------------------------------------------------------------------

// A Planner Attempt that ends Failed, TimedOut or Cancelled blocks the Run with
// limit_reached, resume Planning: the Run-wide Planner retry limit is zero in M1b.
// It includes the output that the Planner contract refuses, a plan that does not
// decode or validate (an invalid scope pattern, a cycle), which no plan validation
// ever sees. Resuming such a Run without a change blocks it again (SPEC §6.3), and
// the Planner is not run a second time.
func TestPlanningPlannerThatDoesNotFinishBlocksTheRun(t *testing.T) {
	badScope := samplePlan(func(pl *artifact.Plan) { pl.Phases[0].ChangeScope = []string{"../escape/**"} })
	cycle := samplePlan(func(pl *artifact.Plan) { pl.Phases[0].DependsOn = []domain.PhaseID{phase2} })
	for _, c := range []struct {
		name   string
		output []byte
		mod    func(*fake.Behavior)
		state  domain.AttemptState
		detail string
	}{
		{"a Planner that fails", nil, func(b *fake.Behavior) { b.Outcome, b.Detail = domain.OutcomeFailed, "the host went away" },
			domain.AttemptStateFailed, "the host went away"},
		{"a Planner that times out", nil, func(b *fake.Behavior) { b.Outcome, b.Stop = domain.OutcomeInterrupted, domain.StopCauseTurnTimeout },
			domain.AttemptStateTimedOut, "timed out"},
		{"a Planner that is cancelled", nil, func(b *fake.Behavior) { b.Outcome, b.Stop = domain.OutcomeInterrupted, domain.StopCauseCancelled },
			domain.AttemptStateCancelled, "was cancelled"},
		{"an answer that is no plan", []byte(`{"phases": []}`), nil, domain.AttemptStateFailed, "output_invalid"},
		{"a plan with an invalid scope pattern", planBytes(t, badScope), nil, domain.AttemptStateFailed, "changeScope"},
		{"a plan with a dependency cycle", planBytes(t, cycle), nil, domain.AttemptStateFailed, "cycle"},
	} {
		t.Run(c.name, func(t *testing.T) {
			output := c.output
			if output == nil {
				output = planBytes(t, samplePlan())
			}
			var mods []func(*fake.Behavior)
			if c.mod != nil {
				mods = append(mods, c.mod)
			}
			rt := plannerReturns(output, mods...)
			p := plannedByTheEngine(t, rt)
			run := p.create(nil)
			runDir := p.runDir(run.ID())

			s := execute(t, run)

			planner := onlyAttempt(t, s, domain.RolePlanner)
			sus := suspension(t, s)
			if planner.State != c.state || s.Run.State != domain.RunStateBlocked ||
				sus.Reason != domain.SuspendReasonLimitReached || sus.ResumeState != domain.RunStatePlanning {
				t.Fatalf("the Planner Attempt is %s and the Run %s with the suspension %+v, want %s, Blocked, limit_reached, resume Planning",
					planner.State, s.Run.State, sus, c.state)
			}
			if !strings.Contains(sus.Detail, string(planner.ID)) || !strings.Contains(sus.Detail, c.detail) || !strings.HasPrefix(sus.Detail, "M1b does not retry the Planner: ") {
				t.Errorf("the detail is %q, want it to say that M1b does not retry the Planner, name the Attempt and say %q", sus.Detail, c.detail)
			}
			if got := eventTypes(t, runDir); slices.Contains(got, domain.EventPlanGenerated) {
				t.Errorf("a plan was generated: %v", got)
			}
			requireNoImplementer(t, s)
			if !s.Run.PendingPlan.IsZero() || s.Run.PlanRevision != 0 {
				t.Errorf("the Run has the pending plan %+v at revision %d", s.Run.PendingPlan, s.Run.PlanRevision)
			}

			// Resumed without a change, the Run is blocked again, and the Planner does not
			// run again.
			mustPropose(t, run, domain.RunResumed{To: domain.RunStatePlanning})
			again := stateOf(t, run)
			if again.Run.State != domain.RunStateBlocked || len(again.Run.Suspensions) != 1 || suspension(t, again).Detail != sus.Detail {
				t.Errorf("the resumed Run is %s with the suspensions %+v, want Blocked again for the same cause", again.Run.State, again.Run.Suspensions)
			}
			if rt.Starts() != 1 || len(attemptsOfRole(again, domain.RolePlanner)) != 1 {
				t.Errorf("the Planner was started %d times with %d Attempts, want once", rt.Starts(), len(attemptsOfRole(again, domain.RolePlanner)))
			}
			equalStates(t, "Replay against the live state", again, replayed(t, runDir))
		})
	}
}

// A Planner Attempt whose outcome is unknown, whether its start or its wait failed,
// puts the Run in RecoveryRequired once no worker runs, and the Planner is not
// started again (invariant 11).
func TestPlanningPlannerWithAnUnknownOutcomeRequiresRecovery(t *testing.T) {
	for _, c := range []struct {
		name string
		mod  func(*fake.Behavior)
	}{
		{"a wait that fails", func(b *fake.Behavior) { b.WaitErr = errors.New("lost track of the process") }},
		{"a start that fails", func(b *fake.Behavior) { b.StartErr = errors.New("the launch may have partly happened") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt := plannerReturns(planBytes(t, samplePlan()), c.mod)
			p := plannedByTheEngine(t, rt)
			run := p.create(nil)
			runDir := p.runDir(run.ID())

			s := execute(t, run)

			planner := onlyAttempt(t, s, domain.RolePlanner)
			sus := suspension(t, s)
			if planner.State != domain.AttemptStateUnknown || s.Run.State != domain.RunStateRecoveryRequired ||
				sus.Reason != domain.SuspendReasonUnknownOutcome || sus.ResumeState != domain.RunStatePlanning || !strings.Contains(sus.Detail, string(planner.ID)) {
				t.Fatalf("the Planner Attempt is %s and the Run %s with the suspension %+v, want Unknown, RecoveryRequired, unknown_outcome, resume Planning",
					planner.State, s.Run.State, sus)
			}
			requireNoImplementer(t, s)
			// Even a Run that is resumed (the reconciliation of M3 is not there) does not run
			// the Planner again: it waits for the reconciliation again.
			mustPropose(t, run, domain.RunResumed{To: domain.RunStatePlanning})
			again := stateOf(t, run)
			if again.Run.State != domain.RunStateRecoveryRequired || rt.Starts() != 1 || len(again.Attempts) != 1 {
				t.Errorf("the resumed Run is %s after %d starts and %d Attempts", again.Run.State, rt.Starts(), len(again.Attempts))
			}
			equalStates(t, "Replay against the live state", again, replayed(t, runDir))
		})
	}
}

// ---------------------------------------------------------------------------
// Plan validation
// ---------------------------------------------------------------------------

// toPlanValidation takes a Created Run to PlanValidation through the commit path
// with the plan candidate: RunPrepared and StrategySelected, a Planner Attempt that
// is scheduled, started and finished with the candidate as its output, and
// PlanGenerated. The driver is not started: the test calls Execute next. A
// candidate that the Planner contract would refuse can reach PlanValidation this
// way only, so the validation of the driver is tested apart from the Planner.
func toPlanValidation(t testing.TB, run *Run, base domain.CommitID, candidate []byte) {
	t.Helper()
	moveToPlanning(t, run, base)
	proposeScheduled(t, run, domain.AttemptScheduled{AttemptID: plannerAttempt, Role: domain.RolePlanner, BaseCommit: base})
	mustPropose(t, run, domain.AttemptStarted{AttemptID: plannerAttempt})
	out := newFile{Path: domain.AttemptOutputPath(plannerAttempt, 1), Data: candidate}
	ref := refOf(t, out)
	mustPropose(t, run, domain.AttemptFinished{AttemptID: plannerAttempt, Output: ref}, out)
	mustPropose(t, run, domain.PlanGenerated{AttemptID: plannerAttempt, Artifact: ref})
}

// A valid plan candidate is written in its canonical form, whatever form it had,
// and accepted as Plan Revision 1 (row run-07): Executing, every Phase Pending.
func TestPlanValidationAcceptsAValidPlanInItsCanonicalForm(t *testing.T) {
	rt := completing(t)
	p := planned(t, rt)
	run := p.create(planBytes(t, samplePlan()))
	runDir := p.runDir(run.ID())
	compact := planBytes(t, samplePlan(func(pl *artifact.Plan) { pl.Phases[1].Title = "A compact, not canonical, candidate" }))
	toPlanValidation(t, run, headOf(t, p.repo), compact)
	if bytes.Equal(compact, canonicalPlan(t, compact)) {
		t.Fatal("the candidate is already canonical")
	}

	s := execute(t, run)

	requireAccepted(t, runDir, s, samplePlan(func(pl *artifact.Plan) { pl.Phases[1].Title = "A compact, not canonical, candidate" }), canonicalPlan(t, compact))
	if got := lastEvent(t, runDir); got.Type != domain.EventPlanAccepted {
		t.Errorf("the last event is %s", got.Type)
	}
}

// An invalid plan candidate blocks the Run with needs_user, resume PlanValidation
// (row run-22): the user must fix the plan, M1b has no Planner retry. Nothing is
// accepted, no plan file is written and no Implementer Attempt is scheduled
// (R-FSM-04). Resumed without a change, the Run is blocked again.
func TestPlanValidationBlocksTheRunForAnInvalidPlan(t *testing.T) {
	for _, c := range []struct {
		name      string
		candidate func(t *testing.T) []byte
		detail    []string
	}{
		{"an unknown verificationRef", func(t *testing.T) []byte {
			return planBytes(t, samplePlan(func(pl *artifact.Plan) { pl.Phases[1].VerificationRefs = []string{"unit-tests", "deploy"} }))
		}, []string{"/phases/1/verificationRefs/1", `"deploy"`, "phase-02"}},
		{"an invalid scope pattern", func(t *testing.T) []byte {
			return planBytes(t, samplePlan(func(pl *artifact.Plan) { pl.Phases[0].ChangeScope = []string{"/etc/**"} }))
		}, []string{"/phases/0/changeScope/0"}},
		{"a dependency cycle", func(t *testing.T) []byte {
			return planBytes(t, samplePlan(func(pl *artifact.Plan) { pl.Phases[0].DependsOn = []domain.PhaseID{phase2} }))
		}, []string{"cycle"}},
		{"a candidate that is no plan", func(*testing.T) []byte { return []byte("{\"candidate\":true}\n") }, []string{"candidate"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt := completing(t)
			p := planned(t, rt)
			run := p.create(planBytes(t, samplePlan()))
			runDir := p.runDir(run.ID())
			toPlanValidation(t, run, headOf(t, p.repo), c.candidate(t))

			s := execute(t, run)

			sus := suspension(t, s)
			if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNeedsUser || sus.ResumeState != domain.RunStatePlanValidation {
				t.Fatalf("the Run is %s with the suspension %+v, want Blocked, needs_user, resume PlanValidation", s.Run.State, sus)
			}
			if !strings.Contains(sus.Detail, "the plan is invalid") || strings.Contains(sus.Detail, "\n") {
				t.Errorf("the detail is %q", sus.Detail)
			}
			for _, want := range c.detail {
				if !strings.Contains(sus.Detail, want) {
					t.Errorf("the detail %q does not mention %q", sus.Detail, want)
				}
			}
			if s.Run.PlanRevision != 0 || len(s.Revisions) != 0 || s.Run.PendingPlan.IsZero() {
				t.Errorf("the Run has plan revision %d, %d revisions and the pending plan %+v", s.Run.PlanRevision, len(s.Revisions), s.Run.PendingPlan)
			}
			if _, err := os.Stat(filepath.Join(runDir, "plans")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the plans directory exists (%v): nothing was accepted", err)
			}
			if got := eventTypes(t, runDir); slices.Contains(got, domain.EventPlanAccepted) || slices.Contains(got, domain.EventPlanValidationFailed) {
				t.Errorf("the events are %v", got)
			}
			if len(s.Attempts) != 1 || rt.Starts() != 0 {
				t.Errorf("the Run has %d Attempts and the engine's runtime started %d times: only the proposed Planner exists", len(s.Attempts), rt.Starts())
			}
			requireNoImplementer(t, s)

			// Resumed without a change, the Run is blocked again with the same detail.
			mustPropose(t, run, domain.RunResumed{To: domain.RunStatePlanValidation})
			again := stateOf(t, run)
			if again.Run.State != domain.RunStateBlocked || len(again.Run.Suspensions) != 1 || suspension(t, again).Detail != sus.Detail {
				t.Errorf("the resumed Run is %s with the suspensions %+v, want Blocked again for the same cause", again.Run.State, again.Run.Suspensions)
			}
			equalStates(t, "Replay against the live state", again, replayed(t, runDir))
		})
	}
}

// The plan that an engine's Planner produced reaches validation with a
// verificationRef that the frozen policy does not define: the Planner contract has no
// policy, so only the engine can refuse it. The whole flow runs: Planner Attempt,
// PlanGenerated, the block for the user.
func TestPlanValidationRefusesAVerificationRefThatThePolicyDoesNotDefine(t *testing.T) {
	plan := samplePlan(func(pl *artifact.Plan) { pl.Phases[1].VerificationRefs = []string{"deploy"} })
	rt := plannerReturns(planBytes(t, plan))
	p := plannedByTheEngine(t, rt)
	run := p.create(nil)
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	planner := onlyAttempt(t, s, domain.RolePlanner)
	sus := suspension(t, s)
	if planner.State != domain.AttemptStateFinished || s.Run.State != domain.RunStateBlocked ||
		sus.Reason != domain.SuspendReasonNeedsUser || sus.ResumeState != domain.RunStatePlanValidation {
		t.Fatalf("the Planner Attempt is %s and the Run %s with the suspension %+v, want Finished, Blocked, needs_user, resume PlanValidation",
			planner.State, s.Run.State, sus)
	}
	if !strings.Contains(sus.Detail, "/phases/1/verificationRefs/0") || !strings.Contains(sus.Detail, `"deploy"`) {
		t.Errorf("the detail is %q", sus.Detail)
	}
	generated := eventOf[domain.PlanGenerated](t, runDir)
	if generated.AttemptID != planner.ID || s.Run.PendingPlan != planner.Output {
		t.Errorf("PlanGenerated is %+v, the pending plan %+v, want the output of %s", generated, s.Run.PendingPlan, planner.ID)
	}
	requireNoImplementer(t, s)
	if rt.Starts() != 1 {
		t.Errorf("the Planner was started %d times", rt.Starts())
	}
}

// The commit of PlanAccepted is the first one of the driver that writes an artifact at
// a path that it derives again after a reopen (plans/rev-0001/plan.json): a crash at
// any point of the commit, in the file, in the journal or in the snapshot, must leave a
// Run that Open and Execute take to Executing with exactly one PlanAccepted, whether
// the event was committed before the crash or not, and the Planner is not run again.
func TestCrashDuringPlanAcceptance(t *testing.T) {
	for _, point := range []storage.CrashPoint{
		storage.CrashArtifactTempSynced, storage.CrashArtifactRenamed, storage.CrashArtifactDirSynced,
		storage.CrashEventTorn, storage.CrashEventWritten, storage.CrashEventSynced,
		storage.CrashSnapshotTempSynced, storage.CrashSnapshotRenamed,
	} {
		t.Run(point.String(), func(t *testing.T) {
			armed := new(atomic.Bool)
			rt := completing(t)
			p := newPipeline(t, rt, func(o *Options) {
				o.Faults = func(at storage.CrashPoint) bool { return armed.Load() && at == point }
			})
			p.cfg = pipelineConfig(t)
			p.hold = domain.RunStateExecuting
			user := planBytes(t, samplePlan())
			run := p.create(user)
			id := run.ID()
			runDir := p.runDir(id)
			toPlanValidation(t, run, headOf(t, p.repo), user)

			armed.Store(true)
			_, err := run.Execute(testCtx(t))
			requireIs(t, err, ErrRunFailed)
			requireIs(t, err, storage.ErrInjectedCrash)
			if err := run.Close(testCtx(t)); err != nil {
				t.Fatalf("Close after the crash: %v", err)
			}
			armed.Store(false)

			reopened, _ := p.open(p.engine(), id, OpenParams{})
			s := execute(t, reopened)

			requireAccepted(t, runDir, s, samplePlan(), canonicalPlan(t, user))
			accepted := 0
			for _, typ := range eventTypes(t, runDir) {
				if typ == domain.EventPlanAccepted {
					accepted++
				}
			}
			if accepted != 1 {
				t.Errorf("the journal holds %d PlanAccepted events, want one", accepted)
			}
			if rt.Starts() != 0 || len(s.Attempts) != 1 {
				t.Errorf("an agent was started after the crash: %d starts, %d Attempts", rt.Starts(), len(s.Attempts))
			}
		})
	}
}

// ---------------------------------------------------------------------------
// R-WS-02: no exported method launches an Attempt
// ---------------------------------------------------------------------------

// The exported methods of *Run, each of which was examined: none launches an
// Attempt in a directory that the caller gives (R-WS-02, invariant 9). A method
// that is added to this list must be examined the same way.
//
// Cancel only stops the Attempts that the handle runs and commits RunCancelled; Resume only
// commits RunResumed. Neither takes a directory or launches anything.
var runExportedMethods = []string{"AwaitAttempt", "Cancel", "Close", "Execute", "ID", "Resume", "State"}

func TestRunExportsNoMethodThatLaunchesAnAttempt(t *testing.T) {
	spec := reflect.TypeFor[AttemptSpec]()
	check := func(typ reflect.Type, allowed []string) {
		for i := range typ.NumMethod() {
			m := typ.Method(i)
			if allowed != nil && !slices.Contains(allowed, m.Name) {
				t.Errorf("%s has the exported method %s, which this test has not examined: it must not launch an Attempt in a directory that the caller gives (add it to runExportedMethods once it is clear that it does not)", typ, m.Name)
			}
			if strings.Contains(m.Name, "StartAttempt") || strings.Contains(m.Name, "LaunchAttempt") {
				t.Errorf("%s.%s launches an Attempt", typ, m.Name)
			}
			for j := 1; j < m.Type.NumIn(); j++ { // the receiver is In(0)
				if m.Type.In(j) == spec {
					t.Errorf("%s.%s takes an AttemptSpec, which names the directory the agent runs in", typ, m.Name)
				}
			}
		}
	}
	check(reflect.TypeFor[*Run](), runExportedMethods)
	check(reflect.TypeFor[*Engine](), nil)
	// The unexported launch is still there for the tests of this package.
	if _, ok := reflect.TypeFor[*Run]().MethodByName("startAttempt"); ok {
		t.Error("reflection sees an unexported method; the test is wrong")
	}
}

// ---------------------------------------------------------------------------
// The input of an Attempt
// ---------------------------------------------------------------------------

// AttemptSpec.Input is finalized at attempts/<id>/input.json in the same commit as the
// launch intent, and AttemptScheduled refers to it; without an input there is no
// file and no reference; an input that is too large for an artifact is refused
// before anything is committed.
func TestPlannerAttemptInputIsFinalizedWithTheLaunchIntent(t *testing.T) {
	v := newEnv(t, plannerReturns(planBytes(t, samplePlan())))
	run := v.create()
	runDir := v.runDir(run.ID())
	mustPropose(t, run, preparedPayload())
	in := artifact.PlannerInput{
		SchemaVersion: artifact.RoleInputSchemaVersion, Request: testRequest, Workspace: t.TempDir(),
		BaseCommit: testBase, Checks: []string{"lint", "unit-tests"},
	}
	data, err := strictjson.EncodeIndent(in)
	if err != nil {
		t.Fatal(err)
	}

	id, err := run.startAttempt(testCtx(t), AttemptSpec{
		Role: domain.RolePlanner, Instructions: in.Instructions(), Workspace: in.Workspace, BaseCommit: testBase, Input: data,
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := run.AwaitAttempt(testCtx(t), id)
	if err != nil {
		t.Fatal(err)
	}

	want := refOf(t, newFile{Path: domain.AttemptInputPath(id), Data: data})
	if a.Input != want {
		t.Errorf("the Attempt refers to its input as %+v, want %+v", a.Input, want)
	}
	if got, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.AttemptInputPath(id)))); err != nil || !bytes.Equal(got, data) {
		t.Errorf("attempts/<id>/input.json holds %q (%v), want the bytes of the spec", got, err)
	}
	var scheduled domain.AttemptScheduled
	for _, ev := range readEvents(t, runDir) {
		if p, ok := ev.Payload.(domain.AttemptScheduled); ok {
			scheduled = p
		}
	}
	if scheduled.Input != want || scheduled.Binding.IsZero() {
		t.Errorf("AttemptScheduled is %+v, want the input %+v and a binding", scheduled, want)
	}
	if !slices.Contains(stateOf(t, run).Artifacts, want) {
		t.Error("the state does not register the input")
	}
	// The input is verified by Open like every artifact.
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	reopened, _ := v.open(v.another(), run.ID(), OpenParams{})
	equalStates(t, "Open", replayed(t, runDir), stateOf(t, reopened))

	t.Run("no input", func(t *testing.T) {
		id, err := reopened.startAttempt(testCtx(t), AttemptSpec{
			Role: domain.RolePlanner, Instructions: "Plan.", Workspace: t.TempDir(), BaseCommit: testBase,
		})
		if err != nil {
			t.Fatal(err)
		}
		a, err := reopened.AwaitAttempt(testCtx(t), id)
		if err != nil {
			t.Fatal(err)
		}
		if !a.Input.IsZero() {
			t.Errorf("an Attempt without an input refers to %+v", a.Input)
		}
		if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.AttemptInputPath(id)))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("an Attempt without an input has an input file (%v)", err)
		}
	})

	t.Run("an input that is too large", func(t *testing.T) {
		before := fileSet(t, runDir)
		_, err := reopened.startAttempt(testCtx(t), AttemptSpec{
			Role: domain.RolePlanner, Instructions: "Plan.", Workspace: t.TempDir(), BaseCommit: testBase,
			Input: make([]byte, storage.DefaultMaxArtifactSize+1),
		})
		requireIs(t, err, ErrInvalidAttemptSpec)
		sameFiles(t, "the refused launch", before, fileSet(t, runDir))
	})
}
