package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
// harmless, and ErrRefExists when it exists at another commit. ref must be a
// Bellona ref (ErrNotBellonaRef) and commit a commit of the repository.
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
	return err
}

// UpdateRef moves ref from oldCommit to newCommit as a compare-and-swap: it
// fails with ErrRefMoved, and leaves the ref as it is, when the ref is not at
// oldCommit. ref must be a Bellona ref. Whether the move is a fast-forward is
// the caller's business (R-INT-10).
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

// IsAncestor reports whether ancestor is an ancestor of descendant, or the same
// commit.
func (g *Git) IsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	if err := checkObject("ancestor", ancestor); err != nil {
		return false, err
	}
	if err := checkObject("descendant", descendant); err != nil {
		return false, err
	}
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
// renames, sorted by path.
func (g *Git) Diff(ctx context.Context, repo, from, to string) ([]Change, error) {
	if err := checkObject("from commit", from); err != nil {
		return nil, err
	}
	if err := checkObject("to commit", to); err != nil {
		return nil, err
	}
	out, err := g.run(ctx, repo, nil, "diff", "--name-status", "-z", "--no-renames", "--no-ext-diff", from, to)
	if err != nil {
		return nil, err
	}
	return parseNameStatus(out)
}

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
	_, err = g.run(ctx, top, nil, "worktree", "add", "--detach", path, commit)
	return err
}

// checkExistingWorktree accepts an existing path as the worktree that
// AddWorktree would have created, or returns ErrWorktreeConflict.
func (g *Git) checkExistingWorktree(ctx context.Context, path, resolved, common, commit string, info fs.FileInfo) error {
	conflict := func(why string) error {
		return fmt.Errorf("%w: %s %s", ErrWorktreeConflict, path, why)
	}
	if !info.IsDir() {
		return conflict("is not a directory")
	}
	// Anything that is not a worktree of this repository, or that Git cannot
	// read, is a conflict; a cancelled context is not.
	notWorktree := func(err error) error {
		if errors.Is(err, ErrGit) {
			return conflict("is not a worktree of the repository")
		}
		return err
	}
	top, err := g.text(ctx, path, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return notWorktree(err)
	}
	if realPath(top) != resolved {
		return conflict("is not the top level of a worktree")
	}
	theirs, err := g.text(ctx, path, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return notWorktree(err)
	}
	if realPath(theirs) != realPath(common) {
		return conflict("belongs to another repository")
	}
	head, ok, err := g.revParseCommit(ctx, path, "HEAD")
	if err != nil {
		return notWorktree(err)
	}
	if !ok || head != commit {
		return conflict("is at " + head + ", not at the commit")
	}
	st, err := g.Status(ctx, path)
	if err != nil {
		return notWorktree(err)
	}
	if len(st.Changes) > 0 {
		return conflict("has changes")
	}
	return nil
}

// ChangeSet determines what the worktree changed relative to base: the commits
// of the worktree's own HEAD, the uncommitted changes of tracked files and the
// untracked files that are not ignored. It works in a private index file in the
// worktree's Git directory (bellona-index, left in place afterwards), so the
// worktree's own index and files are unchanged. base must be a commit of the
// repository.
func (g *Git) ChangeSet(ctx context.Context, worktree, base string) (ChangeSet, error) {
	if err := checkObject("base commit", base); err != nil {
		return ChangeSet{}, err
	}
	head, err := g.headCommit(ctx, worktree)
	if err != nil {
		return ChangeSet{}, err
	}
	descends := head == base
	if !descends {
		if descends, err = g.IsAncestor(ctx, worktree, base, head); err != nil {
			return ChangeSet{}, err
		}
	}
	gitDir, err := g.text(ctx, worktree, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return ChangeSet{}, err
	}
	index := []string{"GIT_INDEX_FILE=" + filepath.Join(gitDir, indexName)}
	if _, err := g.run(ctx, worktree, index, "read-tree", "HEAD"); err != nil {
		return ChangeSet{}, err
	}
	if _, err := g.run(ctx, worktree, index, "add", "-A"); err != nil {
		return ChangeSet{}, err
	}
	out, err := g.run(ctx, worktree, index, "diff", "--cached", "--name-status", "-z", "--no-renames", "--no-ext-diff", base)
	if err != nil {
		return ChangeSet{}, err
	}
	changes, err := parseNameStatus(out)
	if err != nil {
		return ChangeSet{}, err
	}
	tree, err := g.text(ctx, worktree, index, "write-tree")
	if err != nil {
		return ChangeSet{}, err
	}
	if !validObject(tree) {
		return ChangeSet{}, fmt.Errorf("workspace: git write-tree printed %q", tree)
	}
	return ChangeSet{Base: base, Head: head, Descends: descends, Changes: changes, Tree: tree}, nil
}

// Snapshot creates the candidate commit of a change set: a commit with the
// change set's tree and its HEAD as the parent, authored and committed by
// Bellona at when, without signing and without hooks. It then anchors the commit
// with ref, which must be a Bellona ref that does not exist yet or that already
// names this very commit, so a repeated call with the same change set, message
// and time returns the same commit. The change set's HEAD must descend from its
// base (ErrNotDescendant). worktree is a directory of the repository; the
// objects go to the shared object store.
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
		"status", "--porcelain=v2", "-z", "--branch", "--no-ahead-behind", "--untracked-files=all", "--no-renames")
	if err != nil {
		return WorktreeStatus{}, err
	}
	return parseStatus(out)
}

// parseNameStatus reads the output of git diff --name-status -z: a status
// letter and a path, each ended by NUL.
func parseNameStatus(out []byte) ([]Change, error) {
	fields := strings.Split(string(out), "\x00")
	if len(fields) > 0 && fields[len(fields)-1] == "" {
		fields = fields[:len(fields)-1]
	}
	if len(fields)%2 != 0 {
		return nil, fmt.Errorf("workspace: git diff printed an odd number of fields (%d)", len(fields))
	}
	changes := make([]Change, 0, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		st, err := statusOfLetter(fields[i])
		if err != nil {
			return nil, fmt.Errorf("workspace: git diff reported %q: %w", fields[i+1], err)
		}
		if fields[i+1] == "" {
			return nil, errors.New("workspace: git diff reported an empty path")
		}
		changes = append(changes, Change{Path: fields[i+1], Status: st})
	}
	sortChanges(changes)
	return changes, nil
}

// statusOfLetter maps the letter of --name-status. Only A, M, D and T occur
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
			changes = append(changes, Change{Path: rec[2:], Status: Added})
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
			changes = append(changes, Change{Path: fields[8], Status: st})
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
