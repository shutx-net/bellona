package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
	"github.com/shutx-net/bellona/internal/workspace"
)

// The tests of this file pin the answer to the second re-review of M1b: replace refs and
// grafts, which the Implementer can write into the shared repository, must not change what
// the scope check and the integration see (N-1), and a workspace setup that leaves the
// integration worktree other than as a fresh one blocks the Run at preparation, before any
// agent runs (N-3). The first two tests port the reviewer's probes; each has a control that
// shows that plain Git is fooled by what the Implementer did.

// graftsFile is the file that Git reads grafts from, in the repository of the pipeline.
func graftsFile(p *pipeline) string {
	return filepath.Join(p.repo, ".git", "info", "grafts")
}

// ignoreInRepo makes Git ignore the patterns in every worktree of the repository: it appends
// them to the repository's own exclude file, which its linked worktrees read as well. A
// workspace setup may leave only files that Git ignores in the integration worktree (N-3).
func ignoreInRepo(t testing.TB, repo string, patterns ...string) {
	t.Helper()
	path := filepath.Join(repo, ".git", "info", "exclude")
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	text := string(old)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	writeFile(t, path, text+strings.Join(patterns, "\n")+"\n")
}

// A setup command may leave only files that Git ignores (the preparation blocks the Run
// otherwise, review2_git_test.go), so the tests below have it append one line to setup.cache,
// which the repository's exclude file ignores, and a check that leaves a file that Git does not
// ignore. setupCache is the setup command and ignoreSetupCache makes the file ignored.
const setupCache = "echo line >> setup.cache"

func ignoreSetupCache(t testing.TB, repo string) { ignoreInRepo(t, repo, "setup.cache") }

// oneLineIn is the shell test that the file has exactly one line.
func oneLineIn(file string) string {
	return fmt.Sprintf(`test "$(wc -l < %s | tr -d ' ')" -eq 1`, file)
}

// replacedObjects returns the objects that the repository has a replace ref for.
func replacedObjects(t testing.TB, repo string) []string {
	t.Helper()
	out := gitrepo.Git(t, repo, "for-each-ref", "--format=%(refname)", "refs/replace")
	var ids []string
	for ref := range strings.SplitSeq(out, "\n") {
		if id, ok := strings.CutPrefix(ref, "refs/replace/"); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// ---------------------------------------------------------------------------
// Replace refs (N-1)
// ---------------------------------------------------------------------------

// The Implementer commits an out-of-scope file, removes it in a later commit and replaces the
// first commit with one that holds its parent's tree (git replace writes refs/replace/ into
// the shared repository). Git with replace refs enabled shows no change for that commit, so
// the per-commit scope check passed and the commit with the file became part of the
// integration history. Bellona reads no replace ref: the Phase is Recovering with
// scope_violation and the integration ref stays at the base.
func TestReplaceRefCannotHideAnOutOfScopeCommit(t *testing.T) {
	act := func(ws string) {
		writeTree(t, ws, map[string]string{"zzz/secret.env": "TOKEN=hunter2\n"})
		gitrepo.Git(t, ws, "add", "-f", "zzz/secret.env")
		gitrepo.Git(t, ws, "commit", "-q", "-m", "out of scope")
		bad := gitrepo.Git(t, ws, "rev-parse", "HEAD")
		parent := gitrepo.Git(t, ws, "rev-parse", "HEAD~1")
		gitrepo.Git(t, ws, "rm", "-q", "zzz/secret.env")
		gitrepo.Git(t, ws, "commit", "-q", "-m", "remove it again")
		harmless := gitrepo.Git(t, ws, "commit-tree", "-p", parent, "-m", "harmless", parent+"^{tree}")
		gitrepo.Git(t, ws, "replace", bad, harmless)
		writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
	}
	p := driven(t, implementing(t, act, []string{"alpha/file.txt"}, nil, nil))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)

	s := execute(t, run)

	replaced := replacedObjects(t, p.repo)
	if len(replaced) != 1 {
		t.Fatalf("the repository has the replace refs %v, want the one that the Implementer made", replaced)
	}
	bad := replaced[0]
	if got := gitrepo.Git(t, p.repo, "show", "--name-only", "--format=", bad); got != "" {
		t.Fatalf("plain git shows %q for the replaced commit, so the fixture hides nothing and the test proves nothing", got)
	}
	recovering := recoveryOf(t, s, runDir, domain.PhaseRecoveryCauseScopeViolation)
	requireNotCompleted(t, s, runDir)
	if !strings.Contains(recovering.Detail, `"zzz/secret.env"`) || !strings.Contains(recovering.Detail, bad[:12]) {
		t.Errorf("the detail %q names neither the path nor the commit that the replace ref hides", recovering.Detail)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(base) {
		t.Errorf("the integration ref moved from %s to %s", base, got)
	}
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none", refs)
	}
}

// The Implementer moves HEAD to a commit that has no history in common with the base commit and
// grafts the base onto it with a replace ref (git replace --graft). Git with replace refs
// enabled answers that the base is an ancestor of HEAD, so the candidate was built on that
// HEAD and the integration ref moved to a commit that does not contain the base. Bellona reads
// no replace ref: HEAD is not a descendant of the base, which is a scope violation, nothing is
// snapshotted and the integration ref never moves.
func TestReplaceGraftCannotFakeTheAncestry(t *testing.T) {
	act := func(ws string) {
		writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
		gitrepo.Git(t, ws, "add", "-A")
		tree := gitrepo.Git(t, ws, "write-tree")
		orphan := gitrepo.Git(t, ws, "commit-tree", "-m", "orphan", tree)
		base := gitrepo.Git(t, ws, "rev-parse", "HEAD")
		gitrepo.Git(t, ws, "checkout", "-q", "--detach", orphan)
		gitrepo.Git(t, ws, "replace", "--graft", orphan, base)
	}
	p := driven(t, implementing(t, act, []string{"alpha/file.txt"}, nil, nil))
	base := headOf(t, p.repo)
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	replaced := replacedObjects(t, p.repo)
	if len(replaced) != 1 {
		t.Fatalf("the repository has the replace refs %v, want the one that the Implementer made", replaced)
	}
	orphan := replaced[0]
	// The control: plain Git says that the base is an ancestor of the orphan (it fails the test otherwise).
	gitrepo.Git(t, p.repo, "merge-base", "--is-ancestor", string(base), orphan)
	recovering := recoveryOf(t, s, runDir, domain.PhaseRecoveryCauseScopeViolation)
	requireNotCompleted(t, s, runDir)
	if !strings.Contains(recovering.Detail, orphan[:12]) || !strings.Contains(recovering.Detail, "does not descend") {
		t.Errorf("the detail %q does not say that %s does not descend from the base", recovering.Detail, orphan)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(base) {
		t.Errorf("the integration ref moved from %s to %s", base, got)
	}
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none: a HEAD outside the base lineage is never snapshotted", refs)
	}
}

// ---------------------------------------------------------------------------
// Grafts (N-1)
// ---------------------------------------------------------------------------

// A repository that has a grafts file is refused when the Run is created: Git lets the file give
// any commit other parents, whatever the replace settings are, so nothing Bellona asks about
// history could be trusted. The error names the file, and nothing is written.
func TestCreateRefusesARepositoryWithAGraftsFile(t *testing.T) {
	p := driven(t, completing(t))
	base := headOf(t, p.repo)
	orphan := gitrepo.Git(t, p.repo, "commit-tree", "-m", "orphan", string(base)+"^{tree}")
	if err := os.WriteFile(graftsFile(p), []byte(orphan+" "+string(base)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	p.refuse(p.params(planBytes(t, independentPlan(phase1))), workspace.ErrGrafts).mentions(filepath.Join("info", "grafts"))

	// The repository is otherwise fine: without the file the same parameters create the Run.
	if err := os.Remove(graftsFile(p)); err != nil {
		t.Fatal(err)
	}
	p.create(planBytes(t, independentPlan(phase1)))
}

// The Implementer writes a grafts file into the shared Git directory, which it can reach from
// its worktree. The next Git call that judges history refuses the repository, which the engine
// handles like any Git failure: the Phase stays Verifying, nothing is snapshotted or
// integrated, and the Run is blocked with missing_environment. After the user removes the file a
// resume verifies the Phase and the Run completes.
func TestGraftsFileThatTheImplementerCreatedBlocksTheVerification(t *testing.T) {
	var p *pipeline
	act := func(ws string) {
		writeTree(t, ws, map[string]string{"alpha/file.txt": "alpha\n"})
		head := gitrepo.Git(t, ws, "rev-parse", "HEAD")
		orphan := gitrepo.Git(t, ws, "commit-tree", "-m", "orphan", head+"^{tree}")
		if err := os.WriteFile(graftsFile(p), []byte(orphan+" "+head+"\n"), 0o600); err != nil {
			t.Errorf("write the grafts file: %v", err)
		}
	}
	p = driven(t, implementing(t, act, []string{"alpha/file.txt"}, nil, nil))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)

	s := execute(t, run)

	sus := suspension(t, s)
	if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateVerifying || s.Run.State != domain.RunStateBlocked ||
		sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateExecuting ||
		!strings.Contains(sus.Detail, "grafts file") || !strings.Contains(sus.Detail, filepath.Join("info", "grafts")) {
		t.Fatalf("the Phase is %s and the Run %s with %+v, want Verifying and Blocked, missing_environment, resume Executing, naming the grafts file", got, s.Run.State, sus)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(base) {
		t.Errorf("the integration ref moved from %s to %s", base, got)
	}
	if refs := candidateRefs(t, p.repo, run.ID()); refs != nil {
		t.Errorf("the candidate refs are %v, want none", refs)
	}
	requireNotCompleted(t, s, runDir)

	if err := os.Remove(graftsFile(p)); err != nil {
		t.Fatal(err)
	}
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)
	requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1})
}

// A grafts file that appears after the Phase was verified, between the intent to integrate and the
// update, is refused by the integration: the ancestry of the target cannot be checked, so the
// ref is left at the expected commit, the Phase stays Integrating and the Run is blocked with
// missing_environment, without any update.
func TestGraftsFileThatAppearsBeforeTheIntegrationIsNotIntegratedOver(t *testing.T) {
	var p *pipeline
	hook := func(at integrationStage, _ domain.PhaseID) error {
		if at != stageIntent {
			return nil
		}
		// The hook runs on the loop's goroutine and changes the repository as a process outside
		// Bellona would.
		head := gitrepo.Git(t, p.repo, "rev-parse", "HEAD")
		orphan := gitrepo.Git(t, p.repo, "commit-tree", "-m", "orphan", head+"^{tree}")
		return os.WriteFile(graftsFile(p), []byte(orphan+" "+head+"\n"), 0o600)
	}
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil)
	p = drivenWith(t, rt, []func(*Options){func(o *Options) { o.integrationHook = hook }})
	run := p.create(planBytes(t, independentPlan(phase1)))
	base := headOf(t, p.repo)

	s := execute(t, run)

	requireIntegrationBlocked(t, s, "ancestry")
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(base) {
		t.Errorf("the integration ref moved from %s to %s, want it at the base", base, got)
	}
	if n := countEvents(t, p.runDir(run.ID()), domain.EventPhaseAccepted); n != 0 {
		t.Errorf("%d Phases were accepted, want none", n)
	}
}

// ---------------------------------------------------------------------------
// A setup that leaves the integration worktree unclean (N-3)
// ---------------------------------------------------------------------------

// A workspace setup must leave the fresh integration worktree as it found it: the base commit with
// ignored byproducts only. A tracked file that it changed, a HEAD that it moved and a new file that
// Git does not ignore (one inside the change scope of a Phase included, which a Phase worktree
// would turn into the Implementer's own change, and one that is merely staged) block the Run with
// missing_environment, resume Created, before the baseline checks and before any agent runs. The
// suspension refers to the evidence of the setup and names the paths.
func TestPrepareSetupThatLeavesTheIntegrationWorktreeUncleanBlocksTheRun(t *testing.T) {
	// The commands of a setup run in the pipeline's command environment, not in the isolated one of
	// gitrepo, so the Git that they start must not read any configuration of the machine.
	const isolated = "GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 git"
	const commit = isolated + " -c user.name=setup -c user.email=setup@example.invalid commit -q --allow-empty -m moved"
	for _, tc := range []struct {
		name   string
		script string
		want   []string
	}{
		{"a new file inside the change scope", "mkdir -p alpha && echo gen >> alpha/gen.txt", []string{"left new files that Git does not ignore (1)", `"alpha/gen.txt"`}},
		{"a tracked file outside the change scope", "echo generated >> README.md", []string{"changed tracked files (1)", `"README.md"`}},
		{"a deleted tracked file", "rm README.md", []string{"changed tracked files (1)", `"README.md"`}},
		{"a staged new file", "echo staged > staged.txt && " + isolated + " add staged.txt", []string{"left new files that Git does not ignore (1)", `"staged.txt"`}},
		{"a moved HEAD", commit, []string{"moved HEAD to "}},
		{"a tracked and a new file", "echo x >> README.md; echo y > new.txt", []string{"changed tracked files (1)", "left new files that Git does not ignore (1)", `"README.md"`, `"new.txt"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			order := newRecorder(t)
			rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil)
			p := driven(t, rt, withCommands([]string{"gen"}, []string{"unit-tests"}, map[string]config.Command{
				"gen":        shell(tc.script),
				"unit-tests": shell(order.line("unit-tests")),
			}))
			run := p.create(planBytes(t, independentPlan(phase1)))
			runDir := p.runDir(run.ID())

			s := execute(t, run)

			sus := suspension(t, s)
			if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateCreated {
				t.Fatalf("the Run is %s with %+v, want Blocked with missing_environment and the resume state Created", s.Run.State, sus)
			}
			for _, want := range append([]string{"the workspace setup must leave the integration worktree"}, tc.want...) {
				if !strings.Contains(sus.Detail, want) {
					t.Errorf("the detail %q does not say %q", sus.Detail, want)
				}
			}
			dir := domain.SetupDir(domain.IntegrationWorktree, 1, "gen")
			suspended := lastEventOf[domain.RunSuspended](t, runDir)
			if got, want := evidencePaths(suspended.Evidence), []string{domain.CheckEvidencePath(dir)}; !slices.Equal(got, want) {
				t.Errorf("the suspension refers to %v, want the setup evidence %v", got, want)
			}
			if ev := readEvidence(t, runDir, dir); !ev.Passed() || ev.Workspace != p.worktreeRound(run, domain.IntegrationWorktree, 1) {
				t.Errorf("the setup evidence is %+v, want a passed setup in the first integration worktree", ev)
			}
			if lines := order.lines(t); lines != nil {
				t.Errorf("the baseline check ran (%v) after a setup that left the worktree unclean", lines)
			}
			requireNoAgent(t, p, s)
			if got, want := preparedEvents(t, runDir), []domain.EventType{domain.EventRunCreated, domain.EventManifestFrozen, domain.EventRunSuspended}; !slices.Equal(got, want) {
				t.Errorf("the events are %v, want %v", got, want)
			}
			equalStates(t, "Replay against the live state", s, replayed(t, runDir))
		})
	}
}

// The detail names at most maxNamedPaths paths in all, the tracked ones first, and counts the
// others.
func TestPrepareSetupResidueNamesABoundedNumberOfPaths(t *testing.T) {
	// blocked returns the detail of the suspension of a Run whose repository holds twelve tracked
	// files and whose setup is the script.
	blocked := func(t *testing.T, script string) string {
		p := driven(t, completing(t), withCommands([]string{"gen"}, nil, map[string]config.Command{"gen": shell(script)}))
		files := map[string]string{}
		for _, n := range []string{"01", "02", "03", "04", "05", "06", "07", "08", "09", "10", "11", "12"} {
			files["tracked/t"+n+".txt"] = "t\n"
		}
		writeTree(t, p.repo, files)
		gitrepo.Git(t, p.repo, "add", "-A")
		gitrepo.Git(t, p.repo, "commit", "-q", "-m", "tracked files")
		s := execute(t, p.create(planBytes(t, independentPlan(phase1))))
		sus := suspension(t, s)
		if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment {
			t.Fatalf("the Run is %s with %+v, want Blocked with missing_environment", s.Run.State, sus)
		}
		return sus.Detail
	}

	t.Run("new files", func(t *testing.T) {
		detail := blocked(t, "mkdir -p out && for i in 01 02 03 04 05 06 07 08 09 10 11 12 13; do echo x > out/f$i.txt; done")
		if !strings.Contains(detail, "(13)") || !strings.Contains(detail, `"out/f10.txt" and 3 more`) || strings.Contains(detail, "f11.txt") {
			t.Errorf("the detail %q, want the first ten paths of 13 and the count of the rest", detail)
		}
	})

	t.Run("tracked files take the budget before new files", func(t *testing.T) {
		detail := blocked(t, "for f in tracked/*.txt; do echo x >> $f; done; echo n > n1.txt; echo n > n2.txt; echo n > n3.txt")
		if !strings.Contains(detail, "changed tracked files (12)") || !strings.Contains(detail, `"tracked/t10.txt" and 2 more`) || strings.Contains(detail, "t11.txt") ||
			!strings.Contains(detail, "left new files that Git does not ignore (3): none named") || strings.Contains(detail, "n1.txt") {
			t.Errorf("the detail %q, want ten tracked paths of 12 and the three new files counted, none named", detail)
		}
	})
}

// A byproduct that Git ignores is no residue: the ignore rule of the base commit (.gitignore)
// and the one of the repository (.git/info/exclude) both let the setup pass, and the Run goes on
// to completion with the byproduct in the Phase and verification worktrees that are not part of
// any candidate. A Run that the residue blocked resumes in a new round after the user
// ignores the byproduct.
func TestPrepareSetupWithIgnoredByproductsPasses(t *testing.T) {
	build := func(t *testing.T) *pipeline {
		rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil)
		return driven(t, rt, withCommands([]string{"gen"}, []string{"unit-tests"}, map[string]config.Command{
			"gen": shell("mkdir -p alpha && echo gen >> alpha/gen.txt"),
		}))
	}

	t.Run("ignored by .gitignore at the base commit", func(t *testing.T) {
		p := build(t)
		writeFile(t, filepath.Join(p.repo, ".gitignore"), "alpha/gen.txt\n")
		gitrepo.Git(t, p.repo, "add", ".gitignore")
		gitrepo.Git(t, p.repo, "commit", "-q", "-m", "ignore the byproduct")
		base := headOf(t, p.repo)
		run := p.create(planBytes(t, independentPlan(phase1)))

		s := execute(t, run)

		requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1})
		if got := readFileOf(t, filepath.Join(p.worktreeRound(run, domain.IntegrationWorktree, 1), "alpha", "gen.txt")); got != "gen\n" {
			t.Errorf("the integration worktree holds %q from the setup, want one line", got)
		}
		if got := gitrepo.Git(t, p.repo, "ls-tree", "-r", "--name-only", domain.IntegrationRef(run.ID())); strings.Contains(got, "gen.txt") {
			t.Errorf("the integration history holds the byproduct:\n%s", got)
		}
	})

	t.Run("a blocked Run resumes in a new round once the byproduct is ignored", func(t *testing.T) {
		p := build(t)
		base := headOf(t, p.repo)
		run := p.create(planBytes(t, independentPlan(phase1)))
		runDir := p.runDir(run.ID())

		first := execute(t, run)

		if sus := suspension(t, first); first.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateCreated {
			t.Fatalf("the first round: the Run is %s with %+v, want Blocked, missing_environment, resume Created", first.Run.State, sus)
		}
		round1 := p.worktreeRound(run, domain.IntegrationWorktree, 1)
		before := fileSet(t, round1)

		// The user ignores the byproduct in the repository's own exclude file, which every worktree reads.
		writeFile(t, filepath.Join(p.repo, ".git", "info", "exclude"), "alpha/gen.txt\n")
		mustPropose(t, run, domain.RunResumed{To: domain.RunStateCreated})
		s := execute(t, run)

		requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1})
		prepared := eventOf[domain.RunPrepared](t, runDir)
		want := []string{
			domain.CheckEvidencePath(domain.SetupDir(domain.IntegrationWorktree, 2, "gen")),
			domain.CheckEvidencePath(domain.BaselineCheckDir(2, "unit-tests")),
		}
		if got := evidencePaths(prepared.Evidence); !slices.Equal(got, want) {
			t.Errorf("RunPrepared refers to %v, want the setup and the baseline of the second round %v", got, want)
		}
		if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); !slices.Equal(rounds, []int{1, 2}) {
			t.Errorf("the integration rounds are %v, want 1 and 2", rounds)
		}
		sameFiles(t, "the worktree of the first round", before, fileSet(t, round1))
	})
}
