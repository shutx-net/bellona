package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// refPrefix is the prefix of every ref that this package creates or moves.
const refPrefix = "refs/bellona/"

// indexName is the name of the private index file that ChangeSet keeps in the
// Git directory of the worktree. It stays there: Bellona deletes nothing.
const indexName = "bellona-index"

// Repository describes the user's repository at one moment.
type Repository struct {
	// Root is the top level of the working tree, with symbolic links resolved.
	Root string
	// CommonDir is the absolute Git directory that all worktrees of the
	// repository share.
	CommonDir string
	// Head is the commit that HEAD names.
	Head string
	// HeadRef is the ref that HEAD points at, for example refs/heads/main; it is
	// empty when HEAD is detached.
	HeadRef string
	// Dirty reports a modified or deleted tracked file, or an untracked file that
	// is not ignored. Ignored files do not count.
	Dirty bool
}

// Status says how a path differs from the commit it is compared with.
type Status string

// The statuses. The values are the change statuses of the scope report
// (artifact.ChangeStatus): the caller converts by the string.
const (
	Added       Status = "added"
	Modified    Status = "modified"
	Deleted     Status = "deleted"
	TypeChanged Status = "type_changed"
)

// Change is one path that differs. Path is relative to the top level of the
// working tree, uses "/" and is exactly the name that Git reports, so it may
// hold bytes that are not UTF-8.
type Change struct {
	Path   string
	Status Status
	// Gitlink is true when either side of the change has the mode 160000: a
	// submodule, or a repository inside the working tree, which git add -A
	// records as a gitlink without its content. The commit that a gitlink names
	// need not be in the object store.
	Gitlink bool
}

// WorktreeStatus is the state of a worktree against its HEAD.
type WorktreeStatus struct {
	// Head is the commit that HEAD names.
	Head string
	// Changes are the modified, deleted and type-changed tracked paths and the
	// untracked paths that are not ignored, sorted by path. A path with a staged
	// and an unstaged change appears once, with the status that Status derives from
	// both (Added when either side adds it, which includes an intent-to-add entry
	// of git add -N, else Deleted when either side deletes it, else TypeChanged
	// when either changes the type, else Modified). A tracked path that was removed
	// from the index and still exists is a Deleted entry and an untracked Added
	// entry.
	Changes []Change
}

// ChangeSet is the full change of a worktree relative to a base commit.
type ChangeSet struct {
	// Base is the commit the changes are measured against.
	Base string
	// Head is the commit that HEAD of the worktree names: the base, or the
	// Implementer's own commits.
	Head string
	// Descends reports that Head is the base or a descendant of it.
	Descends bool
	// Changes are the differences between Base and the worktree: the committed
	// changes, the uncommitted changes of tracked files and the untracked files
	// that are not ignored, without renames, sorted by path.
	Changes []Change
	// Tree is the tree of the worktree as that full change set gives it: what a
	// candidate commit holds.
	Tree string
}

// Candidate is a snapshot commit.
type Candidate struct {
	Commit string
	Tree   string
	Parent string
}

// CommitChange is one commit of a range and what it changed.
type CommitChange struct {
	// Commit is the commit.
	Commit string
	// Changes are the differences between the commit and its first parent, without
	// renames, sorted by path; for a commit without a parent they are the whole
	// tree, as additions.
	Changes []Change
}

// Preservation says what of a worktree's work Bellona's refs keep. It is
// computed without changing anything.
type Preservation struct {
	// Head is the commit that HEAD of the worktree names.
	Head string
	// HeadPreserved is true when HEAD is reachable from some ref below
	// refs/bellona/, so that the commits of the worktree survive its removal.
	HeadPreserved bool
	// Changes are the changes of the worktree relative to HEAD, as Status reports
	// them.
	Changes []Change
	// Unpreserved are the paths of Changes, sorted, whose content in the worktree
	// is not what the candidate commit holds at that path: the candidate does not
	// have the path, has other content or another mode there, or the worktree
	// holds something whose identity this package cannot establish without
	// writing. With no candidate it is every path of Changes.
	Unpreserved []string
}

// validObject reports whether s is a full object name: 40 (SHA-1) or 64
// (SHA-256) lowercase hexadecimal digits.
func validObject(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func checkObject(what, s string) error {
	if !validObject(s) {
		return fmt.Errorf("%w: %s %q is not 40 or 64 lowercase hexadecimal digits", ErrInvalidObject, what, s)
	}
	return nil
}

// checkRefName reports whether ref is a plain ref name: slash-separated
// components of letters, digits, '.', '_' and '-', none empty, none starting
// with '.', none ending in ".lock", no "..", and no final '.'. It is a subset of
// what Git accepts, and every name that Bellona builds from its identifiers
// passes it.
func checkRefName(ref string) bool {
	if ref == "" || len(ref) > 255 || strings.Contains(ref, "..") || strings.HasSuffix(ref, ".") {
		return false
	}
	for c := range strings.SplitSeq(ref, "/") {
		if c == "" || c[0] == '.' || strings.HasSuffix(c, ".lock") {
			return false
		}
		for i := 0; i < len(c); i++ {
			b := c[i]
			ok := b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '.' || b == '_' || b == '-'
			if !ok {
				return false
			}
		}
	}
	return true
}

// checkBellonaRef refuses a ref that is not below refs/bellona/ (R-INT-01).
func checkBellonaRef(ref string) error {
	if !strings.HasPrefix(ref, refPrefix) || len(ref) == len(refPrefix) {
		return fmt.Errorf("%w: %q does not start with %s", ErrNotBellonaRef, ref, refPrefix)
	}
	if !checkRefName(ref) {
		return fmt.Errorf("%w: %q is not a plain ref name", ErrNotBellonaRef, ref)
	}
	return nil
}

// checkRefRead refuses a ref name that could be taken for something else than a
// fully qualified ref; a read changes nothing, so it is not limited to Bellona's
// refs.
func checkRefRead(ref string) error {
	if !strings.HasPrefix(ref, "refs/") || !checkRefName(ref) {
		return fmt.Errorf("workspace: %q is not a plain fully qualified ref name", ref)
	}
	return nil
}

// Inspect reports the repository that contains dir: the top level of its
// working tree, its common Git directory, HEAD, the ref HEAD points at and
// whether the working tree is dirty. dir must be absolute. A repository without
// a commit is an error (ErrNoCommit), and so is a bare repository. It changes
// nothing: status runs without optional locks.
func (g *Git) Inspect(ctx context.Context, dir string) (Repository, error) {
	root, err := g.text(ctx, dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return Repository{}, err
	}
	common, err := g.text(ctx, root, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return Repository{}, err
	}
	head, err := g.headCommit(ctx, root)
	if err != nil {
		return Repository{}, err
	}
	headRef, err := g.text(ctx, root, nil, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		// Exit status 1 with -q says that HEAD is not a symbolic ref.
		if code, ok := exitCode(err); !ok || code != 1 {
			return Repository{}, err
		}
		headRef = ""
	}
	st, err := g.Status(ctx, root)
	if err != nil {
		return Repository{}, err
	}
	return Repository{Root: root, CommonDir: common, Head: head, HeadRef: headRef, Dirty: len(st.Changes) > 0}, nil
}

// headCommit returns the commit of HEAD in dir, or ErrNoCommit when HEAD is
// unborn.
func (g *Git) headCommit(ctx context.Context, dir string) (string, error) {
	head, ok, err := g.revParseCommit(ctx, dir, "HEAD")
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: HEAD of %s names no commit", ErrNoCommit, dir)
	}
	return head, nil
}

// revParseCommit resolves rev to a commit. ok is false when it names none
// (exit status 1 of rev-parse --verify -q).
func (g *Git) revParseCommit(ctx context.Context, dir, rev string) (commit string, ok bool, err error) {
	out, err := g.text(ctx, dir, nil, "rev-parse", "--verify", "-q", rev+"^{commit}")
	if err != nil {
		if code, isExit := exitCode(err); isExit && code == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	if !validObject(out) {
		return "", false, fmt.Errorf("workspace: git rev-parse printed %q for %s, which is not an object name", out, rev)
	}
	return out, true, nil
}

// requireCommit fails with ErrInvalidObject unless id names a commit that the
// repository holds.
func (g *Git) requireCommit(ctx context.Context, repo, id string) error {
	_, ok, err := g.revParseCommit(ctx, repo, id)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: %s is not a commit of %s", ErrInvalidObject, id, repo)
	}
	return nil
}

// ReadRef returns the commit that ref names, and false when the ref does not
// exist. repo is the top level of the repository or of one of its worktrees. A
// read changes nothing, so any fully qualified plain ref name is accepted, not
// only a Bellona ref.
func (g *Git) ReadRef(ctx context.Context, repo, ref string) (commit string, ok bool, err error) {
	if err := checkRefRead(ref); err != nil {
		return "", false, err
	}
	return g.revParseCommit(ctx, repo, ref)
}

// CreateRef creates ref at commit and fails when it exists. It returns nil
// when the ref exists already at that same commit, so a repeated call is
// harmless, and ErrRefExists when it exists at another commit or names an
// object that is not a commit (a tree or a blob, which git update-ref accepts
// below refs/bellona/). ref must be a Bellona ref (ErrNotBellonaRef) and commit
// a commit of the repository.
func (g *Git) CreateRef(ctx context.Context, repo, ref, commit string) error {
	if err := checkBellonaRef(ref); err != nil {
		return err
	}
	if err := checkObject("commit", commit); err != nil {
		return err
	}
	if err := g.requireCommit(ctx, repo, commit); err != nil {
		return err
	}
	// An empty old value means "the ref must not exist". --no-deref makes the
	// update act on the ref itself, never on what a symbolic ref points at.
	_, err := g.run(ctx, repo, nil, "update-ref", "--no-deref", ref, commit, "")
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrGit) {
		return err
	}
	cur, ok, readErr := g.revParseCommit(ctx, repo, ref)
	switch {
	case readErr != nil:
		return err
	case ok && cur == commit:
		return nil
	case ok:
		return fmt.Errorf("%w: %s is at %s, not %s", ErrRefExists, ref, cur, commit)
	}
	// A ref that names no commit may still exist: it names a tree or a blob.
	if obj, probe := g.text(ctx, repo, nil, "rev-parse", "--verify", "-q", ref); probe == nil {
		return fmt.Errorf("%w: %s names %s, which is not a commit", ErrRefExists, ref, obj)
	}
	return err
}

// UpdateRef moves ref from oldCommit to newCommit as a compare-and-swap: it
// fails with ErrRefMoved, and leaves the ref as it is, when the ref is not at
// oldCommit. ref must be a Bellona ref. Whether the move is a fast-forward is
// the caller's business (R-INT-10); it fails with ErrGrafts, before it touches
// the ref, in a repository that has a grafts file, because the caller's answer
// about the ancestry cannot be trusted there.
func (g *Git) UpdateRef(ctx context.Context, repo, ref, newCommit, oldCommit string) error {
	if err := checkBellonaRef(ref); err != nil {
		return err
	}
	if err := checkObject("new commit", newCommit); err != nil {
		return err
	}
	if err := checkObject("old commit", oldCommit); err != nil {
		return err
	}
	if err := g.CheckGrafts(ctx, repo); err != nil {
		return err
	}
	if err := g.requireCommit(ctx, repo, newCommit); err != nil {
		return err
	}
	_, err := g.run(ctx, repo, nil, "update-ref", "--no-deref", ref, newCommit, oldCommit)
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrGit) {
		return err
	}
	cur, ok, readErr := g.revParseCommit(ctx, repo, ref)
	if readErr == nil && (!ok || cur != oldCommit) {
		return fmt.Errorf("%w: %s is at %q, not %s", ErrRefMoved, ref, cur, oldCommit)
	}
	return err
}

// graftsPath is the file that Git reads grafts from by default, relative to the
// common Git directory. It is joined to the common directory here instead of being
// asked for with rev-parse --git-path, which would answer with GIT_GRAFT_FILE, the
// empty file that every invocation reads its grafts from.
var graftsPath = filepath.Join("info", "grafts")

// CheckGrafts fails with ErrGrafts when the repository that contains dir (the
// top level of the repository or of one of its worktrees) has a grafts file. Git
// reads one whatever the replace settings are and lets it give any commit other
// parents. Bellona's own invocations never read it (GIT_GRAFT_FILE=/dev/null), so
// the file cannot change what Bellona judges; it is refused because the user's own
// Git shows a different history than the one Bellona works on. The file is
// info/grafts in the common Git directory that every worktree shares; any entry at
// that path counts, an
// empty file included, so that the answer does not depend on what Git makes of
// its content. Every operation that judges history calls it first; the engine
// also calls it when it creates a Run.
func (g *Git) CheckGrafts(ctx context.Context, dir string) error {
	common, err := g.text(ctx, dir, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(common) {
		return fmt.Errorf("workspace: git rev-parse printed %q for the common Git directory, which is not an absolute path", common)
	}
	path := filepath.Join(common, graftsPath)
	switch _, err := os.Lstat(path); {
	case err == nil:
		return fmt.Errorf("%w: %s; Git lets it rewrite the history that Bellona judges, so it must not exist", ErrGrafts, path)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("workspace: inspect %s: %w", path, err)
	}
}

// IsAncestor reports whether ancestor is an ancestor of descendant, or the same
// commit, by the real parents of the commits: replace refs are not read, and a
// repository that has a grafts file is an error (ErrGrafts).
func (g *Git) IsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	if err := checkObject("ancestor", ancestor); err != nil {
		return false, err
	}
	if err := checkObject("descendant", descendant); err != nil {
		return false, err
	}
	if err := g.CheckGrafts(ctx, repo); err != nil {
		return false, err
	}
	return g.isAncestor(ctx, repo, ancestor, descendant)
}

// isAncestor is IsAncestor for arguments that are checked and a repository that
// the caller has checked for a grafts file.
func (g *Git) isAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	_, err := g.run(ctx, repo, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if code, ok := exitCode(err); ok && code == 1 {
		return false, nil
	}
	return false, err
}

// TreeOf returns the tree of a commit.
func (g *Git) TreeOf(ctx context.Context, repo, commit string) (string, error) {
	if err := checkObject("commit", commit); err != nil {
		return "", err
	}
	tree, err := g.text(ctx, repo, nil, "rev-parse", "--verify", commit+"^{tree}")
	if err != nil {
		return "", err
	}
	if !validObject(tree) {
		return "", fmt.Errorf("workspace: git rev-parse printed %q for the tree of %s", tree, commit)
	}
	return tree, nil
}

// FirstParent returns the first parent of a commit. A commit without a parent is
// an error that matches ErrNoCommit.
func (g *Git) FirstParent(ctx context.Context, repo, commit string) (string, error) {
	if err := checkObject("commit", commit); err != nil {
		return "", err
	}
	parent, ok, err := g.revParseCommit(ctx, repo, commit+"^1")
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: %s has no parent", ErrNoCommit, commit)
	}
	return parent, nil
}

// Diff lists the paths that differ between the trees of two commits, without
// renames, sorted by path. A moved gitlink is always a change, whatever
// diff.ignoreSubmodules or .gitmodules say.
func (g *Git) Diff(ctx context.Context, repo, from, to string) ([]Change, error) {
	if err := checkObject("from commit", from); err != nil {
		return nil, err
	}
	if err := checkObject("to commit", to); err != nil {
		return nil, err
	}
	out, err := g.run(ctx, repo, nil, append([]string{"diff"}, append(rawDiffOptions, from, to)...)...)
	if err != nil {
		return nil, err
	}
	return parseRaw(out)
}

// rawDiffOptions make a diff or diff-tree print one machine-readable record per
// changed path: no renames (a rename would be a deletion and an addition), no
// external diff driver, no ignored submodule, and unabbreviated object names.
var rawDiffOptions = []string{"--raw", "-z", "--no-renames", "--no-ext-diff", "--ignore-submodules=none", "--no-abbrev"}

// AddWorktree creates a detached worktree of the repository at path, checked out
// at commit; Git creates the parent directories. repo is the top level of the
// repository and path must be absolute and clean. It refuses a path inside the
// repository's working tree or Git directory (ErrInsideRepository). A path that
// exists is accepted, and nothing is done, only when it is the top level of a
// worktree of this repository whose HEAD is commit and that has no change;
// every other existing path is ErrWorktreeConflict.
func (g *Git) AddWorktree(ctx context.Context, repo, path, commit string) error {
	if err := checkObject("commit", commit); err != nil {
		return err
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("workspace: the worktree path %q is not absolute and clean", path)
	}
	top, err := g.text(ctx, repo, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	common, err := g.text(ctx, repo, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	resolved, err := resolveExisting(path)
	if err != nil {
		return fmt.Errorf("workspace: resolve %s: %w", path, err)
	}
	for _, inside := range []string{top, common} {
		if within(resolved, realPath(inside)) {
			return fmt.Errorf("%w: %s lies in %s", ErrInsideRepository, path, inside)
		}
	}
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		return g.checkExistingWorktree(ctx, path, resolved, common, commit, info)
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("workspace: inspect %s: %w", path, err)
	}
	// Git copies the user's sparse-checkout settings into a new worktree unless
	// core.sparseCheckout is off for the command.
	_, err = g.do(ctx, invocation{dir: top, config: fullCheckout}, "worktree", "add", "--detach", path, commit)
	return err
}

// worktreeConflict is the error for a path that is not the worktree asked for.
func worktreeConflict(path, why string) error {
	return fmt.Errorf("%w: %s %s", ErrWorktreeConflict, path, why)
}

// checkMembership returns ErrWorktreeConflict unless path, an existing
// directory whose symbolic links resolve to resolved, is the top level of a
// working tree whose common Git directory is common. Git failing in it is a
// conflict too: it is no worktree. A cancelled context is not.
func (g *Git) checkMembership(ctx context.Context, path, resolved, common string) error {
	notWorktree := func(err error) error {
		if errors.Is(err, ErrGit) {
			return worktreeConflict(path, "is not a worktree of the repository")
		}
		return err
	}
	top, err := g.text(ctx, path, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return notWorktree(err)
	}
	if realPath(top) != resolved {
		return worktreeConflict(path, "is not the top level of a worktree")
	}
	theirs, err := g.text(ctx, path, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return notWorktree(err)
	}
	if realPath(theirs) != realPath(common) {
		return worktreeConflict(path, "belongs to another repository")
	}
	return nil
}

// checkExistingWorktree accepts an existing path as the worktree that
// AddWorktree would have created, or returns ErrWorktreeConflict.
func (g *Git) checkExistingWorktree(ctx context.Context, path, resolved, common, commit string, info fs.FileInfo) error {
	if !info.IsDir() {
		return worktreeConflict(path, "is not a directory")
	}
	if err := g.checkMembership(ctx, path, resolved, common); err != nil {
		return err
	}
	// Anything that Git cannot read is a conflict; a cancelled context is not.
	notWorktree := func(err error) error {
		if errors.Is(err, ErrGit) {
			return worktreeConflict(path, "is not a worktree of the repository")
		}
		return err
	}
	head, ok, err := g.revParseCommit(ctx, path, "HEAD")
	if err != nil {
		return notWorktree(err)
	}
	if !ok || head != commit {
		return worktreeConflict(path, "is at "+head+", not at the commit")
	}
	st, err := g.Status(ctx, path)
	if err != nil {
		return notWorktree(err)
	}
	if len(st.Changes) > 0 {
		return worktreeConflict(path, "has changes")
	}
	return nil
}

// ChangeSet determines what the worktree changed relative to base: the commits
// of the worktree's own HEAD, the uncommitted changes of tracked files and the
// untracked files that are not ignored. It works in a private index file in the
// worktree's Git directory (bellona-index, left in place afterwards), so the
// worktree's own index and files are unchanged. base must be a commit of the
// repository. Descends is judged by the real parents of the commits (replace refs
// are not read), and a repository that has a grafts file is an error (ErrGrafts).
func (g *Git) ChangeSet(ctx context.Context, worktree, base string) (ChangeSet, error) {
	if err := checkObject("base commit", base); err != nil {
		return ChangeSet{}, err
	}
	if err := g.CheckGrafts(ctx, worktree); err != nil {
		return ChangeSet{}, err
	}
	head, err := g.headCommit(ctx, worktree)
	if err != nil {
		return ChangeSet{}, err
	}
	descends := head == base
	if !descends {
		if descends, err = g.isAncestor(ctx, worktree, base, head); err != nil {
			return ChangeSet{}, err
		}
	}
	gitDir, err := g.text(ctx, worktree, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return ChangeSet{}, err
	}
	// The private index is read and written with the sparse-checkout settings off,
	// so that every path of HEAD is in it and a path outside the user's cone is
	// seen like any other.
	inv := invocation{dir: worktree, config: fullCheckout, env: []string{"GIT_INDEX_FILE=" + filepath.Join(gitDir, indexName)}}
	if _, err := g.do(ctx, inv, "read-tree", "HEAD"); err != nil {
		return ChangeSet{}, err
	}
	if _, err := g.do(ctx, inv, "add", "-A"); err != nil {
		return ChangeSet{}, err
	}
	if err := g.stageSkippedGitlinks(ctx, inv); err != nil {
		return ChangeSet{}, err
	}
	out, err := g.do(ctx, inv, append([]string{"diff", "--cached"}, append(rawDiffOptions, base)...)...)
	if err != nil {
		return ChangeSet{}, err
	}
	changes, err := parseRaw(out)
	if err != nil {
		return ChangeSet{}, err
	}
	treeOut, err := g.do(ctx, inv, "write-tree")
	if err != nil {
		return ChangeSet{}, err
	}
	tree := strings.TrimSuffix(string(treeOut), "\n")
	if !validObject(tree) {
		return ChangeSet{}, fmt.Errorf("workspace: git write-tree printed %q", tree)
	}
	return ChangeSet{Base: base, Head: head, Descends: descends, Changes: changes, Tree: tree}, nil
}

// stageSkippedGitlinks makes up for a gitlink that git add -A left out. Git 2.54
// and later skip a submodule whose entry in .gitmodules says ignore = all (add
// prints a hint and stages nothing, and the --ignore-submodules option that the
// diffs get does not reach add), so a submodule that the worktree moved to
// another commit would be missing from the index, the change set and the
// candidate while the worktree, and every check run in it, holds the new commit.
// What add left is what diff-files still finds between the private index and the
// worktree for a gitlink, ignoring changes inside the submodule (those are
// neither staged by add nor a change of the gitlink). Each such gitlink is
// staged explicitly (add -f, with the path taken literally), and one that is
// still left afterwards is an error: a change must not be hidden.
func (g *Git) stageSkippedGitlinks(ctx context.Context, inv invocation) error {
	left, err := g.leftGitlinks(ctx, inv)
	if err != nil || len(left) == 0 {
		return err
	}
	literal := inv
	literal.env = append(slices.Clone(inv.env), "GIT_LITERAL_PATHSPECS=1")
	for _, c := range left {
		if c.Status == Deleted {
			// add -A stages the removal of an ignored submodule; one that it did not
			// is not guessed at and is reported below.
			continue
		}
		if _, err := g.do(ctx, literal, "add", "-f", "--", c.Path); err != nil {
			return err
		}
	}
	if left, err = g.leftGitlinks(ctx, inv); err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("workspace: git add left the gitlink %q out of the index", left[0].Path)
	}
	return nil
}

// leftGitlinks returns the gitlinks that differ between the private index and
// the worktree, not counting changes inside the submodule.
func (g *Git) leftGitlinks(ctx context.Context, inv invocation) ([]Change, error) {
	out, err := g.do(ctx, inv, "diff-files", "--raw", "-z", "--no-renames", "--ignore-submodules=dirty", "--no-abbrev")
	if err != nil {
		return nil, err
	}
	changes, err := parseRaw(out)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(changes, func(c Change) bool { return !c.Gitlink }), nil
}

// Snapshot creates the candidate commit of a change set: a commit with the
// change set's tree and its HEAD as the parent, authored and committed by
// Bellona at when, without signing and without hooks. It then anchors the commit
// with ref, which must be a Bellona ref that does not exist yet or that already
// names this very commit, so a repeated call with the same change set, message
// and time returns the same commit. The change set's HEAD must descend from its
// base (ErrNotDescendant), and the repository must have no grafts file
// (ErrGrafts, checked again here because the change set may be older than the
// file). worktree is a directory of the repository; the objects go to the shared
// object store.
func (g *Git) Snapshot(ctx context.Context, worktree string, cs ChangeSet, ref, message string, when time.Time) (Candidate, error) {
	if err := checkBellonaRef(ref); err != nil {
		return Candidate{}, err
	}
	if err := checkObject("tree", cs.Tree); err != nil {
		return Candidate{}, err
	}
	if err := checkObject("HEAD", cs.Head); err != nil {
		return Candidate{}, err
	}
	switch {
	case !cs.Descends:
		return Candidate{}, fmt.Errorf("%w: %s is not based on %s", ErrNotDescendant, cs.Head, cs.Base)
	case strings.ContainsRune(message, 0):
		return Candidate{}, errors.New("workspace: the commit message holds a NUL byte")
	case when.Unix() < 0:
		return Candidate{}, fmt.Errorf("workspace: the commit time %s is before 1970", when.UTC().Format(time.RFC3339))
	}
	if err := g.CheckGrafts(ctx, worktree); err != nil {
		return Candidate{}, err
	}
	date := fmt.Sprintf("@%d +0000", when.Unix())
	env := []string{"GIT_AUTHOR_DATE=" + date, "GIT_COMMITTER_DATE=" + date}
	commit, err := g.text(ctx, worktree, env, "commit-tree", "-p", cs.Head, "--no-gpg-sign", "-m", message, cs.Tree)
	if err != nil {
		return Candidate{}, err
	}
	if !validObject(commit) {
		return Candidate{}, fmt.Errorf("workspace: git commit-tree printed %q", commit)
	}
	if err := g.CreateRef(ctx, worktree, ref, commit); err != nil {
		return Candidate{}, err
	}
	return Candidate{Commit: commit, Tree: cs.Tree, Parent: cs.Head}, nil
}

// Status reports the state of the worktree against its HEAD without taking the
// optional locks that would let Git refresh its index, so it changes nothing.
// The worktree may be the user's own.
func (g *Git) Status(ctx context.Context, worktree string) (WorktreeStatus, error) {
	out, err := g.run(ctx, worktree, []string{"GIT_OPTIONAL_LOCKS=0"},
		"status", "--porcelain=v2", "-z", "--branch", "--no-ahead-behind", "--untracked-files=all", "--no-renames", "--ignore-submodules=none")
	if err != nil {
		return WorktreeStatus{}, err
	}
	return parseStatus(out)
}

// CommitChanges lists every commit of base..head in history order (parents
// before children: rev-list --reverse --topo-order), each with its changes
// against its first parent, so that a change that a later commit undoes is seen.
// An empty range gives an empty list. head must be base or a descendant of it
// (ErrNotDescendant), and the range may hold at most limit commits
// (ErrTooManyCommits; a limit of 0 allows none). Both commits must be commits of
// the repository. The range is the real one: replace refs are not read, and a
// repository that has a grafts file is an error (ErrGrafts).
func (g *Git) CommitChanges(ctx context.Context, repo, base, head string, limit int) ([]CommitChange, error) {
	if err := checkObject("base commit", base); err != nil {
		return nil, err
	}
	if err := checkObject("head commit", head); err != nil {
		return nil, err
	}
	if limit < 0 {
		return nil, fmt.Errorf("workspace: the commit limit %d is negative", limit)
	}
	if err := g.CheckGrafts(ctx, repo); err != nil {
		return nil, err
	}
	for _, c := range []string{base, head} {
		if err := g.requireCommit(ctx, repo, c); err != nil {
			return nil, err
		}
	}
	descends, err := g.isAncestor(ctx, repo, base, head)
	if err != nil {
		return nil, err
	}
	if !descends {
		return nil, fmt.Errorf("%w: %s is not based on %s", ErrNotDescendant, head, base)
	}
	// One commit more than the limit tells that there are too many; with
	// --reverse Git applies the count before it reverses, and the list is used
	// only when it holds at most limit commits, which is then the whole range.
	args := []string{"rev-list", "--parents", "--topo-order", "--reverse"}
	if limit < math.MaxInt32 {
		args = append(args, "--max-count="+strconv.Itoa(limit+1))
	}
	out, err := g.text(ctx, repo, nil, append(args, base+".."+head)...)
	if err != nil {
		return nil, err
	}
	var lines []string
	if out != "" {
		lines = strings.Split(out, "\n")
	}
	if len(lines) > limit {
		return nil, fmt.Errorf("%w: %s..%s holds more than %d commits", ErrTooManyCommits, base, head, limit)
	}
	commits := make([]CommitChange, 0, len(lines))
	for _, line := range lines {
		ids := strings.Fields(line)
		if len(ids) == 0 || slices.ContainsFunc(ids, func(id string) bool { return !validObject(id) }) {
			return nil, fmt.Errorf("workspace: git rev-list printed %q", line)
		}
		// A commit is compared with its first parent by naming both trees: the
		// one-commit form prints nothing for a merge. A commit without a parent
		// is compared with the empty tree.
		args := []string{"diff-tree", "-r"}
		args = append(args, rawDiffOptions...)
		if len(ids) == 1 {
			args = append(args, "--root", "--no-commit-id", ids[0])
		} else {
			args = append(args, ids[1], ids[0])
		}
		diff, err := g.run(ctx, repo, nil, args...)
		if err != nil {
			return nil, err
		}
		changes, err := parseRaw(diff)
		if err != nil {
			return nil, err
		}
		commits = append(commits, CommitChange{Commit: ids[0], Changes: changes})
	}
	return commits, nil
}

// CheckWorktree verifies that worktree, an absolute clean path, is a worktree
// that belongs to the repository: a directory (not a symbolic link) that is the
// top level of a working tree, whose common Git directory is the repository's
// (symbolic links resolved), and whose own Git directory is a linked worktree's
// of that repository that records this very path. Anything else, such as a
// worktree of another repository, the repository's own working tree, a worktree
// whose .git file was rewritten to name another Git directory, or a path that
// does not exist, is ErrWorktreeConflict. repo is the top level of the
// repository or of one of its worktrees. It reads and changes nothing.
func (g *Git) CheckWorktree(ctx context.Context, repo, worktree string) error {
	if !filepath.IsAbs(worktree) || filepath.Clean(worktree) != worktree {
		return fmt.Errorf("workspace: the worktree path %q is not absolute and clean", worktree)
	}
	common, err := g.text(ctx, repo, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	info, err := os.Lstat(worktree)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return worktreeConflict(worktree, "does not exist")
	case err != nil:
		return fmt.Errorf("workspace: inspect %s: %w", worktree, err)
	case !info.IsDir():
		return worktreeConflict(worktree, "is not a directory")
	}
	resolved, err := resolveExisting(worktree)
	if err != nil {
		return fmt.Errorf("workspace: resolve %s: %w", worktree, err)
	}
	if err := g.checkMembership(ctx, worktree, resolved, common); err != nil {
		return err
	}
	// The top level and the common directory name the repository. Which
	// worktree of it the directory is follows from its own Git directory: it must
	// be <common>/worktrees/<name> and must record this path, or a rewritten .git
	// file could make the directory stand for the repository's own working tree
	// or for another worktree.
	notWorktree := func(err error) error {
		if errors.Is(err, ErrGit) {
			return worktreeConflict(worktree, "is not a worktree of the repository")
		}
		return err
	}
	gitDir, err := g.text(ctx, worktree, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return notWorktree(err)
	}
	admin := realPath(gitDir)
	if filepath.Dir(admin) != filepath.Join(realPath(common), "worktrees") {
		return worktreeConflict(worktree, "is not a linked worktree of the repository")
	}
	recorded, err := os.ReadFile(filepath.Clean(filepath.Join(admin, "gitdir")))
	if err != nil {
		return worktreeConflict(worktree, "has a Git directory that does not record where the worktree is")
	}
	where := strings.TrimRight(string(recorded), "\r\n")
	if !filepath.IsAbs(where) {
		where = filepath.Join(admin, where)
	}
	if realPath(where) != realPath(filepath.Join(resolved, ".git")) {
		return worktreeConflict(worktree, "has a Git directory that belongs to another path")
	}
	return nil
}

// Preservation reports what Bellona's refs keep of the worktree's work, without
// writing an index, an object or a ref: Git runs with GIT_OPTIONAL_LOCKS=0 and
// hash-object runs without -w. candidate is the candidate commit that was made
// of the worktree, or empty when there is none; it must be a commit of the
// repository. A path is preserved when the worktree and the candidate hold the
// same thing at it: for a file the same mode and the object that git add would
// record (the filters of the package comment apply), for a symbolic link the
// same target, for a path that the worktree lacks that the candidate lacks it
// too. A repository inside the worktree is compared by the commit of its HEAD,
// which is no proof that the candidate's repository holds that commit. What
// cannot be established, such as a path that is neither a file nor a symbolic
// link nor a repository, or a file that cannot be read, is unpreserved; so is a
// file whose executable bit differs on a file system that does not keep one
// while core.fileMode is off.
func (g *Git) Preservation(ctx context.Context, worktree, candidate string) (Preservation, error) {
	if candidate != "" {
		if err := checkObject("candidate commit", candidate); err != nil {
			return Preservation{}, err
		}
	}
	readOnly := []string{"GIT_OPTIONAL_LOCKS=0"}
	// Paths are relative to the top level, and so are the commands that follow.
	top, err := g.text(ctx, worktree, readOnly, "rev-parse", "--show-toplevel")
	if err != nil {
		return Preservation{}, err
	}
	if candidate != "" {
		if err := g.requireCommit(ctx, top, candidate); err != nil {
			return Preservation{}, err
		}
	}
	st, err := g.Status(ctx, top)
	if err != nil {
		return Preservation{}, err
	}
	refs, err := g.text(ctx, top, readOnly, "for-each-ref", "--contains", st.Head, "--count=1", "--format=%(refname)", refPrefix)
	if err != nil {
		return Preservation{}, err
	}
	unpreserved, err := g.unpreservedPaths(ctx, top, candidate, st.Changes)
	if err != nil {
		return Preservation{}, err
	}
	return Preservation{Head: st.Head, HeadPreserved: refs != "", Changes: st.Changes, Unpreserved: unpreserved}, nil
}

// worktreeEntry is what a worktree holds at one path.
type worktreeEntry struct {
	// state is entryAbsent (nothing a commit could hold), entryKnown (mode and
	// object are set) or entryUnknown (something that this package cannot
	// identify without writing).
	state  int
	mode   string
	object string
	// link is the target of a symbolic link, file is true for a regular file and
	// nested for a repository inside the worktree; they say how object is found.
	link   string
	file   bool
	nested bool
}

const (
	entryAbsent = iota
	entryKnown
	entryUnknown
)

// unpreservedPaths returns the sorted paths of changes whose content differs
// from the candidate's (see Preservation).
func (g *Git) unpreservedPaths(ctx context.Context, top, candidate string, changes []Change) ([]string, error) {
	seen := make(map[string]bool, len(changes))
	paths := make([]string, 0, len(changes))
	for _, c := range changes {
		if !seen[c.Path] {
			seen[c.Path] = true
			paths = append(paths, c.Path)
		}
	}
	if candidate == "" || len(paths) == 0 {
		return paths, nil
	}
	readOnly := []string{"GIT_OPTIONAL_LOCKS=0"}

	// What the worktree holds, read from the file system, and the object names of
	// what it holds, computed by Git without writing.
	work := make(map[string]*worktreeEntry, len(paths))
	var files []string
	for _, p := range paths {
		e := lstatEntry(top, p)
		work[p] = e
		if e.file {
			files = append(files, p)
		}
	}
	hashes, err := g.hashFiles(ctx, top, files)
	if err != nil {
		return nil, err
	}
	for p, e := range work {
		switch {
		case e.state != entryKnown:
		case e.file:
			if e.object = hashes[p]; e.object == "" {
				e.state = entryUnknown
			}
		case e.mode == "120000":
			out, err := g.do(ctx, invocation{dir: top, env: readOnly, stdin: []byte(e.link)}, "hash-object", "-t", "blob", "--stdin")
			if err != nil {
				return nil, err
			}
			if e.object = strings.TrimSuffix(string(out), "\n"); !validObject(e.object) {
				return nil, fmt.Errorf("workspace: git hash-object printed %q", e.object)
			}
		case e.nested:
			head, err := g.headCommit(ctx, filepath.Join(top, filepath.FromSlash(p)))
			if errors.Is(err, ErrGit) || errors.Is(err, ErrNoCommit) {
				e.state = entryUnknown
			} else if err != nil {
				return nil, err
			}
			e.object = head
		}
	}

	// What the candidate holds at those paths.
	held := make(map[string]treeEntry, len(paths))
	for _, batch := range batches(paths) {
		env := []string{"GIT_OPTIONAL_LOCKS=0", "GIT_LITERAL_PATHSPECS=1"}
		out, err := g.run(ctx, top, env, append([]string{"ls-tree", "-r", "-z", "--full-tree", candidate, "--"}, batch...)...)
		if err != nil {
			return nil, err
		}
		entries, err := parseTree(out)
		if err != nil {
			return nil, err
		}
		for p, e := range entries {
			held[p] = e
		}
	}

	unpreserved := []string{}
	for _, p := range paths {
		e, there := work[p], held[p]
		switch e.state {
		case entryAbsent:
			if there != (treeEntry{}) {
				unpreserved = append(unpreserved, p)
			}
		case entryKnown:
			if there.mode != e.mode || there.object != e.object {
				unpreserved = append(unpreserved, p)
			}
		default:
			unpreserved = append(unpreserved, p)
		}
	}
	return unpreserved, nil
}

// lstatEntry looks at path below top without following a symbolic link.
func lstatEntry(top, path string) *worktreeEntry {
	if !filepath.IsLocal(filepath.FromSlash(path)) {
		return &worktreeEntry{state: entryUnknown}
	}
	abs := filepath.Join(top, filepath.FromSlash(path))
	info, err := os.Lstat(abs)
	switch {
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		return &worktreeEntry{state: entryAbsent}
	case err != nil:
		return &worktreeEntry{state: entryUnknown}
	}
	switch mode := info.Mode(); {
	case mode&fs.ModeSymlink != 0:
		target, err := os.Readlink(abs)
		if err != nil || target == "" {
			return &worktreeEntry{state: entryUnknown}
		}
		return &worktreeEntry{state: entryKnown, mode: "120000", link: target}
	case mode.IsRegular():
		m := "100644"
		if mode.Perm()&0o100 != 0 {
			m = "100755"
		}
		return &worktreeEntry{state: entryKnown, mode: m, file: true}
	case mode.IsDir():
		// A directory is something a commit can hold only as a repository of its
		// own; a directory without one holds files that are changes of their own.
		if _, err := os.Lstat(filepath.Join(abs, ".git")); err != nil {
			return &worktreeEntry{state: entryAbsent}
		}
		return &worktreeEntry{state: entryKnown, mode: gitlinkMode, nested: true}
	}
	return &worktreeEntry{state: entryUnknown}
}

// hashFiles returns the object name that git add would record for each regular
// file of the worktree, computed without writing (hash-object without -w). A file
// that Git cannot hash has no entry in the result.
func (g *Git) hashFiles(ctx context.Context, top string, files []string) (map[string]string, error) {
	hashes := make(map[string]string, len(files))
	env := []string{"GIT_OPTIONAL_LOCKS=0"}
	hash := func(paths []string) ([]string, error) {
		out, err := g.run(ctx, top, env, append([]string{"hash-object", "--"}, paths...)...)
		if err != nil {
			return nil, err
		}
		ids := strings.Fields(string(out))
		if len(ids) != len(paths) || slices.ContainsFunc(ids, func(id string) bool { return !validObject(id) }) {
			return nil, fmt.Errorf("workspace: git hash-object printed %d object names for %d files", len(ids), len(paths))
		}
		return ids, nil
	}
	for _, batch := range batches(files) {
		ids, err := hash(batch)
		switch {
		case err == nil:
			for i, p := range batch {
				hashes[p] = ids[i]
			}
		case errors.Is(err, ErrGit):
			// One file that cannot be read fails the whole call; hash them one by
			// one, so that only that file is unidentified.
			for _, p := range batch {
				one, err := hash([]string{p})
				switch {
				case err == nil:
					hashes[p] = one[0]
				case !errors.Is(err, ErrGit):
					return nil, err
				}
			}
		default:
			return nil, err
		}
	}
	return hashes, nil
}

// treeEntry is an entry of a tree as ls-tree prints it.
type treeEntry struct {
	mode   string
	object string
}

// parseTree reads the output of git ls-tree -r -z: "<mode> <type> <object>" and
// a tab, then the path, each entry ended by NUL.
func parseTree(out []byte) (map[string]treeEntry, error) {
	entries := map[string]treeEntry{}
	for rec := range strings.SplitSeq(string(out), "\x00") {
		if rec == "" {
			continue
		}
		meta, path, ok := strings.Cut(rec, "\t")
		fields := strings.Fields(meta)
		if !ok || path == "" || len(fields) != 3 || !validMode(fields[0]) || !validObject(fields[2]) {
			return nil, fmt.Errorf("workspace: git ls-tree printed a malformed entry %q", rec)
		}
		entries[path] = treeEntry{mode: fields[0], object: fields[2]}
	}
	return entries, nil
}

// Limits of one command line that lists paths: far below what the system allows,
// so that a worktree with thousands of changes needs several calls and no call
// fails for the length of its arguments.
const (
	batchPaths = 256
	batchBytes = 64 << 10
)

// batches splits paths into runs that fit one command line.
func batches(paths []string) [][]string {
	var out [][]string
	start, size := 0, 0
	for i, p := range paths {
		if i > start && (i-start >= batchPaths || size+len(p) > batchBytes) {
			out = append(out, paths[start:i])
			start, size = i, 0
		}
		size += len(p) + 1
	}
	if start < len(paths) {
		out = append(out, paths[start:])
	}
	return out
}

// gitlinkMode is the mode of a gitlink entry: a submodule, or a repository
// inside the working tree.
const gitlinkMode = "160000"

// parseRaw reads the output of git diff --raw -z --no-renames, or of the same
// options of diff-tree: for each path a record ":<mode> <mode> <object>
// <object> <letter>" ended by NUL, then the path ended by NUL.
func parseRaw(out []byte) ([]Change, error) {
	fields := strings.Split(string(out), "\x00")
	if len(fields) > 0 && fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	if len(fields)%2 != 0 {
		return nil, fmt.Errorf("workspace: git diff printed an odd number of fields (%d)", len(fields))
	}
	changes := make([]Change, 0, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		path := fields[i+1]
		record, ok := strings.CutPrefix(fields[i], ":")
		parts := strings.Split(record, " ")
		if !ok || len(parts) != 5 || !validMode(parts[0]) || !validMode(parts[1]) {
			return nil, fmt.Errorf("workspace: git diff printed a malformed record %q for %q", fields[i], path)
		}
		st, err := statusOfLetter(parts[4])
		if err != nil {
			return nil, fmt.Errorf("workspace: git diff reported %q: %w", path, err)
		}
		if path == "" {
			return nil, errors.New("workspace: git diff reported an empty path")
		}
		changes = append(changes, Change{Path: path, Status: st, Gitlink: parts[0] == gitlinkMode || parts[1] == gitlinkMode})
	}
	sortChanges(changes)
	return changes, nil
}

// validMode reports whether s is a mode as diff --raw prints it: six octal digits.
func validMode(s string) bool {
	if len(s) != 6 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '7' {
			return false
		}
	}
	return true
}

// statusOfLetter maps the letter of --raw. Only A, M, D and T occur
// without renames and copies; an unmerged or unknown letter is an error.
func statusOfLetter(letter string) (Status, error) {
	switch letter {
	case "A":
		return Added, nil
	case "M":
		return Modified, nil
	case "D":
		return Deleted, nil
	case "T":
		return TypeChanged, nil
	}
	return "", fmt.Errorf("unsupported change letter %q", letter)
}

// parseStatus reads the output of git status --porcelain=v2 -z --branch: header
// lines, ordinary changed entries and untracked entries. A renamed or copied
// entry, an unmerged one, an ignored one or anything else is an error, because
// the command asks for none of them.
func parseStatus(out []byte) (WorktreeStatus, error) {
	var head string
	changes := []Change{}
	for rec := range strings.SplitSeq(string(out), "\x00") {
		switch {
		case rec == "":
		case strings.HasPrefix(rec, "# "):
			if oid, ok := strings.CutPrefix(rec, "# branch.oid "); ok {
				head = oid
			}
		case strings.HasPrefix(rec, "? "):
			// With --untracked-files=all a directory is listed, with a trailing
			// slash, only when it is a repository of its own: that is a gitlink once
			// git add -A records it, and it is reported under the name that the
			// change set gives it.
			path, nested := strings.CutSuffix(rec[2:], "/")
			if path == "" {
				return WorktreeStatus{}, fmt.Errorf("workspace: git status printed a malformed entry %q", rec)
			}
			changes = append(changes, Change{Path: path, Status: Added, Gitlink: nested})
		case strings.HasPrefix(rec, "1 "):
			// 1 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <path>: the path is the rest.
			fields := strings.SplitN(rec, " ", 9)
			if len(fields) != 9 || fields[8] == "" {
				return WorktreeStatus{}, fmt.Errorf("workspace: git status printed a malformed entry %q", rec)
			}
			st, err := statusOfXY(fields[1])
			if err != nil {
				return WorktreeStatus{}, fmt.Errorf("workspace: git status reported %q: %w", fields[8], err)
			}
			// <sub> is "N..." for an entry that is no submodule and "S<c><m><u>" for
			// a submodule; a mode of 160000 says the same of a gitlink that git
			// status does not call a submodule.
			gitlink := strings.HasPrefix(fields[2], "S") || slices.Contains(fields[3:6], gitlinkMode)
			changes = append(changes, Change{Path: fields[8], Status: st, Gitlink: gitlink})
		default:
			return WorktreeStatus{}, fmt.Errorf("workspace: git status printed an unsupported entry %q", rec)
		}
	}
	switch {
	case head == "(initial)":
		return WorktreeStatus{}, fmt.Errorf("%w: HEAD names no commit", ErrNoCommit)
	case !validObject(head):
		return WorktreeStatus{}, fmt.Errorf("workspace: git status printed %q as the HEAD commit", head)
	}
	sortChanges(changes)
	return WorktreeStatus{Head: head, Changes: changes}, nil
}

// statusOfXY derives one status from the two letters of a porcelain v2 entry: X
// compares the index with HEAD, Y the working tree with the index, and '.' means
// no change. An addition on either side makes the path Added (the index adds it,
// or git add -N recorded an intent to add it and Y says so); otherwise a deletion
// on either side makes it Deleted, then a type change, then a modification. Any
// other letter (renamed, copied, unmerged, unknown) is an error.
func statusOfXY(xy string) (Status, error) {
	if len(xy) != 2 {
		return "", fmt.Errorf("malformed status %q", xy)
	}
	for i := 0; i < 2; i++ {
		if !strings.ContainsRune(".AMDT", rune(xy[i])) {
			return "", fmt.Errorf("unsupported status letter %q in %q", xy[i], xy)
		}
	}
	switch {
	case strings.ContainsRune(xy, 'A'):
		return Added, nil
	case strings.ContainsRune(xy, 'D'):
		return Deleted, nil
	case strings.ContainsRune(xy, 'T'):
		return TypeChanged, nil
	case strings.ContainsRune(xy, 'M'):
		return Modified, nil
	}
	return "", fmt.Errorf("status %q reports no change", xy)
}

// sortChanges orders changes by path, bytewise, keeping the order of equal
// paths.
func sortChanges(changes []Change) {
	slices.SortStableFunc(changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) })
}

// resolveExisting resolves the symbolic links of path as far as it exists: the
// longest existing ancestor is resolved and the missing names are appended. Git
// reports resolved paths, so a path is compared with them in this form.
func resolveExisting(path string) (string, error) {
	var rest []string
	p := path
	for {
		r, err := filepath.EvalSymlinks(p)
		if err == nil {
			return filepath.Join(append([]string{r}, rest...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", err
		}
		rest = slices.Insert(rest, 0, filepath.Base(p))
		p = parent
	}
}

// realPath resolves the symbolic links of p, and returns p itself when that
// fails.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// within reports whether path is root or lies below it. Both are absolute and
// clean.
func within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
