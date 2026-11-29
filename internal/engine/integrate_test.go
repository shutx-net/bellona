package engine

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// Integration, final verification and completion (SPEC §10.2 steps 3 to 6, §12.1, §6 rows
// phase-12, phase-13, phase-19, run-11, run-13, run-15, run-22 and run-24; R-INT-01, R-INT-06,
// R-INT-09, R-INT-10, R-INT-12, R-FSM-05, R-WS-07, R-VER-01, T-20): the verified candidates of
// the Phases are integrated one at a time and only by fast-forward, the intent is committed
// before the integration ref is updated, a candidate whose base is no longer the head is
// stranded, and the Run completes only when the final checks pass on the final integration
// commit in a fresh worktree.

// drivenWith is driven with options for the engine of the pipeline (the hook of a test that
// stops the integration), and the configuration modifications that driven takes.
func drivenWith(t *testing.T, rt *fake.Runtime, opts []func(*Options), mods ...func(*config.Config)) *pipeline {
	t.Helper()
	p := newPipeline(t, rt, opts...)
	p.cfg = pipelineConfig(t, mods...)
	return p
}

// chainFiles are the files that the Implementers of samplePlan write: alpha for phase-01 and
// beta for phase-02, which depends on it.
func chainFiles() map[domain.PhaseID]map[string]string {
	return map[domain.PhaseID]map[string]string{
		phase1: {"alpha/file.txt": "alpha\n"},
		phase2: {"beta/file.txt": "beta\n"},
	}
}

// independentFiles are the files that the Implementers of independentPlan(phase1, phase2)
// write: both Phases have the change scope alpha/**.
func independentFiles() map[domain.PhaseID]map[string]string {
	return map[domain.PhaseID]map[string]string{
		phase1: {"alpha/one.txt": "one\n"},
		phase2: {"alpha/two.txt": "two\n"},
	}
}

// writing returns a fake runtime whose Implementer of a Phase writes the files of the Phase into
// its worktree and reports them, before it returns. gates, when not nil, holds call n (from 1)
// until gates[n-1] is closed, and started, when not nil, signals every call.
func writing(t testing.TB, files map[domain.PhaseID]map[string]string, gates []chan struct{}, started chan<- fake.Call) *fake.Runtime {
	t.Helper()
	outputs := make(map[domain.PhaseID][]byte, len(files))
	for id, f := range files {
		reported := make([]string, 0, len(f))
		for name := range f {
			reported = append(reported, name)
		}
		slices.Sort(reported)
		outputs[id] = implementationOutputOf(t, reported)
	}
	return fakeRuntime(func(c fake.Call) fake.Behavior {
		id := phaseOfCall(c)
		writeTree(t, c.Request.Workspace, files[id])
		b := fake.Behavior{Started: started, Output: outputs[id]}
		if gates != nil {
			b.Gate = gates[c.Seq-1]
		}
		return b
	})
}

// requireCompleted fails the test unless the Run is Completed by a chain of fast-forward
// integrations of the Phases in order: each intent expects the head and targets the candidate,
// whose parent is that head, and each PhaseAccepted records the observed value, which is the
// target, so that the integration ref only moved forward from the base commit to the commit
// that RunCompleted names. It returns the final commit.
func requireCompleted(t *testing.T, p *pipeline, run *Run, s projection.State, base domain.CommitID, order []domain.PhaseID) domain.CommitID {
	t.Helper()
	runDir := p.runDir(run.ID())
	if s.Run.State != domain.RunStateCompleted || len(s.Run.Suspensions) != 0 {
		t.Fatalf("the Run is %s with %+v, want Completed", s.Run.State, s.Run.Suspensions)
	}
	var started []domain.PhaseIntegrationStarted
	var accepted []domain.PhaseAccepted
	for _, ev := range readEvents(t, runDir) {
		switch pl := ev.Payload.(type) {
		case domain.PhaseIntegrationStarted:
			started = append(started, pl)
		case domain.PhaseAccepted:
			accepted = append(accepted, pl)
		}
	}
	if len(started) != len(order) || len(accepted) != len(order) {
		t.Fatalf("%d integrations were started and %d Phases accepted, want %d of each", len(started), len(accepted), len(order))
	}
	head := base
	for i, id := range order {
		ph, intent, done := phaseOf(t, s, id), started[i], accepted[i]
		if intent.PhaseID != id || done.PhaseID != id {
			t.Fatalf("integration %d is for %s and %s, want %s", i+1, intent.PhaseID, done.PhaseID, id)
		}
		if intent.Expected != head || intent.Target != ph.Candidate.Commit || intent.Candidate != ph.Candidate.Commit {
			t.Errorf("the intent of %s is %+v, want the candidate %s as the target and %s as the expected commit", id, intent, ph.Candidate.Commit, head)
		}
		if done.IntegrationCommit != intent.Target || done.AttemptID != ph.Candidate.AttemptID || ph.IntegrationCommit != intent.Target || ph.State != domain.PhaseStateAccepted {
			t.Errorf("%s is %s and was accepted with %+v, want the integration commit %s of Attempt %s", id, ph.State, done, intent.Target, ph.Candidate.AttemptID)
		}
		if parent := gitrepo.Git(t, p.repo, "rev-parse", string(intent.Target)+"^"); parent != string(head) {
			t.Errorf("the candidate of %s has the parent %s, want the head %s: the integration is a fast-forward", id, parent, head)
		}
		if got := gitrepo.Git(t, p.repo, "merge-base", string(head), string(intent.Target)); got != string(head) {
			t.Errorf("the target of %s does not descend from the head %s", id, head)
		}
		head = intent.Target
	}
	completed := eventOf[domain.RunCompleted](t, runDir)
	if completed.IntegrationCommit != head || s.Run.IntegrationHead != head {
		t.Errorf("RunCompleted names %s and the head is %s, want %s", completed.IntegrationCommit, s.Run.IntegrationHead, head)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(head) {
		t.Errorf("the integration ref is at %s, want the final commit %s", got, head)
	}
	return head
}

// requireWorktreesRemain fails the test unless every worktree of the Run is still on disk:
// the integration worktree, the worktree of each Phase and the final worktree, each in its
// first round (R-WS-07: nothing is deleted when the Run completes).
func requireWorktreesRemain(t *testing.T, p *pipeline, run *Run, order []domain.PhaseID, final domain.CommitID) {
	t.Helper()
	names := []string{domain.IntegrationWorktree, domain.FinalWorktree}
	for _, id := range order {
		names = append(names, domain.PhaseWorktree(1, id))
	}
	for _, name := range names {
		path := p.worktreeRound(run, name, 1)
		if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
			t.Errorf("the worktree %s is gone: %v", path, err)
		}
	}
	if got := gitrepo.Git(t, p.worktreeRound(run, domain.FinalWorktree, 1), "rev-parse", "HEAD"); got != string(final) {
		t.Errorf("the final worktree is at %s, want the final commit %s", got, final)
	}
}

// requireFinalEvidence fails the test unless RunCompleted lists, in this order, the evidence of
// the setup commands and then of the final checks of the round, and each record is a passed run
// in the worktree of the round that is bound to the final commit and its tree.
func requireFinalEvidence(t *testing.T, p *pipeline, run *Run, completed domain.RunCompleted, final domain.CommitID, round int, setup, checks []string) {
	t.Helper()
	runDir := p.runDir(run.ID())
	var dirs []string
	for _, name := range setup {
		dirs = append(dirs, domain.SetupDir(domain.FinalWorktree, round, name))
	}
	for _, name := range checks {
		dirs = append(dirs, domain.FinalCheckDir(round, name))
	}
	var got []string
	for _, ref := range completed.Evidence {
		got = append(got, strings.TrimSuffix(ref.Path, "/"+domain.CheckEvidenceName))
	}
	if !slices.Equal(got, dirs) {
		t.Fatalf("RunCompleted lists the evidence of %v, want %v", got, dirs)
	}
	tree := gitrepo.Git(t, p.repo, "rev-parse", string(final)+"^{tree}")
	worktree := p.worktreeRound(run, domain.FinalWorktree, round)
	for i, dir := range dirs {
		ev := readEvidence(t, runDir, dir)
		want := artifact.CheckTarget{Commit: final}
		kind := artifact.CheckKindSetup
		if i >= len(setup) {
			want, kind = artifact.CheckTarget{Commit: final, Tree: domain.TreeID(tree)}, artifact.CheckKindFinal
		}
		if ev.Kind != kind || ev.Target != want || ev.Workspace != worktree || !ev.Passed() {
			t.Errorf("the evidence in %s is %+v, want a passed %s in %s targeting %+v", dir, ev, kind, worktree, want)
		}
		for _, name := range []domain.LogName{domain.LogStdout, domain.LogStderr} {
			if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.CheckLogPath(dir, name)))); err != nil {
				t.Errorf("a log of %s is missing: %v", dir, err)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Unit tests: the queue and the final checks
// ---------------------------------------------------------------------------

// The queue selects the first IntegrationPending Phase in plan order whose candidate was made on
// the integration head; a Phase in another state, and a candidate made on another commit, are
// never selected, and a candidate that is stranded is told apart from one that is not.
func TestSelectCandidate(t *testing.T) {
	head, old := domain.CommitID(sha("a")), domain.CommitID(sha("b"))
	pending := func(id domain.PhaseID, base domain.CommitID) projection.Phase {
		return projection.Phase{ID: id, State: domain.PhaseStateIntegrationPending,
			Candidate: projection.Candidate{AttemptID: "attempt-" + domain.AttemptID(strings.Repeat("0", 16)), Commit: domain.CommitID(sha("c")), Base: base}}
	}
	in := func(state domain.PhaseState, id domain.PhaseID) projection.Phase {
		ph := pending(id, head)
		ph.State = state
		return ph
	}
	for _, c := range []struct {
		name   string
		phases []projection.Phase
		want   domain.PhaseID // empty: nothing is selected
	}{
		{"plan order, not the order of the IDs", []projection.Phase{pending("phase-03", head), pending("phase-01", head)}, "phase-03"},
		{"a stranded candidate is skipped", []projection.Phase{pending("phase-01", old), pending("phase-02", head)}, "phase-02"},
		{"every candidate is stranded", []projection.Phase{pending("phase-01", old), pending("phase-02", old)}, ""},
		{"only IntegrationPending Phases queue", []projection.Phase{
			in(domain.PhaseStateVerifying, "phase-01"), in(domain.PhaseStateRecovering, "phase-02"), in(domain.PhaseStateAccepted, "phase-03"),
			in(domain.PhaseStateIntegrating, "phase-04"), pending("phase-05", head)}, "phase-05"},
		{"nothing is queued", []projection.Phase{in(domain.PhaseStateReady, "phase-01")}, ""},
		{"a Phase without a candidate is not integrable", []projection.Phase{{ID: "phase-01", State: domain.PhaseStateIntegrationPending}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := selectCandidate(projection.Revision{Number: 1, Phases: c.phases}, head)
			if ok != (c.want != "") || got.ID != c.want {
				t.Errorf("selectCandidate = %q, %v, want %q", got.ID, ok, c.want)
			}
		})
	}
}

// The final checks are the required checks of the policy followed by the references of the Phases
// of the accepted plan, in plan order, each name once (decision OQ7c).
func TestFinalChecks(t *testing.T) {
	plan := func(refs ...[]string) artifact.Plan {
		var pl artifact.Plan
		for _, r := range refs {
			pl.Phases = append(pl.Phases, artifact.PlanPhase{VerificationRefs: r})
		}
		return pl
	}
	for _, c := range []struct {
		name     string
		required []string
		plan     artifact.Plan
		want     []string
	}{
		{"required first, then the references in plan order", []string{"unit-tests"}, plan([]string{"lint", "unit-tests"}, []string{"build", "lint"}), []string{"unit-tests", "lint", "build"}},
		{"no required check", nil, plan([]string{"lint"}, []string{"lint", "deps"}), []string{"lint", "deps"}},
		{"no reference", []string{"a", "b", "a"}, plan(nil, []string{}), []string{"a", "b"}},
		{"nothing at all", nil, plan(), []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			policy := config.Config{Verification: config.Verification{RequiredChecks: c.required}}
			got := finalChecks(policy, c.plan)
			if !slices.Equal(got, c.want) || got == nil {
				t.Errorf("finalChecks = %#v, want %#v", got, c.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The pipeline
// ---------------------------------------------------------------------------

// A plan of Phases that depend on each other, and one of independent Phases at a
// maxConcurrency of 1, run to Completed. Every candidate is integrated by fast-forward in plan
// order (the intent names the head and the candidate, and PhaseAccepted the observed value),
// the integration ref ends at the commit that RunCompleted names, each candidate is anchored by
// its ref, the user's branch and working tree are untouched, no hook ran, every worktree
// remains, and the final checks (the required checks, then the references of the plan that are
// not listed) ran in a fresh worktree at the final commit after the workspace setup.
func TestIntegrateFastForwardRunsEveryPlanToCompletion(t *testing.T) {
	for _, c := range []struct {
		name  string
		plan  artifact.Plan
		limit int
		files map[domain.PhaseID]map[string]string
		final map[string]string // files that the final worktree must hold
	}{
		{"a dependency chain", samplePlan(), 2, chainFiles(), map[string]string{"alpha/file.txt": "alpha\n", "beta/file.txt": "beta\n"}},
		{"two independent Phases", independentPlan(phase1, phase2), 1, independentFiles(), map[string]string{"alpha/one.txt": "one\n", "alpha/two.txt": "two\n"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rt := writing(t, c.files, nil, nil)
			p := driven(t, rt, withConcurrency(c.limit), withCommands([]string{"deps"}, []string{"unit-tests"}, nil))
			var marks string
			p.repo, marks = repoWithHooks(t)
			run := p.create(planBytes(t, c.plan))
			id, runDir := run.ID(), p.runDir(run.ID())
			base := headOf(t, p.repo)
			branch := gitrepo.Git(t, p.repo, "rev-parse", "main")
			before := markRepo(t, p.repo)

			s := execute(t, run)
			// Read before the checks below: the git status of requireCheckoutUntouched is the
			// test's own Git, which runs the hook of an index change.
			hooks := hookMarks(t, marks)

			order := []domain.PhaseID{phase1, phase2}
			final := requireCompleted(t, p, run, s, base, order)
			requireWorktreesRemain(t, p, run, order, final)
			requireFinalEvidence(t, p, run, eventOf[domain.RunCompleted](t, runDir), final, 1, []string{"deps"}, []string{"unit-tests", "lint"})
			for name, content := range c.final {
				if got := readFileOf(t, filepath.Join(p.worktreeRound(run, domain.FinalWorktree, 1), filepath.FromSlash(name))); got != content {
					t.Errorf("the final worktree holds %q in %s, want %q", got, name, content)
				}
			}
			if rt.Starts() != 2 {
				t.Errorf("%d Implementers were started, want 2", rt.Starts())
			}

			// The candidates are anchored by their refs, one per Attempt.
			var wantRefs []string
			for _, id2 := range order {
				wantRefs = append(wantRefs, domain.CandidateRef(id, implementerOf(t, s, id2).ID))
			}
			slices.Sort(wantRefs)
			if got := candidateRefs(t, p.repo, id); !slices.Equal(got, wantRefs) {
				t.Errorf("the candidate refs are %v, want %v", got, wantRefs)
			}
			// The user's branch, HEAD and working tree are as they were; the integration ref is
			// the only ref that Bellona moved, and the result is not applied to the user's branch.
			requireCheckoutUntouched(t, p.repo, before)
			if got := gitrepo.Git(t, p.repo, "rev-parse", "main"); got != branch || got != string(base) {
				t.Errorf("main is at %s, want %s: the user's branch must not move", got, branch)
			}
			if hooks != "" {
				t.Errorf("hooks ran:\n%s", hooks)
			}
			// The journal ends with the verification, the completion and nothing after it.
			lines := journalLines(t, runDir)
			if n := len(lines); lines[n-2] != string(domain.EventFinalVerificationStarted) || lines[n-1] != string(domain.EventRunCompleted) {
				t.Errorf("the last events are %v", lines[n-2:])
			}
			equalStates(t, "Replay against the live state", s, replayed(t, runDir))
		})
	}
}

// The active time of a Phase and of the Run includes the intervals of the verification (SPEC
// §11.2, R-PROC-03): the verification of phase-01 and the final verification are charged next to
// the Attempt, here on a fake clock that the test moves while a check is blocked.
func TestIntegrateActiveTimeIncludesTheVerificationIntervals(t *testing.T) {
	phaseUp, phaseGo, finalUp, finalGo := newFifo(t), newFifo(t), newFifo(t), newFifo(t)
	script := fmt.Sprintf(`case "$PWD" in
*/rev-0001/phase-01/*) echo up > '%s'; read x < '%s';;
*/final/*) echo up > '%s'; read x < '%s';;
esac`, phaseUp, phaseGo, finalUp, finalGo)
	gate, started := make(chan struct{}), make(chan fake.Call, 1)
	rt := writing(t, chainFiles(), []chan struct{}{gate, nil}, started)
	p := driven(t, rt, withCommands(nil, []string{"unit-tests"}, map[string]config.Command{"unit-tests": shell(script)}))
	run := p.create(planBytes(t, samplePlan()))
	done := executeAsync(t, run)

	// The Implementer of phase-01 runs for 3 minutes, its candidate is verified for 5, and the
	// final verification takes 11. The durations are distinct from every timeout of the Run.
	receiveCall(t, started, "the Implementer of phase-01")
	p.fc.Advance(3 * time.Minute)
	close(gate)
	awaitFifo(t, phaseUp)
	p.fc.Advance(5 * time.Minute)
	release(t, phaseGo)
	awaitFifo(t, finalUp)
	p.fc.Advance(11 * time.Minute)
	release(t, finalGo)
	s := awaitSettled(t, done)

	if s.Run.State != domain.RunStateCompleted {
		t.Fatalf("the Run is %s with %+v, want Completed", s.Run.State, s.Run.Suspensions)
	}
	turn := mustTimeLimits(t, p.cfg).Turn
	now := p.fc.Now()
	if got := s.PhaseActiveTime(1, phase1, now, turn); got != 8*time.Minute {
		t.Errorf("the active time of phase-01 is %s, want 8m0s: 3 minutes of the Attempt and 5 of its verification", got)
	}
	if got := s.PhaseActiveTime(1, phase2, now, turn); got != 0 {
		t.Errorf("the active time of phase-02 is %s, want 0s", got)
	}
	if got := s.RunActiveTime(now, turn); got != 19*time.Minute {
		t.Errorf("the active time of the Run is %s, want 19m0s: the 8 minutes of phase-01 and the 11 of the final verification", got)
	}
	var runLevel []projection.VerificationInterval
	for _, v := range s.Verifications {
		if v.PhaseID == "" {
			runLevel = append(runLevel, v)
		}
	}
	if len(runLevel) != 1 || runLevel[0].End.IsZero() || runLevel[0].End.Sub(runLevel[0].Start) != 11*time.Minute {
		t.Errorf("the final verification interval is %+v, want one closed interval of 11 minutes", runLevel)
	}
}

// release unblocks a command that waits on a read of the named pipe.
func release(t testing.TB, fifo string) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- os.WriteFile(fifo, []byte("go\n"), 0o600) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-testCtx(t).Done():
		t.Fatal("the command did not read the pipe")
	}
}

// ---------------------------------------------------------------------------
// A candidate that cannot be integrated by fast-forward
// ---------------------------------------------------------------------------

// runToStranded runs two independent Phases at a maxConcurrency of 2 until the Run is blocked:
// both Implementers are started, from the same base commit, before either is released; the first
// is released and its end is committed, so that its candidate is verified and integrated first;
// then the second is released, and its candidate, which was made on the old head, is stranded.
func runToStranded(t *testing.T) (p *pipeline, run *Run, s projection.State, base domain.CommitID) {
	t.Helper()
	started := make(chan fake.Call, 2)
	gates := []chan struct{}{make(chan struct{}), make(chan struct{})}
	rt := writing(t, independentFiles(), gates, started)
	p = driven(t, rt, withConcurrency(2))
	run = p.create(planBytes(t, independentPlan(phase1, phase2)))
	base = headOf(t, p.repo)
	done := executeAsync(t, run)

	first := receiveCall(t, started, "the first Implementer")
	second := receiveCall(t, started, "the second Implementer")
	if phaseOfCall(first) != phase1 || phaseOfCall(second) != phase2 || rt.Active() != 2 {
		t.Fatalf("the executions work for %s and %s with %d running, want phase-01 and phase-02, both running", phaseOfCall(first), phaseOfCall(second), rt.Active())
	}
	close(gates[0])
	// The end of the first Attempt is committed before the second is released, so the first
	// Phase is the one that is verified and integrated first, whatever the scheduling.
	if _, err := run.AwaitAttempt(testCtx(t), implementerOf(t, stateOf(t, run), phase1).ID); err != nil {
		t.Fatal(err)
	}
	close(gates[1])
	return p, run, awaitSettled(t, done), base
}

// Two independent Phases run at the same time from the same base commit. The first is
// integrated by fast-forward. The second candidate was made on a commit that is no longer the
// head, so it is never selected: it stays IntegrationPending with its candidate, its ref and its
// evidence, nothing is merged, and the Run, in which nothing else can progress, is blocked with
// no_progress and a detail that names the Phase, its base, the head and M4. It never completes.
func TestIntegrateStrandedCandidateStaysIntegrationPending(t *testing.T) {
	p, run, s, base := runToStranded(t)
	runDir := p.runDir(run.ID())

	first, second := phaseOf(t, s, phase1), phaseOf(t, s, phase2)
	if first.State != domain.PhaseStateAccepted || first.IntegrationCommit != first.Candidate.Commit {
		t.Fatalf("phase-01 is %s with the integration commit %s, want Accepted by fast-forward onto its candidate %s", first.State, first.IntegrationCommit, first.Candidate.Commit)
	}
	head := first.IntegrationCommit
	if second.State != domain.PhaseStateIntegrationPending || second.Candidate.Base != base || second.Candidate.Commit == "" {
		t.Fatalf("phase-02 is %s with the candidate %+v, want IntegrationPending with a candidate made on the base %s", second.State, second.Candidate, base)
	}
	if s.Run.IntegrationHead != head {
		t.Errorf("the integration head is %s, want %s", s.Run.IntegrationHead, head)
	}
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNoProgress || sus.ResumeState != domain.RunStateExecuting {
		t.Fatalf("the Run is %s with %+v, want Blocked with no_progress, resume Executing", s.Run.State, sus)
	}
	for _, text := range []string{"phase-02 IntegrationPending", "stranded", string(second.Candidate.Commit), string(base), string(head), "arrives in M4"} {
		if !strings.Contains(sus.Detail, text) {
			t.Errorf("the detail %q does not mention %q", sus.Detail, text)
		}
	}
	for _, typ := range []domain.EventType{domain.EventRunCompleted, domain.EventFinalVerificationStarted} {
		if n := countEvents(t, runDir, typ); n != 0 {
			t.Errorf("the journal holds %d %s events, want none: the Run never completes", n, typ)
		}
	}
	if n := countEvents(t, runDir, domain.EventPhaseIntegrationStarted); n != 1 {
		t.Errorf("%d integrations were started, want only the first Phase's", n)
	}

	// Nothing of the stranded candidate was thrown away or merged: its ref, its commit and
	// its evidence are there, and the integration ref is still at the first Phase's commit.
	a2 := implementerOf(t, s, phase2)
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.CandidateRef(run.ID(), a2.ID)); got != string(second.Candidate.Commit) {
		t.Errorf("the candidate ref of phase-02 is at %s, want %s", got, second.Candidate.Commit)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(head) {
		t.Errorf("the integration ref is at %s, want %s", got, head)
	}
	var queued domain.PhaseIntegrationQueued
	for _, ev := range readEvents(t, runDir) {
		if q, ok := ev.Payload.(domain.PhaseIntegrationQueued); ok && q.PhaseID == phase2 {
			queued = q
		}
	}
	if len(queued.Evidence) == 0 {
		t.Fatal("the journal holds no PhaseIntegrationQueued for phase-02")
	}
	for _, ref := range queued.Evidence {
		if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(ref.Path))); err != nil {
			t.Errorf("the evidence %s of the stranded candidate is gone: %v", ref.Path, err)
		}
	}
	if _, err := os.Stat(p.worktreeRound(run, domain.FinalWorktree, 1)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a final worktree exists (%v) although the Run never reached final verification", err)
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// R-INT-10: the ref moves only forward. UpdateRef is a compare-and-swap that does not check the
// ancestry, so the engine does: an intent whose target does not descend from the commit that the
// ref names is not carried out. Here the intent that the driver would never commit (the
// reducer accepts it) names the stranded candidate, which is not a descendant of the head: the
// ref stays where it is and the outcome is reported as one that is not known (T-20).
func TestIntegrateFastForwardNeverMovesTheRefToACommitThatDoesNotDescendFromIt(t *testing.T) {
	p, run, s, _ := runToStranded(t)
	runDir := p.runDir(run.ID())
	ref := domain.IntegrationRef(run.ID())
	head, stranded := s.Run.IntegrationHead, phaseOf(t, s, phase2).Candidate.Commit
	if got := gitrepo.Git(t, p.repo, "merge-base", string(head), string(stranded)); got == string(head) {
		t.Fatalf("the stranded candidate %s descends from the head %s", stranded, head)
	}

	mustPropose(t, run, domain.PhaseIntegrationStarted{Revision: 1, PhaseID: phase2, Candidate: stranded, Expected: head, Target: stranded})
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)

	if got := gitrepo.Git(t, p.repo, "rev-parse", ref); got != string(head) {
		t.Errorf("the integration ref moved to %s, want it at %s", got, head)
	}
	if ph := phaseOf(t, s, phase2); ph.State != domain.PhaseStateRecoveryRequired {
		t.Errorf("phase-02 is %s, want RecoveryRequired", ph.State)
	}
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateRecoveryRequired || sus.Reason != domain.SuspendReasonUnknownOutcome || sus.ResumeState != domain.RunStateExecuting ||
		!strings.Contains(sus.Detail, "the integration of the phase phase-02") {
		t.Errorf("the Run is %s with %+v, want RecoveryRequired, unknown_outcome, resume Executing naming the integration of phase-02", s.Run.State, sus)
	}
	if n := countEvents(t, runDir, domain.EventPhaseAccepted); n != 1 {
		t.Errorf("%d Phases were accepted, want only phase-01", n)
	}
	if s.Run.IntegrationHead != head {
		t.Errorf("the integration head is %s, want %s", s.Run.IntegrationHead, head)
	}
}

// ---------------------------------------------------------------------------
// Crashes and the reconciliation of the integration ref
// ---------------------------------------------------------------------------

// errCrash is the error with which a hook of a test stops the integration.
var errCrash = errors.New("simulated crash")

// A crash after the intent and before the update, and one after the update and before
// PhaseAccepted (R-INT-09, T-20): the handle stops, and the next Open and Execute conclude the
// integration from the intent and the ref. A ref at the expected commit is updated, a ref at the
// target is accepted, the intent is not committed again, the Implementer is not launched again,
// and the Run completes with the integration ref at the final commit.
func TestIntegrateReconcilesACrashAfterTheIntentAndAfterTheUpdate(t *testing.T) {
	for _, stage := range []integrationStage{stageIntent, stageUpdated} {
		t.Run(string(stage), func(t *testing.T) {
			var crashes atomic.Int32
			hook := func(at integrationStage, _ domain.PhaseID) error {
				if at == stage && crashes.Add(1) == 1 {
					return errCrash
				}
				return nil
			}
			rt := writing(t, chainFiles(), nil, nil)
			p := drivenWith(t, rt, []func(*Options){func(o *Options) { o.integrationHook = hook }})
			run := p.create(planBytes(t, samplePlan()))
			id, runDir := run.ID(), p.runDir(run.ID())
			base := headOf(t, p.repo)
			before := markRepo(t, p.repo)

			_, err := run.Execute(testCtx(t))
			requireIs(t, err, ErrRunFailed)
			requireIs(t, err, errCrash)
			if err := run.Close(testCtx(t)); err != nil {
				t.Fatalf("Close after the crash: %v", err)
			}

			// What the crash left: the intent, no PhaseAccepted, and the ref at the expected
			// commit or at the target.
			crashed := replayed(t, runDir)
			ph := phaseOf(t, crashed, phase1)
			if ph.State != domain.PhaseStateIntegrating || ph.Integration.Expected != base || ph.Integration.Target != ph.Candidate.Commit {
				t.Fatalf("phase-01 is %s with the intent %+v, want Integrating with the intent to fast-forward %s to its candidate", ph.State, ph.Integration, base)
			}
			wantRef := base
			if stage == stageUpdated {
				wantRef = ph.Candidate.Commit
			}
			if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(id)); got != string(wantRef) {
				t.Fatalf("the integration ref is at %s after the crash, want %s", got, wantRef)
			}
			if crashed.Run.IntegrationHead != base {
				t.Errorf("the head is %s after the crash, want %s: PhaseAccepted was never committed", crashed.Run.IntegrationHead, base)
			}

			reopened, rep := p.open(p.engine(), id, OpenParams{})
			if len(rep.UncertainAttempts) != 0 {
				t.Errorf("Open reports the uncertain Attempts %v", rep.UncertainAttempts)
			}
			s := execute(t, reopened)

			requireCompleted(t, p, reopened, s, base, []domain.PhaseID{phase1, phase2})
			if n := countEvents(t, runDir, domain.EventPhaseIntegrationStarted); n != 2 {
				t.Errorf("%d intents were committed, want one for each Phase: the interrupted one is not committed again", n)
			}
			if rt.Starts() != 2 {
				t.Errorf("%d Implementers were started, want 2: nothing is launched again", rt.Starts())
			}
			requireCheckoutUntouched(t, p.repo, before)
		})
	}
}

// The ref is moved by a process outside Bellona between the intent and the update: it is neither
// at the expected commit nor at the target, so the outcome is not known. The Phase is suspended
// to RecoveryRequired with the resume state Integrating (row phase-19), the Run, once nothing
// runs, to RecoveryRequired with unknown_outcome and the resume state Executing (row run-24,
// T-20), and Bellona neither moves the ref again nor accepts the Phase.
func TestIntegrateRefMovedBetweenIntentAndUpdateIsAnUnknownOutcome(t *testing.T) {
	gitEnv := gitrepo.Env(t)
	var p *pipeline
	var ref string
	var foreign domain.CommitID
	var moved atomic.Int32
	hook := func(at integrationStage, _ domain.PhaseID) error {
		if at != stageIntent || moved.Add(1) != 1 {
			return nil
		}
		// The hook runs on the loop's goroutine: it changes the repository as another process
		// would, and calls no method of the Run.
		cmd := exec.Command("git", "-C", p.repo, "update-ref", ref, string(foreign))
		cmd.Env = gitEnv
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("move the ref: %w: %s", err, out)
		}
		return nil
	}
	rt := writing(t, chainFiles(), nil, nil)
	p = drivenWith(t, rt, []func(*Options){func(o *Options) { o.integrationHook = hook }})
	run := p.create(planBytes(t, samplePlan()))
	ref = domain.IntegrationRef(run.ID())
	base := headOf(t, p.repo)
	foreign = domain.CommitID(gitrepo.Git(t, p.repo, "commit-tree", "-m", "foreign", string(base)+"^{tree}"))

	s := execute(t, run)

	if got := gitrepo.Git(t, p.repo, "rev-parse", ref); got != string(foreign) {
		t.Errorf("the integration ref is at %s, want %s: Bellona must leave a ref that someone else moved", got, foreign)
	}
	if ph := phaseOf(t, s, phase1); ph.State != domain.PhaseStateRecoveryRequired {
		t.Errorf("phase-01 is %s, want RecoveryRequired", ph.State)
	}
	var suspended domain.PhaseSuspended
	for _, ev := range readEvents(t, p.runDir(run.ID())) {
		if sp, ok := ev.Payload.(domain.PhaseSuspended); ok {
			suspended = sp
		}
	}
	if suspended.PhaseID != phase1 || suspended.To != domain.PhaseStateRecoveryRequired || suspended.ResumeState != domain.PhaseStateIntegrating {
		t.Errorf("PhaseSuspended is %+v, want phase-01 to RecoveryRequired with the resume state Integrating", suspended)
	}
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateRecoveryRequired || sus.Reason != domain.SuspendReasonUnknownOutcome || sus.ResumeState != domain.RunStateExecuting ||
		!strings.Contains(sus.Detail, "the integration of the phase phase-01") || !strings.Contains(sus.Detail, string(base)) {
		t.Errorf("the Run is %s with %+v, want RecoveryRequired, unknown_outcome, resume Executing naming the integration of phase-01", s.Run.State, sus)
	}
	if n := countEvents(t, p.runDir(run.ID()), domain.EventPhaseAccepted); n != 0 {
		t.Errorf("%d Phases were accepted, want none", n)
	}
	if rt.Starts() != 1 {
		t.Errorf("%d Implementers were started, want 1: the dependent Phase must not start", rt.Starts())
	}
}

// requireIntegrationBlocked fails the test unless phase-01 is still Integrating and the Run is
// Blocked with missing_environment, resume Executing, with a detail that holds text: the ref is
// known to be unchanged, so the integration is concluded again after a resume.
func requireIntegrationBlocked(t *testing.T, s projection.State, text string) {
	t.Helper()
	if ph := phaseOf(t, s, phase1); ph.State != domain.PhaseStateIntegrating {
		t.Errorf("phase-01 is %s, want Integrating: nothing was changed", ph.State)
	}
	if sus := suspension(t, s); s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment ||
		sus.ResumeState != domain.RunStateExecuting || !strings.Contains(sus.Detail, text) {
		t.Errorf("the Run is %s with %+v, want Blocked with missing_environment, resume Executing, whose detail says %q", s.Run.State, sus, text)
	}
}

// A Git that fails during the integration. The Git here is a wrapper that fails by a mode that
// the hook sets after the intent (the preparation and the verification of the Run need a working
// Git): an update that fails with the ref unchanged leaves the Phase Integrating, blocks the Run
// with missing_environment, and a resumed Run concludes the integration from the intent that
// stands; an update that happened although Git reported a failure is accepted; a ref that cannot
// be read, or is not there, before any update leaves the ref as it was and blocks the Run the
// same way (a resume concludes the integration); a ref that cannot be read after an update
// failed is an unknown outcome.
func TestIntegrateGitFailures(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH")
	}
	for _, c := range []struct {
		mode string
		want func(t *testing.T, s projection.State)
	}{
		{"fail-update", func(t *testing.T, s projection.State) {
			if ph := phaseOf(t, s, phase1); ph.State != domain.PhaseStateIntegrating {
				t.Errorf("phase-01 is %s, want Integrating: the ref is known to be unchanged", ph.State)
			}
			if sus := suspension(t, s); s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment ||
				sus.ResumeState != domain.RunStateExecuting || !strings.Contains(sus.Detail, "updating the integration ref failed") {
				t.Errorf("the Run is %s with %+v, want Blocked with missing_environment, resume Executing, naming the failed update", s.Run.State, sus)
			}
		}},
		{"fail-read", func(t *testing.T, s projection.State) {
			requireIntegrationBlocked(t, s, "cannot be read")
		}},
		{"missing-ref", func(t *testing.T, s projection.State) {
			requireIntegrationBlocked(t, s, "does not exist")
		}},
		{"fail-update-and-read", func(t *testing.T, s projection.State) {
			if ph := phaseOf(t, s, phase1); ph.State != domain.PhaseStateRecoveryRequired {
				t.Errorf("phase-01 is %s, want RecoveryRequired: the update failed and the ref cannot be read", ph.State)
			}
			if sus := suspension(t, s); s.Run.State != domain.RunStateRecoveryRequired || sus.Reason != domain.SuspendReasonUnknownOutcome {
				t.Errorf("the Run is %s with %+v, want RecoveryRequired with unknown_outcome", s.Run.State, sus)
			}
		}},
		{"apply-then-fail", nil},
	} {
		t.Run(c.mode, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "mode")
			wrapper := filepath.Join(t.TempDir(), "git")
			script := fmt.Sprintf(`#!/bin/sh
mode=$(cat '%[1]s' 2>/dev/null)
for a in "$@"; do
  case "$a" in
    update-ref)
      case "$mode" in
        fail-update) echo 'simulated failure of update-ref' >&2; exit 1;;
        apply-then-fail) '%[2]s' "$@"; echo 'simulated failure after update-ref' >&2; exit 1;;
        fail-update-and-read) echo 'simulated failure of update-ref' >&2; echo fail-update-and-read-unreadable > '%[1]s'; exit 1;;
      esac;;
    rev-parse)
      case "$mode" in
        fail-read|fail-update-and-read-unreadable) echo 'simulated failure of rev-parse' >&2; exit 128;;
        missing-ref) exit 1;; # what rev-parse --verify -q does for a ref that does not exist
      esac;;
  esac
done
exec '%[2]s' "$@"
`, marker, realGit)
			if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			var once atomic.Bool
			hook := func(at integrationStage, _ domain.PhaseID) error {
				if at == stageIntent && once.CompareAndSwap(false, true) {
					return os.WriteFile(marker, []byte(c.mode), 0o600)
				}
				return nil
			}
			rt := writing(t, chainFiles(), nil, nil)
			p := drivenWith(t, rt, []func(*Options){func(o *Options) { o.integrationHook = hook; o.GitPath = wrapper }})
			run := p.create(planBytes(t, samplePlan()))
			runDir := p.runDir(run.ID())
			base := headOf(t, p.repo)

			s := execute(t, run)

			if c.want == nil {
				// The update happened although Git said that it failed: the ref is read back and
				// the Phase is accepted.
				requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1, phase2})
				return
			}
			c.want(t, s)
			if n := countEvents(t, runDir, domain.EventPhaseAccepted); n != 0 {
				t.Errorf("%d Phases were accepted, want none", n)
			}
			if c.mode == "fail-update-and-read" {
				return // an unknown outcome: nothing resumes in M1b
			}
			// The ref is at the expected commit; the user fixes Git and resumes, and the intent
			// that stands in the journal is concluded: it is not committed again.
			if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(base) {
				t.Errorf("the integration ref is at %s, want the base %s", got, base)
			}
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
			mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
			s = execute(t, run)
			requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1, phase2})
			if n := countEvents(t, runDir, domain.EventPhaseIntegrationStarted); n != 2 {
				t.Errorf("%d intents were committed, want 2: the one that stood is concluded, not repeated", n)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Final verification
// ---------------------------------------------------------------------------

// noBeta is a command that fails when the second Phase's file exists, unless the file that the
// test creates to say that the failure is resolved exists too.
func noBeta(resolved string) config.Command {
	return shell(fmt.Sprintf("test ! -e beta/file.txt || test -e '%s'", resolved))
}

// finalFailure runs the chain whose first Phase references a check that fails only on the
// integrated result: phase-01 checks that phase-02's file does not exist, which holds in its own
// worktree, and phase-02 adds the file. Both candidates pass, the final checks fail.
func finalFailure(t *testing.T) (p *pipeline, run *Run, s projection.State, resolved string) {
	t.Helper()
	resolved = filepath.Join(t.TempDir(), "resolved")
	plan := samplePlan(func(pl *artifact.Plan) {
		pl.Phases[0].VerificationRefs = []string{"unit-tests", "no-beta"}
		pl.Phases[1].VerificationRefs = []string{"unit-tests"}
	})
	p = driven(t, writing(t, chainFiles(), nil, nil), withCommands(nil, []string{"unit-tests"}, map[string]config.Command{"no-beta": noBeta(resolved)}))
	run = p.create(planBytes(t, plan))
	return p, run, execute(t, run), resolved
}

// R-FSM-05, §10.2 step 6: a failure that only the integrated result shows. Both candidates pass
// their own checks, because phase-01's reference checks that phase-02's file does not exist, and
// then the combined result fails the final check. The Run is not Completed: it is blocked with
// needs_user, resume FinalVerification (row run-22: the repair replanning of row run-16 is M3),
// with the evidence of the final checks, the candidates stay integrated and nothing is deleted.
func TestFinalVerificationThatFailsOnlyOnTheIntegratedResultBlocksTheRun(t *testing.T) {
	p, run, s, _ := finalFailure(t)
	runDir := p.runDir(run.ID())

	for _, id := range []domain.PhaseID{phase1, phase2} {
		if got := phaseOf(t, s, id).State; got != domain.PhaseStateAccepted {
			t.Errorf("%s is %s, want Accepted: its own checks passed", id, got)
		}
	}
	if n := countEvents(t, runDir, domain.EventRunCompleted); n != 0 {
		t.Fatalf("the journal holds %d RunCompleted events, want none", n)
	}
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNeedsUser || sus.ResumeState != domain.RunStateFinalVerification {
		t.Fatalf("the Run is %s with %+v, want Blocked with needs_user, resume FinalVerification", s.Run.State, sus)
	}
	final := s.Run.IntegrationHead
	for _, text := range []string{"no-beta exited with code 1", string(final)} {
		if !strings.Contains(sus.Detail, text) {
			t.Errorf("the detail %q does not mention %q", sus.Detail, text)
		}
	}
	if strings.Contains(sus.Detail, "unit-tests") {
		t.Errorf("the detail %q names a check that passed", sus.Detail)
	}
	suspended := eventOf[domain.RunSuspended](t, runDir)
	var dirs []string
	for _, ref := range suspended.Evidence {
		dirs = append(dirs, evidenceDir(ref))
	}
	if want := []string{domain.FinalCheckDir(1, "unit-tests"), domain.FinalCheckDir(1, "no-beta")}; !slices.Equal(dirs, want) {
		t.Fatalf("the suspension lists the evidence of %v, want %v", dirs, want)
	}
	if ev := readEvidence(t, runDir, dirs[0]); !ev.Passed() || ev.Kind != artifact.CheckKindFinal || string(ev.Target.Commit) != string(final) {
		t.Errorf("the evidence of unit-tests is %+v, want a passed final check of %s", ev, final)
	}
	ev := readEvidence(t, runDir, dirs[1])
	if ev.Passed() || ev.ExitCode == nil || *ev.ExitCode != 1 || ev.Kind != artifact.CheckKindFinal || string(ev.Target.Commit) != string(final) ||
		ev.Target.Tree == "" || ev.Workspace != p.worktreeRound(run, domain.FinalWorktree, 1) {
		t.Errorf("the evidence of no-beta is %+v, want a failed final check (exit code 1) of %s in the final worktree", ev, final)
	}
	// The final verification examined the integrated result: both Phases' files.
	final1 := p.worktreeRound(run, domain.FinalWorktree, 1)
	for _, name := range []string{"alpha/file.txt", "beta/file.txt"} {
		if _, err := os.Stat(filepath.Join(final1, name)); err != nil {
			t.Errorf("the final worktree lacks %s: %v", name, err)
		}
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(final) {
		t.Errorf("the integration ref is at %s, want %s: a failed final verification never rewinds it", got, final)
	}
	// The Run's verification interval is closed, so that the failed verification is charged.
	var open int
	for _, v := range s.Verifications {
		if v.End.IsZero() {
			open++
		}
	}
	if open != 0 {
		t.Errorf("%d verification intervals are still open", open)
	}
}

// A resumed Run in FinalVerification verifies again in a new round: a fresh worktree final/0002
// and the run number 2 for the evidence and the logs; the worktree, the evidence and the logs of
// the first round stay byte for byte as they were, so that no check of the second round runs
// over a byproduct of the first. When the cause persists the Run is blocked again with the same
// reason (SPEC §6.3).
func TestFinalVerificationRerunsInANewRound(t *testing.T) {
	p, run, s, resolved := finalFailure(t)
	runDir := p.runDir(run.ID())
	if s.Run.State != domain.RunStateBlocked {
		t.Fatalf("the Run is %s, want Blocked", s.Run.State)
	}
	final := s.Run.IntegrationHead
	round1 := p.worktreeRound(run, domain.FinalWorktree, 1)
	filesBefore, evidenceBefore := fileSet(t, round1), fileSet(t, filepath.Join(runDir, "verification", "final", "0001"))

	// The cause persists: the second round fails the same way, in the next round.
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateFinalVerification})
	s = execute(t, run)
	if sus := suspension(t, s); s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNeedsUser || sus.ResumeState != domain.RunStateFinalVerification {
		t.Fatalf("the Run is %s with %+v, want Blocked again with needs_user", s.Run.State, sus)
	}
	if rounds := p.worktreeRounds(run, domain.FinalWorktree); !slices.Equal(rounds, []int{1, 2}) {
		t.Fatalf("the final worktrees are %v, want rounds 1 and 2", rounds)
	}

	// The user resolves it, and the third round passes.
	writeFile(t, resolved, "")
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateFinalVerification})
	s = execute(t, run)

	if got := requireCompleted(t, p, run, s, s.Run.BaseCommit, []domain.PhaseID{phase1, phase2}); got != final {
		t.Errorf("the Run completed at %s, want %s", got, final)
	}
	if rounds := p.worktreeRounds(run, domain.FinalWorktree); !slices.Equal(rounds, []int{1, 2, 3}) {
		t.Errorf("the final worktrees are %v, want rounds 1 to 3: no round is reused", rounds)
	}
	requireFinalEvidence(t, p, run, eventOf[domain.RunCompleted](t, runDir), final, 3, nil, []string{"unit-tests", "no-beta"})
	sameFiles(t, "the first final worktree", filesBefore, fileSet(t, round1))
	sameFiles(t, "the evidence and the logs of the first round", evidenceBefore, fileSet(t, filepath.Join(runDir, "verification", "final", "0001")))
	for _, n := range []int{1, 2, 3} {
		if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.CheckEvidencePath(domain.FinalCheckDir(n, "no-beta"))))); err != nil {
			t.Errorf("the evidence of the final check in round %d is missing: %v", n, err)
		}
	}
	if n := countEvents(t, runDir, domain.EventFinalVerificationStarted); n != 1 {
		t.Errorf("%d FinalVerificationStarted events were committed, want 1: a resume stays in FinalVerification", n)
	}
}

// A setup command that fails in the final worktree blocks the Run with missing_environment, the
// resume state FinalVerification and the evidence of the setup; no final check runs, since the
// checks of a worktree that was not set up prove nothing, and the Run is not Completed.
func TestFinalVerificationSetupFailureBlocksTheRun(t *testing.T) {
	// The setup passes in every worktree but the final one.
	install := shell(`case "$PWD" in */final/*) echo nope >&2; exit 7;; esac`)
	order := newRecorder(t)
	p := driven(t, writing(t, chainFiles(), nil, nil),
		withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{
			"install": install, "lint": shell(order.line("lint")), "unit-tests": shell(order.line("unit-tests-$PWD")),
		}))
	run := p.create(planBytes(t, samplePlan()))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	for _, id := range []domain.PhaseID{phase1, phase2} {
		if got := phaseOf(t, s, id).State; got != domain.PhaseStateAccepted {
			t.Errorf("%s is %s, want Accepted", id, got)
		}
	}
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateFinalVerification ||
		!strings.Contains(sus.Detail, "workspace setup failed in the final worktree") || !strings.Contains(sus.Detail, "install exited with code 7") {
		t.Fatalf("the Run is %s with %+v, want Blocked with missing_environment, resume FinalVerification, naming the failed setup", s.Run.State, sus)
	}
	if n := countEvents(t, runDir, domain.EventRunCompleted); n != 0 {
		t.Errorf("the journal holds %d RunCompleted events, want none", n)
	}
	suspended := eventOf[domain.RunSuspended](t, runDir)
	if len(suspended.Evidence) != 1 || evidenceDir(suspended.Evidence[0]) != domain.SetupDir(domain.FinalWorktree, 1, "install") {
		t.Fatalf("the suspension lists the evidence %+v, want the one of the setup command", suspended.Evidence)
	}
	ev := readEvidence(t, runDir, evidenceDir(suspended.Evidence[0]))
	if ev.Kind != artifact.CheckKindSetup || ev.Passed() || ev.ExitCode == nil || *ev.ExitCode != 7 || ev.Workspace != p.worktreeRound(run, domain.FinalWorktree, 1) ||
		string(ev.Target.Commit) != string(s.Run.IntegrationHead) {
		t.Errorf("the evidence is %+v, want a failed setup (exit code 7) in the final worktree at the final commit", ev)
	}
	// No check ran in the final worktree: its logs exist, empty, and there is no evidence.
	if readEvidenceIfAny(runDir, domain.FinalCheckDir(1, "unit-tests")) {
		t.Error("a final check has evidence although the setup failed")
	}
	for _, line := range order.lines(t) {
		if strings.Contains(line, "/final/") {
			t.Errorf("a command ran in the final worktree after the setup failed: %s", line)
		}
	}
}

// The Run time limit cuts a final check: the check is failed (decision OQ7d), its evidence names
// the limit, and the Run is blocked for the limit (limit_reached, resume FinalVerification), not
// for the user to fix the check.
func TestFinalVerificationCutByTheRunTimeLimitBlocksTheRunForTheLimit(t *testing.T) {
	const limit = 29 * time.Minute
	fifo := newFifo(t)
	script := fmt.Sprintf(`case "$PWD" in */final/*) echo up > '%s'; exec sleep 3600;; esac`, fifo)
	p := driven(t, writing(t, chainFiles(), nil, nil),
		withCommands(nil, []string{"unit-tests"}, map[string]config.Command{"unit-tests": shell(script)}),
		func(cfg *config.Config) { cfg.Execution.Timeout = limit.String() })
	run := p.create(planBytes(t, samplePlan()))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)

	awaitFifo(t, fifo)
	p.fc.Advance(limit)
	s := awaitSettled(t, done)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonLimitReached || sus.ResumeState != domain.RunStateFinalVerification {
		t.Fatalf("the Run is %s with %+v, want Blocked with limit_reached, resume FinalVerification", s.Run.State, sus)
	}
	suspended := eventOf[domain.RunSuspended](t, runDir)
	if len(suspended.Evidence) == 0 {
		t.Fatal("the suspension lists no evidence")
	}
	ev := readEvidence(t, runDir, evidenceDir(suspended.Evidence[0]))
	if ev.Outcome != artifact.CheckOutcomeCut || ev.CutBy != string(artifact.CancelCauseRunTimeLimit) || ev.Passed() {
		t.Errorf("the evidence is %+v, want a final check cut by the Run time limit", ev)
	}
	if n := countEvents(t, runDir, domain.EventRunCompleted); n != 0 {
		t.Errorf("the journal holds %d RunCompleted events, want none", n)
	}
}

// closedDuringFinal runs the chain until the final check blocks, and closes the Run there. The
// final check blocks unless the marker file exists. It returns the pipeline, the Run's ID, and the
// marker.
func closedDuringFinal(t *testing.T, mods ...func(*config.Config)) (p *pipeline, id domain.RunID, marker string) {
	t.Helper()
	fifo, marker := newFifo(t), filepath.Join(t.TempDir(), "resolved")
	script := fmt.Sprintf(`case "$PWD" in */final/*) if [ -e '%s' ]; then exit 0; fi; echo up > '%s'; exec sleep 3600;; esac`, marker, fifo)
	p = driven(t, writing(t, chainFiles(), nil, nil),
		append([]func(*config.Config){withCommands(nil, []string{"unit-tests"}, map[string]config.Command{"unit-tests": shell(script)})}, mods...)...)
	run := p.create(planBytes(t, samplePlan()))
	id = run.ID()
	waiting := executeAsync(t, run)
	awaitFifo(t, fifo)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("the Execute that waited returned %v, want ErrClosed", r.err)
	}
	if s := replayed(t, p.runDir(id)); s.Run.State != domain.RunStateFinalVerification {
		t.Fatalf("the Run is %s after the Close, want FinalVerification: the result of the cancelled job commits nothing", s.Run.State)
	}
	return p, id, marker
}

// Close during the final job commits nothing for the job: the Run stays in FinalVerification, and
// the next Open and Execute verify the final commit again in a new round, with a fresh worktree
// and the next run number. The worktree and the logs of the interrupted round stay as they were,
// and the interrupted round left no evidence, so no check of the second round runs over what the
// first one left.
func TestFinalVerificationInterruptedByCloseVerifiesAgainInANewRound(t *testing.T) {
	p, id, marker := closedDuringFinal(t)
	runDir := p.runDir(id)
	base := replayed(t, runDir).Run.BaseCommit
	round1 := filepath.Join(readManifest(t, runDir).Repository.WorkspaceRoot, "final", "0001")
	filesBefore := fileSet(t, round1)
	logsBefore := fileSet(t, filepath.Join(runDir, "verification", "final", "0001"))
	if readEvidenceIfAny(runDir, domain.FinalCheckDir(1, "unit-tests")) {
		t.Fatal("the cancelled round left an evidence record")
	}

	writeFile(t, marker, "")
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	final := requireCompleted(t, p, reopened, s, base, []domain.PhaseID{phase1, phase2})
	if rounds := p.worktreeRounds(reopened, domain.FinalWorktree); !slices.Equal(rounds, []int{1, 2}) {
		t.Errorf("the final worktrees are %v, want rounds 1 and 2", rounds)
	}
	requireFinalEvidence(t, p, reopened, eventOf[domain.RunCompleted](t, runDir), final, 2, nil, []string{"unit-tests", "lint"})
	sameFiles(t, "the worktree of the interrupted round", filesBefore, fileSet(t, round1))
	sameFiles(t, "the logs of the interrupted round", logsBefore, fileSet(t, filepath.Join(runDir, "verification", "final", "0001")))
	if n := countEvents(t, runDir, domain.EventFinalVerificationStarted); n != 1 {
		t.Errorf("%d FinalVerificationStarted events were committed, want 1", n)
	}
}

// A Run that is opened again in FinalVerification after the Run time limit was used up does not
// start the verification again: the open verification interval of the interrupted round is
// charged (at most the Turn timeout), so the limit is reached, and the Run is blocked for the
// limit with the resume state FinalVerification. No worktree is created for it.
func TestFinalVerificationDoesNotStartWhenTheRunTimeIsUsedUp(t *testing.T) {
	const limit = 29 * time.Minute // below the Turn timeout of 1h, which bounds an open interval
	p, id, _ := closedDuringFinal(t, func(cfg *config.Config) { cfg.Execution.Timeout = limit.String() })
	runDir := p.runDir(id)

	p.fc.Advance(90 * time.Minute)
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonLimitReached || sus.ResumeState != domain.RunStateFinalVerification {
		t.Fatalf("the Run is %s with %+v, want Blocked with limit_reached, resume FinalVerification", s.Run.State, sus)
	}
	if rounds := p.worktreeRounds(reopened, domain.FinalWorktree); !slices.Equal(rounds, []int{1}) {
		t.Errorf("the final worktrees are %v, want only the interrupted round 1", rounds)
	}
	if n := countEvents(t, runDir, domain.EventRunCompleted); n != 0 {
		t.Errorf("the journal holds %d RunCompleted events, want none", n)
	}
}
