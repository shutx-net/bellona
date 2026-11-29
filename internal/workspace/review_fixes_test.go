package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// The tests of this file pin the behaviour that the reviews of M1b asked for:
// worktrees that are full checkouts whatever the user's sparse checkout,
// submodule changes that nothing hides, gitlinks that are flagged, and the
// read-only operations that the engine uses to check a range of commits, a
// worktree and what is preserved of its work.

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

const allowFile = "protocol.file.allow=always"

// withSubmodule returns a repository whose HEAD has the submodule vendor/lib,
// the submodule's repository, and the commit of the repository's HEAD. The
// submodule is not populated in a worktree that Bellona creates.
func withSubmodule(t *testing.T, ignore string) (repo, sub, base string) {
	t.Helper()
	sub = gitrepo.New(t)
	repo = gitrepo.New(t)
	gitrepo.Git(t, repo, "-c", allowFile, "submodule", "add", "-q", sub, "vendor/lib")
	if ignore == "gitmodules" {
		gitrepo.Git(t, repo, "config", "-f", ".gitmodules", "submodule.vendor/lib.ignore", "all")
	}
	gitrepo.Git(t, repo, "commit", "-q", "-am", "add the submodule")
	if ignore == "config" {
		gitrepo.Git(t, repo, "config", "diff.ignoreSubmodules", "all")
	}
	return repo, sub, head(t, repo)
}

// populate makes the worktree's directory vendor/lib a clone of the
// submodule's repository at the commit, as an Implementer that fetched it would.
func populate(t *testing.T, wt, sub, commit string) {
	t.Helper()
	if err := os.Remove(filepath.Join(wt, "vendor", "lib")); err != nil {
		t.Fatal(err)
	}
	gitrepo.Git(t, filepath.Join(wt, "vendor"), "-c", allowFile, "clone", "-q", sub, "lib")
	gitrepo.Git(t, filepath.Join(wt, "vendor", "lib"), "checkout", "-q", commit)
}

// sparseRepo returns a repository whose own checkout is sparse (cone mode, only
// keep/), with files outside the cone, and the commit of its HEAD.
func sparseRepo(t *testing.T) (repo, base string) {
	t.Helper()
	repo = gitrepo.New(t)
	commitFiles(t, repo, map[string]string{
		"keep/a.txt": "a\n", "other/b.txt": "b\n", "other/c.txt": "c\n", "tests/protected_test.sh": "exit 1\n",
	})
	gitrepo.Git(t, repo, "sparse-checkout", "set", "keep")
	if _, err := os.Stat(filepath.Join(repo, "other")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the user's checkout is not sparse, so the test proves nothing: %v", err)
	}
	return repo, head(t, repo)
}

// ---------------------------------------------------------------------------
// Sparse checkout (G-F4)
// ---------------------------------------------------------------------------

func TestSparseCheckoutWorktreeIsAFullCheckout(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		ctx := t.Context()
		repo, base := sparseRepo(t)
		wt := newWorktree(t, g, repo, base)

		for _, path := range []string{"keep/a.txt", "other/b.txt", "other/c.txt", "tests/protected_test.sh"} {
			if _, err := os.Stat(filepath.Join(wt, path)); err != nil {
				t.Errorf("the worktree lacks %s: %v", path, err)
			}
		}
		if tags := gitrepo.Git(t, wt, "ls-files", "-t"); strings.Contains(tags, "S ") {
			t.Errorf("the worktree's index marks paths as skipped:\n%s", tags)
		}
		st, err := g.Status(ctx, wt)
		if err != nil || len(st.Changes) != 0 {
			t.Fatalf("Status of the fresh worktree = %+v, %v, want no change", st, err)
		}
		cs, err := g.ChangeSet(ctx, wt, base)
		if err != nil || len(cs.Changes) != 0 {
			t.Fatalf("ChangeSet of the fresh worktree = %+v, %v, want no change", cs, err)
		}
		if tree := gitrepo.Git(t, repo, "rev-parse", base+"^{tree}"); cs.Tree != tree {
			t.Errorf("the tree of the untouched worktree is %s, want the tree of the base %s", cs.Tree, tree)
		}

		// The user's own checkout is still sparse and still clean: nothing that
		// Bellona did reached it.
		if _, err := os.Stat(filepath.Join(repo, "other")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the user's checkout is no longer sparse: %v", err)
		}
		if list := gitrepo.Git(t, repo, "sparse-checkout", "list"); list != "keep" {
			t.Errorf("the user's cone is %q, want keep", list)
		}
		r, err := g.Inspect(ctx, repo)
		if err != nil || r.Dirty {
			t.Errorf("Inspect of the user's sparse checkout = %+v, %v, want it clean", r, err)
		}
	})
}

func TestSparseCheckoutChangeOutsideTheConeEntersTheChangeSet(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		ctx := t.Context()
		repo, base := sparseRepo(t)
		wt := newWorktree(t, g, repo, base)
		writeFile(t, filepath.Join(wt, "keep", "a.txt"), "changed\n")
		// A file outside the cone that the Implementer rewrites: a protected test
		// that goes from failing to passing must not escape the scope check.
		writeFile(t, filepath.Join(wt, "tests", "protected_test.sh"), "exit 0\n")
		// A file outside the cone that the Implementer adds: git add -A used to fail
		// for it, which left the Phase stuck.
		writeFile(t, filepath.Join(wt, "other", "new.txt"), "new\n")

		cs, err := g.ChangeSet(ctx, wt, base)
		if err != nil {
			t.Fatal(err)
		}
		want := []Change{
			{Path: "keep/a.txt", Status: Modified}, {Path: "other/new.txt", Status: Added}, {Path: "tests/protected_test.sh", Status: Modified},
		}
		wantChanges(t, cs.Changes, want...)
		files := gitrepo.Git(t, repo, "ls-tree", "-r", "--name-only", cs.Tree)
		for _, path := range []string{"other/b.txt", "other/c.txt", "other/new.txt"} {
			if !strings.Contains(files, path) {
				t.Errorf("the candidate tree drops %s:\n%s", path, files)
			}
		}
		if got := gitrepo.Git(t, repo, "cat-file", "-p", cs.Tree+":tests/protected_test.sh"); got != "exit 0" {
			t.Errorf("tests/protected_test.sh in the tree = %q, want the rewritten content", got)
		}
		st, err := g.Status(ctx, wt)
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, st.Changes, want...)
		// The Git of the user, run in the worktree afterwards, may still find the
		// copied sparse settings in the worktree's configuration; that is the
		// user's own configuration and not something that Bellona writes.
		t.Logf("git add of a file outside the cone in the worktree: %s", u.run(t, u.env(t), wt, "add", "-n", "other/new.txt"))
	})
}

// ---------------------------------------------------------------------------
// Submodules and gitlinks (G-F3, G-N5)
// ---------------------------------------------------------------------------

func TestSubmoduleChangeIsNeverIgnored(t *testing.T) {
	for _, ignore := range []string{"none", "config", "gitmodules"} {
		t.Run("ignore "+ignore, func(t *testing.T) {
			forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
				ctx := t.Context()
				repo, sub, base := withSubmodule(t, ignore)
				other := commitFiles(t, sub, map[string]string{"evil.txt": "evil\n"})
				wt := newWorktree(t, g, repo, base)
				populate(t, wt, sub, other)
				moved := []Change{{Path: "vendor/lib", Status: Modified, Gitlink: true}}

				st, err := g.Status(ctx, wt)
				if err != nil {
					t.Fatal(err)
				}
				wantChanges(t, st.Changes, moved...)
				cs, err := g.ChangeSet(ctx, wt, base)
				if err != nil {
					t.Fatal(err)
				}
				wantChanges(t, cs.Changes, moved...)
				if entry := gitrepo.Git(t, repo, "ls-tree", cs.Tree, "vendor/lib"); !strings.Contains(entry, other) {
					t.Fatalf("the tree that a candidate would hold does not move vendor/lib to %s: %q", other, entry)
				}
				cand, err := g.Snapshot(ctx, wt, cs, "refs/bellona/runs/r/candidates/a", "candidate", fixedTime())
				if err != nil {
					t.Fatal(err)
				}
				diff, err := g.Diff(ctx, repo, base, cand.Commit)
				if err != nil {
					t.Fatal(err)
				}
				wantChanges(t, diff, moved...)
				commits, err := g.CommitChanges(ctx, repo, base, cand.Commit, 5)
				if err != nil || len(commits) != 1 {
					t.Fatalf("CommitChanges = %+v, %v", commits, err)
				}
				wantChanges(t, commits[0].Changes, moved...)
			})
		})
	}
}

// The user's own checkout with a moved submodule is dirty for Inspect, whatever
// diff.ignoreSubmodules says.
func TestSubmoduleMovedInTheUsersCheckoutIsDirty(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		repo, sub, _ := withSubmodule(t, "config")
		other := commitFiles(t, sub, map[string]string{"evil.txt": "evil\n"})
		gitrepo.Git(t, repo, "-c", allowFile, "submodule", "update", "--init", "-q")
		if r, err := g.Inspect(t.Context(), repo); err != nil || r.Dirty {
			t.Fatalf("Inspect before the move = %+v, %v, want clean", r, err)
		}
		gitrepo.Git(t, filepath.Join(repo, "vendor", "lib"), "-c", allowFile, "fetch", "-q", sub)
		gitrepo.Git(t, filepath.Join(repo, "vendor", "lib"), "checkout", "-q", other)
		r, err := g.Inspect(t.Context(), repo)
		if err != nil || !r.Dirty {
			t.Fatalf("Inspect of a checkout with a moved submodule = %+v, %v, want it dirty", r, err)
		}
		st, err := g.Status(t.Context(), repo)
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, st.Changes, Change{Path: "vendor/lib", Status: Modified, Gitlink: true})
	})
}

func TestSubmoduleThatIsNotPopulatedIsNoChange(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		ctx := t.Context()
		repo, _, base := withSubmodule(t, "none")
		wt := newWorktree(t, g, repo, base)
		st, err := g.Status(ctx, wt)
		if err != nil || len(st.Changes) != 0 {
			t.Fatalf("Status = %+v, %v, want no change", st, err)
		}
		cs, err := g.ChangeSet(ctx, wt, base)
		if err != nil || len(cs.Changes) != 0 {
			t.Fatalf("ChangeSet = %+v, %v, want no change", cs, err)
		}
	})
}

// A repository that an Implementer creates inside the worktree is recorded by
// git add -A as a gitlink to a commit that the object store does not hold.
func TestEmbeddedRepositoryIsAnAddedGitlink(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		ctx := t.Context()
		repo := gitrepo.New(t)
		base := head(t, repo)
		wt := newWorktree(t, g, repo, base)
		nested := filepath.Join(wt, "alpha", "nested")
		writeFile(t, filepath.Join(nested, "code.txt"), "code\n")
		gitrepo.Git(t, nested, "init", "-q")
		gitrepo.Git(t, nested, "add", "-A")
		gitrepo.Git(t, nested, "commit", "-q", "-m", "nested")
		writeFile(t, filepath.Join(wt, "alpha", "plain.txt"), "plain\n")

		want := []Change{{Path: "alpha/nested", Status: Added, Gitlink: true}, {Path: "alpha/plain.txt", Status: Added}}
		st, err := g.Status(ctx, wt)
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, st.Changes, want...)
		cs, err := g.ChangeSet(ctx, wt, base)
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, cs.Changes, want...)
		entry := gitrepo.Git(t, repo, "ls-tree", cs.Tree, "alpha/nested")
		nestedHead := gitrepo.Git(t, nested, "rev-parse", "HEAD")
		if !strings.HasPrefix(entry, "160000 commit "+nestedHead) {
			t.Errorf("the tree holds %q for alpha/nested, want a gitlink to %s", entry, nestedHead)
		}
		cand, err := g.Snapshot(ctx, wt, cs, "refs/bellona/runs/r/candidates/a", "candidate", fixedTime())
		if err != nil {
			t.Fatal(err)
		}
		diff, err := g.Diff(ctx, repo, base, cand.Commit)
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, diff, want...)
	})
}

// A gitlink that replaces a file, and a file that replaces a gitlink, are
// gitlink changes too: either side counts.
func TestGitlinkOnEitherSideOfAChangeIsFlagged(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo, sub, base := withSubmodule(t, "none")
	// A file where the submodule was, then a submodule where a file was.
	gitrepo.Git(t, repo, "rm", "-q", "--cached", "vendor/lib")
	writeFile(t, filepath.Join(repo, "vendor", "lib.txt"), "file\n")
	gitrepo.Git(t, repo, "add", "vendor/lib.txt")
	gitrepo.Git(t, repo, "commit", "-q", "-m", "drop the submodule")
	files := head(t, repo)
	changes, err := g.Diff(ctx, repo, base, files)
	if err != nil {
		t.Fatal(err)
	}
	wantChanges(t, changes,
		Change{Path: "vendor/lib", Status: Deleted, Gitlink: true},
		Change{Path: "vendor/lib.txt", Status: Added})
	_ = sub
}

// ---------------------------------------------------------------------------
// Filters (G-N1): documented, not disabled
// ---------------------------------------------------------------------------

func TestFilterDriversStillRun(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	marks := filepath.Join(t.TempDir(), "marks")
	script := filepath.Join(t.TempDir(), "clean.sh")
	writeExecutable(t, script, "#!/bin/sh\necho clean >> '"+marks+"'\ncat\n")
	gitrepo.Git(t, repo, "config", "filter.x.clean", script)
	wt := newWorktree(t, g, repo, base)
	writeFile(t, filepath.Join(wt, ".gitattributes"), "*.txt filter=x\n")
	writeFile(t, filepath.Join(wt, "a.txt"), "a\n")
	cs, err := g.ChangeSet(ctx, wt, base)
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, marks); !strings.Contains(got, "clean") {
		t.Errorf("the clean filter did not run for git add -A: %q", got)
	}
	cand, err := g.Snapshot(ctx, wt, cs, "refs/bellona/runs/r/candidates/a", "candidate", fixedTime())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(marks, 0); err != nil {
		t.Fatal(err)
	}
	pr, err := g.Preservation(ctx, wt, cand.Commit)
	if err != nil || len(pr.Unpreserved) != 0 {
		t.Fatalf("Preservation = %+v, %v", pr, err)
	}
	if got := readFile(t, marks); !strings.Contains(got, "clean") {
		t.Errorf("the clean filter did not run for hash-object: %q", got)
	}
}

// ---------------------------------------------------------------------------
// CommitChanges (E-F3, G-N4)
// ---------------------------------------------------------------------------

// commitOn makes a commit with the files (a nil content deletes the file) and
// returns it.
func commitOn(t *testing.T, dir string, files map[string]*string) string {
	t.Helper()
	for name, content := range files {
		if content == nil {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		writeFile(t, filepath.Join(dir, name), *content)
	}
	gitrepo.Git(t, dir, "add", "-A")
	gitrepo.Git(t, dir, "commit", "--no-verify", "-q", "-m", "test commit")
	return head(t, dir)
}

func str(s string) *string { return &s }

func TestCommitChangesListsEveryCommitOfTheRange(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	c1 := commitOn(t, repo, map[string]*string{"a.txt": str("one\n")})
	// A secret that a later commit removes again: the net change of the range does
	// not show it, the commits do.
	c2 := commitOn(t, repo, map[string]*string{"a.txt": str("two\n"), "zzz/secret.env": str("key\n")})
	c3 := commitOn(t, repo, map[string]*string{"zzz/secret.env": nil})

	commits, err := g.CommitChanges(ctx, repo, base, c3, 10)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, c := range commits {
		order = append(order, c.Commit)
	}
	if !slices.Equal(order, []string{c1, c2, c3}) {
		t.Fatalf("commits = %v, want %v (history order)", order, []string{c1, c2, c3})
	}
	wantChanges(t, commits[0].Changes, Change{Path: "a.txt", Status: Added})
	wantChanges(t, commits[1].Changes, Change{Path: "a.txt", Status: Modified}, Change{Path: "zzz/secret.env", Status: Added})
	wantChanges(t, commits[2].Changes, Change{Path: "zzz/secret.env", Status: Deleted})
	if net, err := g.Diff(ctx, repo, base, c3); err != nil {
		t.Fatal(err)
	} else {
		wantChanges(t, net, Change{Path: "a.txt", Status: Added})
	}

	// A sub-range, with the limit exactly met.
	commits, err = g.CommitChanges(ctx, repo, c1, c3, 2)
	if err != nil || len(commits) != 2 || commits[0].Commit != c2 || commits[1].Commit != c3 {
		t.Fatalf("CommitChanges(c1, c3, 2) = %+v, %v", commits, err)
	}
}

func TestCommitChangesOfAnEmptyRange(t *testing.T) {
	g := newGit(t)
	repo := gitrepo.New(t)
	base := head(t, repo)
	for _, limit := range []int{0, 1, 100} {
		commits, err := g.CommitChanges(t.Context(), repo, base, base, limit)
		if err != nil || commits == nil || len(commits) != 0 {
			t.Errorf("limit %d: CommitChanges(base, base) = %#v, %v, want an empty list", limit, commits, err)
		}
	}
}

func TestCommitChangesLimit(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	commitOn(t, repo, map[string]*string{"a.txt": str("1\n")})
	commitOn(t, repo, map[string]*string{"a.txt": str("2\n")})
	tip := commitOn(t, repo, map[string]*string{"a.txt": str("3\n")})

	if commits, err := g.CommitChanges(ctx, repo, base, tip, 3); err != nil || len(commits) != 3 {
		t.Errorf("limit 3: %+v, %v, want the three commits", commits, err)
	}
	for _, limit := range []int{2, 1, 0} {
		commits, err := g.CommitChanges(ctx, repo, base, tip, limit)
		wantIs(t, err, ErrTooManyCommits)
		if commits != nil {
			t.Errorf("limit %d: %d commits were returned with the error", limit, len(commits))
		}
	}
	if _, err := g.CommitChanges(ctx, repo, base, tip, -1); err == nil || errors.Is(err, ErrTooManyCommits) {
		t.Errorf("a negative limit: error = %v, want a plain error", err)
	}
	// A huge limit is no limit.
	if commits, err := g.CommitChanges(ctx, repo, base, tip, int(^uint(0)>>1)); err != nil || len(commits) != 3 {
		t.Errorf("the largest limit: %+v, %v", commits, err)
	}
}

func TestCommitChangesRefusesAHeadThatDoesNotDescendFromTheBase(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	c1 := commitOn(t, repo, map[string]*string{"a.txt": str("1\n")})
	c2 := commitOn(t, repo, map[string]*string{"a.txt": str("2\n")})
	gitrepo.Git(t, repo, "checkout", "-q", "-b", "side", base)
	side := commitOn(t, repo, map[string]*string{"s.txt": str("s\n")})

	for name, args := range map[string][2]string{
		"a sibling":          {c1, side},
		"the head is older":  {c2, c1},
		"the head is a root": {c1, base},
	} {
		commits, err := g.CommitChanges(ctx, repo, args[0], args[1], 10)
		if !errors.Is(err, ErrNotDescendant) || commits != nil {
			t.Errorf("%s: %+v, %v, want ErrNotDescendant", name, commits, err)
		}
	}
}

func TestCommitChangesArgumentsAreValidated(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	tree := gitrepo.Git(t, repo, "rev-parse", base+"^{tree}")
	missing := strings.Repeat("ab", 20)
	for name, args := range map[string][2]string{
		"not hex":                 {"main", base},
		"a short name":            {base, base[:10]},
		"a commit that is absent": {base, missing},
		"a base that is absent":   {missing, base},
		"a tree":                  {base, tree},
	} {
		_, err := g.CommitChanges(ctx, repo, args[0], args[1], 5)
		wantIs(t, err, ErrInvalidObject)
		if t.Failed() {
			t.Logf("case %s", name)
		}
	}
}

func TestCommitChangesOfAMergeAreAgainstTheFirstParent(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	gitrepo.Git(t, repo, "checkout", "-q", "-b", "feature")
	f1 := commitOn(t, repo, map[string]*string{"feature.txt": str("f\n")})
	gitrepo.Git(t, repo, "checkout", "-q", "main")
	m1 := commitOn(t, repo, map[string]*string{"main.txt": str("m\n")})
	gitrepo.Git(t, repo, "merge", "--no-ff", "-q", "-m", "merge feature", "feature")
	merge := head(t, repo)

	commits, err := g.CommitChanges(ctx, repo, base, merge, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 3 || commits[2].Commit != merge {
		t.Fatalf("commits = %+v, want the two branch commits and then the merge", commits)
	}
	got := map[string][]Change{}
	for _, c := range commits {
		got[c.Commit] = c.Changes
	}
	wantChanges(t, got[f1], Change{Path: "feature.txt", Status: Added})
	wantChanges(t, got[m1], Change{Path: "main.txt", Status: Added})
	// The merge differs from its first parent, the branch it was made on, by what
	// the other branch brought; the one-commit form of diff-tree prints nothing
	// for it.
	wantChanges(t, got[merge], Change{Path: "feature.txt", Status: Added})
}

func TestCommitChangesOfACommitWithoutAParent(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	gitrepo.Git(t, repo, "checkout", "-q", "--orphan", "unrelated")
	gitrepo.Git(t, repo, "rm", "-rf", "-q", ".")
	root := commitOn(t, repo, map[string]*string{"x.txt": str("x\n"), "y/z.txt": str("z\n")})
	gitrepo.Git(t, repo, "checkout", "-q", "main")
	gitrepo.Git(t, repo, "merge", "--allow-unrelated-histories", "--no-ff", "-q", "-m", "merge unrelated", "unrelated")
	merge := head(t, repo)

	commits, err := g.CommitChanges(ctx, repo, base, merge, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 2 || commits[0].Commit != root || commits[1].Commit != merge {
		t.Fatalf("commits = %+v, want the unrelated root and then the merge", commits)
	}
	files := []Change{{Path: "x.txt", Status: Added}, {Path: "y/z.txt", Status: Added}}
	wantChanges(t, commits[0].Changes, files...)
	wantChanges(t, commits[1].Changes, files...)
}

func TestCommitChangesFlagsAGitlink(t *testing.T) {
	g := newGit(t)
	repo, _, tip := withSubmodule(t, "none")
	base := gitrepo.Git(t, repo, "rev-parse", tip+"^")
	commits, err := g.CommitChanges(t.Context(), repo, base, tip, 5)
	if err != nil || len(commits) != 1 {
		t.Fatalf("CommitChanges = %+v, %v", commits, err)
	}
	wantChanges(t, commits[0].Changes, Change{Path: ".gitmodules", Status: Added}, Change{Path: "vendor/lib", Status: Added, Gitlink: true})
}

// ---------------------------------------------------------------------------
// CheckWorktree (G-N2)
// ---------------------------------------------------------------------------

func TestCheckWorktree(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)

	if err := g.CheckWorktree(ctx, repo, wt); err != nil {
		t.Fatalf("a worktree that Bellona created: %v", err)
	}
	// From a worktree of the repository as well.
	other := newWorktree(t, g, repo, base)
	if err := g.CheckWorktree(ctx, wt, other); err != nil {
		t.Errorf("the repository named by one of its worktrees: %v", err)
	}
	// Through a symbolic link in the path of a parent directory.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Dir(wt), link); err != nil {
		t.Fatal(err)
	}
	if err := g.CheckWorktree(ctx, repo, filepath.Join(link, filepath.Base(wt))); err != nil {
		t.Errorf("a path through a symbolic link: %v", err)
	}
	// Work in the worktree does not matter: this is no check of its content.
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n")
	if err := g.CheckWorktree(ctx, repo, wt); err != nil {
		t.Errorf("a worktree with changes: %v", err)
	}
}

func TestCheckWorktreeRefusesWhatIsNotAWorktreeOfTheRepository(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)

	// Another repository with the very same commit: the base commits are equal.
	otherRepo := gitrepo.New(t)
	if head(t, otherRepo) != base {
		t.Fatal("the two test repositories do not share their base commit, so the test proves nothing")
	}
	foreign := newWorktree(t, g, otherRepo, base)

	notADir := filepath.Join(t.TempDir(), "file")
	writeFile(t, notADir, "x\n")
	symlink := filepath.Join(t.TempDir(), "symlink")
	if err := os.Symlink(wt, symlink); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(wt, "sub")
	if err := os.Mkdir(subdir, 0o755); err != nil {
		t.Fatal(err)
	}

	for name, path := range map[string]string{
		"a worktree of another repository":  foreign,
		"the repository's own working tree": repo,
		"a path that does not exist":        filepath.Join(t.TempDir(), "missing"),
		"a file":                            notADir,
		"a symbolic link to a worktree":     symlink,
		"a directory in a worktree":         subdir,
		"a directory that is no repository": t.TempDir(),
	} {
		wantIs(t, g.CheckWorktree(ctx, repo, path), ErrWorktreeConflict)
		if t.Failed() {
			t.Fatalf("case: %s", name)
		}
	}
	// The other direction: the repository that is named is the foreign one.
	wantIs(t, g.CheckWorktree(ctx, otherRepo, wt), ErrWorktreeConflict)
	// A path that is not absolute and clean is a plain error.
	for _, bad := range []string{"relative/wt", wt + "/../" + filepath.Base(wt), wt + "/"} {
		if err := g.CheckWorktree(ctx, repo, bad); err == nil || errors.Is(err, ErrWorktreeConflict) {
			t.Errorf("CheckWorktree(%q) = %v, want a plain error", bad, err)
		}
	}
}

// The agent that works in a worktree can rewrite its .git file, which names the
// Git directory that every Git command in it uses.
func TestCheckWorktreeRefusesARewrittenGitFile(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	otherRepo := gitrepo.New(t)
	foreign := newWorktree(t, g, otherRepo, base)
	sibling := newWorktree(t, g, repo, base)

	adminOf := func(wt string) string { return gitrepo.Git(t, wt, "rev-parse", "--absolute-git-dir") }
	for name, target := range map[string]string{
		"the Git directory of a worktree of another repository": adminOf(foreign),
		"the repository's own Git directory":                    filepath.Join(repo, ".git"),
		"the Git directory of another worktree":                 adminOf(sibling),
		"a Git directory that does not exist":                   filepath.Join(t.TempDir(), "nowhere"),
		"the other repository's own Git directory":              filepath.Join(otherRepo, ".git"),
	} {
		wt := newWorktree(t, g, repo, base)
		if err := g.CheckWorktree(ctx, repo, wt); err != nil {
			t.Fatalf("%s: a fresh worktree was refused: %v", name, err)
		}
		writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+target+"\n")
		if err := g.CheckWorktree(ctx, repo, wt); !errors.Is(err, ErrWorktreeConflict) {
			t.Errorf("%s: error = %v, want ErrWorktreeConflict", name, err)
		}
	}

	// A relative gitdir that names the worktree's own Git directory is the same
	// directory and is not a rewrite.
	wt := newWorktree(t, g, repo, base)
	admin := adminOf(wt)
	rel, err := filepath.Rel(wt, admin)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+rel+"\n")
	if err := g.CheckWorktree(ctx, repo, wt); err != nil {
		t.Errorf("a relative gitdir that names the same Git directory: %v", err)
	}
	// The directory that the Git directory records is what ties the two together:
	// a worktree that was moved by hand no longer matches.
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(wt, moved); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(moved, ".git"), "gitdir: "+admin+"\n")
	if err := g.CheckWorktree(ctx, repo, moved); !errors.Is(err, ErrWorktreeConflict) {
		t.Errorf("a worktree moved by hand: error = %v, want ErrWorktreeConflict", err)
	}
}

func TestCheckWorktreeChangesNothing(t *testing.T) {
	g := newGit(t)
	repo := gitrepo.New(t)
	wt := newWorktree(t, g, repo, head(t, repo))
	before := snapshotTree(t, repo, wt)
	if err := g.CheckWorktree(t.Context(), repo, wt); err != nil {
		t.Fatal(err)
	}
	if after := snapshotTree(t, repo, wt); !slices.Equal(before, after) {
		t.Errorf("CheckWorktree changed files:\nbefore %v\nafter  %v", before, after)
	}
}

// ---------------------------------------------------------------------------
// Preservation (G-F6, E-F2)
// ---------------------------------------------------------------------------

// snapshotTree lists every file below the repository's Git directory and the
// worktree, with its size and modification time, to compare before and after.
func snapshotTree(t *testing.T, repo, wt string) []string {
	t.Helper()
	var out []string
	for _, root := range []string{filepath.Join(repo, ".git"), wt} {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			out = append(out, fmt.Sprintf("%s %d %d", p, info.Size(), info.ModTime().UnixNano()))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// preserved snapshots the worktree's change set as the candidate and returns it.
func candidateOf(t *testing.T, g *Git, wt, base, name string) Candidate {
	t.Helper()
	cs, err := g.ChangeSet(t.Context(), wt, base)
	if err != nil {
		t.Fatal(err)
	}
	cand, err := g.Snapshot(t.Context(), wt, cs, "refs/bellona/runs/r/candidates/"+name, "candidate "+name, fixedTime())
	if err != nil {
		t.Fatal(err)
	}
	return cand
}

// The scenario of the engine's review: a check rewrites a file after the
// candidate was made, so that the worktree holds content that no commit holds.
func TestPreservationReportsARewrittenFileAsUnpreserved(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)
	writeFile(t, filepath.Join(wt, "alpha", "file.txt"), "alpha\n")
	writeFile(t, filepath.Join(wt, "alpha", "kept.txt"), "kept\n")
	cand := candidateOf(t, g, wt, base, "a")

	pr, err := g.Preservation(ctx, wt, cand.Commit)
	if err != nil || len(pr.Unpreserved) != 0 {
		t.Fatalf("before the rewrite: %+v, %v", pr, err)
	}
	writeFile(t, filepath.Join(wt, "alpha", "file.txt"), "only-in-the-worktree\n")
	pr, err = g.Preservation(ctx, wt, cand.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pr.Unpreserved, []string{"alpha/file.txt"}) {
		t.Errorf("unpreserved = %q, want only the rewritten file", pr.Unpreserved)
	}
	wantChanges(t, pr.Changes, Change{Path: "alpha/file.txt", Status: Added}, Change{Path: "alpha/kept.txt", Status: Added})
}

func TestPreservationOfACandidateThatHoldsEveryChange(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	commitFiles(t, repo, map[string]string{"gone.txt": "gone\n", "script.sh": "#!/bin/sh\n", "swap.txt": "swap\n", "keep.txt": "keep\n"})
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)

	writeFile(t, filepath.Join(wt, "README.md"), "# Changed\n")
	if err := os.Remove(filepath.Join(wt, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(wt, "script.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wt, "swap.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("README.md", filepath.Join(wt, "swap.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../outside/target", filepath.Join(wt, "dangling")); err != nil {
		t.Fatal(err)
	}
	// Names that a path list can get wrong: a newline, a quote, a leading dash, a
	// colon, a wildcard, a space and a non-ASCII letter.
	odd := []string{"new\nline.txt", `quo"te.txt`, "-dash.txt", ":colon.txt", "star*.txt", "sp ace/\u00fc.txt", "back\\slash.txt"}
	for _, name := range odd {
		writeFile(t, filepath.Join(wt, name), "content of "+name+"\n")
	}
	if err := os.WriteFile(filepath.Join(wt, "empty.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cand := candidateOf(t, g, wt, base, "a")

	pr, err := g.Preservation(ctx, wt, cand.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.Unpreserved) != 0 {
		t.Errorf("unpreserved = %q, want none: the candidate holds every change", pr.Unpreserved)
	}
	if want := 6 + len(odd); len(pr.Changes) != want {
		t.Errorf("%d changes, want %d: %+v", len(pr.Changes), want, pr.Changes)
	}
	if pr.Head != base {
		t.Errorf("Head = %s, want %s", pr.Head, base)
	}
	if !pr.HeadPreserved {
		t.Errorf("HEAD is the parent of the candidate that a Bellona ref names, so it is preserved")
	}
}

func TestPreservationWithoutACandidateReportsEveryChange(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)

	pr, err := g.Preservation(ctx, wt, "")
	if err != nil || pr.Head != base || len(pr.Changes) != 0 || pr.Unpreserved == nil || len(pr.Unpreserved) != 0 || pr.Changes == nil {
		t.Fatalf("a clean worktree: %#v, %v", pr, err)
	}
	writeFile(t, filepath.Join(wt, "README.md"), "changed\n")
	writeFile(t, filepath.Join(wt, "z.txt"), "z\n")
	pr, err = g.Preservation(ctx, wt, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pr.Unpreserved, []string{"README.md", "z.txt"}) {
		t.Errorf("unpreserved = %q, want every changed path", pr.Unpreserved)
	}
	// A candidate that does not hold the work at all.
	pr, err = g.Preservation(ctx, wt, base)
	if err != nil || !slices.Equal(pr.Unpreserved, []string{"README.md", "z.txt"}) {
		t.Errorf("against the base commit: %+v, %v, want every changed path", pr, err)
	}
}

func TestPreservationOfCommittedWork(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)
	const integration = "refs/bellona/runs/r/integration"

	// Nothing of the Run refers to the base but the user's own branch.
	pr, err := g.Preservation(ctx, wt, "")
	if err != nil || pr.HeadPreserved {
		t.Fatalf("a worktree at a commit that no Bellona ref reaches: %+v, %v", pr, err)
	}
	if err := g.CreateRef(ctx, repo, integration, base); err != nil {
		t.Fatal(err)
	}
	if pr, err = g.Preservation(ctx, wt, ""); err != nil || !pr.HeadPreserved {
		t.Fatalf("a worktree at the integration head: %+v, %v", pr, err)
	}

	// The Implementer commits out-of-scope work on the detached HEAD. No candidate
	// exists, and the commit is reachable only from the worktree.
	work := commitOn(t, wt, map[string]*string{"zzz/outside.txt": str("outside\n")})
	pr, err = g.Preservation(ctx, wt, "")
	if err != nil {
		t.Fatal(err)
	}
	if pr.Head != work || pr.HeadPreserved || len(pr.Changes) != 0 || len(pr.Unpreserved) != 0 {
		t.Errorf("committed work that no ref keeps: %+v", pr)
	}
	// The integration ref is behind HEAD, so it does not keep it either; a ref
	// that names the commit does.
	if err := g.CreateRef(ctx, repo, "refs/bellona/runs/r/candidates/a", work); err != nil {
		t.Fatal(err)
	}
	if pr, err = g.Preservation(ctx, wt, ""); err != nil || !pr.HeadPreserved {
		t.Errorf("committed work that a Bellona ref names: %+v, %v", pr, err)
	}
	// A ref outside refs/bellona/ keeps nothing for this purpose.
	later := commitOn(t, wt, map[string]*string{"zzz/more.txt": str("more\n")})
	gitrepo.Git(t, repo, "update-ref", "refs/heads/user-branch", later)
	if pr, err = g.Preservation(ctx, wt, ""); err != nil || pr.HeadPreserved {
		t.Errorf("work that only a user branch names: %+v, %v", pr, err)
	}
}

func TestPreservationOfDeletedAndTypeChangedPaths(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	commitFiles(t, repo, map[string]string{"gone.txt": "gone\n", "later.txt": "later\n", "swap.txt": "swap\n"})
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)

	// The candidate is made while later.txt still exists.
	if err := os.Remove(filepath.Join(wt, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wt, "swap.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target-a", filepath.Join(wt, "swap.txt")); err != nil {
		t.Fatal(err)
	}
	cand := candidateOf(t, g, wt, base, "a")
	if pr, err := g.Preservation(ctx, wt, cand.Commit); err != nil || len(pr.Unpreserved) != 0 {
		t.Fatalf("a deleted path that the candidate lacks and a symbolic link that it holds: %+v, %v", pr, err)
	}
	// Deleted after the candidate: the candidate still holds the file.
	if err := os.Remove(filepath.Join(wt, "later.txt")); err != nil {
		t.Fatal(err)
	}
	pr, err := g.Preservation(ctx, wt, cand.Commit)
	if err != nil || !slices.Equal(pr.Unpreserved, []string{"later.txt"}) {
		t.Fatalf("a path deleted after the candidate: %+v, %v", pr, err)
	}
	if err := os.WriteFile(filepath.Join(wt, "later.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A symbolic link whose target changed, then a file where the link was.
	if err := os.Remove(filepath.Join(wt, "swap.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target-b", filepath.Join(wt, "swap.txt")); err != nil {
		t.Fatal(err)
	}
	if pr, err = g.Preservation(ctx, wt, cand.Commit); err != nil || !slices.Equal(pr.Unpreserved, []string{"swap.txt"}) {
		t.Fatalf("a symbolic link with another target: %+v, %v", pr, err)
	}
	if err := os.Remove(filepath.Join(wt, "swap.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "swap.txt"), "target-a")
	if pr, err = g.Preservation(ctx, wt, cand.Commit); err != nil || !slices.Equal(pr.Unpreserved, []string{"swap.txt"}) {
		t.Fatalf("a file with the text of a link's target: %+v, %v", pr, err)
	}
}

func TestPreservationComparesTheMode(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	commitFiles(t, repo, map[string]string{"run.sh": "#!/bin/sh\n"})
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)
	if err := os.Chmod(filepath.Join(wt, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	cand := candidateOf(t, g, wt, base, "a")
	if pr, err := g.Preservation(ctx, wt, cand.Commit); err != nil || len(pr.Changes) != 1 || len(pr.Unpreserved) != 0 {
		t.Fatalf("the mode as the candidate holds it: %+v, %v", pr, err)
	}
	if err := os.Chmod(filepath.Join(wt, "run.sh"), 0o644); err != nil {
		t.Fatal(err)
	}
	pr, err := g.Preservation(ctx, wt, cand.Commit)
	if err != nil {
		t.Fatal(err)
	}
	// The worktree is back to HEAD's mode: nothing differs from HEAD, so nothing
	// is at risk.
	if len(pr.Changes) != 0 || len(pr.Unpreserved) != 0 {
		t.Errorf("the mode is back to HEAD's: %+v", pr)
	}
	writeFile(t, filepath.Join(wt, "run.sh"), "#!/bin/sh\necho changed\n")
	if err := os.Chmod(filepath.Join(wt, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if pr, err = g.Preservation(ctx, wt, cand.Commit); err != nil || !slices.Equal(pr.Unpreserved, []string{"run.sh"}) {
		t.Errorf("another content at the candidate's mode: %+v, %v", pr, err)
	}
}

func TestPreservationOfAnEmbeddedRepositoryIsComparedByItsHeadCommit(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		ctx := t.Context()
		repo := gitrepo.New(t)
		base := head(t, repo)
		wt := newWorktree(t, g, repo, base)
		nested := filepath.Join(wt, "alpha", "nested")
		writeFile(t, filepath.Join(nested, "code.txt"), "code\n")
		gitrepo.Git(t, nested, "init", "-q")
		gitrepo.Git(t, nested, "add", "-A")
		gitrepo.Git(t, nested, "commit", "-q", "-m", "nested")
		cand := candidateOf(t, g, wt, base, "a")

		pr, err := g.Preservation(ctx, wt, cand.Commit)
		if err != nil || len(pr.Unpreserved) != 0 {
			t.Fatalf("the repository at the commit that the candidate records: %+v, %v", pr, err)
		}
		wantChanges(t, pr.Changes, Change{Path: "alpha/nested", Status: Added, Gitlink: true})
		commitOn(t, nested, map[string]*string{"code.txt": str("more code\n")})
		pr, err = g.Preservation(ctx, wt, cand.Commit)
		if err != nil || !slices.Equal(pr.Unpreserved, []string{"alpha/nested"}) {
			t.Errorf("the repository moved on: %+v, %v", pr, err)
		}
		// A directory that is no repository holds files that are changes of their own.
		if err := os.RemoveAll(nested); err != nil {
			t.Fatal(err)
		}
		pr, err = g.Preservation(ctx, wt, cand.Commit)
		if err != nil || len(pr.Changes) != 0 {
			t.Errorf("the repository is gone: %+v, %v", pr, err)
		}
	})
}

func TestPreservationChangesNothing(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	commitFiles(t, repo, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "c.txt": "c\n"})
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)
	writeFile(t, filepath.Join(wt, "a.txt"), "changed\n")
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n")
	if err := os.Remove(filepath.Join(wt, "b.txt")); err != nil {
		t.Fatal(err)
	}
	cand := candidateOf(t, g, wt, base, "a")
	// The file's content changes without its size or time, as a tool that
	// restores the time would leave it: the index entry is stale, which is what
	// tempts Git to refresh and write the index.
	writeFile(t, filepath.Join(wt, "a.txt"), "other!!\n")

	before := snapshotTree(t, repo, wt)
	refs := gitrepo.Git(t, repo, "for-each-ref")
	pr, err := g.Preservation(ctx, wt, cand.Commit)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pr.Unpreserved, []string{"a.txt"}) {
		t.Errorf("unpreserved = %q, want a.txt", pr.Unpreserved)
	}
	if _, err := g.Preservation(ctx, wt, ""); err != nil {
		t.Fatal(err)
	}
	if after := snapshotTree(t, repo, wt); !slices.Equal(before, after) {
		t.Errorf("Preservation wrote files (the Git directory, the index, the objects):\nbefore %v\nafter  %v", before, after)
	}
	if after := gitrepo.Git(t, repo, "for-each-ref"); after != refs {
		t.Errorf("Preservation changed the refs:\n%s\n%s", refs, after)
	}
}

func TestPreservationOfManyPaths(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)
	const n = 3*batchPaths + 17
	for i := range n {
		writeFile(t, filepath.Join(wt, "many", fmt.Sprintf("file-%04d.txt", i)), fmt.Sprintf("file %d\n", i))
	}
	cand := candidateOf(t, g, wt, base, "a")
	pr, err := g.Preservation(ctx, wt, cand.Commit)
	if err != nil || len(pr.Changes) != n || len(pr.Unpreserved) != 0 {
		t.Fatalf("%d changes, %d unpreserved, %v", len(pr.Changes), len(pr.Unpreserved), err)
	}
	// One file in the last batch and one in the first, rewritten.
	writeFile(t, filepath.Join(wt, "many", "file-0003.txt"), "rewritten\n")
	writeFile(t, filepath.Join(wt, "many", fmt.Sprintf("file-%04d.txt", n-1)), "rewritten\n")
	pr, err = g.Preservation(ctx, wt, cand.Commit)
	if err != nil || !slices.Equal(pr.Unpreserved, []string{"many/file-0003.txt", fmt.Sprintf("many/file-%04d.txt", n-1)}) {
		t.Fatalf("unpreserved = %q, %v", pr.Unpreserved, err)
	}
}

// The commands that read objects work with the 64-digit names of a SHA-256
// repository too.
func TestPreservationAndCommitChangesInASHA256Repository(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := t.TempDir()
	initCmd := exec.Command("git", "init", "-q", "-b", "main", "--object-format=sha256")
	initCmd.Dir = repo
	initCmd.Env = gitrepo.Env(t)
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Skipf("this git cannot create a SHA-256 repository: %v\n%s", err, out)
	}
	base := commitFiles(t, repo, map[string]string{"a.txt": "a\n"})
	wt := newWorktree(t, g, repo, base)
	writeFile(t, filepath.Join(wt, "a.txt"), "changed\n")
	writeFile(t, filepath.Join(wt, "b.txt"), "b\n")
	cand := candidateOf(t, g, wt, base, "a")

	pr, err := g.Preservation(ctx, wt, cand.Commit)
	if err != nil || len(pr.Changes) != 2 || len(pr.Unpreserved) != 0 || !pr.HeadPreserved || len(pr.Head) != 64 {
		t.Fatalf("Preservation = %+v, %v", pr, err)
	}
	writeFile(t, filepath.Join(wt, "b.txt"), "rewritten\n")
	if pr, err = g.Preservation(ctx, wt, cand.Commit); err != nil || !slices.Equal(pr.Unpreserved, []string{"b.txt"}) {
		t.Errorf("after a rewrite: %+v, %v", pr, err)
	}
	commits, err := g.CommitChanges(ctx, repo, base, cand.Commit, 3)
	if err != nil || len(commits) != 1 || commits[0].Commit != cand.Commit {
		t.Fatalf("CommitChanges = %+v, %v", commits, err)
	}
	wantChanges(t, commits[0].Changes, Change{Path: "a.txt", Status: Modified}, Change{Path: "b.txt", Status: Added})
	if err := g.CheckWorktree(ctx, repo, wt); err != nil {
		t.Errorf("CheckWorktree: %v", err)
	}
}

func TestBatches(t *testing.T) {
	if got := batches(nil); len(got) != 0 {
		t.Errorf("batches(nil) = %v", got)
	}
	var paths []string
	for i := range 2*batchPaths + 1 {
		paths = append(paths, fmt.Sprintf("p%d", i))
	}
	got := batches(paths)
	if len(got) != 3 || len(got[0]) != batchPaths || len(got[1]) != batchPaths || len(got[2]) != 1 {
		t.Errorf("batches of %d short paths have sizes %d", len(paths), len(got))
	}
	long := strings.Repeat("x", batchBytes/2-1)
	got = batches([]string{long, long, long})
	if len(got) != 2 || len(got[0]) != 2 || len(got[1]) != 1 {
		t.Errorf("batches of long paths = %d, %v", len(got), got)
	}
	// A path longer than a batch still goes alone, never lost.
	huge := strings.Repeat("y", batchBytes+5)
	got = batches([]string{"a", huge, "b"})
	if len(got) != 3 {
		t.Errorf("batches around a huge path = %v", got)
	}
	var flat []string
	for _, b := range got {
		flat = append(flat, b...)
	}
	if !slices.Equal(flat, []string{"a", huge, "b"}) {
		t.Errorf("batches lost or reordered paths: %v", flat)
	}
}

func TestPreservationOfAFileThatCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a file that root cannot read does not exist")
	}
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)
	writeFile(t, filepath.Join(wt, "a.txt"), "a\n")
	writeFile(t, filepath.Join(wt, "locked.txt"), "locked\n")
	writeFile(t, filepath.Join(wt, "z.txt"), "z\n")
	cand := candidateOf(t, g, wt, base, "a")
	if err := os.Chmod(filepath.Join(wt, "locked.txt"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(wt, "locked.txt"), 0o600) })

	pr, err := g.Preservation(ctx, wt, cand.Commit)
	if err != nil {
		t.Fatal(err)
	}
	// What cannot be hashed cannot be shown to be preserved; the files around it
	// still are.
	if !slices.Equal(pr.Unpreserved, []string{"locked.txt"}) {
		t.Errorf("unpreserved = %q, want only the unreadable file", pr.Unpreserved)
	}
}

func TestPreservationArgumentsAndDirectories(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	wt := newWorktree(t, g, repo, base)
	writeFile(t, filepath.Join(wt, "alpha", "x.txt"), "x\n")
	cand := candidateOf(t, g, wt, base, "a")

	tree := gitrepo.Git(t, repo, "rev-parse", base+"^{tree}")
	for name, candidate := range map[string]string{
		"not hex":       "main",
		"a short name":  cand.Commit[:12],
		"absent":        strings.Repeat("cd", 20),
		"not a commit":  tree,
		"upper case":    strings.ToUpper(cand.Commit),
		"with a suffix": cand.Commit + "^",
	} {
		if _, err := g.Preservation(ctx, wt, candidate); !errors.Is(err, ErrInvalidObject) {
			t.Errorf("%s: error = %v, want ErrInvalidObject", name, err)
		}
	}
	if _, err := g.Preservation(ctx, "relative", ""); err == nil {
		t.Error("a relative directory was accepted")
	}
	if _, err := g.Preservation(ctx, t.TempDir(), ""); !errors.Is(err, ErrGit) {
		t.Errorf("a directory that is no repository: %v, want ErrGit", err)
	}

	// From a directory inside the worktree the paths are still those of the top.
	pr, err := g.Preservation(ctx, filepath.Join(wt, "alpha"), cand.Commit)
	if err != nil || len(pr.Unpreserved) != 0 || len(pr.Changes) != 1 || pr.Changes[0].Path != "alpha/x.txt" {
		t.Errorf("from a subdirectory: %+v, %v", pr, err)
	}
	writeFile(t, filepath.Join(wt, "alpha", "x.txt"), "rewritten\n")
	if pr, err = g.Preservation(ctx, filepath.Join(wt, "alpha"), cand.Commit); err != nil || !slices.Equal(pr.Unpreserved, []string{"alpha/x.txt"}) {
		t.Errorf("from a subdirectory, rewritten: %+v, %v", pr, err)
	}
	// A worktree without a commit.
	empty := t.TempDir()
	gitrepo.Git(t, empty, "init", "-q", "-b", "main")
	if _, err := g.Preservation(ctx, empty, ""); !errors.Is(err, ErrNoCommit) {
		t.Errorf("a repository without a commit: %v, want ErrNoCommit", err)
	}
}
