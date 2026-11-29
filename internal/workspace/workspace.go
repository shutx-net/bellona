// Package workspace is the one place in Bellona that runs Git (SPEC §10.2, §13).
// It inspects the user's repository, keeps Bellona's own refs, creates detached
// worktrees, determines the change set of a worktree, snapshots it as a
// candidate commit and reports the status of a worktree. It writes no file
// itself: Git writes the worktrees, the refs, the objects and the private index
// file, and nothing here deletes any of them (SPEC §12, §13, R-WS-07).
//
// # How Git is started
//
// Every Git process starts through internal/runtime/process, which supervises
// it as the leader of its own process group and stops it in stages when the
// context ends. The command line and the environment are the same for every
// invocation, and Options and the caller's environment cannot weaken them:
//
//   - git -C <dir> -c core.hooksPath=/dev/null -c commit.gpgSign=false
//     -c tag.gpgSign=false -c core.fsmonitor=false -c gc.auto=0
//     -c maintenance.auto=false, then one -c hook.<event>.enabled=false for every
//     event of hookEvents, then the subcommand. Repository hooks and signing
//     would make Bellona's internal commits depend on the hooks and the keys of
//     the user's repository (R-INT-04); core.fsmonitor and the automatic
//     maintenance would start processes that outlive the supervision. A Git that
//     has configuration-based hooks (hook.<name>.event and hook.<name>.command)
//     ignores core.hooksPath for them, so they are switched off per event;
//     an older Git does not know the keys and ignores them. commit-tree also gets
//     --no-gpg-sign, because it does not read commit.gpgSign (checked on Git 2.43
//     and 2.56).
//   - The environment is Options.Env without every GIT_* variable except
//     GIT_CONFIG_GLOBAL, GIT_CONFIG_SYSTEM, GIT_CONFIG_NOSYSTEM and
//     GIT_EXEC_PATH, so that a variable such as GIT_DIR, GIT_INDEX_FILE,
//     GIT_AUTHOR_NAME or GIT_CONFIG_COUNT of the caller's process cannot
//     redirect Git, and without LC_ALL. It then holds GIT_TERMINAL_PROMPT=0,
//     LC_ALL=C and the identity Bellona <bellona@localhost> as author and
//     committer, and the variables that one operation sets itself (the private
//     index file, the commit dates, GIT_OPTIONAL_LOCKS=0 for read-only status).
//     The user's global configuration still applies otherwise, for example the
//     ignore rules.
//
// # Worktrees
//
// AddWorktree creates a detached worktree at a commit, below a path that the
// caller names and that lies outside the working tree and the Git directory of the
// repository. It accepts a path that exists only when it is a clean worktree of this
// repository at that commit, and it never resets, cleans or removes anything
// (R-WS-07): the engine gives every round of a worktree a path that does not exist
// yet, so a worktree that a setup command or a check left byproducts in is never
// reused. Nothing in Bellona removes a worktree. The user does, with git worktree
// remove in the repository, and not with rm -rf, which leaves Git's record of a
// missing worktree and makes that path unusable for a new one until git worktree
// prune. Status reports the changes of a worktree, so that a worktree that holds work
// that nothing preserves can be told from one that does not.
//
// # Refs
//
// Bellona touches only refs below refs/bellona/ (R-INT-01): CreateRef, UpdateRef
// and Snapshot refuse any other name, so a user branch can never move. A ref is
// never deleted or moved back by this package. UpdateRef is a compare-and-swap
// and a ref name is never followed through a symbolic ref.
//
// # Commits
//
// Commit arguments are 40 or 64 lowercase hexadecimal digits (the object names
// of SHA-1 and SHA-256 repositories) and are checked before a process starts.
// Output is parsed only from machine-readable forms (NUL-separated records,
// porcelain version 2) and from the exit status, never from messages.
package workspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shutx-net/bellona/internal/runtime/process"
)

// Clock is the source of time for the grace periods of the staged stop. It has
// the method set of process.Clock. Tests inject a fake one.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// Options configure a Git.
type Options struct {
	// Git is the Git executable: an absolute path, or a bare name that
	// internal/runtime/process resolves on Bellona's own PATH.
	Git string
	// Env is the complete environment before filtering, as NAME=value entries. It
	// is never inherited from the process: the caller passes what Git may see,
	// typically PATH and HOME. Every GIT_* entry except GIT_CONFIG_GLOBAL,
	// GIT_CONFIG_SYSTEM, GIT_CONFIG_NOSYSTEM and GIT_EXEC_PATH, and every LC_ALL
	// entry, is removed.
	Env []string
	// Grace is how long the staged stop waits after each stage when the context
	// ends. 0 means 5 seconds.
	Grace time.Duration
	// Clock times the grace periods. Nil means the real clock.
	Clock Clock
	// MaxOutputBytes bounds the standard output of one Git process. Output beyond
	// it is an error (ErrOutputTooLarge), never a truncated result. 0 means
	// 64 MiB.
	MaxOutputBytes int64
}

const (
	defaultGrace          = 5 * time.Second
	defaultMaxOutputBytes = int64(64 << 20)

	// stderrKeep is how much of the end of the standard error an ErrGit error
	// holds.
	stderrKeep = 1024

	// identityName and identityEmail are the author and the committer of every
	// commit that Bellona creates.
	identityName  = "Bellona"
	identityEmail = "bellona@localhost"
)

// neutralisation are the -c settings that every invocation carries, in this
// order, right after -C <dir>.
var neutralisation = []string{
	"core.hooksPath=/dev/null",
	"commit.gpgSign=false",
	"tag.gpgSign=false",
	"core.fsmonitor=false",
	"gc.auto=0",
	"maintenance.auto=false",
}

// hookEvents are the hook events that a configuration-based hook can be
// attached to and that a Git command of this package, or a commit or a merge,
// can fire: ref updates (reference-transaction), checkouts (post-checkout),
// index writes (post-index-change), commits and merges. Each gets
// -c hook.<event>.enabled=false. The tests register a hook for every event of
// githooks(5) and fail when an operation fires one that is not listed here.
var hookEvents = []string{
	"reference-transaction",
	"post-checkout",
	"post-index-change",
	"pre-commit",
	"prepare-commit-msg",
	"commit-msg",
	"post-commit",
	"pre-merge-commit",
	"post-merge",
}

// keptGitVariables are the GIT_* variables of Options.Env that survive the
// filter: they say which configuration files Git reads and where its helper
// programs are, and none of them names a repository, an index or an identity.
var keptGitVariables = []string{
	"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_EXEC_PATH",
}

// Errors of the package. They are matched with errors.Is.
var (
	// ErrGit is matched by the error of a Git process that exited with a non-zero
	// status. The error names the subcommand and holds at most 1 KiB of the end of
	// the standard error.
	ErrGit = errors.New("workspace: git failed")
	// ErrOutputTooLarge is matched when a Git process wrote more standard output
	// than Options.MaxOutputBytes. The output is not used: a truncated list of
	// changes would read as a complete one.
	ErrOutputTooLarge = errors.New("workspace: git output is too large")
	// ErrRefExists is matched by CreateRef when the ref exists at another commit
	// (the same commit is not an error).
	ErrRefExists = errors.New("workspace: ref exists at another commit")
	// ErrRefMoved is matched by UpdateRef when the ref is not at the expected
	// commit. The ref is unchanged.
	ErrRefMoved = errors.New("workspace: ref is not at the expected commit")
	// ErrWorktreeConflict is matched by AddWorktree when the path exists and is not
	// a clean worktree of this repository at the requested commit.
	ErrWorktreeConflict = errors.New("workspace: path exists and is not a clean worktree at the commit")
	// ErrInsideRepository is matched by AddWorktree for a path inside the
	// repository's working tree or Git directory.
	ErrInsideRepository = errors.New("workspace: path is inside the repository")
	// ErrNotBellonaRef is matched for a ref that does not start with refs/bellona/
	// or is not a plain ref name below it.
	ErrNotBellonaRef = errors.New("workspace: ref is not a Bellona ref")
	// ErrNoCommit is matched when there is no commit to report: Inspect of a
	// repository whose HEAD is unborn, Status of such a worktree, and FirstParent
	// of a commit without a parent.
	ErrNoCommit = errors.New("workspace: no commit")
	// ErrInvalidObject is matched for a commit argument that is not 40 or 64
	// lowercase hexadecimal digits, and for one that names no commit in the
	// repository where a commit is required.
	ErrInvalidObject = errors.New("workspace: invalid object name")
	// ErrNotDescendant is matched by Snapshot for a change set whose HEAD does not
	// descend from its base commit.
	ErrNotDescendant = errors.New("workspace: HEAD does not descend from the base commit")
)

// Git runs Git for one Bellona process. It is safe for concurrent use; two
// operations on the same repository that write (an index, a ref) must still be
// ordered by the caller.
type Git struct {
	path      string
	env       []string // the filtered Options.Env
	grace     time.Duration
	clock     Clock
	maxOutput int64
}

// New returns a Git for the options. It starts nothing.
func New(o Options) (*Git, error) {
	switch {
	case o.Git == "" || strings.ContainsRune(o.Git, 0):
		return nil, errors.New("workspace: Options.Git is empty")
	case strings.Contains(o.Git, "/") && !filepath.IsAbs(o.Git):
		return nil, fmt.Errorf("workspace: Options.Git %q is neither an absolute path nor a bare name", o.Git)
	case o.Grace < 0:
		return nil, fmt.Errorf("workspace: Options.Grace %s is negative", o.Grace)
	case o.MaxOutputBytes < 0:
		return nil, fmt.Errorf("workspace: Options.MaxOutputBytes %d is negative", o.MaxOutputBytes)
	}
	g := &Git{
		path:      o.Git,
		env:       filterEnv(o.Env),
		grace:     o.Grace,
		clock:     o.Clock,
		maxOutput: o.MaxOutputBytes,
	}
	if g.grace == 0 {
		g.grace = defaultGrace
	}
	if g.maxOutput == 0 {
		g.maxOutput = defaultMaxOutputBytes
	}
	return g, nil
}

// filterEnv drops from env every entry that is not NAME=value, every LC_ALL and
// every GIT_* variable that is not kept.
func filterEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		switch {
		case !ok || name == "" || name == "LC_ALL":
			continue
		case strings.HasPrefix(name, "GIT_") && !slices.Contains(keptGitVariables, name):
			continue
		}
		out = append(out, kv)
	}
	return out
}

// environ returns the environment of one invocation: the filtered Options.Env,
// the fixed variables, then extra, which an operation sets for itself. A later
// entry replaces an earlier one of the same name.
func (g *Git) environ(extra []string) []string {
	all := make([]string, 0, len(g.env)+8+len(extra))
	all = append(all, g.env...)
	all = append(all,
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"GIT_AUTHOR_NAME="+identityName,
		"GIT_AUTHOR_EMAIL="+identityEmail,
		"GIT_COMMITTER_NAME="+identityName,
		"GIT_COMMITTER_EMAIL="+identityEmail,
	)
	all = append(all, extra...)
	// Keep the last entry of each name, in the order of their last appearance.
	seen := make(map[string]bool, len(all))
	out := make([]string, 0, len(all))
	for i := len(all) - 1; i >= 0; i-- {
		name, _, _ := strings.Cut(all[i], "=")
		if !seen[name] {
			seen[name] = true
			out = append(out, all[i])
		}
	}
	slices.Reverse(out)
	return out
}

// arguments returns the argument list of one invocation without argv[0].
func arguments(dir string, sub []string) []string {
	args := make([]string, 0, 2+2*(len(neutralisation)+len(hookEvents))+len(sub))
	args = append(args, "-C", dir)
	for _, c := range neutralisation {
		args = append(args, "-c", c)
	}
	for _, ev := range hookEvents {
		args = append(args, "-c", "hook."+ev+".enabled=false")
	}
	return append(args, sub...)
}

// subcommandName names the subcommand for messages: the first argument, and
// the second one too for the subcommands that have their own (worktree add).
func subcommandName(sub []string) string {
	switch {
	case len(sub) == 0:
		return "(none)"
	case sub[0] == "worktree" && len(sub) > 1:
		return sub[0] + " " + sub[1]
	}
	return sub[0]
}

// exitError is the error of a Git process that exited with a non-zero status.
type exitError struct {
	sub    string
	code   int // -1 when a signal ended the process
	stderr string
}

func (e *exitError) Error() string {
	text := strings.Join(strings.Fields(strings.ToValidUTF8(e.stderr, "?")), " ")
	if e.code < 0 {
		return fmt.Sprintf("%v: git %s was ended by a signal: %s", ErrGit, e.sub, text)
	}
	return fmt.Sprintf("%v: git %s exited with status %d: %s", ErrGit, e.sub, e.code, text)
}

func (e *exitError) Unwrap() error { return ErrGit }

// exitCode returns the exit status of a Git process that failed with err.
func exitCode(err error) (int, bool) {
	var ee *exitError
	if errors.As(err, &ee) {
		return ee.code, true
	}
	return 0, false
}

// run starts Git in dir with the subcommand and its arguments, waits for it and
// returns its standard output. extra is added to the environment. A cancelled
// context stops the process in stages and ends the call with the context's
// error, unless the process had already ended successfully.
func (g *Git) run(ctx context.Context, dir string, extra []string, sub ...string) ([]byte, error) {
	name := subcommandName(sub)
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("workspace: git %s: the directory %q is not absolute", name, dir)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("workspace: git %s: %w", name, err)
	}
	stdout := &limitBuffer{max: g.maxOutput}
	stderr := &tailBuffer{max: stderrKeep}
	p, err := process.Start(process.Spec{
		Path:   g.path,
		Args:   arguments(dir, sub),
		Env:    g.environ(extra),
		Stdout: stdout,
		Stderr: stderr,
		Grace:  g.grace,
		Clock:  g.clock,
	})
	if err != nil {
		return nil, fmt.Errorf("workspace: start git %s: %w", name, err)
	}
	cancelled := false
	select {
	case <-p.Done():
	case <-ctx.Done():
		cancelled = true
		p.Stop()
	}
	exit := p.Wait()
	switch {
	case cancelled && exit.Code != 0:
		return nil, fmt.Errorf("workspace: git %s: %w", name, ctx.Err())
	case exit.Code != 0:
		return nil, &exitError{sub: name, code: exit.Code, stderr: stderr.String()}
	case stdout.over:
		return nil, fmt.Errorf("%w: git %s wrote more than %d bytes", ErrOutputTooLarge, name, g.maxOutput)
	case exit.PipesHeldOpen:
		return nil, fmt.Errorf("workspace: git %s: a background process kept the output open, so the output may be incomplete", name)
	}
	return stdout.buf, nil
}

// text runs Git and returns its standard output without the trailing line
// feed.
func (g *Git) text(ctx context.Context, dir string, extra []string, sub ...string) (string, error) {
	out, err := g.run(ctx, dir, extra, sub...)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// limitBuffer collects standard output up to max bytes. A write that would pass
// the limit fails and sets over; the supervisor then stops writing to it and
// keeps draining, so Git never blocks on a full pipe. The buffer is written by
// one goroutine and read after the process was waited for.
type limitBuffer struct {
	max  int64
	buf  []byte
	over bool
}

var errLimit = errors.New("workspace: output limit")

func (b *limitBuffer) Write(p []byte) (int, error) {
	if int64(len(b.buf))+int64(len(p)) > b.max {
		b.over = true
		return 0, errLimit
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// tailBuffer keeps the last max bytes of the standard error.
type tailBuffer struct {
	max int
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = slices.Delete(b.buf, 0, len(b.buf)-b.max)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string { return string(b.buf) }
