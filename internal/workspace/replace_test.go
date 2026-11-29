package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// The tests of this file pin the answer to the second re-review of M1b (N-1): the
// Implementer can write to the shared repository, so it can add replace refs
// (git replace writes refs/replace/) and a grafts file (.git/info/grafts), and both
// make Git lie about history. Bellona never reads replace refs, and it refuses a
// repository that has a grafts file. Every test has a control: the same fixture
// with plain Git, which is fooled, so that the test fails if the fixture stops
// doing what it claims.

const secretFile = "zzz/secret.env"

// orphanOf returns a root commit that holds the tree of base, so that it has no
// history in common with it.
func orphanOf(t *testing.T, repo, base string) string {
	t.Helper()
	return gitrepo.Git(t, repo, "commit-tree", "-m", "orphan", base+"^{tree}")
}

// plainGit runs the Git under test directly, with the isolated environment and none
// of the package's settings, and returns its standard output.
func plainGit(t *testing.T, u gitUnderTest, dir string, args ...string) string {
	t.Helper()
	return u.run(t, u.env(t), dir, args...)
}

func TestReplaceRefDoesNotHideACommitOfTheRange(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		ctx := t.Context()
		repo := gitrepo.New(t)
		base := head(t, repo)
		wt := newWorktree(t, g, repo, base)
		// The Implementer commits an out-of-scope file, removes it in a later commit
		// and replaces the first commit with one that holds its parent's tree.
		secret := commitFiles(t, wt, map[string]string{secretFile: "TOKEN=hunter2\n"})
		gitrepo.Git(t, wt, "rm", "-q", secretFile)
		gitrepo.Git(t, wt, "commit", "--no-verify", "-q", "-m", "remove it again")
		tip := head(t, wt)
		harmless := gitrepo.Git(t, wt, "commit-tree", "-p", base, "-m", "harmless", base+"^{tree}")
		gitrepo.Git(t, wt, "replace", secret, harmless)

		// The control: Git with replace refs enabled sees the harmless commit, and the real one without them.
		if got := plainGit(t, u, repo, "show", "--name-only", "--format=", secret); got != "" {
			t.Fatalf("plain git shows %q for the replaced commit, so the fixture does not hide anything", got)
		}
		if got := plainGit(t, u, repo, "--no-replace-objects", "show", "--name-only", "--format=", secret); got != secretFile {
			t.Fatalf("git --no-replace-objects shows %q for the real commit, want %s", got, secretFile)
		}

		commits, err := g.CommitChanges(ctx, repo, base, tip, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(commits) != 2 || commits[0].Commit != secret || commits[1].Commit != tip {
			t.Fatalf("CommitChanges = %+v, want the commits %s and %s", commits, secret, tip)
		}
		wantChanges(t, commits[0].Changes, Change{Path: secretFile, Status: Added})
		wantChanges(t, commits[1].Changes, Change{Path: secretFile, Status: Deleted})
	})
}

func TestReplaceRefDoesNotChangeWhatTheChangeSetAndTheStatusSee(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		ctx := t.Context()
		repo := gitrepo.New(t)
		base := head(t, repo)
		wt := newWorktree(t, g, repo, base)
		// The Implementer edits README.md and replaces the base commit with a root
		// commit that already holds that edit, so that the edit is no change.
		writeFile(t, filepath.Join(wt, "README.md"), "edited\n")
		gitrepo.Git(t, wt, "add", "README.md")
		edited := gitrepo.Git(t, wt, "write-tree")
		gitrepo.Git(t, wt, "reset", "-q")
		fake := gitrepo.Git(t, wt, "commit-tree", "-m", "fake base", edited)
		gitrepo.Git(t, wt, "replace", base, fake)

		if got := plainGit(t, u, wt, "diff", "--name-only", base); got != "" {
			t.Fatalf("plain git diff against the replaced base lists %q, so the fixture does not hide the edit", got)
		}
		if got := plainGit(t, u, wt, "--no-replace-objects", "diff", "--name-only", base); got != "README.md" {
			t.Fatalf("git --no-replace-objects diff lists %q, want README.md", got)
		}

		cs, err := g.ChangeSet(ctx, wt, base)
		if err != nil {
			t.Fatal(err)
		}
		if cs.Head != base || !cs.Descends {
			t.Errorf("ChangeSet = head %s, descends %v, want the base and true", cs.Head, cs.Descends)
		}
		wantChanges(t, cs.Changes, Change{Path: "README.md", Status: Modified})
		st, err := g.Status(ctx, wt)
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, st.Changes, Change{Path: "README.md", Status: Modified})
	})
}

func TestReplaceGraftDoesNotFakeTheAncestry(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		ctx := t.Context()
		repo := gitrepo.New(t)
		base := head(t, repo)
		wt := newWorktree(t, g, repo, base)
		// The Implementer moves HEAD to a commit that has no history in common with
		// the base and grafts the base onto it as its parent.
		orphan := orphanOf(t, wt, base)
		gitrepo.Git(t, wt, "checkout", "-q", "--detach", orphan)
		gitrepo.Git(t, wt, "replace", "--graft", orphan, base)

		// The control: plain Git says that the base is an ancestor of the orphan.
		plainGit(t, u, repo, "merge-base", "--is-ancestor", base, orphan)

		check := func(name string, g *Git) {
			t.Helper()
			if ok, err := g.IsAncestor(ctx, repo, base, orphan); err != nil || ok {
				t.Errorf("%s: IsAncestor = %v, %v, want false", name, ok, err)
			}
			_, err := g.CommitChanges(ctx, repo, base, orphan, 10)
			if !errors.Is(err, ErrNotDescendant) {
				t.Errorf("%s: CommitChanges: %v, want ErrNotDescendant", name, err)
			}
			cs, err := g.ChangeSet(ctx, wt, base)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if cs.Descends || cs.Head != orphan {
				t.Errorf("%s: ChangeSet = head %s, descends %v, want %s and false", name, cs.Head, cs.Descends, orphan)
			}
			ref := "refs/bellona/runs/r/candidates/" + strings.ReplaceAll(name, " ", "-")
			if _, err := g.Snapshot(ctx, wt, cs, ref, "candidate", fixedTime()); !errors.Is(err, ErrNotDescendant) {
				t.Errorf("%s: Snapshot: %v, want ErrNotDescendant", name, err)
			}
			if _, ok, err := g.ReadRef(ctx, repo, ref); err != nil || ok {
				t.Errorf("%s: the candidate ref exists (%v, %v) although the snapshot was refused", name, ok, err)
			}
		}
		check("default", g)

		// A caller that asks for replace refs, in its environment or in the user's
		// configuration, does not get them.
		config := filepath.Join(t.TempDir(), "gitconfig")
		writeFile(t, config, "[core]\n\tuseReplaceRefs = true\n")
		check("hostile-environment", u.git(t, "GIT_NO_REPLACE_OBJECTS=0", "GIT_CONFIG_GLOBAL="+config))
	})
}

func TestGraftsFileIsRefused(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		ctx := t.Context()
		repo := gitrepo.New(t)
		base := head(t, repo)
		wt := newWorktree(t, g, repo, base)
		writeFile(t, filepath.Join(wt, "a.txt"), "a\n")
		// What the engine holds before the file appears: a change set, and a ref at the base.
		cs, err := g.ChangeSet(ctx, wt, base)
		if err != nil {
			t.Fatal(err)
		}
		const integration = "refs/bellona/runs/r/integration"
		if err := g.CreateRef(ctx, repo, integration, base); err != nil {
			t.Fatal(err)
		}
		orphan := orphanOf(t, wt, base)
		for _, dir := range []string{repo, wt} {
			if err := g.CheckGrafts(ctx, dir); err != nil {
				t.Fatalf("CheckGrafts(%s) without a grafts file: %v", dir, err)
			}
		}

		// The Implementer writes the file into the common Git directory, which every
		// worktree shares.
		grafts := filepath.Join(repo, ".git", "info", "grafts")
		writeFile(t, grafts, orphan+" "+base+"\n")
		// The control: Git still reads it, whatever GIT_NO_REPLACE_OBJECTS says.
		plainGit(t, u, repo, "-c", "core.useReplaceRefs=false", "merge-base", "--is-ancestor", base, orphan)

		refused := func(what string, err error) {
			t.Helper()
			if !errors.Is(err, ErrGrafts) {
				t.Errorf("%s: %v, want ErrGrafts", what, err)
				return
			}
			if errors.Is(err, ErrGit) || errors.Is(err, ErrNotDescendant) || errors.Is(err, ErrRefMoved) {
				t.Errorf("%s: %v matches a sentinel that says something else", what, err)
			}
			if !strings.Contains(err.Error(), filepath.Join("info", "grafts")) {
				t.Errorf("%s: the error does not name the file: %v", what, err)
			}
		}
		attempt := func(label string) {
			t.Helper()
			refused(label+" CheckGrafts of the repository", g.CheckGrafts(ctx, repo))
			refused(label+" CheckGrafts of a worktree", g.CheckGrafts(ctx, wt))
			ok, err := g.IsAncestor(ctx, repo, base, orphan)
			refused(label+" IsAncestor", err)
			if ok {
				t.Errorf("%s: IsAncestor answered true", label)
			}
			_, err = g.CommitChanges(ctx, repo, base, orphan, 10)
			refused(label+" CommitChanges", err)
			_, err = g.ChangeSet(ctx, wt, base)
			refused(label+" ChangeSet", err)
			_, err = g.Snapshot(ctx, wt, cs, "refs/bellona/runs/r/candidates/a", "candidate", fixedTime())
			refused(label+" Snapshot", err)
			if _, ok, err := g.ReadRef(ctx, repo, "refs/bellona/runs/r/candidates/a"); err != nil || ok {
				t.Errorf("%s: the candidate ref exists (%v, %v) although the snapshot was refused", label, ok, err)
			}
			refused(label+" UpdateRef", g.UpdateRef(ctx, repo, integration, orphan, base))
			if cur, ok, err := g.ReadRef(ctx, repo, integration); err != nil || !ok || cur != base {
				t.Errorf("%s: the integration ref is at %q (%v, %v), want it at the base %s", label, cur, ok, err, base)
			}
		}
		attempt("a grafts file:")

		// A file that appears after the check and before the command changes nothing
		// either: the commands themselves never read it (GIT_GRAFT_FILE=/dev/null).
		// isAncestor is the command without the check.
		if ok, err := g.isAncestor(ctx, repo, base, orphan); err != nil || ok {
			t.Errorf("the ancestry command with a grafts file in place = %v, %v, want false", ok, err)
		}
		if parents := strings.Fields(g.mustText(t, ctx, repo, "rev-list", "--parents", "-1", orphan)); len(parents) != 1 {
			t.Errorf("rev-list through the package reports the parents %q of the orphan, want none", parents[1:])
		}

		// An empty file counts as well: nothing depends on what Git makes of its content.
		writeFile(t, grafts, "")
		attempt("an empty grafts file:")

		// The check reads the repository every time: with the file gone, everything works again.
		if err := os.Remove(grafts); err != nil {
			t.Fatal(err)
		}
		if err := g.CheckGrafts(ctx, repo); err != nil {
			t.Fatalf("CheckGrafts after the file was removed: %v", err)
		}
		if ok, err := g.IsAncestor(ctx, repo, base, orphan); err != nil || ok {
			t.Errorf("IsAncestor without the file = %v, %v, want false", ok, err)
		}
		cand, err := g.Snapshot(ctx, wt, cs, "refs/bellona/runs/r/candidates/a", "candidate", fixedTime())
		if err != nil {
			t.Fatal(err)
		}
		if err := g.UpdateRef(ctx, repo, integration, cand.Commit, base); err != nil {
			t.Fatal(err)
		}
	})
}

// mustText runs one Git command through the package's own invocation, as every
// operation does, and fails the test on an error.
func (g *Git) mustText(t *testing.T, ctx context.Context, dir string, args ...string) string {
	t.Helper()
	out, err := g.text(ctx, dir, nil, args...)
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return out
}
