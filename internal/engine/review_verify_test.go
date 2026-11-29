package engine

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
	"github.com/shutx-net/bellona/internal/workspace"
)

// The fixes of the review of candidate verification (SPEC §9, §10.2 steps 2 and 4, §11.2,
// §12.2; R-INT-03, R-VER-01, R-VER-07, R-ERR-06, R-PROC-03):
//
//   - the checks of a candidate run in a fresh verification worktree at the candidate, after
//     the workspace setup, so that a reused candidate, or a worktree that changed after the
//     snapshot, is never checked in place of the candidate;
//   - every commit of base..HEAD is checked against the scope, and a gitlink is a violation;
//   - the Phase enters Verifying when its verification starts, so that the wait for the
//     command lane is not charged to it;
//   - a failure to read the engine's own artifacts stops the handle.

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// inVerifyWorktrees is a shell script that runs body in a verification worktree (the path
// holds /verify/) and does nothing, and passes, anywhere else: the baseline checks run it
// in the integration worktree first.
func inVerifyWorktrees(body string) config.Command {
	return shell(fmt.Sprintf(`case "$PWD" in */verify/*) %s;; esac`, body))
}

// withoutRefs returns the plan with no verificationRefs: the mandatory checks of a Phase are
// the required checks of the configuration then.
func withoutRefs(plan artifact.Plan) artifact.Plan {
	for i := range plan.Phases {
		plan.Phases[i].VerificationRefs = []string{}
	}
	return plan
}

// lastEventOf returns the payload of the last event of the type T in the journal.
func lastEventOf[T domain.Payload](t testing.TB, runDir string) T {
	t.Helper()
	var found T
	ok := false
	for _, ev := range readEvents(t, runDir) {
		if p, is := ev.Payload.(T); is {
			found, ok = p, true
		}
	}
	if !ok {
		t.Fatalf("the journal holds no %T", found)
	}
	return found
}

// evidencePaths returns the paths of the references.
func evidencePaths(refs []domain.ArtifactRef) []string {
	paths := make([]string, len(refs))
	for i, r := range refs {
		paths[i] = r.Path
	}
	return paths
}

// recoveryOf asserts that the Phase is Recovering with the cause and returns the event.
func recoveryOf(t testing.TB, s projection.State, runDir string, cause domain.PhaseRecoveryCause) domain.PhaseRecovering {
	t.Helper()
	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != cause {
		t.Fatalf("the Phase is %s (cause %q), want Recovering with %s", ph.State, ph.RecoveryCause, cause)
	}
	return lastEventOf[domain.PhaseRecovering](t, runDir)
}

// requireNotCompleted fails the test when the Run went as far as RunCompleted.
func requireNotCompleted(t testing.TB, s projection.State, runDir string) {
	t.Helper()
	if s.Run.State == domain.RunStateCompleted || countEvents(t, runDir, domain.EventRunCompleted) != 0 {
		t.Fatalf("the Run is %s and completed, want a Run that never reaches Completed", s.Run.State)
	}
}

// gated is the gate and the signal of an Implementer that waits, after it changed its
// worktree, until the test has looked at the worktree.
type gated struct {
	gate    chan struct{}
	started chan fake.Call
}

func newGated() gated { return gated{gate: make(chan struct{}), started: make(chan fake.Call, 1)} }

// ---------------------------------------------------------------------------
// Every commit of base..HEAD is checked (E-F3, G-N4, G-N5)
// ---------------------------------------------------------------------------

// An agent that commits an out-of-scope file (here also one that Git ignores, forced in with
// add -f) and removes it again in a later commit used to pass the scope check, because only
// the net change set was compared, and the commit that holds the file became part of the
// integration history. Every commit is inspected now: the Phase is Recovering with
// scope_violation, the report names the commit, nothing is staged, no verification worktree
// is added, the integration ref stays at the base, and the Run never completes.
func TestVerifyIntermediateAgentCommitsAreScopeChecked(t *testing.T) {
	var mu sync.Mutex
	var secret, removal string
	h := newGated()
	act := func(ws string) {
		writeTree(t, ws, map[string]string{"zzz/secret.env": "TOKEN=hunter2\n"})
		gitrepo.Git(t, ws, "add", "-f", "zzz/secret.env")
		gitrepo.Git(t, ws, "commit", "-q", "-m", "out of scope")
		first := gitrepo.Git(t, ws, "rev-parse", "HEAD")
		gitrepo.Git(t, ws, "rm", "-q", "zzz/secret.env")
		gitrepo.Git(t, ws, "commit", "-q", "-m", "remove it again")
		mu.Lock()
		secret, removal = first, gitrepo.Git(t, ws, "rev-parse", "HEAD")
		mu.Unlock()
		writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
	}
	order := newRecorder(t)
	cmds := map[string]config.Command{"unit-tests": shell(order.line("unit-$PWD"))}
	p := driven(t, implementing(t, act, []string{"alpha/file.txt"}, h.gate, h.started), withCommands(nil, []string{"unit-tests"}, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)
	done := executeAsync(t, run)
	call := receiveCall(t, h.started, "the Implementer")
	filesBefore := fileSet(t, call.Request.Workspace)
	close(h.gate)
	s := awaitSettled(t, done)

	a := implementerOf(t, s, phase1)
	recovering := recoveryOf(t, s, runDir, domain.PhaseRecoveryCauseScopeViolation)
	requireNotCompleted(t, s, runDir)
	mu.Lock()
	defer mu.Unlock()
	rep := readScopeReport(t, runDir, a.ID, 1)
	if !rep.Violation() || len(rep.OutOfScope) != 0 || len(rep.Protected) != 0 || len(rep.Changes) != 1 || rep.Changes[0].Path != "alpha/file.txt" {
		t.Errorf("the scope report is %+v, want a net change set of alpha/file.txt that is clean", rep)
	}
	// Both commits change zzz/secret.env, the one that adds it and the one that removes it: a
	// path is out of scope whatever the status of the change.
	if len(rep.Commits) != 2 || string(rep.Commits[0].Commit) != secret || string(rep.Commits[1].Commit) != removal ||
		!slices.Equal(rep.Commits[0].OutOfScope, []string{"zzz/secret.env"}) || !slices.Equal(rep.Commits[1].OutOfScope, []string{"zzz/secret.env"}) {
		t.Errorf("the commits of the report are %+v, want %s and %s with zzz/secret.env out of scope", rep.Commits, secret, removal)
	}
	if !strings.Contains(recovering.Detail, `"zzz/secret.env"`) || !strings.Contains(recovering.Detail, secret[:12]) {
		t.Errorf("the detail %q names neither the path nor the commit", recovering.Detail)
	}
	if got := evidencePaths(recovering.Evidence); !slices.Equal(got, []string{domain.ScopeReportPath(a.ID, 1)}) {
		t.Errorf("the evidence is %v, want the scope report only", got)
	}
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none", refs)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(base) {
		t.Errorf("the integration ref moved from %s to %s", base, got)
	}
	if rounds := p.worktreeRounds(run, domain.VerifyWorktree(1, phase1)); rounds != nil {
		t.Errorf("verification worktrees %v exist for a scope violation", rounds)
	}
	for _, line := range order.lines(t) {
		if !strings.Contains(line, "/integration/") {
			t.Errorf("a check ran for a scope violation: %s", line)
		}
	}
	sameFiles(t, "the Phase worktree", filesBefore, fileSet(t, call.Request.Workspace))
}

// A protected file that an intermediate commit deleted or changed without a step, and a later
// commit restored, is a violation of that commit: the net change set is clean. A file that the
// Implementer added itself is not protected, whatever its later commits do to it, like an
// added file in the net change set, and a step that names the file allows every commit that
// changes it.
func TestVerifyIntermediateProtectedChangesAreScopeChecked(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{"src/code.go": "package src\n", "tests/keep_test.go": "package tests // keep\n"})
	step := func(file string, action artifact.StepAction) artifact.PlanStep {
		return artifact.PlanStep{File: file, Action: action, Detail: "do it"}
	}
	commit := func(t testing.TB, ws, message string) { gitrepo.Git(t, ws, "commit", "-q", "-a", "-m", message) }
	write := func(ws, rel, content string) { writeTree(t, ws, map[string]string{rel: content}) }
	for _, c := range []struct {
		name  string
		act   func(ws string)
		steps []artifact.PlanStep
		// protected is the protected path of each commit that has an entry in the report,
		// empty when the Phase is Accepted.
		protected [][]string
	}{
		{"a protected file that is deleted and restored", func(ws string) {
			gitrepo.Git(t, ws, "rm", "-q", "tests/keep_test.go")
			commit(t, ws, "delete")
			write(ws, "tests/keep_test.go", "package tests // keep\n")
			gitrepo.Git(t, ws, "add", "tests/keep_test.go")
			commit(t, ws, "restore")
		}, []artifact.PlanStep{step("src/code.go", artifact.StepModify)}, [][]string{{"tests/keep_test.go"}}},
		{"a protected file that is changed and reverted", func(ws string) {
			write(ws, "tests/keep_test.go", "package tests // changed\n")
			commit(t, ws, "change")
			write(ws, "tests/keep_test.go", "package tests // keep\n")
			commit(t, ws, "revert")
		}, []artifact.PlanStep{step("src/code.go", artifact.StepModify)}, [][]string{{"tests/keep_test.go"}, {"tests/keep_test.go"}}},
		{"a protected file that is changed in two commits with a modify step", func(ws string) {
			write(ws, "tests/keep_test.go", "package tests // one\n")
			commit(t, ws, "one")
			write(ws, "tests/keep_test.go", "package tests // two\n")
			commit(t, ws, "two")
		}, []artifact.PlanStep{step("tests/keep_test.go", artifact.StepModify)}, nil},
		{"a protected-looking file that the Implementer adds and changes", func(ws string) {
			write(ws, "tests/new_test.go", "package tests // one\n")
			gitrepo.Git(t, ws, "add", "tests/new_test.go")
			commit(t, ws, "add")
			write(ws, "tests/new_test.go", "package tests // two\n")
			commit(t, ws, "change")
		}, []artifact.PlanStep{step("src/code.go", artifact.StepModify)}, nil},
		{"a protected-looking file that the Implementer adds and deletes", func(ws string) {
			write(ws, "tests/tmp_test.go", "package tests // tmp\n")
			gitrepo.Git(t, ws, "add", "tests/tmp_test.go")
			commit(t, ws, "add")
			gitrepo.Git(t, ws, "rm", "-q", "tests/tmp_test.go")
			commit(t, ws, "delete")
			write(ws, "src/code.go", "package src // changed\n")
		}, []artifact.PlanStep{step("src/code.go", artifact.StepModify)}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := driven(t, implementing(t, c.act, nil, nil, nil), func(cfg *config.Config) { cfg.Verification.ProtectedPaths = []string{"tests/**"} })
			p.repo = gitrepo.FromDir(t, src)
			plan := samplePlan(func(pl *artifact.Plan) {
				pl.Phases = pl.Phases[:1]
				pl.Phases[0].ChangeScope = []string{"src/**", "tests/**"}
				pl.Phases[0].Steps = c.steps
			})
			run := p.create(planBytes(t, plan))
			runDir := p.runDir(run.ID())
			s := execute(t, run)

			ph := phaseOf(t, s, phase1)
			if c.protected == nil {
				if ph.State != domain.PhaseStateAccepted {
					t.Fatalf("the Phase is %s (cause %q), want Accepted", ph.State, ph.RecoveryCause)
				}
				return
			}
			a := implementerOf(t, s, phase1)
			recovering := recoveryOf(t, s, runDir, domain.PhaseRecoveryCauseScopeViolation)
			rep := readScopeReport(t, runDir, a.ID, 1)
			if len(rep.Protected) != 0 || len(rep.OutOfScope) != 0 || len(rep.Commits) != len(c.protected) {
				t.Fatalf("the report is %+v, want a clean net change set and %d violating commits", rep, len(c.protected))
			}
			for i, want := range c.protected {
				if !slices.Equal(rep.Commits[i].Protected, want) || len(rep.Commits[i].OutOfScope) != 0 || len(rep.Commits[i].Gitlinks) != 0 {
					t.Errorf("commit %d of the report is %+v, want protected %v only", i, rep.Commits[i], want)
				}
			}
			if !strings.Contains(recovering.Detail, `"tests/keep_test.go"`) || !strings.Contains(recovering.Detail, "protected") {
				t.Errorf("the detail %q does not name the protected file", recovering.Detail)
			}
			if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
				t.Errorf("the candidate refs are %v, want none", refs)
			}
			requireNotCompleted(t, s, runDir)
		})
	}
}

// An embedded repository that the Implementer creates is staged as a gitlink that points at
// an object that is not in the object store: a violation in M1b, with the path in the report
// and nothing staged. A gitlink that an intermediate commit added and a later commit removed
// is a violation of those commits.
func TestVerifyGitlinksAreAViolation(t *testing.T) {
	for _, c := range []struct {
		name    string
		act     func(ws string)
		net     []string
		commits int
	}{
		{"an embedded repository", func(ws string) {
			nested := filepath.Join(ws, "alpha", "nested")
			if err := os.MkdirAll(nested, 0o755); err != nil {
				t.Errorf("mkdir: %v", err)
				return
			}
			gitrepo.Git(t, nested, "init", "-q", "-b", "main")
			writeTree(t, nested, map[string]string{"inner.txt": "inner\n"})
			gitrepo.Git(t, nested, "add", "-A")
			gitrepo.Git(t, nested, "commit", "-q", "-m", "inner")
			writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
		}, []string{"alpha/nested"}, 0},
		{"a gitlink that a later commit removes", func(ws string) {
			head := gitrepo.Git(t, ws, "rev-parse", "HEAD")
			gitrepo.Git(t, ws, "update-index", "--add", "--cacheinfo", "160000,"+head+",alpha/sub")
			gitrepo.Git(t, ws, "commit", "-q", "-m", "a gitlink")
			gitrepo.Git(t, ws, "rm", "-q", "--cached", "alpha/sub")
			gitrepo.Git(t, ws, "commit", "-q", "-m", "remove it")
			writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
		}, nil, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newGated()
			p := driven(t, implementing(t, c.act, nil, h.gate, h.started))
			run := p.create(planBytes(t, independentPlan(phase1)))
			runDir := p.runDir(run.ID())
			done := executeAsync(t, run)
			call := receiveCall(t, h.started, "the Implementer")
			before := fileSet(t, call.Request.Workspace)
			close(h.gate)
			s := awaitSettled(t, done)

			a := implementerOf(t, s, phase1)
			recovering := recoveryOf(t, s, runDir, domain.PhaseRecoveryCauseScopeViolation)
			rep := readScopeReport(t, runDir, a.ID, 1)
			if !slices.Equal(rep.Gitlinks, c.net) || len(rep.Commits) != c.commits || !rep.Violation() {
				t.Errorf("the report is %+v, want the gitlinks %v and %d violating commits", rep, c.net, c.commits)
			}
			for _, cm := range rep.Commits {
				if !slices.Equal(cm.Gitlinks, []string{"alpha/sub"}) {
					t.Errorf("the entry of %s is %+v, want the gitlink alpha/sub", cm.Commit, cm)
				}
			}
			if !strings.Contains(recovering.Detail, "alpha/") || !strings.Contains(recovering.Detail, "repository inside the worktree") {
				t.Errorf("the detail %q does not name the gitlink", recovering.Detail)
			}
			if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
				t.Errorf("the candidate refs are %v, want none", refs)
			}
			sameFiles(t, "the Phase worktree", before, fileSet(t, call.Request.Workspace))
			requireNotCompleted(t, s, runDir)
		})
	}
}

// A range of more commits than the report can list is not inspected in full, which is a
// violation too: the report is truncated and says why.
func TestVerifyMoreCommitsThanTheBoundAreAViolation(t *testing.T) {
	env := gitrepo.Env(t)
	act := func(ws string) {
		script := fmt.Sprintf(`p=$(git rev-parse HEAD); t=$(git rev-parse 'HEAD^{tree}'); i=0; `+
			`while [ $i -lt %d ]; do p=$(git commit-tree -p $p -m x $t) || exit 1; i=$((i+1)); done; git update-ref --no-deref HEAD $p`, maxScopeCommits+6)
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir, cmd.Env = ws, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("make the commits: %v\n%s", err, out)
		}
		writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
	}
	p := driven(t, implementing(t, act, nil, nil, nil))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	s := execute(t, run)

	a := implementerOf(t, s, phase1)
	recovering := recoveryOf(t, s, runDir, domain.PhaseRecoveryCauseScopeViolation)
	rep := readScopeReport(t, runDir, a.ID, 1)
	if !rep.Truncated || !rep.Violation() || len(rep.Commits) != 0 || !rep.HeadDescendsFromBase {
		t.Errorf("the report is %+v, want a truncated violation without commit entries", rep)
	}
	if !strings.Contains(recovering.Detail, strconv.Itoa(maxScopeCommits)+" commits") {
		t.Errorf("the detail %q does not say that there are too many commits", recovering.Detail)
	}
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none", refs)
	}
}

// ---------------------------------------------------------------------------
// The verification worktree (G-F2, G-F2a, E-N7)
// ---------------------------------------------------------------------------

// The checks run in a fresh worktree, detached at the candidate, after the workspace setup
// ran in it: the setup of the Phase worktree ran before the Implementer, the setup of the
// verification worktree runs before the checks, the evidence is listed in the order scope
// report, setup, checks, the setup evidence is bound to the candidate, and nothing ran in the
// Phase worktree afterwards, which is byte for byte as the Implementer left it.
func TestVerifyRunsTheChecksInAFreshWorktreeAtTheCandidate(t *testing.T) {
	order := newRecorder(t)
	cmds := map[string]config.Command{
		"install":    shell(order.line("install-$PWD")),
		"unit-tests": shell(order.line("unit-$PWD")),
		"lint":       shell(order.line("lint-$PWD")),
	}
	h := newGated()
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, h.gate, h.started)
	p := driven(t, rt, withCommands([]string{"install"}, []string{"unit-tests"}, cmds))
	run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)
	call := receiveCall(t, h.started, "the Implementer")
	phaseWorktree := call.Request.Workspace
	filesBefore := fileSet(t, phaseWorktree)
	close(h.gate)
	s := awaitSettled(t, done)

	a := implementerOf(t, s, phase1)
	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateAccepted {
		t.Fatalf("the Phase is %s (cause %q), want Accepted", ph.State, ph.RecoveryCause)
	}
	verified := p.worktreeRound(run, domain.VerifyWorktree(1, phase1), 1)
	if verified == phaseWorktree || !strings.Contains(verified, string(filepath.Separator)+"verify"+string(filepath.Separator)) {
		t.Fatalf("the verification worktree is %s (the Phase worktree is %s)", verified, phaseWorktree)
	}

	// The commands ran where they should: the setup in the preparation, in the Phase
	// worktree and in the verification worktree, the checks in the verification worktree only.
	var ran []string
	for _, line := range order.lines(t) {
		if !strings.Contains(line, "/final/") { // the final verification follows the integration
			ran = append(ran, strings.NewReplacer(phaseWorktree, "PHASE", verified, "VERIFY", p.integrationWorktree(run), "INTEGRATION").Replace(line))
		}
	}
	if want := []string{"install-INTEGRATION", "unit-INTEGRATION", "install-PHASE", "install-VERIFY", "unit-VERIFY"}; !slices.Equal(ran, want) {
		t.Errorf("the commands ran as %v, want %v", ran, want)
	}

	// The verification worktree is a detached checkout of the candidate.
	candidate := string(ph.Candidate.Commit)
	if got := gitrepo.Git(t, verified, "rev-parse", "HEAD"); got != candidate {
		t.Errorf("HEAD of the verification worktree is %s, want the candidate %s", got, candidate)
	}
	if got := gitrepo.Git(t, verified, "rev-parse", "--abbrev-ref", "HEAD"); got != "HEAD" {
		t.Errorf("the verification worktree is on %q, want a detached HEAD", got)
	}
	sameFiles(t, "the Phase worktree", filesBefore, fileSet(t, phaseWorktree))

	// The evidence, in order, bound to the candidate.
	queued := eventOf[domain.PhaseIntegrationQueued](t, runDir)
	want := []string{
		domain.ScopeReportPath(a.ID, 1),
		domain.CheckEvidencePath(domain.CandidateSetupDir(a.ID, 1, "install")),
		domain.CheckEvidencePath(domain.CandidateCheckDir(a.ID, 1, "unit-tests")),
	}
	if got := evidencePaths(queued.Evidence); !slices.Equal(got, want) {
		t.Fatalf("the evidence is %v, want %v", got, want)
	}
	setup := readEvidence(t, runDir, domain.CandidateSetupDir(a.ID, 1, "install"))
	wantTarget := artifact.CheckTarget{Commit: ph.Candidate.Commit, Revision: 1, PhaseID: phase1}
	if setup.Kind != artifact.CheckKindSetup || setup.Command != "install" || !setup.Passed() || setup.Target != wantTarget || setup.Workspace != verified {
		t.Errorf("the setup evidence is %+v, want a passed setup in %s targeting %+v", setup, verified, wantTarget)
	}
	check := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 1, "unit-tests"))
	if check.Kind != artifact.CheckKindCandidate || check.Workspace != verified || !check.Passed() || string(check.Target.Commit) != candidate {
		t.Errorf("the check evidence is %+v, want a passed candidate check in %s", check, verified)
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// A check after which a tracked file of the verification worktree differs from the candidate
// ends the round: the later checks are not started and say why, the Phase is Recovering with
// checks_failed and a detail that names the check and the paths, and the candidate stays
// preserved. It holds for the last check too, although every check exited 0. Untracked
// byproducts are tolerated, and the later checks of the round see them. A check that moves
// HEAD ends the round as well.
func TestVerifyACheckThatChangesTheCandidateStopsTheRound(t *testing.T) {
	gitCommit := "git -c user.name=check -c user.email=check@example.com commit -q --allow-empty -m x"
	commandsOf := func(order recorder) map[string]config.Command {
		return map[string]config.Command{
			"fmt":     inVerifyWorktrees("echo fixed > alpha/file.txt"),
			"commit":  inVerifyWorktrees(gitCommit),
			"cache":   inVerifyWorktrees("echo cache > .cache"),
			"reads":   inVerifyWorktrees("test -e .cache && " + order.line("saw-cache")),
			"unit":    inVerifyWorktrees(order.line("unit")),
			"lint":    inVerifyWorktrees(order.line("lint")),
			"deleter": inVerifyWorktrees("rm alpha/file.txt"),
		}
	}
	for _, c := range []struct {
		name string
		// checks are the required checks, in order.
		checks []string
		// changedBy is the check that ended the round, empty when none did, and later the
		// checks that were not started.
		changedBy string
		later     []string
		detail    string
	}{
		{"a check that rewrites a tracked file", []string{"fmt", "unit", "lint"}, "fmt", []string{"unit", "lint"}, `"alpha/file.txt"`},
		{"the last check rewrites a tracked file", []string{"unit", "fmt"}, "fmt", nil, `"alpha/file.txt"`},
		{"a check that deletes a tracked file", []string{"deleter", "unit"}, "deleter", []string{"unit"}, `"alpha/file.txt"`},
		{"a check that moves HEAD", []string{"commit", "unit"}, "commit", []string{"unit"}, "moved HEAD"},
		{"an untracked byproduct is tolerated and seen by the later checks", []string{"cache", "reads"}, "", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			order := newRecorder(t)
			cmds := commandsOf(order)
			cmds["install"] = shell("exit 0")
			p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil),
				withCommands([]string{"install"}, c.checks, cmds))
			run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
			runDir := p.runDir(run.ID())
			base := headOf(t, p.repo)
			s := execute(t, run)

			a := implementerOf(t, s, phase1)
			if c.changedBy == "" {
				if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateAccepted {
					t.Fatalf("the Phase is %s, want Accepted: an untracked byproduct is no change of the candidate", got)
				}
				if lines := order.lines(t); !slices.Equal(lines, []string{"saw-cache"}) {
					t.Errorf("the recorder holds %v, want the second check to have seen the byproduct", lines)
				}
				return
			}
			recovering := recoveryOf(t, s, runDir, domain.PhaseRecoveryCauseChecksFailed)
			ref := domain.CandidateRef(run.ID(), a.ID)
			if refs := candidateRefs(t, p.repo, run.ID()); !slices.Equal(refs, []string{ref}) {
				t.Errorf("the candidate refs are %v, want the preserved candidate", refs)
			}
			if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(base) {
				t.Errorf("the integration ref moved from %s to %s", base, got)
			}
			if !strings.Contains(recovering.Detail, strconv.Quote(c.changedBy)) || !strings.Contains(recovering.Detail, c.detail) {
				t.Errorf("the detail %q must name the check %q and %q", recovering.Detail, c.changedBy, c.detail)
			}
			// The scope report, then the setup of the round, then the checks.
			wantEvidence := []string{domain.ScopeReportPath(a.ID, 1), domain.CheckEvidencePath(domain.CandidateSetupDir(a.ID, 1, "install"))}
			for _, name := range c.checks {
				wantEvidence = append(wantEvidence, domain.CheckEvidencePath(domain.CandidateCheckDir(a.ID, 1, name)))
			}
			if got := evidencePaths(recovering.Evidence); !slices.Equal(got, wantEvidence) {
				t.Fatalf("the evidence is %v, want %v", got, wantEvidence)
			}
			if ev := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 1, c.changedBy)); !ev.Passed() {
				t.Errorf("the check that ended the round is %+v, want an exit of 0: the round stopped for what it changed", ev)
			}
			for _, name := range c.later {
				ev := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 1, name))
				if ev.Outcome != artifact.CheckOutcomeNotStarted || ev.Passed() || !strings.Contains(ev.Detail, c.changedBy) {
					t.Errorf("the evidence of %s is %+v, want not_started with a detail that names %s", name, ev, c.changedBy)
				}
			}
			for _, line := range order.lines(t) {
				if slices.Contains(c.later, line) {
					t.Errorf("the check %s ran after the one that changed the candidate", line)
				}
			}
			if n := countEvents(t, runDir, domain.EventPhaseIntegrationQueued); n != 0 {
				t.Errorf("%d PhaseIntegrationQueued events, want none", n)
			}
			requireNotCompleted(t, s, runDir)
		})
	}
}

// A setup command that does not pass in the verification worktree stops the dispatch like a
// failed setup of a Phase worktree: the Phase stays Verifying, no check runs, the Run is
// blocked with missing_environment and the suspension refers to the setup evidence of the
// round. The candidate is preserved, and a resumed Run verifies the Phase in a new round,
// under the next run number, in a new verification worktree.
func TestVerifySetupFailureInTheVerificationWorktreeStopsDispatch(t *testing.T) {
	ok := filepath.Join(t.TempDir(), "ok")
	order := newRecorder(t)
	cmds := map[string]config.Command{
		"install": inVerifyWorktrees(fmt.Sprintf("echo nope >&2; if [ -e '%s' ]; then exit 0; fi; exit 7", ok)),
		"unit":    shell(order.line("unit-$PWD")),
	}
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil),
		withCommands([]string{"install"}, []string{"unit"}, cmds))
	run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
	runDir := p.runDir(run.ID())
	s := execute(t, run)

	a := implementerOf(t, s, phase1)
	sus := suspension(t, s)
	if got := phaseOf(t, s, phase1); got.State != domain.PhaseStateVerifying || s.Run.State != domain.RunStateBlocked ||
		sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateExecuting {
		t.Fatalf("the Phase is %s and the Run %s with %+v, want Verifying and Blocked, missing_environment, resume Executing", got.State, s.Run.State, sus)
	}
	if !strings.Contains(sus.Detail, "workspace setup failed in the verification worktree") || !strings.Contains(sus.Detail, "install exited with code 7") {
		t.Errorf("the detail is %q", sus.Detail)
	}
	suspended := lastEventOf[domain.RunSuspended](t, runDir)
	if got, want := evidencePaths(suspended.Evidence), []string{domain.CheckEvidencePath(domain.CandidateSetupDir(a.ID, 1, "install"))}; !slices.Equal(got, want) {
		t.Errorf("the suspension refers to %v, want the setup evidence %v", got, want)
	}
	if ev := readEvidence(t, runDir, domain.CandidateSetupDir(a.ID, 1, "install")); ev.Passed() || ev.Kind != artifact.CheckKindSetup ||
		ev.Workspace != p.worktreeRound(run, domain.VerifyWorktree(1, phase1), 1) {
		t.Errorf("the setup evidence is %+v, want a failed setup in the verification worktree", ev)
	}
	if lines := order.lines(t); len(lines) != 1 || !strings.HasPrefix(lines[0], "unit-") || !strings.Contains(lines[0], "/integration/") {
		t.Errorf("the commands ran as %v, want the baseline check and no check of the candidate", lines)
	}
	ref := domain.CandidateRef(run.ID(), a.ID)
	if refs := candidateRefs(t, p.repo, run.ID()); !slices.Equal(refs, []string{ref}) {
		t.Errorf("the candidate refs are %v, want the candidate", refs)
	}
	if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.ScopeReportPath(a.ID, 1)))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the scope report of the stopped round exists (%v): it is written with the event that refers to it", err)
	}

	// The user repairs the environment and resumes: a new round verifies the candidate again.
	if err := os.WriteFile(ok, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateAccepted {
		t.Fatalf("the Phase is %s after the repair, want Accepted (%+v)", got, s.Run.Suspensions)
	}
	queued := eventOf[domain.PhaseIntegrationQueued](t, runDir)
	want := []string{
		domain.ScopeReportPath(a.ID, 2),
		domain.CheckEvidencePath(domain.CandidateSetupDir(a.ID, 2, "install")),
		domain.CheckEvidencePath(domain.CandidateCheckDir(a.ID, 2, "unit")),
	}
	if got := evidencePaths(queued.Evidence); !slices.Equal(got, want) {
		t.Errorf("the evidence of the second round is %v, want %v", got, want)
	}
	if rounds := p.worktreeRounds(run, domain.VerifyWorktree(1, phase1)); !slices.Equal(rounds, []int{1, 2}) {
		t.Errorf("the verification worktrees are %v, want a round for each verification", rounds)
	}
}

// A workspace setup that changes a tracked file of the verification worktree leaves a tree
// that is not the candidate's: the round stops before any check, with missing_environment and
// the setup evidence, instead of checking something else than the candidate.
func TestVerifySetupThatChangesATrackedFileStopsDispatch(t *testing.T) {
	order := newRecorder(t)
	cmds := map[string]config.Command{
		"install": inVerifyWorktrees("echo tidy >> alpha/file.txt"),
		"unit":    shell(order.line("unit-$PWD")),
	}
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil),
		withCommands([]string{"install"}, []string{"unit"}, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	s := execute(t, run)

	a := implementerOf(t, s, phase1)
	sus := suspension(t, s)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateVerifying || sus.Reason != domain.SuspendReasonMissingEnvironment ||
		!strings.Contains(sus.Detail, "the workspace setup changed tracked files") || !strings.Contains(sus.Detail, `"alpha/file.txt"`) {
		t.Fatalf("the Phase is %s with %+v, want Verifying and a missing_environment that names the setup and alpha/file.txt", got, sus)
	}
	if got, want := evidencePaths(lastEventOf[domain.RunSuspended](t, runDir).Evidence), []string{domain.CheckEvidencePath(domain.CandidateSetupDir(a.ID, 1, "install"))}; !slices.Equal(got, want) {
		t.Errorf("the suspension refers to %v, want %v", got, want)
	}
	for _, line := range order.lines(t) {
		if !strings.Contains(line, "/integration/") {
			t.Errorf("a check of the candidate ran: %s", line)
		}
	}
}

// ---------------------------------------------------------------------------
// The Phase worktree is checked before it is looked at (G-N2)
// ---------------------------------------------------------------------------

// An Implementer can rewrite the .git file of its worktree so that Git works on the user's
// repository. The worktree is checked before the change set is taken: the Phase stays
// Verifying, the dispatch stops with missing_environment, nothing is snapshotted, and the
// user's repository is as it was.
func TestVerifyWorktreeThatIsNotAWorktreeOfTheRepositoryStopsDispatch(t *testing.T) {
	var p *pipeline
	act := func(ws string) {
		writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
		gitFile := "gitdir: " + filepath.Join(p.repo, ".git") + "\n"
		if err := os.WriteFile(filepath.Join(ws, ".git"), []byte(gitFile), 0o644); err != nil {
			t.Errorf("rewrite the .git file: %v", err)
		}
	}
	p = driven(t, implementing(t, act, nil, nil, nil))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	before := markRepo(t, p.repo)
	s := execute(t, run)

	sus := suspension(t, s)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateVerifying || sus.Reason != domain.SuspendReasonMissingEnvironment ||
		!strings.Contains(sus.Detail, "check the worktree") {
		t.Fatalf("the Phase is %s with %+v, want Verifying and a missing_environment that names the worktree check", got, sus)
	}
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none", refs)
	}
	if n := countEvents(t, runDir, domain.EventPhaseRecovering) + countEvents(t, runDir, domain.EventPhaseIntegrationQueued); n != 0 {
		t.Errorf("%d events moved the Phase out of Verifying", n)
	}
	requireCheckoutUntouched(t, p.repo, before)
}

// ---------------------------------------------------------------------------
// A reused candidate (G-F2, E-N7)
// ---------------------------------------------------------------------------

// A round that Close cut short leaves the candidate on its ref, and the next round reuses it.
// Its checks used to run in the Phase worktree, over whatever the interrupted round left there:
// "fmt" rewrites the file that the candidate holds as "broken", the interrupted run did not
// finish, and the reused round passed "unit-tests" over the rewritten file and was integrated.
// Now the reused round checks a fresh worktree at the candidate: the Phase is not Accepted, and
// the integration ref never holds the broken content.
func TestVerifyReuseStatelessCheckDoesNotPassOverAChangedWorktree(t *testing.T) {
	fifo, seen := newFifo(t), filepath.Join(t.TempDir(), "seen")
	cmds := map[string]config.Command{
		"unit-tests": inPhaseWorktrees("grep -q fixed alpha/file.txt"),
		"fmt": inPhaseWorktrees(fmt.Sprintf(
			"echo fixed > alpha/file.txt; if [ ! -e '%s' ]; then touch '%s'; echo up > '%s'; exec sleep 3600; fi", seen, seen, fifo)),
	}
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "broken\n"}), []string{"alpha/file.txt"}, nil, nil),
		withCommands(nil, []string{"unit-tests", "fmt"}, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	id, runDir := run.ID(), p.runDir(run.ID())
	waiting := executeAsync(t, run)
	awaitFifo(t, fifo)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("Execute returned %v", r.err)
	}
	a := implementerOf(t, replayed(t, runDir), phase1)
	phaseWorktree := p.worktreeRound(run, domain.PhaseWorktree(1, phase1), 1)
	if got := readFileOf(t, filepath.Join(phaseWorktree, "alpha", "file.txt")); got != "broken\n" {
		t.Fatalf("the interrupted round changed the Phase worktree to %q: the checks run in a worktree of their own", got)
	}

	p.fc.Advance(5 * time.Minute)
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	ph := phaseOf(t, s, phase1)
	if ph.State == domain.PhaseStateAccepted || ph.State == domain.PhaseStateIntegrationPending {
		t.Fatalf("the Phase is %s: a check passed over a worktree that is not the candidate", ph.State)
	}
	unit := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 2, "unit-tests"))
	if unit.Passed() {
		t.Errorf("unit-tests passed on the candidate, whose alpha/file.txt is %q", gitrepo.Git(t, p.repo, "show", domain.CandidateRef(id, a.ID)+":alpha/file.txt"))
	}
	if unit.Workspace != p.worktreeRound(run, domain.VerifyWorktree(1, phase1), 2) {
		t.Errorf("the second round ran in %s, want the verification worktree of round 2", unit.Workspace)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(id)); got != string(headOf(t, p.repo)) {
		t.Errorf("the integration ref moved to %s", got)
	}
	if got := gitrepo.Git(t, p.repo, "ls-tree", "-r", "--name-only", domain.IntegrationRef(id)); strings.Contains(got, "alpha/file.txt") {
		t.Errorf("the integration ref holds alpha/file.txt:\n%s", got)
	}
	requireNotCompleted(t, s, runDir)
}

// The simple variant: the first run of the check rewrites the file in its worktree and is cut by
// Close, and the second run, in the reused round, used to see the rewritten file. It sees the
// candidate now, which still says "broken".
func TestVerifyReuseCheckSeesTheCandidateNotTheInterruptedRound(t *testing.T) {
	fifo, seen := newFifo(t), filepath.Join(t.TempDir(), "seen")
	cmds := map[string]config.Command{"unit-tests": inPhaseWorktrees(fmt.Sprintf(
		"if [ -e '%s' ]; then grep -q fixed alpha/file.txt; exit $?; fi; touch '%s'; echo fixed > alpha/file.txt; echo up > '%s'; exec sleep 3600",
		seen, seen, fifo))}
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "broken\n"}), []string{"alpha/file.txt"}, nil, nil),
		withCommands(nil, []string{"unit-tests"}, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	id, runDir := run.ID(), p.runDir(run.ID())
	waiting := executeAsync(t, run)
	awaitFifo(t, fifo)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("Execute returned %v", r.err)
	}
	p.fc.Advance(5 * time.Minute)
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	ph := phaseOf(t, s, phase1)
	a := implementerOf(t, s, phase1)
	ev := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 2, "unit-tests"))
	content := gitrepo.Git(t, p.repo, "show", domain.CandidateRef(id, a.ID)+":alpha/file.txt")
	if ev.Passed() || content != "broken" {
		t.Errorf("the check on the reused candidate (alpha/file.txt is %q) passed=%v, want a failure", content, ev.Passed())
	}
	if ph.State == domain.PhaseStateAccepted {
		t.Errorf("the Phase is Accepted although its candidate holds %q", content)
	}
	if rep := readScopeReport(t, runDir, a.ID, 2); rep.Violation() || len(rep.Changes) != 1 {
		t.Errorf("the rebuilt scope report is %+v, want the clean report of the candidate", rep)
	}
	requireNotCompleted(t, s, runDir)
}

// ---------------------------------------------------------------------------
// A candidate ref that the Implementer wrote (the reuse path fails closed)
// ---------------------------------------------------------------------------

// A ref below refs/bellona/ is not out of an Implementer's reach: it can read the Attempt ID
// from the Run directory and create the candidate ref itself, and the next job reuses whatever
// the ref names. Nothing is trusted about it: the scope report is computed from the candidate
// (the net change set, every commit reachable from it and not from the base, gitlinks and the
// descent from the base), and a candidate that does not pass is a scope violation with the
// scope report as its evidence, never a Git failure that blocks the Run again and again. The ref
// stays as the Implementer made it, nothing is checked, and the Run never completes.
func TestVerifyACandidateRefThatTheImplementerCreatedIsInspected(t *testing.T) {
	// Every helper runs Git in the worktree of the Implementer.
	git := func(ws string, args ...string) string { return gitrepo.Git(t, ws, args...) }
	secret := func(ws string) {
		writeTree(t, ws, map[string]string{"zzz/secret.env": "TOKEN=hunter2\n"})
		git(ws, "add", "-f", "zzz/secret.env")
		git(ws, "commit", "-q", "-m", "out of scope")
	}
	remove := func(ws string) {
		git(ws, "rm", "-q", "zzz/secret.env")
		git(ws, "commit", "-q", "-m", "remove it again")
	}
	inScope := func(ws string) {
		writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
		git(ws, "add", "alpha/file.txt")
		git(ws, "commit", "-q", "-m", "in scope")
	}
	for _, c := range []struct {
		name string
		// act makes the history in the worktree of the Implementer and creates the ref.
		act func(ws, ref string)
		// detail is what the detail of the recovery names; commits is the number of commits of
		// the report; descends is whether the report says that the head descends from the base.
		detail     string
		commits    int
		descends   bool
		truncated  bool
		netChanges int
	}{
		{"a candidate whose history holds an out-of-scope commit that a later commit reverted", func(ws, ref string) {
			secret(ws)
			remove(ws)
			inScope(ws)
			git(ws, "update-ref", ref, "HEAD")
		}, `"zzz/secret.env"`, 2, true, false, 1},
		{"a merge whose second parent holds the reverted commit", func(ws, ref string) {
			base := git(ws, "rev-parse", "HEAD")
			secret(ws)
			remove(ws)
			side := git(ws, "rev-parse", "HEAD")
			git(ws, "checkout", "-q", "--detach", base)
			inScope(ws)
			git(ws, "merge", "-q", "--no-ff", "-m", "merge", side)
			git(ws, "update-ref", ref, "HEAD")
		}, `"zzz/secret.env"`, 2, true, false, 1},
		{"a candidate that is a root commit, unrelated to the base", func(ws, ref string) {
			git(ws, "update-ref", ref, git(ws, "commit-tree", "-m", "unrelated", "HEAD^{tree}"))
		}, "does not descend from the base commit", 0, false, false, 0},
		{"a candidate whose history is unrelated to the base", func(ws, ref string) {
			root := git(ws, "commit-tree", "-m", "unrelated", "HEAD^{tree}")
			git(ws, "update-ref", ref, git(ws, "commit-tree", "-p", root, "-m", "on the unrelated root", "HEAD^{tree}"))
		}, "does not descend from the base commit", 0, false, false, 0},
		{"a ref that names a tree, not a commit", func(ws, ref string) {
			writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
			git(ws, "update-ref", ref, git(ws, "rev-parse", "HEAD^{tree}"))
		}, "exists and was not made by the snapshot", 0, true, true, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			var run *Run
			var mu sync.Mutex
			var made, madeAt string
			act := func(ws string) {
				s, err := run.State(testCtx(t))
				if err != nil {
					t.Errorf("State: %v", err)
					return
				}
				for _, a := range s.Attempts {
					if a.Role == domain.RoleImplementer && a.PhaseID == phase1 {
						ref := domain.CandidateRef(run.ID(), a.ID)
						c.act(ws, ref)
						mu.Lock()
						made, madeAt = ref, gitrepo.Git(t, ws, "rev-parse", ref)
						mu.Unlock()
					}
				}
			}
			order := newRecorder(t)
			cmds := map[string]config.Command{"unit-tests": shell(order.line("unit-$PWD"))}
			p := driven(t, implementing(t, act, nil, nil, nil), withCommands(nil, []string{"unit-tests"}, cmds))
			run = p.create(planBytes(t, independentPlan(phase1)))
			runDir := p.runDir(run.ID())
			base := headOf(t, p.repo)
			s := execute(t, run)

			a := implementerOf(t, s, phase1)
			recovering := recoveryOf(t, s, runDir, domain.PhaseRecoveryCauseScopeViolation)
			requireNotCompleted(t, s, runDir)
			mu.Lock()
			defer mu.Unlock()
			if made != domain.CandidateRef(run.ID(), a.ID) || madeAt == "" {
				t.Fatalf("the Implementer made the ref %q at %q", made, madeAt)
			}
			rep := readScopeReport(t, runDir, a.ID, 1)
			if !rep.Violation() || rep.HeadDescendsFromBase != c.descends || rep.Truncated != c.truncated ||
				len(rep.Commits) != c.commits || len(rep.Changes) != c.netChanges {
				t.Errorf("the scope report is %+v, want a violation with %d commits, %d net changes, descends %v and truncated %v",
					rep, c.commits, c.netChanges, c.descends, c.truncated)
			}
			if !strings.Contains(recovering.Detail, c.detail) {
				t.Errorf("the detail %q does not hold %q", recovering.Detail, c.detail)
			}
			if got := evidencePaths(recovering.Evidence); !slices.Equal(got, []string{domain.ScopeReportPath(a.ID, 1)}) {
				t.Errorf("the evidence is %v, want the scope report only", got)
			}
			if got := gitrepo.Git(t, p.repo, "rev-parse", made); got != madeAt {
				t.Errorf("the ref the Implementer made moved from %s to %s", madeAt, got)
			}
			if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(base) {
				t.Errorf("the integration ref moved from %s to %s", base, got)
			}
			if rounds := p.worktreeRounds(run, domain.VerifyWorktree(1, phase1)); rounds != nil {
				t.Errorf("verification worktrees %v exist for a candidate that was not accepted", rounds)
			}
			for _, line := range order.lines(t) {
				if !strings.Contains(line, "/integration/") {
					t.Errorf("a check ran for a candidate that is a violation: %s", line)
				}
			}
			if n := countEvents(t, runDir, domain.EventRunSuspended); n != 1 || suspension(t, s).Reason != domain.SuspendReasonNoProgress {
				t.Errorf("%d suspensions, the last %+v, want one no_progress: the Phase waits in Recovering, no Git failure loop", n, suspension(t, s))
			}
		})
	}
}

// The legitimate reuse still passes: a round that Close cut short leaves the candidate that the
// job snapshotted, whose parent is the Implementer's own commit, and the next round, which
// inspects the candidate and the commits behind it instead of the worktree, verifies it in a
// new worktree and queues it. Its report names that commit as its head and lists no violation.
func TestVerifyReuseOfTheCandidateThatACrashLeftStillPasses(t *testing.T) {
	var mu sync.Mutex
	var own string
	act := func(ws string) {
		writeTree(t, ws, map[string]string{"alpha/committed.txt": "committed\n"})
		gitrepo.Git(t, ws, "add", "-A")
		gitrepo.Git(t, ws, "commit", "-q", "-m", "the Implementer's own commit")
		mu.Lock()
		own = gitrepo.Git(t, ws, "rev-parse", "HEAD")
		mu.Unlock()
		writeTree(t, ws, map[string]string{"alpha/uncommitted.txt": "uncommitted\n"})
	}
	fifo, seen := newFifo(t), filepath.Join(t.TempDir(), "seen")
	cmds := map[string]config.Command{"unit-tests": inVerifyWorktrees(fmt.Sprintf(
		"if [ -e '%s' ]; then exit 0; fi; touch '%s'; echo up > '%s'; exec sleep 3600", seen, seen, fifo))}
	p := driven(t, implementing(t, act, nil, nil, nil), withCommands(nil, []string{"unit-tests"}, cmds))
	run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
	id, runDir := run.ID(), p.runDir(run.ID())
	waiting := executeAsync(t, run)
	awaitFifo(t, fifo)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("Execute returned %v", r.err)
	}
	a := implementerOf(t, replayed(t, runDir), phase1)
	ref := domain.CandidateRef(id, a.ID)
	commit := gitrepo.Git(t, p.repo, "rev-parse", ref)

	p.fc.Advance(5 * time.Minute)
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	ph := phaseOf(t, s, phase1)
	if ph.State != domain.PhaseStateAccepted || string(ph.Candidate.Commit) != commit {
		t.Fatalf("the Phase is %s with the candidate %+v, want Accepted with the candidate %s that the crash left", ph.State, ph.Candidate, commit)
	}
	mu.Lock()
	defer mu.Unlock()
	if parent := gitrepo.Git(t, p.repo, "rev-parse", commit+"^"); parent != own {
		t.Fatalf("the candidate's parent is %s, want the Implementer's commit %s", parent, own)
	}
	rep := readScopeReport(t, runDir, a.ID, 2)
	if rep.Violation() || string(rep.Head) != own || !rep.HeadDescendsFromBase || len(rep.Commits) != 0 || len(rep.Changes) != 2 {
		t.Errorf("the report of the reused round is %+v, want a clean report of the two files with the head %s", rep, own)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", ref); got != commit {
		t.Errorf("the candidate ref moved from %s to %s", commit, got)
	}
}

// ---------------------------------------------------------------------------
// The wait for the command lane is not charged (E-F1)
// ---------------------------------------------------------------------------

// A Phase whose Implementer has finished waits in Running, with its Attempt, while another
// Phase's setup holds the command lane: PhaseVerificationStarted is committed when the
// verification can start, so the wait is not charged to the Phase (SPEC §11.2) and does not
// use up its Phase time limit, however long it lasts.
func TestVerifyLaneWaitIsNotChargedToTheVerifyingPhase(t *testing.T) {
	for _, advance := range []bool{false, true} {
		t.Run(fmt.Sprintf("advance=%v", advance), func(t *testing.T) { laneWait(t, advance) })
	}
}

func laneWait(t *testing.T, advance bool) {
	const limit = 29 * time.Minute
	up, release := newFifo(t), newFifo(t)
	// The setup of phase-02's own worktree holds the lane until the test releases it; it passes
	// everywhere else, the verification worktrees included.
	install := shell(fmt.Sprintf(`case "$PWD" in */verify/*) ;; */phase-02/*) echo up > '%s'; read line < '%s';; esac`, up, release))
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), nil, nil, nil)
	p := driven(t, rt, withConcurrency(2),
		withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{"install": install}),
		func(c *config.Config) { c.Execution.PhaseTimeout = limit.String() })
	run := p.create(planBytes(t, independentPlan(phase1, phase2)))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)

	awaitFifo(t, up) // phase-02's setup holds the lane
	a1 := implementerOf(t, stateOf(t, run), phase1)
	if got, err := run.AwaitAttempt(testCtx(t), a1.ID); err != nil || got.State != domain.AttemptStateFinished {
		t.Fatalf("the Attempt of phase-01 is %s (%v), want Finished", got.State, err)
	}
	// The loop settled the Attempt before it answered this request: it is one goroutine.
	if ph := phaseOf(t, stateOf(t, run), phase1); ph.State != domain.PhaseStateRunning {
		t.Fatalf("phase-01 is %s while the lane is busy, want Running with its finished Attempt: nothing runs for its verification", ph.State)
	}
	if advance {
		p.fc.Advance(limit + time.Minute) // the lane stays busy; nothing runs for phase-01
	}
	released := make(chan error, 1)
	go func() { released <- os.WriteFile(release, []byte("go\n"), 0o600) }()
	s := awaitSettled(t, done)
	if err := <-released; err != nil {
		t.Fatal(err)
	}

	if ph := phaseOf(t, s, phase1); ph.State != domain.PhaseStateAccepted {
		t.Errorf("phase-01 is %s (%s), want Accepted: it failed only because it waited for the lane", ph.State, ph.RecoveryCause)
	}
	lines := journalLines(t, runDir)
	scheduled, started := indexOf(lines, "AttemptScheduled phase-02"), indexOf(lines, "PhaseVerificationStarted phase-01")
	if scheduled < 0 || started < 0 || started < scheduled {
		t.Errorf("the events are %v, want PhaseVerificationStarted of phase-01 after the dispatch of phase-02 that held the lane", lines)
	}
	a := implementerOf(t, s, phase1)
	if ev := readEvidence(t, runDir, domain.CandidateCheckDir(a.ID, 1, "unit-tests")); !ev.Passed() {
		t.Errorf("the check of phase-01 is %+v, want a pass", ev)
	}
}

// A Phase that waits in Running with its finished Attempt is also there when the Run is
// suspended: dispatch stops (the setup of the other Phase failed), the Run is blocked with
// missing_environment, and a resumed Run starts the verification and accepts the Phase.
func TestVerifyFinishedPhaseThatWaitsForTheLaneSurvivesASuspension(t *testing.T) {
	up, release := newFifo(t), newFifo(t)
	ok := filepath.Join(t.TempDir(), "ok")
	install := shell(fmt.Sprintf(`case "$PWD" in */verify/*) ;; */phase-02/*) if [ -e '%s' ]; then exit 0; fi; echo up > '%s'; read line < '%s'; exit 9;; esac`, ok, up, release))
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), nil, nil, nil)
	p := driven(t, rt, withConcurrency(2), withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{"install": install}))
	run := p.create(planBytes(t, independentPlan(phase1, phase2)))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)

	awaitFifo(t, up)
	a1 := implementerOf(t, stateOf(t, run), phase1)
	if got, err := run.AwaitAttempt(testCtx(t), a1.ID); err != nil || got.State != domain.AttemptStateFinished {
		t.Fatalf("the Attempt of phase-01 is %s (%v), want Finished", got.State, err)
	}
	released := make(chan error, 1)
	go func() { released <- os.WriteFile(release, []byte("go\n"), 0o600) }()
	s := awaitSettled(t, done)
	if err := <-released; err != nil {
		t.Fatal(err)
	}

	sus := suspension(t, s)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateRunning || s.Run.State != domain.RunStateBlocked ||
		sus.Reason != domain.SuspendReasonMissingEnvironment || !strings.Contains(sus.Detail, "phase-02") {
		t.Fatalf("phase-01 is %s and the Run %s with %+v, want Running with its finished Attempt and a Run blocked for the setup of phase-02", got, s.Run.State, sus)
	}
	if n := countEvents(t, runDir, domain.EventPhaseVerificationStarted); n != 0 {
		t.Errorf("%d PhaseVerificationStarted events while dispatch was stopped, want none", n)
	}

	if err := os.WriteFile(ok, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateAccepted {
		t.Errorf("phase-01 is %s after the resume, want Accepted (the Run is %s: %+v)", got, s.Run.State, s.Run.Suspensions)
	}
}

// ---------------------------------------------------------------------------
// The engine's own artifacts (E-N3)
// ---------------------------------------------------------------------------

// A failure to read the output, the binding or the input of a Finished Implementer Attempt
// through the store (modified, missing) is a storage failure and stops the handle with
// ErrRunFailed: it is no verdict on the Implementer, so no PhaseRecovering with output_invalid
// is committed, and the Phase stays Running with its Attempt.
func TestVerifyArtifactsThatCannotBeReadFailTheHandle(t *testing.T) {
	const id domain.AttemptID = "attempt-eeeeeeeeeeeeee01"
	for _, c := range []struct {
		name   string
		damage func(path string) error
		which  func(id domain.AttemptID) string
	}{
		{"a modified output", func(p string) error { return rewrite(p, "{}\n") }, func(id domain.AttemptID) string { return domain.AttemptOutputPath(id, 1) }},
		{"a modified binding", func(p string) error { return rewrite(p, "{}\n") }, domain.AttemptBindingPath},
		{"a modified input", func(p string) error { return rewrite(p, "{}\n") }, domain.AttemptInputPath},
		{"a missing output", os.Remove, func(id domain.AttemptID) string { return domain.AttemptOutputPath(id, 1) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := planned(t, completing(t))
			run := p.create(planBytes(t, independentPlan(phase1)))
			runDir := p.runDir(run.ID())
			s := execute(t, run) // the planning ends in Executing, where the driver is held
			base := s.Run.IntegrationHead
			worktree := p.worktreeRound(run, domain.PhaseWorktree(1, phase1), 1)

			inData := mustEncodeInput(t, worktree, base)
			input := newFile{Path: domain.AttemptInputPath(id), Data: inData}
			binding := mustEncodeBinding(t, id, worktree, base)
			bindingFile := newFile{Path: domain.AttemptBindingPath(id), Data: binding}
			output := newFile{Path: domain.AttemptOutputPath(id, 1), Data: validOutput(t)}
			mustPropose(t, run, domain.PhaseReady{Revision: 1, PhaseID: phase1})
			mustPropose(t, run, domain.AttemptScheduled{
				AttemptID: id, Role: domain.RoleImplementer, PhaseID: phase1, Revision: 1, BaseCommit: base,
				Binding: refOf(t, bindingFile), Input: refOf(t, input),
			}, bindingFile, input)
			mustPropose(t, run, domain.AttemptStarted{AttemptID: id})
			mustPropose(t, run, domain.AttemptFinished{AttemptID: id, Output: refOf(t, output)}, output)
			events := len(readEvents(t, runDir))

			if err := c.damage(filepath.Join(runDir, filepath.FromSlash(c.which(id)))); err != nil {
				t.Fatal(err)
			}
			if err := run.holdDriverAt(testCtx(t), ""); err != nil { // the driver goes on in Executing
				t.Fatal(err)
			}
			_, err := run.Execute(testCtx(t))

			requireIs(t, err, ErrRunFailed)
			if got := len(readEvents(t, runDir)); got != events {
				t.Errorf("the journal grew from %d to %d events after the failure", events, got)
			}
			if n := countEvents(t, runDir, domain.EventPhaseRecovering); n != 0 {
				t.Errorf("%d PhaseRecovering events: a failure to read the engine's artifacts is no verdict on the output", n)
			}
			if got := phaseOf(t, replayed(t, runDir), phase1).State; got != domain.PhaseStateRunning {
				t.Errorf("the Phase is %s, want Running", got)
			}
		})
	}
}

// mustEncodeInput is the fixed input of the Implementer of phase-01 in the worktree.
func mustEncodeInput(t testing.TB, worktree string, base domain.CommitID) []byte {
	t.Helper()
	data, err := strictjson.EncodeIndent(artifact.ImplementerInput{
		SchemaVersion: artifact.RoleInputSchemaVersion, Revision: 1, Phase: independentPlan(phase1).Phases[0],
		Dependencies: []artifact.DependencyResult{}, Workspace: worktree, BaseCommit: base,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// mustEncodeBinding is the Attempt binding that describes the Implementer Attempt.
func mustEncodeBinding(t testing.TB, id domain.AttemptID, worktree string, base domain.CommitID) []byte {
	t.Helper()
	data, err := strictjson.EncodeIndent(artifact.AttemptBinding{
		SchemaVersion: artifact.AttemptBindingSchemaVersion, AttemptID: id, Role: domain.RoleImplementer,
		PlanRevision: 1, PhaseID: phase1, Workspace: worktree, BaseCommit: base,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// rewrite replaces the content of an artifact file, which the store makes read-only.
func rewrite(path, content string) error {
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o600)
}

// ---------------------------------------------------------------------------
// Unit tests
// ---------------------------------------------------------------------------

// A change that involves a gitlink is listed in Gitlinks of the report and is a violation.
func TestScopeReportListsGitlinks(t *testing.T) {
	cs := workspace.ChangeSet{
		Base: sha("a"), Head: sha("a"), Descends: true,
		Changes: []workspace.Change{
			{Path: "src/a.go", Status: workspace.Modified},
			{Path: "src/mod", Status: workspace.Added, Gitlink: true},
			{Path: "src/old", Status: workspace.Deleted, Gitlink: true},
		},
	}
	rep, unrecorded := scopeReport(cs, reportPhase(), nil, nil, reportIDs{attempt: "attempt-aaaaaaaaaaaaaa01", revision: 1})
	if !slices.Equal(rep.Gitlinks, []string{"src/mod", "src/old"}) || !rep.Violation() || len(unrecorded) != 0 {
		t.Errorf("the report lists the gitlinks %v (violation %v), want src/mod and src/old", rep.Gitlinks, rep.Violation())
	}
	if err := rep.Validate(); err != nil {
		t.Errorf("the report does not validate: %v", err)
	}
	if clean, _ := scopeReport(workspace.ChangeSet{Base: sha("a"), Head: sha("a"), Descends: true}, reportPhase(), nil, nil, reportIDs{attempt: "attempt-aaaaaaaaaaaaaa01", revision: 1}); clean.Gitlinks != nil || clean.Violation() {
		t.Errorf("a change set without a gitlink gives %+v", clean)
	}
}

// commitScopes applies the rules of the net change set to each commit: out of scope, a gitlink,
// and a protected file that existed in the base and that no step allows.
func TestScopeCommitScopesRules(t *testing.T) {
	phase := reportPhase() // the scope src/**, tests/**, docs/*.md; steps on tests/a_test.go, gone_test.go, new_test.go
	protected := parsed(t, "tests/**")
	commits := []workspace.CommitChange{
		{Commit: sha("1"), Changes: []workspace.Change{
			{Path: "other/z.txt", Status: workspace.Added},
			{Path: "other/a.txt", Status: workspace.Added},
			{Path: "src/ok.go", Status: workspace.Added},
		}},
		{Commit: sha("2"), Changes: []workspace.Change{{Path: "src/ok.go", Status: workspace.Modified}}},
		{Commit: sha("3"), Changes: []workspace.Change{
			{Path: "tests/keep_test.go", Status: workspace.Modified},  // protected, existed in the base
			{Path: "tests/fresh_test.go", Status: workspace.Modified}, // protected pattern, but added by the Implementer
			{Path: "tests/a_test.go", Status: workspace.Modified},     // a step names it
			{Path: "tests/new_test.go", Status: workspace.Added},      // an added file is never protected
		}},
		{Commit: sha("4"), Changes: []workspace.Change{{Path: "src/sub", Status: workspace.Added, Gitlink: true}}},
	}
	var asked []string
	existed := func(commit string, c workspace.Change) (bool, error) {
		asked = append(asked, commit[:1]+":"+c.Path)
		return c.Path == "tests/keep_test.go", nil
	}
	scopes, unrecorded, capped, err := commitScopes(commits, phase, protected, existed)
	if err != nil || len(unrecorded) != 0 || capped {
		t.Fatalf("commitScopes: %v, unrecorded %v, capped %v", err, unrecorded, capped)
	}
	want := []artifact.CommitScope{
		{Commit: domain.CommitID(sha("1")), OutOfScope: []string{"other/a.txt", "other/z.txt"}},
		{Commit: domain.CommitID(sha("3")), Protected: []string{"tests/keep_test.go"}},
		{Commit: domain.CommitID(sha("4")), Gitlinks: []string{"src/sub"}},
	}
	if len(scopes) != len(want) {
		t.Fatalf("commitScopes = %+v, want %+v", scopes, want)
	}
	for i := range want {
		if scopes[i].Commit != want[i].Commit || !slices.Equal(scopes[i].OutOfScope, want[i].OutOfScope) ||
			!slices.Equal(scopes[i].Protected, want[i].Protected) || !slices.Equal(scopes[i].Gitlinks, want[i].Gitlinks) {
			t.Errorf("entry %d = %+v, want %+v", i, scopes[i], want[i])
		}
	}
	// The base is asked only about a path that could be protected: it matches a protected
	// pattern, was modified, type-changed or deleted, and no step names it.
	if !slices.Equal(asked, []string{"3:tests/keep_test.go", "3:tests/fresh_test.go"}) {
		t.Errorf("existed was asked about %v", asked)
	}
	rep := artifact.ScopeReport{
		SchemaVersion: artifact.ScopeReportSchemaVersion, AttemptID: "attempt-aaaaaaaaaaaaaa01", Revision: 1, PhaseID: "phase-01",
		Base: domain.CommitID(sha("a")), Head: domain.CommitID(sha("b")), HeadDescendsFromBase: true,
		Changes: []artifact.FileChange{}, OutOfScope: []string{}, Protected: []string{}, Unreported: []string{}, ReportedUnchanged: []string{},
		Commits: scopes,
	}
	if err := rep.Validate(); err != nil || !rep.Violation() {
		t.Errorf("a report with the entries: validate %v, violation %v", err, rep.Violation())
	}

	// A path that no report can record is returned, and an error of the lookup is returned.
	weird := []workspace.CommitChange{{Commit: sha("5"), Changes: []workspace.Change{
		{Path: "src/we\\ird.go", Status: workspace.Added}, {Path: "src/we\\ird.go", Status: workspace.Modified}, {Path: "src/\xff.go", Status: workspace.Added},
	}}}
	if scopes, lost, _, err := commitScopes(weird, phase, protected, existed); err != nil || len(scopes) != 0 || !slices.Equal(lost, []string{"src/we\\ird.go", "src/\xff.go"}) {
		t.Errorf("commitScopes of paths that cannot be recorded = %+v, %q, %v, want them returned once, sorted", scopes, lost, err)
	}
	boom := errors.New("git failed")
	if _, _, _, err := commitScopes(commits[2:3], phase, protected, func(string, workspace.Change) (bool, error) { return false, boom }); !errors.Is(err, boom) {
		t.Errorf("commitScopes returned %v, want the error of the lookup", err)
	}
}

// The entries of a commit stop at the bound of the paths that a report holds together.
func TestScopeCommitScopesStopAtTheBound(t *testing.T) {
	var changes []workspace.Change
	for i := range artifact.MaxScopeReportChanges {
		changes = append(changes, workspace.Change{Path: fmt.Sprintf("other/f%06d.txt", i), Status: workspace.Added})
	}
	commits := []workspace.CommitChange{
		{Commit: sha("1"), Changes: changes},
		{Commit: sha("2"), Changes: []workspace.Change{{Path: "other/one-more.txt", Status: workspace.Added}}},
	}
	scopes, _, capped, err := commitScopes(commits, reportPhase(), nil, nil)
	if err != nil || !capped || len(scopes) != 1 || scopes[0].Commit != domain.CommitID(sha("1")) {
		t.Errorf("commitScopes: %d entries, capped %v, %v, want the first commit and the bound reached", len(scopes), capped, err)
	}
}

// The detail names the gitlinks and the commits, and at most maxNamedCommits of them.
func TestScopeDetailNamesGitlinksAndCommits(t *testing.T) {
	rep := artifact.ScopeReport{HeadDescendsFromBase: true, Gitlinks: []string{"src/mod"}}
	for i := range maxNamedCommits + 2 {
		rep.Commits = append(rep.Commits, artifact.CommitScope{Commit: domain.CommitID(sha(strconv.Itoa(i))), OutOfScope: []string{fmt.Sprintf("out/f%d.txt", i)}})
	}
	rep.Commits[0].Protected = []string{"tests/p.go"}
	detail := scopeDetail(rep, nil, "the range holds too many commits")
	for _, text := range []string{
		`a submodule or a repository inside the worktree (1): "src/mod"`, "commits that violated the scope on their own", "(7)",
		sha("0")[:12], `outside the change scope: "out/f0.txt"`, `protected without a step: "tests/p.go"`, "and 2 more commits", "the range holds too many commits",
	} {
		if !strings.Contains(detail, text) {
			t.Errorf("the detail does not hold %q:\n%s", text, detail)
		}
	}
	if named := strings.Count(detail, "outside the change scope: "); named > maxNamedCommits {
		t.Errorf("the detail names %d commits, want at most %d:\n%s", named, maxNamedCommits, detail)
	}
	// The explanation of a truncated report that holds no note and no unrecorded path stays.
	if got := scopeDetail(artifact.ScopeReport{HeadDescendsFromBase: true, Truncated: true}, nil); !strings.Contains(got, "too large for a scope report") {
		t.Errorf("the detail of a truncated report is %q", got)
	}
}

// A report that is too large is cut by commits when no change is left, and the cut report
// validates: its gitlinks stay a subset of the recorded changes.
func TestScopeEncodeCutsCommitsAndGitlinks(t *testing.T) {
	rep := artifact.ScopeReport{
		SchemaVersion: artifact.ScopeReportSchemaVersion, AttemptID: "attempt-aaaaaaaaaaaaaa01", Revision: 1, PhaseID: "phase-01",
		Base: domain.CommitID(sha("a")), Head: domain.CommitID(sha("b")), HeadDescendsFromBase: true,
		Changes: []artifact.FileChange{}, OutOfScope: []string{}, Protected: []string{}, Unreported: []string{}, ReportedUnchanged: []string{},
	}
	for i := range 40 {
		path := fmt.Sprintf("mod/m%02d", i)
		rep.Changes = append(rep.Changes, artifact.FileChange{Path: path, Status: artifact.ChangeAdded})
		rep.Gitlinks = append(rep.Gitlinks, path)
		rep.Unreported = append(rep.Unreported, path)
	}
	whole, data, err := encodeScopeReport(rep, 1<<30)
	if err != nil || whole.Truncated {
		t.Fatalf("encodeScopeReport: %v, truncated %v", err, whole.Truncated)
	}
	cut, cutData, err := encodeScopeReport(rep, len(data)/2)
	if err != nil || !cut.Truncated || len(cut.Gitlinks) == 0 || len(cut.Gitlinks) >= 40 || len(cutData) > len(data)/2 {
		t.Fatalf("the cut report has %d gitlinks, truncated %v, %d bytes against %d (%v)", len(cut.Gitlinks), cut.Truncated, len(cutData), len(data)/2, err)
	}
	if err := cut.Validate(); err != nil {
		t.Errorf("the cut report does not validate: %v", err)
	}

	// With no change at all, the commits are halved.
	rep = artifact.ScopeReport{
		SchemaVersion: artifact.ScopeReportSchemaVersion, AttemptID: "attempt-aaaaaaaaaaaaaa01", Revision: 1, PhaseID: "phase-01",
		Base: domain.CommitID(sha("a")), Head: domain.CommitID(sha("b")), HeadDescendsFromBase: true,
		Changes: []artifact.FileChange{}, OutOfScope: []string{}, Protected: []string{}, Unreported: []string{}, ReportedUnchanged: []string{},
	}
	for i := range 100 {
		rep.Commits = append(rep.Commits, artifact.CommitScope{Commit: domain.CommitID(fmt.Sprintf("%040x", i+1)), OutOfScope: []string{fmt.Sprintf("out/f%03d.txt", i)}})
	}
	_, data, err = encodeScopeReport(rep, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	cut, cutData, err = encodeScopeReport(rep, len(data)/2)
	if err != nil || !cut.Truncated || len(cut.Commits) == 0 || len(cut.Commits) >= 100 || len(cutData) > len(data)/2 || !cut.Violation() {
		t.Fatalf("the cut report has %d commits, truncated %v, %d bytes against %d (%v)", len(cut.Commits), cut.Truncated, len(cutData), len(data)/2, err)
	}
	if _, _, err := encodeScopeReport(rep, 10); err == nil {
		t.Error("a limit that no report meets was accepted")
	}
}

// The gate also requires the setup of the verification worktree: one passed record for each
// setup command, in order, bound to the candidate's commit, Plan Revision and Phase.
func TestGateCandidateRequiresTheSetupOfTheVerificationWorktree(t *testing.T) {
	want := candidateTarget{commit: domain.CommitID(sha("c")), tree: domain.TreeID(sha("d")), revision: 1, phase: "phase-01", attempt: "attempt-aaaaaaaaaaaaaa01"}
	exit := func(code int) *int { return &code }
	setupTarget := artifact.CheckTarget{Commit: want.commit, Revision: 1, PhaseID: "phase-01"}
	setupEv := func(name string, mod func(*artifact.CheckEvidence)) artifact.CheckEvidence {
		e := artifact.CheckEvidence{Kind: artifact.CheckKindSetup, Command: name, Outcome: artifact.CheckOutcomeExited, ExitCode: exit(0), Target: setupTarget}
		if mod != nil {
			mod(&e)
		}
		return e
	}
	check := artifact.CheckEvidence{Kind: artifact.CheckKindCandidate, Command: "unit-tests", Outcome: artifact.CheckOutcomeExited, ExitCode: exit(0), Target: want.checkTarget()}
	names, checks := []string{"install", "tools"}, []artifact.CheckEvidence{check}
	good := []artifact.CheckEvidence{setupEv("install", nil), setupEv("tools", nil)}
	if err := gateCandidate(names, good, []string{"unit-tests"}, checks, want); err != nil {
		t.Fatalf("the gate refuses good evidence: %v", err)
	}
	for _, c := range []struct {
		name    string
		setup   []artifact.CheckEvidence
		mention string
	}{
		{"a setup command that failed", []artifact.CheckEvidence{setupEv("install", func(e *artifact.CheckEvidence) { e.ExitCode = exit(1) }), setupEv("tools", nil)}, `setup command "install" did not pass`},
		{"a setup command that was cut", []artifact.CheckEvidence{setupEv("install", nil), setupEv("tools", func(e *artifact.CheckEvidence) { e.Outcome, e.ExitCode = artifact.CheckOutcomeCut, nil })}, "(cut)"},
		{"missing setup evidence", []artifact.CheckEvidence{setupEv("install", nil)}, `setup command "tools" has no evidence`},
		{"no setup evidence", nil, "0 evidence records for 2 setup commands"},
		{"extra setup evidence", []artifact.CheckEvidence{setupEv("install", nil), setupEv("tools", nil), setupEv("more", nil)}, `"more" is not for a setup command`},
		{"setup evidence in another order", []artifact.CheckEvidence{setupEv("tools", nil), setupEv("install", nil)}, `is for "tools", want "install"`},
		{"evidence of another kind", []artifact.CheckEvidence{setupEv("install", func(e *artifact.CheckEvidence) { e.Kind = artifact.CheckKindBaseline }), setupEv("tools", nil)}, "of kind baseline"},
		{"setup evidence for another commit", []artifact.CheckEvidence{setupEv("install", func(e *artifact.CheckEvidence) { e.Target.Commit = domain.CommitID(sha("e")) }), setupEv("tools", nil)}, "not this candidate"},
		{"setup evidence for another Phase", []artifact.CheckEvidence{setupEv("install", func(e *artifact.CheckEvidence) { e.Target.PhaseID = "phase-02" }), setupEv("tools", nil)}, "not this candidate"},
		{"setup evidence that names an Attempt", []artifact.CheckEvidence{setupEv("install", func(e *artifact.CheckEvidence) { e.Target.AttemptID = want.attempt }), setupEv("tools", nil)}, "not this candidate"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := gateCandidate(names, c.setup, []string{"unit-tests"}, checks, want)
			if err == nil || !strings.Contains(err.Error(), c.mention) {
				t.Errorf("the gate returned %v, want an error that mentions %q", err, c.mention)
			}
		})
	}
}

// The directory of the setup of a round takes its run number, like the scope report and the
// directory of the checks.
func TestVerifyRoundIsTakenByTheSetupOfAnEarlierRound(t *testing.T) {
	const attempt domain.AttemptID = "attempt-aaaaaaaaaaaaaa01"
	l := bareLoop(t)
	setup := func(run int) string { return domain.CandidateSetupDir(attempt, run, "install") }
	check := func(run int) string { return domain.CandidateCheckDir(attempt, run, "unit-tests") }
	taken := func(run int) (bool, error) { return l.verifyRunTaken(attempt, run) }
	_, logs, err := l.createRoundLogs([]func(int) string{setup, check}, taken)
	if err != nil {
		t.Fatal(err)
	}
	for _, lg := range logs {
		lg.close()
	}
	if used, err := l.verifyRunTaken(attempt, 1); err != nil || !used {
		t.Errorf("verifyRunTaken(1) = %v, %v, want taken by the logs of the setup", used, err)
	}
	// A round whose only logs are those of the setup takes the number as well.
	only := func(run int) string { return domain.CandidateSetupDir(attempt, run, "install") }
	_, logs, err = l.createRoundLogs([]func(int) string{only}, func(run int) (bool, error) { return l.verifyRunTaken(attempt, run) })
	if err != nil || len(logs) != 1 || logs[0].dir != only(2) {
		t.Fatalf("the next round of the setup: %v, %+v, want number 2", err, logs)
	}
	logs[0].close()
	if used, err := l.verifyRunTaken(attempt, 2); err != nil || !used {
		t.Errorf("verifyRunTaken(2) = %v, %v, want taken", used, err)
	}
	if used, err := l.verifyRunTaken(attempt, 3); err != nil || used {
		t.Errorf("verifyRunTaken(3) = %v, %v, want free", used, err)
	}
}
