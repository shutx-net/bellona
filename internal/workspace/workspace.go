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
//     maintenance would start processes that outlive the supervision. commit-tree
//     also gets --no-gpg-sign, because it does not read commit.gpgSign (checked on
//     Git 2.43 and 2.56).
//   - Configuration-based hooks (hook.<name>.event and hook.<name>.command, Git
//     2.54 and later) ignore core.hooksPath. Git 2.55 added the event switch
//     hook.<event>.enabled, which switches off every hook of an event, but Git 2.54
//     honours only hook.<name>.enabled, which switches off one hook. So before
//     every Git command the package reads the hook names that the effective
//     configuration of the command's directory defines (git config --null
//     --name-only --get-regexp over the keys hook.<name>.<variable>, run with the
//     six standing settings above: no definition is not an error, and a Git that
//     has no configuration-based hooks lists none) and the command runs with
//     hook.<name>.enabled=false for each of them. Those settings travel in
//     GIT_CONFIG_COUNT, GIT_CONFIG_KEY_<n> and GIT_CONFIG_VALUE_<n>, not in -c
//     arguments, because a -c argument splits at the first '=' and a hook name may
//     hold any byte that Git allows in a subsection name, '=' included. The event
//     switches stay for the Gits that honour them. This was verified on Git
//     2.54.0, 2.55.0 and 2.56.0 with a hook for every event of githooks(5)
//     (TestNoHookRunsAndNoSigningIsNeeded, which also runs once for each directory
//     that BELLONA_TEST_GIT_DIRS lists); on Git 2.43 configuration-based hooks do
//     not exist. A hook that is defined between the read and the command is not
//     seen: the window is the time between two processes of one call. One gap is
//     known on Git 2.54 only: the read runs in the directory of the command, with
//     the Git directory of that command's repository, but the processes that
//     git worktree add starts for the new worktree read the configuration with the
//     new worktree's Git directory, so a hook that only a conditional include
//     defines (includeIf "gitdir:**/worktrees/**", for example) is not in the list
//     and can still run during worktree add on Git 2.54 (the other commands of this
//     package, ChangeSet and Snapshot included, are not affected). Git 2.55 and
//     later switch it off with the event switch, which no include can undo, and a
//     Git before 2.54 has no such hooks: use Git 2.55 or later.
//   - The environment is Options.Env without every GIT_* variable except
//     GIT_CONFIG_GLOBAL, GIT_CONFIG_SYSTEM, GIT_CONFIG_NOSYSTEM and
//     GIT_EXEC_PATH, so that a variable such as GIT_DIR, GIT_INDEX_FILE,
//     GIT_AUTHOR_NAME or GIT_CONFIG_COUNT of the caller's process cannot
//     redirect Git, and without LC_ALL. It then holds GIT_TERMINAL_PROMPT=0,
//     GIT_NO_REPLACE_OBJECTS=1 and GIT_GRAFT_FILE=/dev/null (below), LC_ALL=C and the identity
//     Bellona <bellona@localhost> as author and committer, the hook switches
//     above, and the variables that one operation
//     sets itself (the private index file, the commit dates, GIT_OPTIONAL_LOCKS=0
//     for read-only status). The user's global configuration still applies
//     otherwise, for example the ignore rules.
//
// # Replace refs and grafts
//
// The Implementer works in a worktree of the user's repository and can write to the
// shared Git directory, so it can add replace refs (git replace writes
// refs/replace/) and a grafts file (.git/info/grafts). Both make Git answer with
// parents other than the real ones: a replace ref can swap a commit that holds an
// out-of-scope file for one that holds nothing, so that CommitChanges does not see
// the file, and git replace --graft can make a commit with no history in common with
// the base look like its descendant, so that IsAncestor, ChangeSet and Snapshot say
// yes and the integration ref moves to a commit that does not contain the base.
//
// Replace refs are never read: every invocation has GIT_NO_REPLACE_OBJECTS=1 in its
// environment, which also beats core.useReplaceRefs in any configuration file and
// the caller's own GIT_NO_REPLACE_OBJECTS (checked on Git 2.43, 2.54, 2.55 and
// 2.56). That variable does not reach a grafts file, which Git reads whatever the
// replace settings are (Git 2.56 still does, with a deprecation hint), so every
// invocation also has GIT_GRAFT_FILE=/dev/null: Git reads its grafts from that
// empty file and never from info/grafts (checked on Git 2.54 and 2.56), so a grafts
// file cannot change any answer, also one that appears while a command runs. A
// repository that has one is refused all the same, so that the user learns that
// Bellona does not see the history that their own Git shows: CheckGrafts fails with
// ErrGrafts when info/grafts exists in the common Git directory that every worktree
// shares. ChangeSet,
// CommitChanges, IsAncestor, Snapshot and UpdateRef call it first, and the engine
// calls it when it creates a Run.
//
// # Filters
//
// Bellona does not disable filter drivers. The clean, smudge and process filters
// that the user's or the repository's configuration defines run during worktree
// add (smudge), add -A (clean) and hash-object (clean), and a worktree's own
// .gitattributes can select them for a path. A repository that uses Git LFS or a
// similar filter needs them for a correct checkout and a correct snapshot, so
// switching them off would make the candidate differ from what the user's own Git
// would record. They are the user's or the repository's configuration, as the
// ignore rules are, and unlike hooks they are not events that Bellona's own
// commits and ref updates could depend on. A filter driver is a program that the
// configuration names, so this package cannot make a repository whose own
// configuration is hostile safe; the hook switches and the signing settings are
// what R-INT-04 asks for.
//
// # Checkouts and submodules
//
// A worktree is always a full checkout, whatever the user's checkout looks like:
// worktree add and the commands of ChangeSet that read or fill the private index
// run with core.sparseCheckout=false and core.sparseCheckoutCone=false, because
// Git copies the sparse-checkout settings of the user's checkout into a new
// worktree, and a path outside the cone would then be invisible to the change set
// while the checks see it (R-VER-01, R-VER-07). Status and Inspect run without
// these settings: they describe the worktree as it is, and Inspect describes the
// user's own checkout.
//
// Every diff and status passes --ignore-submodules=none, so that diff.ignoreSubmodules
// and the ignore setting of .gitmodules cannot hide a moved gitlink. Git 2.54 and
// later also make git add -A skip a submodule whose .gitmodules entry says
// ignore = all, so ChangeSet stages such a gitlink explicitly afterwards and fails
// when one is still left out. A change that has the mode 160000 on either side (a
// submodule, or a repository that the Implementer created inside the worktree,
// which git add -A records as a gitlink without its content) has Change.Gitlink
// set, so that the caller can refuse it (R-ART-06).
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
// # Reading what the Implementer left
//
// CommitChanges lists the changes of every commit of a range against its first
// parent, so that a commit that a later one undoes is seen, and CheckWorktree
// verifies that a directory is a worktree of the repository (and not one that a
// rewritten .git file turned into another repository's or the user's own) before
// anything is read from it. Preservation tells, without writing anything, whether
// the commits of a worktree are reachable from a Bellona ref and which of its
// changed paths hold content that a given candidate commit does not hold, so that
// work that nothing keeps can be told from work that is kept.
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
	"strconv"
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
	// descend from its base commit, and by CommitChanges for a head that does not
	// descend from its base.
	ErrNotDescendant = errors.New("workspace: HEAD does not descend from the base commit")
	// ErrTooManyCommits is matched by CommitChanges when base..head holds more
	// commits than the limit that the caller gave.
	ErrTooManyCommits = errors.New("workspace: too many commits")
	// ErrGrafts is matched by CheckGrafts, and by every operation that judges
	// history (ChangeSet, CommitChanges, IsAncestor, Snapshot and UpdateRef), when
	// the repository has a grafts file. Git reads .git/info/grafts, whatever the
	// replace settings are, and lets it rewrite the parents of any commit, so no
	// answer about ancestry or about the commits of a range can be trusted.
	ErrGrafts = errors.New("workspace: the repository has a grafts file")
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
	all := make([]string, 0, len(g.env)+9+len(extra))
	all = append(all, g.env...)
	all = append(all,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"GIT_GRAFT_FILE=/dev/null", // an empty file: no grafts, whatever info/grafts holds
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

// fullCheckout are the settings that make a command see every path of the
// commit, whatever sparse checkout the user has set up (see the package comment).
var fullCheckout = []string{"core.sparseCheckout=false", "core.sparseCheckoutCone=false"}

// standingArguments returns the start of every command line: -C <dir> and the
// settings of neutralisation.
func standingArguments(dir string, room int) []string {
	args := make([]string, 0, 2+2*len(neutralisation)+room)
	args = append(args, "-C", dir)
	for _, c := range neutralisation {
		args = append(args, "-c", c)
	}
	return args
}

// arguments returns the argument list of one invocation without argv[0]: the
// standing arguments, the event switches of hookEvents, then config (more
// -c settings) and the subcommand.
func arguments(dir string, config, sub []string) []string {
	args := standingArguments(dir, 2*(len(hookEvents)+len(config))+len(sub))
	for _, ev := range hookEvents {
		args = append(args, "-c", "hook."+ev+".enabled=false")
	}
	for _, c := range config {
		args = append(args, "-c", c)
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

// invocation describes one command that the package runs.
type invocation struct {
	dir string
	// config are -c settings after the standing ones.
	config []string
	// env is added to the environment (see Git.environ).
	env []string
	// stdin is written to the command's standard input.
	stdin []byte
}

// run starts Git in dir with the subcommand and its arguments, waits for it and
// returns its standard output. extra is added to the environment. A cancelled
// context stops the process in stages and ends the call with the context's
// error, unless the process had already ended successfully.
func (g *Git) run(ctx context.Context, dir string, extra []string, sub ...string) ([]byte, error) {
	return g.do(ctx, invocation{dir: dir, env: extra}, sub...)
}

// do runs one invocation. Before the command it reads the hook names that the
// configuration of the directory defines, and the command runs with each of
// them disabled (the package comment says why and how).
func (g *Git) do(ctx context.Context, inv invocation, sub ...string) ([]byte, error) {
	name := subcommandName(sub)
	if !filepath.IsAbs(inv.dir) {
		return nil, fmt.Errorf("workspace: git %s: the directory %q is not absolute", name, inv.dir)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("workspace: git %s: %w", name, err)
	}
	hooks, err := g.configuredHooks(ctx, inv.dir, name)
	if err != nil {
		return nil, err
	}
	env := slices.Concat(inv.env, hookSwitches(hooks))
	return g.start(ctx, name, arguments(inv.dir, inv.config, sub), g.environ(env), inv.stdin)
}

// configuredHooks returns the names of the hooks that the effective configuration
// of dir defines, sorted and without duplicates: the <name> of every key
// hook.<name>.<variable>. A key with no <name> (hook.<variable>) is no hook. The
// read runs with the standing settings of every command and without the event
// switches, which would show up in its own output. Git exits with status 1 when
// nothing matches, which is not an error; every other failure is, and it matches
// ErrGit like the command's own. command names the subcommand that the read is for.
func (g *Git) configuredHooks(ctx context.Context, dir, command string) ([]string, error) {
	args := append(standingArguments(dir, 5), "config", "--null", "--name-only", "--get-regexp", `^hook\.`)
	out, err := g.start(ctx, "config", args, g.environ(nil), nil)
	if err != nil {
		if code, ok := exitCode(err); ok && code == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("workspace: git %s: list the configured hooks: %w", command, err)
	}
	seen := map[string]bool{}
	var names []string
	for key := range strings.SplitSeq(string(out), "\x00") {
		rest, ok := strings.CutPrefix(key, "hook.")
		if !ok {
			continue
		}
		// The variable is what follows the last dot; a subsection name, which is the
		// hook's name, may hold dots itself.
		i := strings.LastIndexByte(rest, '.')
		if i <= 0 {
			continue
		}
		if name := rest[:i]; !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// hookSwitches returns the environment entries that disable the named hooks:
// GIT_CONFIG_COUNT and a GIT_CONFIG_KEY_<n> and GIT_CONFIG_VALUE_<n> pair for each.
func hookSwitches(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	env := make([]string, 0, 1+2*len(names))
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(names)))
	for i, name := range names {
		n := strconv.Itoa(i)
		env = append(env, "GIT_CONFIG_KEY_"+n+"=hook."+name+".enabled", "GIT_CONFIG_VALUE_"+n+"=false")
	}
	return env
}

// start runs one Git process with the arguments and the environment as they
// are and returns its standard output. name is the subcommand, for messages.
func (g *Git) start(ctx context.Context, name string, args, env []string, stdin []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("workspace: git %s: %w", name, err)
	}
	stdout := &limitBuffer{max: g.maxOutput}
	stderr := &tailBuffer{max: stderrKeep}
	p, err := process.Start(process.Spec{
		Path:   g.path,
		Args:   args,
		Env:    env,
		Stdin:  stdin,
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
