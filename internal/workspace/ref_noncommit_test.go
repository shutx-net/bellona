package workspace

import (
	"testing"

	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// A ref that names a tree or a blob exists although it names no commit (git update-ref accepts
// one below refs/bellona/): CreateRef and Snapshot report it as a ref that exists
// (ErrRefExists) instead of a plain Git failure, so that the engine can tell a ref that is not
// Bellona's from a Git that does not work. ReadRef still says that the ref names no commit.
func TestCreateRefOverARefThatNamesNoCommitIsRefused(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	tree := gitrepo.Git(t, repo, "rev-parse", "HEAD^{tree}")
	blob := gitrepo.Git(t, repo, "rev-parse", "HEAD:README.md")
	for name, object := range map[string]string{"a tree": tree, "a blob": blob} {
		t.Run(name, func(t *testing.T) {
			ref := "refs/bellona/runs/run-0123456789abcdef/candidates/attempt-" + object[:16]
			gitrepo.Git(t, repo, "update-ref", ref, object)

			wantIs(t, g.CreateRef(ctx, repo, ref, base), ErrRefExists)
			if got := gitrepo.Git(t, repo, "rev-parse", ref); got != object {
				t.Errorf("the refused CreateRef moved the ref to %s", got)
			}
			if _, ok, err := g.ReadRef(ctx, repo, ref); err != nil || ok {
				t.Errorf("ReadRef = %v, %v, want a ref that names no commit", ok, err)
			}
			cs, err := g.ChangeSet(ctx, repo, base)
			if err != nil {
				t.Fatal(err)
			}
			_, err = g.Snapshot(ctx, repo, cs, ref, "candidate", fixedTime())
			wantIs(t, err, ErrRefExists)
		})
	}
}
