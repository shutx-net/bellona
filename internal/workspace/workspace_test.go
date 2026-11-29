package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// fixedTime is the commit time of the snapshots in the tests.
func fixedTime() time.Time { return time.Unix(1700000000, 0).UTC() }

// newGit returns a Git that runs the real git with the isolated environment of
// gitrepo. The test is skipped when git is missing (gitrepo.Env skips).
func newGit(t *testing.T) *Git {
	t.Helper()
	g, err := New(Options{Git: "git", Env: gitrepo.Env(t)})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// commitFiles writes the files into the working tree at dir, commits everything
// with the isolated Git of gitrepo and returns the new HEAD.
func commitFiles(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	gitrepo.Git(t, dir, "add", "-A")
	gitrepo.Git(t, dir, "commit", "--no-verify", "-q", "-m", "test commit")
	return head(t, dir)
}

func head(t *testing.T, dir string) string {
	t.Helper()
	return gitrepo.Git(t, dir, "rev-parse", "HEAD")
}

func realDir(t *testing.T, dir string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// newWorktree creates a detached worktree of repo at base in a fresh directory.
func newWorktree(t *testing.T, g *Git, repo, base string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt")
	if err := g.AddWorktree(t.Context(), repo, wt, base); err != nil {
		t.Fatal(err)
	}
	return wt
}

// noHooks makes a stub answer the read of the configured hooks that precedes
// every command, as a repository without a hook does (git config exits with
// status 1 when nothing matches), so that the script that follows only sees the
// command that the test is about.
const noHooks = `for a in "$@"; do if [ "$a" = "--get-regexp" ]; then exit 1; fi; done
`

// stubGit returns a Git whose executable is a shell script with the given body,
// which only runs for a command other than the read of the configured hooks. The
// environment holds PATH and extra.
func stubGit(t *testing.T, extra []string, body string, o Options) *Git {
	t.Helper()
	return rawStubGit(t, extra, noHooks+body, o)
}

// rawStubGit is stubGit with the script as it is: it answers every invocation,
// the read of the configured hooks included.
func rawStubGit(t *testing.T, extra []string, body string, o Options) *Git {
	t.Helper()
	script := filepath.Join(t.TempDir(), "git")
	writeExecutable(t, script, "#!/bin/sh\n"+body)
	o.Git = script
	o.Env = append([]string{"PATH=" + os.Getenv("PATH")}, extra...)
	g, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func wantIs(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("error = %v, want one that matches %v", err, target)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func wantChanges(t *testing.T, got []Change, want ...Change) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("changes = %v, want %v", got, want)
	}
}

// ---------------------------------------------------------------------------
// Options, environment and command line
// ---------------------------------------------------------------------------

func TestNewValidatesOptions(t *testing.T) {
	for _, tt := range []struct {
		name string
		o    Options
		ok   bool
	}{
		{"a bare name", Options{Git: "git"}, true},
		{"an absolute path", Options{Git: "/usr/bin/git", Grace: time.Second, MaxOutputBytes: 10}, true},
		{"no executable", Options{}, false},
		{"a relative path", Options{Git: "bin/git"}, false},
		{"a dot path", Options{Git: "./git"}, false},
		{"a negative grace", Options{Git: "git", Grace: -time.Second}, false},
		{"a negative output limit", Options{Git: "git", MaxOutputBytes: -1}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g, err := New(tt.o)
			if (err == nil) != tt.ok {
				t.Fatalf("New error = %v, want ok %v", err, tt.ok)
			}
			if err == nil && (g.grace <= 0 || g.maxOutput <= 0) {
				t.Errorf("defaults not applied: grace %s, output limit %d", g.grace, g.maxOutput)
			}
		})
	}
}

func TestEnvironmentFilter(t *testing.T) {
	g, err := New(Options{Git: "git", Env: []string{
		"PATH=/bin", "HOME=/h", "LANG=de_DE.UTF-8",
		"LC_ALL=de_DE.UTF-8",
		"GIT_DIR=/elsewhere/.git", "GIT_WORK_TREE=/elsewhere", "GIT_INDEX_FILE=/elsewhere/index",
		"GIT_AUTHOR_NAME=Someone", "GIT_COMMITTER_EMAIL=someone@example.invalid", "GIT_AUTHOR_DATE=2000-01-01T00:00:00Z",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/hooks", "GIT_CONFIG_PARAMETERS='core.hooksPath=/hooks'",
		"GIT_TERMINAL_PROMPT=1", "GIT_OPTIONAL_LOCKS=1", "GIT_SSH=/bin/ssh",
		"GIT_NO_REPLACE_OBJECTS=0", "GIT_GRAFT_FILE=/elsewhere/grafts", "GIT_REPLACE_REF_BASE=refs/elsewhere/",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_EXEC_PATH=/exec",
		"NOEQUALS", "=novalue", "GITX=1", "git_dir=lower",
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"PATH=/bin", "HOME=/h", "LANG=de_DE.UTF-8",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_EXEC_PATH=/exec",
		"GITX=1", "git_dir=lower",
	}
	if !slices.Equal(g.env, want) {
		t.Errorf("filtered environment = %q, want %q", g.env, want)
	}

	// The invocation adds its fixed variables, and an operation's own variables
	// replace an earlier one of the same name.
	env := g.environ([]string{"GIT_INDEX_FILE=/idx", "PATH=/other"})
	count := map[string]int{}
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		count[name]++
	}
	for name, n := range count {
		if n != 1 {
			t.Errorf("%s appears %d times in %q", name, n, env)
		}
	}
	for _, kv := range []string{
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_GRAFT_FILE=/dev/null", "LC_ALL=C",
		"GIT_AUTHOR_NAME=Bellona", "GIT_AUTHOR_EMAIL=bellona@localhost",
		"GIT_COMMITTER_NAME=Bellona", "GIT_COMMITTER_EMAIL=bellona@localhost", "GIT_INDEX_FILE=/idx", "PATH=/other",
	} {
		if !slices.Contains(env, kv) {
			t.Errorf("environment lacks %q: %q", kv, env)
		}
	}
	if slices.Contains(env, "PATH=/bin") {
		t.Errorf("an earlier PATH survived: %q", env)
	}
}

func TestArgumentsCarryTheNeutralisation(t *testing.T) {
	got := arguments("/some/dir", nil, []string{"status", "--porcelain=v2"})
	prefix := []string{
		"-C", "/some/dir",
		"-c", "core.hooksPath=/dev/null",
		"-c", "commit.gpgSign=false",
		"-c", "tag.gpgSign=false",
		"-c", "core.fsmonitor=false",
		"-c", "gc.auto=0",
		"-c", "maintenance.auto=false",
	}
	if len(got) < len(prefix) || !slices.Equal(got[:len(prefix)], prefix) {
		t.Fatalf("arguments = %q, want them to start with %q", got, prefix)
	}
	rest := got[len(prefix):]
	if len(rest) < 2 || !slices.Equal(rest[len(rest)-2:], []string{"status", "--porcelain=v2"}) {
		t.Fatalf("arguments = %q, want the subcommand last", got)
	}
	events := map[string]bool{}
	for i := 0; i+1 < len(rest)-2; i += 2 {
		name, ok := strings.CutSuffix(strings.TrimPrefix(rest[i+1], "hook."), ".enabled=false")
		if rest[i] != "-c" || !ok || !strings.HasPrefix(rest[i+1], "hook.") {
			t.Fatalf("unexpected pair %q %q in %q", rest[i], rest[i+1], got)
		}
		events[name] = true
	}
	// The events that the commands of this package fire on a Git with
	// configuration-based hooks.
	for _, ev := range []string{"reference-transaction", "post-checkout", "post-index-change"} {
		if !events[ev] {
			t.Errorf("hook.%s.enabled=false is missing", ev)
		}
	}
	if len(events) != len(hookEvents) {
		t.Errorf("%d distinct hook events in the arguments, want %d", len(events), len(hookEvents))
	}
}

// loggedRun is one invocation that the recording wrapper saw.
type loggedRun struct {
	argv []string
	env  map[string]string
}

// recordingGit returns a Git that starts a wrapper script, which logs the
// arguments and the environment of each invocation and then runs the real git,
// and a function that returns what was logged.
func recordingGit(t *testing.T, extraEnv []string) (*Git, func() []loggedRun) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH")
	}
	logPath := filepath.Join(t.TempDir(), "log")
	wrapper := filepath.Join(t.TempDir(), "git-wrapper")
	writeExecutable(t, wrapper, `#!/bin/sh
{
  printf 'ARGV'
  for a in "$@"; do printf '\t%s' "$a"; done
  printf '\n'
  env | sort | while IFS= read -r l; do printf 'ENV\t%s\n' "$l"; done
  printf 'END\n'
} >> "$BELLONA_TEST_LOG"
exec "$BELLONA_TEST_GIT" "$@"
`)
	env := append(gitrepo.Env(t), "BELLONA_TEST_LOG="+logPath, "BELLONA_TEST_GIT="+realGit)
	env = append(env, extraEnv...)
	g, err := New(Options{Git: wrapper, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	read := func() []loggedRun {
		t.Helper()
		var runs []loggedRun
		var cur *loggedRun
		for line := range strings.SplitSeq(readFile(t, logPath), "\n") {
			switch {
			case strings.HasPrefix(line, "ARGV"):
				cur = &loggedRun{env: map[string]string{}}
				fields := strings.Split(line, "\t")
				cur.argv = fields[1:]
			case strings.HasPrefix(line, "ENV\t"):
				name, value, _ := strings.Cut(strings.TrimPrefix(line, "ENV\t"), "=")
				cur.env[name] = value
			case line == "END":
				runs = append(runs, *cur)
				cur = nil
			}
		}
		return runs
	}
	return g, read
}

func TestEveryInvocationIsNeutralisedAndIsolated(t *testing.T) {
	// The caller's environment holds every kind of variable that could redirect
	// Git, change its identity or inject configuration; none may reach it.
	hostile := []string{
		"GIT_DIR=/nonexistent/.git", "GIT_WORK_TREE=/nonexistent", "GIT_INDEX_FILE=/nonexistent/index",
		"GIT_AUTHOR_NAME=Mallory", "GIT_COMMITTER_NAME=Mallory", "GIT_AUTHOR_EMAIL=m@example.invalid",
		"GIT_AUTHOR_DATE=2001-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2001-01-01T00:00:00Z",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/nonexistent/hooks",
		"GIT_CONFIG_PARAMETERS='core.hooksPath=/nonexistent/hooks'",
		"GIT_OPTIONAL_LOCKS=1", "GIT_TERMINAL_PROMPT=1", "LC_ALL=de_DE.UTF-8",
		"GIT_NO_REPLACE_OBJECTS=0", "GIT_GRAFT_FILE=/nonexistent/grafts", "GIT_REPLACE_REF_BASE=refs/hostile/",
	}
	g, readLog := recordingGit(t, hostile)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)

	if _, err := g.Inspect(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if err := g.CreateRef(ctx, repo, "refs/bellona/runs/r/integration", base); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	if err := g.AddWorktree(ctx, repo, wt, base); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "README.md"), "changed\n")
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n")
	cs, err := g.ChangeSet(ctx, wt, base)
	if err != nil {
		t.Fatal(err)
	}
	cand, err := g.Snapshot(ctx, wt, cs, "refs/bellona/runs/r/candidates/a", "candidate", fixedTime())
	if err != nil {
		t.Fatal(err)
	}
	if err := g.UpdateRef(ctx, repo, "refs/bellona/runs/r/integration", cand.Commit, base); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Status(ctx, wt); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Diff(ctx, repo, base, cand.Commit); err != nil {
		t.Fatal(err)
	}
	if _, err := g.TreeOf(ctx, repo, cand.Commit); err != nil {
		t.Fatal(err)
	}
	if _, err := g.FirstParent(ctx, repo, cand.Commit); err != nil {
		t.Fatal(err)
	}
	if _, err := g.IsAncestor(ctx, repo, base, cand.Commit); err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.ReadRef(ctx, repo, "refs/bellona/runs/r/integration"); err != nil {
		t.Fatal(err)
	}

	gitDir := gitrepo.Git(t, wt, "rev-parse", "--absolute-git-dir")
	runs := readLog()
	if len(runs) < 20 {
		t.Fatalf("%d invocations logged, want the whole sequence", len(runs))
	}
	fixed := []string{
		"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false",
		"-c", "core.fsmonitor=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false",
	}
	// The variables that one subcommand sets for itself, and only for it.
	own := map[string]map[string]string{
		"read-tree":  {"GIT_INDEX_FILE": filepath.Join(gitDir, "bellona-index")},
		"add":        {"GIT_INDEX_FILE": filepath.Join(gitDir, "bellona-index")},
		"diff":       nil, // the two diffs differ: the cached one has the private index
		"write-tree": {"GIT_INDEX_FILE": filepath.Join(gitDir, "bellona-index")},
		"diff-files": {"GIT_INDEX_FILE": filepath.Join(gitDir, "bellona-index")},
		"commit-tree": {
			"GIT_AUTHOR_DATE": "@1700000000 +0000", "GIT_COMMITTER_DATE": "@1700000000 +0000",
		},
		"status": {"GIT_OPTIONAL_LOCKS": "0"},
	}
	fixedVars := map[string]string{
		"GIT_TERMINAL_PROMPT": "0", "LC_ALL": "C", "GIT_NO_REPLACE_OBJECTS": "1", // replace refs are never read (replace_test.go)
		"GIT_GRAFT_FILE":  "/dev/null", // and neither is a grafts file (replace_test.go)
		"GIT_AUTHOR_NAME": "Bellona", "GIT_AUTHOR_EMAIL": "bellona@localhost",
		"GIT_COMMITTER_NAME": "Bellona", "GIT_COMMITTER_EMAIL": "bellona@localhost",
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
	}
	seen := map[string]bool{}
	for _, r := range runs {
		if len(r.argv) < 2+len(fixed) || r.argv[0] != "-C" || !filepath.IsAbs(r.argv[1]) || !slices.Equal(r.argv[2:2+len(fixed)], fixed) {
			t.Fatalf("invocation %q does not start with -C <dir> and the neutralisation", r.argv)
		}
		rest := r.argv[2+len(fixed):]
		var settings []string
		for len(rest) >= 2 && rest[0] == "-c" {
			settings = append(settings, rest[1])
			rest = rest[2:]
		}
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			t.Fatalf("invocation %q has no subcommand after the settings", r.argv)
		}
		sub := rest[0]
		seen[sub] = true
		// The read of the configured hooks has no event switches, which its own
		// output would list; every other command has them all.
		for _, ev := range hookEvents {
			if has := slices.Contains(settings, "hook."+ev+".enabled=false"); has != (sub != "config") {
				t.Errorf("git %s: the switch for %s is present: %v", sub, ev, has)
			}
		}
		// The commands that read or fill a worktree's index or create a worktree
		// see every path, whatever the user's sparse checkout.
		wantFull := sub == "read-tree" || sub == "add" || sub == "write-tree" || sub == "diff-files" || (sub == "worktree" && rest[1] == "add") ||
			(sub == "diff" && slices.Contains(rest, "--cached"))
		for _, setting := range fullCheckout {
			if has := slices.Contains(settings, setting); has != wantFull {
				t.Errorf("git %s %q: %s is present: %v, want %v", sub, rest[1:], setting, has, wantFull)
			}
		}
		if wantFull != (len(settings) > len(hookEvents)) {
			t.Errorf("git %s %q: unexpected settings %q", sub, rest[1:], settings)
		}
		for name, want := range fixedVars {
			if r.env[name] != want {
				t.Errorf("git %s: %s = %q, want %q", sub, name, r.env[name], want)
			}
		}
		for name, value := range r.env {
			if !strings.HasPrefix(name, "GIT_") {
				continue
			}
			if _, fixed := fixedVars[name]; fixed || name == "GIT_CONFIG_SYSTEM" || name == "GIT_EXEC_PATH" {
				continue
			}
			if want, ok := own[sub][name]; ok && value == want {
				continue
			}
			if sub == "diff" && name == "GIT_INDEX_FILE" && slices.Contains(rest, "--cached") && value == filepath.Join(gitDir, "bellona-index") {
				continue
			}
			t.Errorf("git %s: unexpected %s=%q in the environment", sub, name, value)
		}
		for name, want := range own[sub] {
			if r.env[name] != want {
				t.Errorf("git %s: %s = %q, want %q", sub, name, r.env[name], want)
			}
		}
		if sub == "commit-tree" && !slices.Contains(rest, "--no-gpg-sign") {
			t.Errorf("commit-tree runs without --no-gpg-sign: %q", r.argv)
		}
		if sub == "update-ref" && !slices.Contains(rest, "--no-deref") {
			t.Errorf("update-ref runs without --no-deref: %q", r.argv)
		}
	}
	for _, sub := range []string{
		"rev-parse", "symbolic-ref", "status", "update-ref", "worktree", "read-tree", "add", "diff", "write-tree",
		"commit-tree", "merge-base", "config", "diff-files",
	} {
		if !seen[sub] {
			t.Errorf("the sequence never ran git %s", sub)
		}
	}
}

// ---------------------------------------------------------------------------
// Process handling
// ---------------------------------------------------------------------------

func TestGitFailureNamesTheSubcommandAndKeepsTheEndOfStandardError(t *testing.T) {
	g := stubGit(t, nil, `i=0
while [ $i -lt 200 ]; do echo "warning line $i about something" >&2; i=$((i+1)); done
echo "fatal: the real reason" >&2
exit 3
`, Options{})
	_, err := g.text(t.Context(), t.TempDir(), nil, "rev-parse", "--show-toplevel")
	wantIs(t, err, ErrGit)
	code, ok := exitCode(err)
	if !ok || code != 3 {
		t.Errorf("exit code = %d, %v, want 3", code, ok)
	}
	msg := err.Error()
	if !strings.Contains(msg, "rev-parse") || !strings.Contains(msg, "status 3") || !strings.Contains(msg, "fatal: the real reason") {
		t.Errorf("message = %q", msg)
	}
	if strings.Contains(msg, "warning line 0 ") || len(msg) > stderrKeep+200 {
		t.Errorf("the message holds too much standard error (%d bytes): %q", len(msg), msg)
	}
	_, err = g.run(t.Context(), t.TempDir(), nil, "worktree", "add", "x")
	if err == nil || !strings.Contains(err.Error(), "worktree add") {
		t.Errorf("worktree add error = %v, want it to name worktree add", err)
	}
}

func TestOutputOverTheLimitIsAnError(t *testing.T) {
	body := `i=0
while [ $i -lt 100 ]; do echo 0123456789012345678901234567890123456789012345678901234567890123456789; i=$((i+1)); done
`
	g := stubGit(t, nil, body, Options{MaxOutputBytes: 1024})
	out, err := g.run(t.Context(), t.TempDir(), nil, "status")
	wantIs(t, err, ErrOutputTooLarge)
	if out != nil {
		t.Errorf("a truncated output of %d bytes was returned", len(out))
	}
	// The limit itself is allowed.
	g = stubGit(t, nil, "printf 0123456789\n", Options{MaxOutputBytes: 10})
	out, err = g.run(t.Context(), t.TempDir(), nil, "status")
	if err != nil || string(out) != "0123456789" {
		t.Fatalf("output at the limit = %q, %v", out, err)
	}
	g = stubGit(t, nil, "printf 0123456789\n", Options{MaxOutputBytes: 9})
	_, err = g.run(t.Context(), t.TempDir(), nil, "status")
	wantIs(t, err, ErrOutputTooLarge)
}

func TestARelativeDirectoryIsRefused(t *testing.T) {
	g := newGit(t)
	_, err := g.Inspect(t.Context(), "relative/dir")
	if err == nil || !strings.Contains(err.Error(), "not absolute") {
		t.Fatalf("Inspect(relative) error = %v", err)
	}
}

func TestAGitThatCannotStartIsAnError(t *testing.T) {
	g, err := New(Options{Git: filepath.Join(t.TempDir(), "missing-git")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = g.Inspect(t.Context(), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "start git") {
		t.Fatalf("error = %v, want a start error", err)
	}
	if errors.Is(err, ErrGit) {
		t.Errorf("a git that never ran matches ErrGit: %v", err)
	}
}

func TestACancelledContextStartsNothing(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "mark")
	g := stubGit(t, []string{"MARK=" + mark}, "echo started > \"$MARK\"\n", Options{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := g.Inspect(ctx, t.TempDir())
	wantIs(t, err, context.Canceled)
	if got := readFile(t, mark); got != "" {
		t.Errorf("git started although the context was cancelled: %q", got)
	}
}

func TestCancellingTheContextStopsGit(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("cannot create a FIFO: %v", err)
	}
	// The stub announces itself on the FIFO, which blocks until the test reads,
	// and then waits to be stopped.
	g := stubGit(t, []string{"FIFO=" + fifo}, "echo started > \"$FIFO\"\nexec sleep 600\n", Options{Grace: 50 * time.Millisecond})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, err := g.Inspect(ctx, dir)
		done <- err
	}()
	started := make(chan struct{})
	go func() {
		defer close(started)
		f, err := os.Open(fifo)
		if err != nil {
			return
		}
		buf := make([]byte, 8)
		_, _ = f.Read(buf)
		_ = f.Close()
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("Inspect returned before git started: %v", err)
	}
	cancel()
	err := <-done
	wantIs(t, err, context.Canceled)
	if errors.Is(err, ErrGit) {
		t.Errorf("a stopped git matches ErrGit: %v", err)
	}
}

func TestGitIsSafeForConcurrentUse(t *testing.T) {
	g := newGit(t)
	repo := gitrepo.New(t)
	base := head(t, repo)
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 8 {
		wg.Go(func() {
			if _, err := g.Inspect(t.Context(), repo); err != nil {
				errs <- err
			}
			if _, ok, err := g.ReadRef(t.Context(), repo, "refs/heads/main"); err != nil {
				errs <- err
			} else if !ok {
				errs <- errors.New("ReadRef did not find the branch")
			}
			if _, err := g.TreeOf(t.Context(), repo, base); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// ---------------------------------------------------------------------------
// Inspect and Status
// ---------------------------------------------------------------------------

func TestInspect(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)

	r, err := g.Inspect(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	want := Repository{
		Root:      realDir(t, repo),
		CommonDir: filepath.Join(realDir(t, repo), ".git"),
		Head:      base,
		HeadRef:   "refs/heads/main",
	}
	if r != want {
		t.Errorf("Inspect = %+v, want %+v", r, want)
	}

	t.Run("from a subdirectory", func(t *testing.T) {
		sub := filepath.Join(repo, "deep", "dir")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := g.Inspect(ctx, sub)
		if err != nil || got != want {
			t.Fatalf("Inspect(sub) = %+v, %v, want %+v", got, err, want)
		}
	})

	t.Run("a detached HEAD has no ref", func(t *testing.T) {
		repo := gitrepo.New(t)
		gitrepo.Git(t, repo, "checkout", "-q", "--detach")
		got, err := g.Inspect(ctx, repo)
		if err != nil || got.HeadRef != "" || got.Head != head(t, repo) {
			t.Fatalf("Inspect = %+v, %v", got, err)
		}
	})

	t.Run("a linked worktree", func(t *testing.T) {
		repo := gitrepo.New(t)
		wt := newWorktree(t, g, repo, head(t, repo))
		got, err := g.Inspect(ctx, wt)
		if err != nil {
			t.Fatal(err)
		}
		if got.Root != realDir(t, wt) || got.CommonDir != filepath.Join(realDir(t, repo), ".git") || got.HeadRef != "" || got.Dirty {
			t.Errorf("Inspect(worktree) = %+v", got)
		}
	})

	t.Run("a repository without a commit", func(t *testing.T) {
		dir := t.TempDir()
		gitrepo.Git(t, dir, "init", "-q", "-b", "main")
		_, err := g.Inspect(ctx, dir)
		wantIs(t, err, ErrNoCommit)
	})

	t.Run("not a repository", func(t *testing.T) {
		_, err := g.Inspect(ctx, t.TempDir())
		wantIs(t, err, ErrGit)
	})
}

func TestInspectDirty(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	newRepo := func(t *testing.T) string {
		repo := gitrepo.New(t)
		commitFiles(t, repo, map[string]string{".gitignore": "ignored/\n*.log\n", "tracked.txt": "tracked\n", "dir/other.txt": "other\n"})
		return repo
	}
	for _, tt := range []struct {
		name  string
		edit  func(t *testing.T, repo string)
		dirty bool
	}{
		{"clean", func(*testing.T, string) {}, false},
		{"a modified tracked file", func(t *testing.T, repo string) { writeFile(t, filepath.Join(repo, "tracked.txt"), "changed\n") }, true},
		{"a deleted tracked file", func(t *testing.T, repo string) {
			if err := os.Remove(filepath.Join(repo, "tracked.txt")); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"an untracked file", func(t *testing.T, repo string) { writeFile(t, filepath.Join(repo, "dir", "new.txt"), "new\n") }, true},
		{"an intent to add", func(t *testing.T, repo string) {
			writeFile(t, filepath.Join(repo, "intent.txt"), "intent\n")
			gitrepo.Git(t, repo, "add", "-N", "intent.txt")
		}, true},
		{"a staged file", func(t *testing.T, repo string) {
			writeFile(t, filepath.Join(repo, "staged.txt"), "staged\n")
			gitrepo.Git(t, repo, "add", "staged.txt")
		}, true},
		{"only ignored files", func(t *testing.T, repo string) {
			writeFile(t, filepath.Join(repo, "ignored", "junk.bin"), "junk\n")
			writeFile(t, filepath.Join(repo, "build.log"), "log\n")
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := newRepo(t)
			tt.edit(t, repo)
			r, err := g.Inspect(ctx, repo)
			if err != nil {
				t.Fatal(err)
			}
			if r.Dirty != tt.dirty {
				t.Errorf("Dirty = %v, want %v", r.Dirty, tt.dirty)
			}
		})
	}
}

func TestStatusDoesNotRefreshTheIndex(t *testing.T) {
	g := newGit(t)
	// Touching a file makes its stat data in the index stale, which a status that
	// takes the optional locks writes back. The control shows that the plain
	// command does so, so that the check is not vacuous.
	stale := func(t *testing.T) (repo string, index []byte) {
		t.Helper()
		repo = gitrepo.New(t)
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(filepath.Join(repo, "README.md"), later, later); err != nil {
			t.Fatal(err)
		}
		return repo, []byte(readFile(t, filepath.Join(repo, ".git", "index")))
	}

	repo, before := stale(t)
	gitrepo.Git(t, repo, "status", "--porcelain")
	if after := readFile(t, filepath.Join(repo, ".git", "index")); after == string(before) {
		t.Fatal("control: a plain git status did not rewrite the stale index, so the check below proves nothing")
	}

	repo, before = stale(t)
	st, err := g.Status(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Changes) != 0 {
		t.Errorf("changes = %v, want none", st.Changes)
	}
	if after := readFile(t, filepath.Join(repo, ".git", "index")); after != string(before) {
		t.Error("Status rewrote the index")
	}
}

func TestStatus(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := commitFiles(t, repo, map[string]string{
		".gitignore": "ignored/\n", "keep.txt": "keep\n", "mod.txt": "mod\n", "del.txt": "del\n", "type.txt": "type\n",
		"both.txt": "both\n", "staged-del.txt": "x\n", "space dir/file name.txt": "space\n",
	})
	wt := newWorktree(t, g, repo, base)

	clean, err := g.Status(ctx, wt)
	if err != nil || clean.Head != base || len(clean.Changes) != 0 {
		t.Fatalf("clean Status = %+v, %v", clean, err)
	}

	writeFile(t, filepath.Join(wt, "mod.txt"), "modified\n")
	if err := os.Remove(filepath.Join(wt, "del.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wt, "type.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("keep.txt", filepath.Join(wt, "type.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "untracked dir", "new file.txt"), "new\n")
	writeFile(t, filepath.Join(wt, "ignored", "junk"), "junk\n")
	writeFile(t, filepath.Join(wt, "space dir", "file name.txt"), "changed space\n")
	// A staged addition that is modified again, a staged modification that is
	// deleted from the working tree, and a staged deletion.
	writeFile(t, filepath.Join(wt, "added.txt"), "added\n")
	gitrepo.Git(t, wt, "add", "added.txt")
	writeFile(t, filepath.Join(wt, "added.txt"), "added and changed\n")
	// An intent to add (git add -N) is reported as ".A".
	writeFile(t, filepath.Join(wt, "intent.txt"), "intent\n")
	gitrepo.Git(t, wt, "add", "-N", "intent.txt")
	writeFile(t, filepath.Join(wt, "both.txt"), "staged\n")
	gitrepo.Git(t, wt, "add", "both.txt")
	if err := os.Remove(filepath.Join(wt, "both.txt")); err != nil {
		t.Fatal(err)
	}
	gitrepo.Git(t, wt, "rm", "-q", "--cached", "staged-del.txt")
	if err := os.Remove(filepath.Join(wt, "staged-del.txt")); err != nil {
		t.Fatal(err)
	}

	st, err := g.Status(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if st.Head != base {
		t.Errorf("Head = %s, want %s", st.Head, base)
	}
	wantChanges(t, st.Changes,
		Change{Path: "added.txt", Status: Added},
		Change{Path: "both.txt", Status: Deleted},
		Change{Path: "del.txt", Status: Deleted},
		Change{Path: "intent.txt", Status: Added},
		Change{Path: "mod.txt", Status: Modified},
		Change{Path: "space dir/file name.txt", Status: Modified},
		Change{Path: "staged-del.txt", Status: Deleted},
		Change{Path: "type.txt", Status: TypeChanged},
		Change{Path: "untracked dir/new file.txt", Status: Added},
	)
	// The worktree itself was only read.
	if got := gitrepo.Git(t, wt, "diff", "--cached", "--name-only"); !strings.Contains(got, "added.txt") {
		t.Errorf("the staged state was lost: %q", got)
	}
}

func TestParseStatus(t *testing.T) {
	const oid = "0123456789abcdef0123456789abcdef01234567"
	entry := func(xy, path string) string {
		return "1 " + xy + " N... 100644 100644 100644 " + oid + " " + oid + " " + path
	}
	header := "# branch.oid " + oid + "\x00# branch.head main\x00"
	for _, tt := range []struct {
		xy   string
		want Status
	}{
		{"A.", Added}, {"AM", Added}, {"AD", Added}, {"AT", Added}, {".A", Added},
		{"D.", Deleted}, {".D", Deleted}, {"MD", Deleted}, {"TD", Deleted},
		{"T.", TypeChanged}, {".T", TypeChanged}, {"TM", TypeChanged}, {"MT", TypeChanged},
		{"M.", Modified}, {".M", Modified}, {"MM", Modified},
	} {
		st, err := parseStatus([]byte(header + entry(tt.xy, "a b/c d") + "\x00"))
		if err != nil {
			t.Errorf("%s: %v", tt.xy, err)
			continue
		}
		wantChanges(t, st.Changes, Change{Path: "a b/c d", Status: tt.want})
	}

	st, err := parseStatus([]byte(header + "? z.txt\x00" + entry(".M", "m.txt") + "\x00? a.txt\x00"))
	if err != nil || st.Head != oid {
		t.Fatalf("parseStatus = %+v, %v", st, err)
	}
	wantChanges(t, st.Changes, Change{Path: "a.txt", Status: Added}, Change{Path: "m.txt", Status: Modified}, Change{Path: "z.txt", Status: Added})

	empty, err := parseStatus([]byte(header))
	if err != nil || empty.Changes == nil || len(empty.Changes) != 0 {
		t.Fatalf("empty status = %+v, %v", empty, err)
	}

	for _, bad := range []string{
		header + entry("R.", "x") + "\x00",
		header + entry("U.", "x") + "\x00",
		header + entry("..", "x") + "\x00",
		header + entry("?M", "x") + "\x00",
		header + entry("M", "x") + "\x00",
		header + "u UU N... 100644 100644 100644 100644 " + oid + " " + oid + " " + oid + " x\x00",
		header + "2 R. N... 100644 100644 100644 " + oid + " " + oid + " R100 new\x00old\x00",
		header + "! ignored\x00",
		header + "1 M. N... 100644 100644 100644 " + oid + " " + oid + " \x00",
		"? only-untracked\x00",
		"# branch.oid abc\x00",
	} {
		if _, err := parseStatus([]byte(bad)); err == nil {
			t.Errorf("parseStatus accepted %q", bad)
		}
	}
	_, err = parseStatus([]byte("# branch.oid (initial)\x00# branch.head main\x00"))
	wantIs(t, err, ErrNoCommit)
}

func TestParseRaw(t *testing.T) {
	const oid = "0123456789abcdef0123456789abcdef01234567"
	const zero = "0000000000000000000000000000000000000000"
	rec := func(src, dst, letter, path string) string {
		return ":" + src + " " + dst + " " + zero + " " + oid + " " + letter + "\x00" + path + "\x00"
	}
	got, err := parseRaw([]byte(
		rec("100644", "100644", "M", "z.txt") + rec("000000", "100644", "A", "a b.txt") +
			rec("100644", "000000", "D", "m\\x") + rec("100644", "120000", "T", "t") +
			rec("000000", "160000", "A", "vendor/new") + rec("160000", "160000", "M", "vendor/lib") +
			rec("160000", "100644", "T", "was-a-gitlink") + rec("100755", "160000", "T", "becomes-a-gitlink")))
	if err != nil {
		t.Fatal(err)
	}
	wantChanges(t, got,
		Change{Path: "a b.txt", Status: Added}, Change{Path: "becomes-a-gitlink", Status: TypeChanged, Gitlink: true},
		Change{Path: "m\\x", Status: Deleted}, Change{Path: "t", Status: TypeChanged},
		Change{Path: "vendor/lib", Status: Modified, Gitlink: true}, Change{Path: "vendor/new", Status: Added, Gitlink: true},
		Change{Path: "was-a-gitlink", Status: TypeChanged, Gitlink: true}, Change{Path: "z.txt", Status: Modified})
	empty, err := parseRaw(nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty = %v, %v", empty, err)
	}
	for _, bad := range []string{
		":100644 100644 a M\x00x\x00",                    // too few fields
		rec("100644", "100644", "R100", "x"),             // a rename
		rec("100644", "100644", "U", "x"),                // unmerged
		rec("100644", "100644", "X", "x"),                // unknown letter
		rec("100644", "100644", "MM", "x"),               // two letters
		rec("100644", "100644", "M", ""),                 // empty path
		rec("10064", "100644", "M", "x"),                 // a short mode
		rec("100648", "100644", "M", "x"),                // not octal
		"M\x00a\x00",                                     // the old --name-status form
		rec("100644", "100644", "M", "x") + "stray\x00",  // an odd number of fields
		oid + "\x00" + rec("100644", "100644", "M", "x"), // a commit header
	} {
		if _, err := parseRaw([]byte(bad)); err == nil {
			t.Errorf("parseRaw accepted %q", bad)
		}
	}
}

// ---------------------------------------------------------------------------
// Refs
// ---------------------------------------------------------------------------

func TestRefNamesOutsideBellonaAreRefused(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	for _, ref := range []string{
		"refs/heads/main", "refs/tags/v1", "refs/bellona", "refs/bellona/", "refs/bellonax/runs/r", "HEAD", "",
		"refs/bellona/../heads/main", "refs/bellona/runs/../../heads/main", "refs/bellona/./x", "refs/bellona//x",
		"refs/bellona/x/", "refs/bellona/x.lock", "refs/bellona/.x", "refs/bellona/x y", "refs/bellona/x:y",
		"refs/bellona/x~1", "refs/bellona/x^", "refs/bellona/x*", "refs/bellona/x?", "refs/bellona/x[", "refs/bellona/x\\y",
		"refs/bellona/x@{1}", "refs/bellona/x\ny", "refs/bellona/-x/..", "/refs/bellona/x", "refs/bellona/x.",
		"-refs/bellona/x",
	} {
		if err := g.CreateRef(ctx, repo, ref, base); !errors.Is(err, ErrNotBellonaRef) {
			t.Errorf("CreateRef(%q) = %v, want ErrNotBellonaRef", ref, err)
		}
		if err := g.UpdateRef(ctx, repo, ref, base, base); !errors.Is(err, ErrNotBellonaRef) {
			t.Errorf("UpdateRef(%q) = %v, want ErrNotBellonaRef", ref, err)
		}
	}
	if got := gitrepo.Git(t, repo, "for-each-ref", "--format=%(refname)"); got != "refs/heads/main" {
		t.Errorf("refs = %q, want only the user's branch", got)
	}
	if got := gitrepo.Git(t, repo, "rev-parse", "refs/heads/main"); got != base {
		t.Errorf("the user's branch moved to %s", got)
	}
	for _, ref := range []string{"HEAD", "main", "refs/heads/../x", "-x", "refs/heads/x y", ""} {
		if _, _, err := g.ReadRef(ctx, repo, ref); err == nil {
			t.Errorf("ReadRef(%q) accepted the name", ref)
		}
	}
}

func TestCreateAndReadRef(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	second := commitFiles(t, repo, map[string]string{"second.txt": "second\n"})
	const ref = "refs/bellona/runs/run-0123456789abcdef/integration"

	if _, ok, err := g.ReadRef(ctx, repo, ref); err != nil || ok {
		t.Fatalf("ReadRef of a missing ref = %v, %v", ok, err)
	}
	if err := g.CreateRef(ctx, repo, ref, base); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := g.ReadRef(ctx, repo, ref); err != nil || !ok || got != base {
		t.Fatalf("ReadRef = %q, %v, %v, want %s", got, ok, err, base)
	}
	if got := gitrepo.Git(t, repo, "rev-parse", ref); got != base {
		t.Errorf("git sees %s, want %s", got, base)
	}
	// Creating it again at the same commit is a no-op; at another commit it is
	// refused and the ref stays.
	if err := g.CreateRef(ctx, repo, ref, base); err != nil {
		t.Errorf("repeated CreateRef: %v", err)
	}
	wantIs(t, g.CreateRef(ctx, repo, ref, second), ErrRefExists)
	if got := gitrepo.Git(t, repo, "rev-parse", ref); got != base {
		t.Errorf("a refused CreateRef moved the ref to %s", got)
	}
	// A user branch can be read, never written.
	if got, ok, err := g.ReadRef(ctx, repo, "refs/heads/main"); err != nil || !ok || got != second {
		t.Errorf("ReadRef(main) = %q, %v, %v", got, ok, err)
	}
}

func TestRefArgumentsAreValidated(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	tree := gitrepo.Git(t, repo, "rev-parse", base+"^{tree}")
	const ref = "refs/bellona/x"
	for _, bad := range []string{"", "abc", strings.ToUpper(base), base[:39], base + "0", "HEAD", strings.Repeat("g", 40), base + "\n"} {
		wantIs(t, g.CreateRef(ctx, repo, ref, bad), ErrInvalidObject)
		wantIs(t, g.UpdateRef(ctx, repo, ref, bad, base), ErrInvalidObject)
		wantIs(t, g.UpdateRef(ctx, repo, ref, base, bad), ErrInvalidObject)
		if _, err := g.IsAncestor(ctx, repo, bad, base); !errors.Is(err, ErrInvalidObject) {
			t.Errorf("IsAncestor(%q) = %v", bad, err)
		}
		if _, err := g.TreeOf(ctx, repo, bad); !errors.Is(err, ErrInvalidObject) {
			t.Errorf("TreeOf(%q) = %v", bad, err)
		}
		if _, err := g.FirstParent(ctx, repo, bad); !errors.Is(err, ErrInvalidObject) {
			t.Errorf("FirstParent(%q) = %v", bad, err)
		}
		if _, err := g.Diff(ctx, repo, bad, base); !errors.Is(err, ErrInvalidObject) {
			t.Errorf("Diff(%q) = %v", bad, err)
		}
		wantIs(t, g.AddWorktree(ctx, repo, filepath.Join(t.TempDir(), "wt"), bad), ErrInvalidObject)
		if _, err := g.ChangeSet(ctx, repo, bad); !errors.Is(err, ErrInvalidObject) {
			t.Errorf("ChangeSet(%q) = %v", bad, err)
		}
	}
	// A well-formed name that is no commit of the repository, and a tree.
	wantIs(t, g.CreateRef(ctx, repo, ref, strings.Repeat("1", 40)), ErrInvalidObject)
	wantIs(t, g.CreateRef(ctx, repo, ref, tree), ErrInvalidObject)
	wantIs(t, g.UpdateRef(ctx, repo, ref, tree, base), ErrInvalidObject)
	if _, ok, err := g.ReadRef(ctx, repo, ref); err != nil || ok {
		t.Errorf("a refused ref exists: %v, %v", ok, err)
	}
	// SHA-256 object names have the right length too.
	if !validObject(strings.Repeat("a", 64)) || validObject(strings.Repeat("a", 41)) {
		t.Error("validObject does not accept exactly 40 or 64 digits")
	}
}

func TestUpdateRefIsACompareAndSwap(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	second := commitFiles(t, repo, map[string]string{"second.txt": "second\n"})
	third := commitFiles(t, repo, map[string]string{"third.txt": "third\n"})
	const ref = "refs/bellona/runs/r/integration"
	if err := g.CreateRef(ctx, repo, ref, base); err != nil {
		t.Fatal(err)
	}

	if err := g.UpdateRef(ctx, repo, ref, second, base); err != nil {
		t.Fatal(err)
	}
	if got := gitrepo.Git(t, repo, "rev-parse", ref); got != second {
		t.Fatalf("ref = %s, want %s", got, second)
	}
	// A stale expectation fails and leaves the ref alone.
	err := g.UpdateRef(ctx, repo, ref, third, base)
	wantIs(t, err, ErrRefMoved)
	if errors.Is(err, ErrGit) {
		t.Errorf("ErrRefMoved also matches ErrGit: %v", err)
	}
	if got := gitrepo.Git(t, repo, "rev-parse", ref); got != second {
		t.Errorf("a refused UpdateRef moved the ref to %s", got)
	}
	// A ref that does not exist is not at the expected commit.
	wantIs(t, g.UpdateRef(ctx, repo, "refs/bellona/runs/r/missing", third, base), ErrRefMoved)
	if _, ok, err := g.ReadRef(ctx, repo, "refs/bellona/runs/r/missing"); err != nil || ok {
		t.Errorf("UpdateRef created a ref: %v, %v", ok, err)
	}
	// The same value is accepted when the expectation holds.
	if err := g.UpdateRef(ctx, repo, ref, second, second); err != nil {
		t.Errorf("no-op UpdateRef: %v", err)
	}
	if got := gitrepo.Git(t, repo, "rev-parse", "refs/heads/main"); got != third {
		t.Errorf("the user's branch is at %s, want %s", got, third)
	}
}

func TestARefIsNeverFollowedThroughASymbolicRef(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	second := commitFiles(t, repo, map[string]string{"second.txt": "second\n"})
	gitrepo.Git(t, repo, "symbolic-ref", "refs/bellona/evil", "refs/heads/main")

	// Whatever these calls do to the symbolic ref itself, the branch it points at
	// must not move.
	_ = g.UpdateRef(ctx, repo, "refs/bellona/evil", base, second)
	if got := gitrepo.Git(t, repo, "rev-parse", "refs/heads/main"); got != second {
		t.Errorf("UpdateRef moved the user's branch to %s through a symbolic ref", got)
	}
	gitrepo.Git(t, repo, "symbolic-ref", "refs/bellona/evil2", "refs/heads/main")
	_ = g.CreateRef(ctx, repo, "refs/bellona/evil2", base)
	if got := gitrepo.Git(t, repo, "rev-parse", "refs/heads/main"); got != second {
		t.Errorf("CreateRef moved the user's branch to %s through a symbolic ref", got)
	}
}

func TestGraphQueries(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	second := commitFiles(t, repo, map[string]string{"README.md": "changed\n", "added.txt": "added\n"})

	for _, tt := range []struct {
		a, d string
		want bool
	}{{base, second, true}, {second, base, false}, {base, base, true}} {
		got, err := g.IsAncestor(ctx, repo, tt.a, tt.d)
		if err != nil || got != tt.want {
			t.Errorf("IsAncestor(%s, %s) = %v, %v, want %v", tt.a[:7], tt.d[:7], got, err, tt.want)
		}
	}
	if _, err := g.IsAncestor(ctx, repo, strings.Repeat("1", 40), base); !errors.Is(err, ErrGit) {
		t.Errorf("IsAncestor of an unknown commit = %v, want ErrGit", err)
	}

	tree, err := g.TreeOf(ctx, repo, second)
	if want := gitrepo.Git(t, repo, "rev-parse", second+"^{tree}"); err != nil || tree != want {
		t.Errorf("TreeOf = %q, %v, want %s", tree, err, want)
	}
	if parent, err := g.FirstParent(ctx, repo, second); err != nil || parent != base {
		t.Errorf("FirstParent = %q, %v, want %s", parent, err, base)
	}
	_, err = g.FirstParent(ctx, repo, base)
	wantIs(t, err, ErrNoCommit)

	changes, err := g.Diff(ctx, repo, base, second)
	if err != nil {
		t.Fatal(err)
	}
	wantChanges(t, changes, Change{Path: "README.md", Status: Modified}, Change{Path: "added.txt", Status: Added})
	reverse, err := g.Diff(ctx, repo, second, base)
	if err != nil {
		t.Fatal(err)
	}
	wantChanges(t, reverse, Change{Path: "README.md", Status: Modified}, Change{Path: "added.txt", Status: Deleted})
	none, err := g.Diff(ctx, repo, base, base)
	if err != nil || len(none) != 0 {
		t.Errorf("Diff(base, base) = %v, %v", none, err)
	}
}

// ---------------------------------------------------------------------------
// Worktrees
// ---------------------------------------------------------------------------

func TestAddWorktree(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	second := commitFiles(t, repo, map[string]string{"second.txt": "second\n"})

	// Git creates the parent directories; the worktree is detached at the commit.
	wt := filepath.Join(t.TempDir(), "state", "runs", "r1", "worktrees", "rev-0001", "phase-1")
	if err := g.AddWorktree(ctx, repo, wt, base); err != nil {
		t.Fatal(err)
	}
	if got := head(t, wt); got != base {
		t.Errorf("worktree HEAD = %s, want %s", got, base)
	}
	if got := gitrepo.Git(t, wt, "rev-parse", "--abbrev-ref", "HEAD"); got != "HEAD" {
		t.Errorf("worktree is on %q, want a detached HEAD", got)
	}
	if _, err := os.Stat(filepath.Join(wt, "README.md")); err != nil {
		t.Errorf("the worktree has no checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, "second.txt")); err == nil {
		t.Error("the worktree holds a file of the later commit")
	}

	// A repeated call for the same commit changes nothing.
	if err := g.AddWorktree(ctx, repo, wt, base); err != nil {
		t.Errorf("repeated AddWorktree: %v", err)
	}
	// Another commit, or a change, is a conflict.
	wantIs(t, g.AddWorktree(ctx, repo, wt, second), ErrWorktreeConflict)
	writeFile(t, filepath.Join(wt, "scratch.txt"), "scratch\n")
	wantIs(t, g.AddWorktree(ctx, repo, wt, base), ErrWorktreeConflict)
	if _, err := os.Stat(filepath.Join(wt, "scratch.txt")); err != nil {
		t.Errorf("a refused AddWorktree touched the worktree: %v", err)
	}

	t.Run("an ignored file does not make a worktree conflict", func(t *testing.T) {
		repo := gitrepo.New(t)
		base := commitFiles(t, repo, map[string]string{".gitignore": "ignored/\n"})
		wt := newWorktree(t, g, repo, base)
		writeFile(t, filepath.Join(wt, "ignored", "junk"), "junk\n")
		if err := g.AddWorktree(ctx, repo, wt, base); err != nil {
			t.Errorf("AddWorktree over ignored files: %v", err)
		}
	})

	t.Run("two worktrees at once", func(t *testing.T) {
		a := newWorktree(t, g, repo, second)
		b := newWorktree(t, g, repo, second)
		if a == b || head(t, a) != second || head(t, b) != second {
			t.Errorf("worktrees %s and %s", a, b)
		}
	})
}

func TestAddWorktreeRefusesAPathInsideTheRepository(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Skipf("cannot create a symbolic link: %v", err)
	}
	for name, path := range map[string]string{
		"the top level":            repo,
		"a subdirectory":           filepath.Join(repo, "wt"),
		"a deep path":              filepath.Join(repo, "a", "b", "c"),
		"the Git directory":        filepath.Join(repo, ".git"),
		"inside the Git directory": filepath.Join(repo, ".git", "wt"),
		"through a symbolic link":  filepath.Join(alias, "wt"),
		"the link itself":          alias,
	} {
		t.Run(name, func(t *testing.T) {
			wantIs(t, g.AddWorktree(ctx, repo, path, base), ErrInsideRepository)
		})
	}
	if _, err := os.Stat(filepath.Join(repo, "wt")); err == nil {
		t.Error("a worktree was created inside the repository")
	}
	if _, err := os.Stat(filepath.Join(repo, "a")); err == nil {
		t.Error("a directory was created inside the repository")
	}
	// A sibling whose name starts like the repository's is outside it.
	sibling := repo + "-sibling"
	if err := g.AddWorktree(ctx, repo, sibling, base); err != nil {
		t.Errorf("a sibling directory was refused: %v", err)
	}
}

func TestAddWorktreeRefusesOtherExistingPaths(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo := gitrepo.New(t)
	base := head(t, repo)
	root := t.TempDir()

	t.Run("an empty directory", func(t *testing.T) {
		dir := filepath.Join(root, "empty")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		wantIs(t, g.AddWorktree(ctx, repo, dir, base), ErrWorktreeConflict)
	})
	t.Run("a directory with files", func(t *testing.T) {
		dir := filepath.Join(root, "full")
		writeFile(t, filepath.Join(dir, "file"), "x\n")
		wantIs(t, g.AddWorktree(ctx, repo, dir, base), ErrWorktreeConflict)
	})
	t.Run("a file", func(t *testing.T) {
		file := filepath.Join(root, "file")
		writeFile(t, file, "x\n")
		wantIs(t, g.AddWorktree(ctx, repo, file, base), ErrWorktreeConflict)
	})
	t.Run("a symbolic link to a worktree", func(t *testing.T) {
		wt := newWorktree(t, g, repo, base)
		link := filepath.Join(root, "link")
		if err := os.Symlink(wt, link); err != nil {
			t.Skipf("cannot create a symbolic link: %v", err)
		}
		wantIs(t, g.AddWorktree(ctx, repo, link, base), ErrWorktreeConflict)
	})
	t.Run("a directory inside a worktree", func(t *testing.T) {
		wt := newWorktree(t, g, repo, base)
		sub := filepath.Join(wt, "sub")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		wantIs(t, g.AddWorktree(ctx, repo, sub, base), ErrWorktreeConflict)
	})
	t.Run("a worktree of another repository at the same commit", func(t *testing.T) {
		other := gitrepo.New(t)
		if head(t, other) != base {
			t.Skip("the two test repositories do not share their commit")
		}
		wt := newWorktree(t, g, other, base)
		wantIs(t, g.AddWorktree(ctx, repo, wt, base), ErrWorktreeConflict)
	})
	t.Run("a repository of its own", func(t *testing.T) {
		wantIs(t, g.AddWorktree(ctx, repo, gitrepo.New(t), base), ErrWorktreeConflict)
	})
	t.Run("a relative path", func(t *testing.T) {
		if err := g.AddWorktree(ctx, repo, "rel/wt", base); err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("an unclean path", func(t *testing.T) {
		if err := g.AddWorktree(ctx, repo, root+"/a/../b", base); err == nil {
			t.Error("an unclean path was accepted")
		}
	})
	t.Run("an unknown commit", func(t *testing.T) {
		path := filepath.Join(root, "unknown")
		err := g.AddWorktree(ctx, repo, path, strings.Repeat("1", 40))
		if err == nil {
			t.Fatal("an unknown commit was accepted")
		}
	})
}

// ---------------------------------------------------------------------------
// Change sets and snapshots
// ---------------------------------------------------------------------------

// changeRepo returns a repository with tracked files for every kind of change,
// and the base commit.
func changeRepo(t *testing.T) (repo, base string) {
	t.Helper()
	repo = gitrepo.New(t)
	base = commitFiles(t, repo, map[string]string{
		".gitignore": "ignored/\n*.tmp\n", "a.txt": "a\n", "del.txt": "del\n", "dir/b.txt": "b\n",
		"ren.txt": "a long enough content to be a rename candidate\nsecond line\nthird line\n", "type.txt": "type\n",
	})
	return repo, base
}

func TestChangeSet(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo, base := changeRepo(t)
	wt := newWorktree(t, g, repo, base)

	writeFile(t, filepath.Join(wt, "a.txt"), "a changed\n")
	writeFile(t, filepath.Join(wt, "dir", "new.txt"), "new\n")
	if err := os.Remove(filepath.Join(wt, "del.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(wt, "ren.txt"), filepath.Join(wt, "ren2.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wt, "type.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(wt, "type.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, "ignored", "junk.bin"), "junk\n")
	writeFile(t, filepath.Join(wt, "scratch.tmp"), "tmp\n")

	statusBefore := gitrepo.Git(t, wt, "status", "--porcelain=v1", "--untracked-files=all")
	cs, err := g.ChangeSet(ctx, wt, base)
	if err != nil {
		t.Fatal(err)
	}
	if cs.Base != base || cs.Head != base || !cs.Descends {
		t.Errorf("ChangeSet = base %s head %s descends %v", cs.Base, cs.Head, cs.Descends)
	}
	// A rename is a deletion and an addition; ignored files are absent; the
	// paths are sorted.
	wantChanges(t, cs.Changes,
		Change{Path: "a.txt", Status: Modified},
		Change{Path: "del.txt", Status: Deleted},
		Change{Path: "dir/new.txt", Status: Added},
		Change{Path: "ren.txt", Status: Deleted},
		Change{Path: "ren2.txt", Status: Added},
		Change{Path: "type.txt", Status: TypeChanged},
	)

	// The tree is that of the full working tree.
	files := strings.Split(gitrepo.Git(t, repo, "ls-tree", "-r", "--name-only", cs.Tree), "\n")
	wantFiles := []string{".gitignore", "README.md", "a.txt", "dir/b.txt", "dir/new.txt", "ren2.txt", "type.txt"}
	if !slices.Equal(files, wantFiles) {
		t.Errorf("files of the tree = %q, want %q", files, wantFiles)
	}
	if got := gitrepo.Git(t, repo, "cat-file", "-p", cs.Tree+":a.txt"); got != "a changed" {
		t.Errorf("a.txt in the tree = %q", got)
	}
	if got := gitrepo.Git(t, repo, "ls-tree", cs.Tree, "type.txt"); !strings.HasPrefix(got, "120000 ") {
		t.Errorf("type.txt in the tree = %q, want a symbolic link", got)
	}

	// The worktree's own index and files are unchanged: nothing is staged, and
	// the status is what it was.
	if got := gitrepo.Git(t, wt, "diff", "--cached", "--name-only"); got != "" {
		t.Errorf("ChangeSet staged %q in the worktree's index", got)
	}
	if got := gitrepo.Git(t, wt, "status", "--porcelain=v1", "--untracked-files=all"); got != statusBefore {
		t.Errorf("the status changed:\n%s\n--- was\n%s", got, statusBefore)
	}
	gitDir := gitrepo.Git(t, wt, "rev-parse", "--absolute-git-dir")
	if _, err := os.Stat(filepath.Join(gitDir, "bellona-index")); err != nil {
		t.Errorf("the private index is not in the Git directory of the worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(gitDir, "index")); err != nil {
		t.Errorf("the worktree's index is gone: %v", err)
	}

	t.Run("a second call sees what is there now", func(t *testing.T) {
		// Undo everything and add one file: stale entries of the first call must
		// not survive in the private index.
		writeFile(t, filepath.Join(wt, "a.txt"), "a\n")
		writeFile(t, filepath.Join(wt, "del.txt"), "del\n")
		writeFile(t, filepath.Join(wt, "ren.txt"), "a long enough content to be a rename candidate\nsecond line\nthird line\n")
		if err := os.Remove(filepath.Join(wt, "ren2.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(wt, "dir", "new.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(wt, "type.txt")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(wt, "type.txt"), "type\n")
		writeFile(t, filepath.Join(wt, "only.txt"), "only\n")
		again, err := g.ChangeSet(ctx, wt, base)
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, again.Changes, Change{Path: "only.txt", Status: Added})
	})

	t.Run("nothing changed", func(t *testing.T) {
		repo, base := changeRepo(t)
		wt := newWorktree(t, g, repo, base)
		cs, err := g.ChangeSet(ctx, wt, base)
		if err != nil {
			t.Fatal(err)
		}
		want, err := g.TreeOf(ctx, repo, base)
		if err != nil || len(cs.Changes) != 0 || cs.Changes == nil || cs.Tree != want || !cs.Descends {
			t.Errorf("ChangeSet = %+v, %v, want the tree %s and no change", cs, err, want)
		}
	})
}

func TestChangeSetIncludesTheImplementersCommits(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo, base := changeRepo(t)
	wt := newWorktree(t, g, repo, base)

	writeFile(t, filepath.Join(wt, "committed.txt"), "committed\n")
	writeFile(t, filepath.Join(wt, "a.txt"), "a committed\n")
	gitrepo.Git(t, wt, "add", "-A")
	gitrepo.Git(t, wt, "commit", "--no-verify", "-q", "-m", "implementer commit")
	own := head(t, wt)
	writeFile(t, filepath.Join(wt, "a.txt"), "a changed again\n")
	writeFile(t, filepath.Join(wt, "untracked.txt"), "untracked\n")
	if err := os.Remove(filepath.Join(wt, "del.txt")); err != nil {
		t.Fatal(err)
	}

	cs, err := g.ChangeSet(ctx, wt, base)
	if err != nil {
		t.Fatal(err)
	}
	if cs.Head != own || !cs.Descends || cs.Base != base {
		t.Errorf("ChangeSet = head %s descends %v base %s, want head %s", cs.Head, cs.Descends, cs.Base, own)
	}
	wantChanges(t, cs.Changes,
		Change{Path: "a.txt", Status: Modified},
		Change{Path: "committed.txt", Status: Added},
		Change{Path: "del.txt", Status: Deleted},
		Change{Path: "untracked.txt", Status: Added},
	)
	if got := gitrepo.Git(t, repo, "cat-file", "-p", cs.Tree+":a.txt"); got != "a changed again" {
		t.Errorf("a.txt in the tree = %q", got)
	}

	cand, err := g.Snapshot(ctx, wt, cs, "refs/bellona/runs/r/candidates/a", "candidate", fixedTime())
	if err != nil {
		t.Fatal(err)
	}
	if cand.Parent != own || cand.Tree != cs.Tree {
		t.Errorf("Candidate = %+v, want parent %s and tree %s", cand, own, cs.Tree)
	}
	if got := gitrepo.Git(t, repo, "rev-parse", cand.Commit+"^"); got != own {
		t.Errorf("the candidate's parent is %s, want the Implementer's commit %s", got, own)
	}
}

func TestChangeSetOfAHeadOutsideTheBaseLineage(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	repo, base := changeRepo(t)
	wt := newWorktree(t, g, repo, base)
	tree, err := g.TreeOf(ctx, repo, base)
	if err != nil {
		t.Fatal(err)
	}
	// A root commit has no history in common with the base.
	unrelated := gitrepo.Git(t, repo, "commit-tree", "-m", "unrelated", tree)
	gitrepo.Git(t, wt, "checkout", "-q", "--detach", unrelated)
	writeFile(t, filepath.Join(wt, "a.txt"), "a changed\n")

	cs, err := g.ChangeSet(ctx, wt, base)
	if err != nil {
		t.Fatal(err)
	}
	if cs.Descends || cs.Head != unrelated {
		t.Errorf("ChangeSet = head %s descends %v, want head %s that does not descend", cs.Head, cs.Descends, unrelated)
	}
	wantChanges(t, cs.Changes, Change{Path: "a.txt", Status: Modified})

	const ref = "refs/bellona/runs/r/candidates/unrelated"
	_, err = g.Snapshot(ctx, wt, cs, ref, "candidate", fixedTime())
	wantIs(t, err, ErrNotDescendant)
	if _, ok, err := g.ReadRef(ctx, repo, ref); err != nil || ok {
		t.Errorf("a refused Snapshot created the ref: %v, %v", ok, err)
	}
}

func TestChangeSetNeedsABaseThatExists(t *testing.T) {
	g := newGit(t)
	repo, base := changeRepo(t)
	wt := newWorktree(t, g, repo, base)
	_, err := g.ChangeSet(t.Context(), wt, strings.Repeat("1", 40))
	wantIs(t, err, ErrGit)
}

// snapshotScenario runs the same steps in a fresh repository and returns the
// commit of the candidate.
func snapshotScenario(t *testing.T, g *Git, ref, message string, when time.Time) (repo, wt string, cs ChangeSet, cand Candidate) {
	t.Helper()
	repo = gitrepo.New(t)
	base := head(t, repo)
	wt = newWorktree(t, g, repo, base)
	writeFile(t, filepath.Join(wt, "README.md"), "# Changed\n")
	writeFile(t, filepath.Join(wt, "src", "new.go"), "package src\n")
	var err error
	if cs, err = g.ChangeSet(t.Context(), wt, base); err != nil {
		t.Fatal(err)
	}
	if cand, err = g.Snapshot(t.Context(), wt, cs, ref, message, when); err != nil {
		t.Fatal(err)
	}
	return repo, wt, cs, cand
}

func TestSnapshot(t *testing.T) {
	g := newGit(t)
	ctx := t.Context()
	const ref = "refs/bellona/runs/run-0123456789abcdef/candidates/attempt-0123456789abcdef"
	repo, wt, cs, cand := snapshotScenario(t, g, ref, "Candidate of phase-1", fixedTime())

	if cand.Tree != cs.Tree || cand.Parent != cs.Head || !validObject(cand.Commit) {
		t.Fatalf("Candidate = %+v for the change set %+v", cand, cs)
	}
	got := gitrepo.Git(t, repo, "log", "-1", "--format=%an|%ae|%cn|%ce|%at|%ct|%ai|%P|%T|%B", cand.Commit)
	want := fmt.Sprintf("Bellona|bellona@localhost|Bellona|bellona@localhost|1700000000|1700000000|2023-11-14 22:13:20 +0000|%s|%s|Candidate of phase-1\n", cs.Head, cs.Tree)
	if got != strings.TrimSuffix(want, "\n") {
		t.Errorf("commit =\n%s\nwant\n%s", got, want)
	}
	if hdr := gitrepo.Git(t, repo, "cat-file", "commit", cand.Commit); strings.Contains(hdr, "gpgsig") {
		t.Errorf("the candidate is signed:\n%s", hdr)
	}
	if r, ok, err := g.ReadRef(ctx, repo, ref); err != nil || !ok || r != cand.Commit {
		t.Errorf("the candidate ref = %q, %v, %v, want %s", r, ok, err, cand.Commit)
	}
	// The worktree and its index were not touched by the snapshot.
	if got := gitrepo.Git(t, wt, "diff", "--cached", "--name-only"); got != "" {
		t.Errorf("Snapshot staged %q", got)
	}
	if got := head(t, wt); got != cs.Head {
		t.Errorf("the worktree's HEAD moved to %s", got)
	}

	t.Run("a repeated call is idempotent", func(t *testing.T) {
		again, err := g.Snapshot(ctx, wt, cs, ref, "Candidate of phase-1", fixedTime())
		if err != nil || again != cand {
			t.Errorf("repeated Snapshot = %+v, %v, want %+v", again, err, cand)
		}
	})

	t.Run("another commit for the same ref is refused", func(t *testing.T) {
		_, err := g.Snapshot(ctx, wt, cs, ref, "another message", fixedTime())
		wantIs(t, err, ErrRefExists)
		_, err = g.Snapshot(ctx, wt, cs, ref, "Candidate of phase-1", fixedTime().Add(time.Second))
		wantIs(t, err, ErrRefExists)
		if r, _, _ := g.ReadRef(ctx, repo, ref); r != cand.Commit {
			t.Errorf("the ref moved to %s", r)
		}
	})

	t.Run("a ref outside Bellona's is refused before anything is created", func(t *testing.T) {
		_, err := g.Snapshot(ctx, wt, cs, "refs/heads/candidate", "x", fixedTime())
		wantIs(t, err, ErrNotBellonaRef)
		if _, ok, err := g.ReadRef(ctx, repo, "refs/heads/candidate"); err != nil || ok {
			t.Errorf("a branch was created: %v, %v", ok, err)
		}
	})

	t.Run("arguments", func(t *testing.T) {
		const r = "refs/bellona/runs/r/candidates/args"
		bad := cs
		bad.Tree = "abc"
		_, err := g.Snapshot(ctx, wt, bad, r, "x", fixedTime())
		wantIs(t, err, ErrInvalidObject)
		bad = cs
		bad.Head = ""
		_, err = g.Snapshot(ctx, wt, bad, r, "x", fixedTime())
		wantIs(t, err, ErrInvalidObject)
		if _, err := g.Snapshot(ctx, wt, cs, r, "x", time.Unix(-1, 0)); err == nil {
			t.Error("a time before 1970 was accepted")
		}
		if _, err := g.Snapshot(ctx, wt, cs, r, "x\x00y", fixedTime()); err == nil {
			t.Error("a message with a NUL byte was accepted")
		}
		if _, ok, err := g.ReadRef(ctx, repo, r); err != nil || ok {
			t.Errorf("a refused Snapshot created the ref: %v, %v", ok, err)
		}
	})
}

func TestSnapshotCommitIsDeterministic(t *testing.T) {
	g := newGit(t)
	const ref = "refs/bellona/runs/r/candidates/a"
	_, _, csA, a := snapshotScenario(t, g, ref, "candidate", fixedTime())
	_, _, csB, b := snapshotScenario(t, g, ref, "candidate", fixedTime())
	if csA.Base != csB.Base {
		t.Skip("the two test repositories do not share their base commit")
	}
	if a != b {
		t.Errorf("two independent runs gave %+v and %+v", a, b)
	}
	_, _, _, c := snapshotScenario(t, g, ref, "candidate", fixedTime().Add(time.Second))
	if c.Commit == a.Commit {
		t.Error("the commit time does not enter the commit")
	}
	_, _, _, d := snapshotScenario(t, g, ref, "another candidate", fixedTime())
	if d.Commit == a.Commit {
		t.Error("the message does not enter the commit")
	}
}

// TestSHA256Repository runs the whole sequence in a repository whose object
// names have 64 digits. The test is skipped when this Git cannot create one.
func TestSHA256Repository(t *testing.T) {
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
	if len(base) != 64 {
		t.Fatalf("the base commit %q has %d digits, want 64", base, len(base))
	}

	r, err := g.Inspect(ctx, repo)
	if err != nil || r.Head != base || r.Dirty {
		t.Fatalf("Inspect = %+v, %v", r, err)
	}
	wt := newWorktree(t, g, repo, base)
	writeFile(t, filepath.Join(wt, "a.txt"), "changed\n")
	writeFile(t, filepath.Join(wt, "b.txt"), "b\n")
	cs, err := g.ChangeSet(ctx, wt, base)
	if err != nil || len(cs.Tree) != 64 || !cs.Descends {
		t.Fatalf("ChangeSet = %+v, %v", cs, err)
	}
	wantChanges(t, cs.Changes, Change{Path: "a.txt", Status: Modified}, Change{Path: "b.txt", Status: Added})
	const ref = "refs/bellona/runs/r/candidates/a"
	cand, err := g.Snapshot(ctx, wt, cs, ref, "candidate", fixedTime())
	if err != nil || len(cand.Commit) != 64 {
		t.Fatalf("Snapshot = %+v, %v", cand, err)
	}
	const integration = "refs/bellona/runs/r/integration"
	if err := g.CreateRef(ctx, repo, integration, base); err != nil {
		t.Fatal(err)
	}
	if err := g.UpdateRef(ctx, repo, integration, cand.Commit, base); err != nil {
		t.Fatal(err)
	}
	wantIs(t, g.UpdateRef(ctx, repo, integration, base, base), ErrRefMoved)
	if ok, err := g.IsAncestor(ctx, repo, base, cand.Commit); err != nil || !ok {
		t.Errorf("IsAncestor = %v, %v", ok, err)
	}
	if parent, err := g.FirstParent(ctx, repo, cand.Commit); err != nil || parent != base {
		t.Errorf("FirstParent = %q, %v", parent, err)
	}
}

// ---------------------------------------------------------------------------
// The Git under test
// ---------------------------------------------------------------------------

// gitUnderTest is a Git that the tests whose outcome depends on the Git version
// run with: the one on PATH, and one more for every directory that the
// environment variable BELLONA_TEST_GIT_DIRS lists (colon-separated).
type gitUnderTest struct {
	name  string
	path  string // Options.Git: "git" for the one on PATH, else an absolute path
	major int
	minor int
}

// hasConfigHooks reports whether this Git has configuration-based hooks
// (hook.<name>.event and hook.<name>.command, Git 2.54 and later).
func (u gitUnderTest) hasConfigHooks() bool {
	return u.major > 2 || (u.major == 2 && u.minor >= 54)
}

// env is the isolated environment of gitrepo, with the Git under test first on
// PATH, and extra entries after it.
func (u gitUnderTest) env(t *testing.T, extra ...string) []string {
	t.Helper()
	env := gitrepo.Env(t)
	if filepath.IsAbs(u.path) {
		env = append(env, "PATH="+filepath.Dir(u.path)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	return append(env, extra...)
}

// git returns a Git of the package that runs this Git.
func (u gitUnderTest) git(t *testing.T, extra ...string) *Git {
	t.Helper()
	g, err := New(Options{Git: u.path, Env: u.env(t, extra...)})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// run runs this Git directly, with none of the package's neutralisation, in dir
// with the environment env, and returns its standard output.
func (u gitUnderTest) run(t *testing.T, env []string, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(u.path, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimRight(string(out), "\r\n")
}

// gitsUnderTest returns the Gits to run a version-dependent test with. A
// directory of BELLONA_TEST_GIT_DIRS that holds no git executable fails the
// test; an unset variable means the Git on PATH only.
func gitsUnderTest(t *testing.T) []gitUnderTest {
	t.Helper()
	paths := []string{"git"}
	for dir := range strings.SplitSeq(os.Getenv("BELLONA_TEST_GIT_DIRS"), string(os.PathListSeparator)) {
		if dir == "" {
			continue
		}
		path := filepath.Join(dir, "git")
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			t.Fatalf("BELLONA_TEST_GIT_DIRS names %q, which holds no git executable: %v", dir, err)
		}
		paths = append(paths, path)
	}
	gits := make([]gitUnderTest, 0, len(paths))
	for _, path := range paths {
		u := gitUnderTest{path: path}
		out := u.run(t, u.env(t), t.TempDir(), "--version")
		if _, err := fmt.Sscanf(out, "git version %d.%d", &u.major, &u.minor); err != nil {
			t.Fatalf("cannot read the version of %s from %q: %v", path, out, err)
		}
		u.name = fmt.Sprintf("git %d.%d", u.major, u.minor)
		if path == "git" {
			u.name = "PATH " + u.name
		}
		gits = append(gits, u)
	}
	return gits
}

// forEachGit runs f as a subtest for every Git under test.
func forEachGit(t *testing.T, f func(t *testing.T, u gitUnderTest, g *Git)) {
	t.Helper()
	for _, u := range gitsUnderTest(t) {
		t.Run(u.name, func(t *testing.T) {
			f(t, u, u.git(t))
		})
	}
}

// ---------------------------------------------------------------------------
// Hooks and signing (R-INT-04)
// ---------------------------------------------------------------------------

// allHookEvents are the events of githooks(5). The guard registers a marker
// for every one of them, so an operation that fires an event that hookEvents
// does not disable fails the guard.
var allHookEvents = []string{
	"applypatch-msg", "pre-applypatch", "post-applypatch", "pre-commit", "pre-merge-commit",
	"prepare-commit-msg", "commit-msg", "post-commit", "pre-rebase", "post-checkout", "post-merge",
	"pre-push", "pre-receive", "update", "proc-receive", "post-receive", "post-update",
	"reference-transaction", "push-to-checkout", "pre-auto-gc", "post-rewrite", "sendemail-validate",
	"fsmonitor-watchman", "p4-changelist", "p4-prepare-changelist", "p4-post-changelist", "p4-pre-submit",
	"post-index-change",
}

// awkwardHook is the name of a configuration-based hook that holds every byte
// that a subsection name can hold and that a -c argument cannot carry: '=', '"',
// '\\', '.', and a space.
const awkwardHook = `we"ird=n.ame \ x`

// subsection escapes a subsection name for a configuration file.
var subsection = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// hookConfig returns the text of a configuration file that defines a
// configuration-based hook for every event of githooks(5) with the name
// prefix+event, which runs mark with the argument label+event, and, when awkward
// is set, one hook with the name awkwardHook for every event. With enabled the
// hooks of the first kind also say enabled = true.
func hookConfig(mark, prefix, label string, awkward, enabled bool) string {
	var b strings.Builder
	for _, ev := range allHookEvents {
		fmt.Fprintf(&b, "[hook \"%s\"]\n\tevent = %s\n\tcommand = '%s' %s%s\n", subsection.Replace(prefix+ev), ev, mark, label, ev)
		if enabled {
			fmt.Fprintf(&b, "[hook \"%s\"]\n\tenabled = true\n", subsection.Replace(prefix+ev))
		}
	}
	if awkward {
		fmt.Fprintf(&b, "[hook \"%s\"]\n\tcommand = '%s' %s\n", subsection.Replace(awkwardHook), mark, label+"awkward")
		for _, ev := range allHookEvents {
			fmt.Fprintf(&b, "[hook \"%s\"]\n\tevent = %s\n", subsection.Replace(awkwardHook), ev)
		}
	}
	return b.String()
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// hostileRepository makes the repository's own configuration as unfriendly as
// it can be: a script for every hook event (below core.hooksPath, or in the
// default hooks directory), the same events as configuration-based hooks, one of
// them with a name that no -c argument can carry and every other with
// enabled = true, a fsmonitor hook, forced signing with a program that does not
// exist, and automatic maintenance. Every script appends a line to marks.
func hostileRepository(t *testing.T, repo, marks string, useHooksPath bool) {
	t.Helper()
	tools := t.TempDir()
	mark := filepath.Join(tools, "mark.sh")
	writeExecutable(t, mark, "#!/bin/sh\necho \"$1\" >> '"+marks+"'\n")
	hooksDir := filepath.Join(repo, ".git", "hooks")
	if useHooksPath {
		hooksDir = filepath.Join(tools, "hooks")
		gitrepo.Git(t, repo, "config", "core.hooksPath", hooksDir)
	}
	for _, ev := range allHookEvents {
		writeExecutable(t, filepath.Join(hooksDir, ev), "#!/bin/sh\necho 'hook:"+ev+"' >> '"+marks+"'\n")
	}
	appendFile(t, filepath.Join(repo, ".git", "config"), hookConfig(mark, "m-", "config:", true, true))
	fsmonitor := filepath.Join(tools, "fsmonitor.sh")
	writeExecutable(t, fsmonitor, "#!/bin/sh\necho fsmonitor >> '"+marks+"'\n")
	gitrepo.Git(t, repo, "config", "core.fsmonitor", fsmonitor)
	gitrepo.Git(t, repo, "config", "commit.gpgSign", "true")
	gitrepo.Git(t, repo, "config", "tag.gpgSign", "true")
	gitrepo.Git(t, repo, "config", "gpg.program", "/nonexistent")
	gitrepo.Git(t, repo, "config", "gc.auto", "1")
	gitrepo.Git(t, repo, "config", "maintenance.auto", "true")
}

// requireControl checks that hooks fire when the package's neutralisation is
// absent, so that a guard that sees no mark is not passing for want of hooks: a
// traditional hook fires on every Git, a configuration-based one on a Git that
// has them, and one from the user's global configuration likewise.
func requireControl(t *testing.T, u gitUnderTest, marks string, global bool) {
	t.Helper()
	got := readFile(t, marks)
	want := []string{"hook:post-checkout"}
	if u.hasConfigHooks() {
		want = append(want, "config:post-checkout", "config:awkward")
		if global {
			want = append(want, "global:post-checkout")
		}
	}
	for _, mark := range want {
		if !slices.Contains(strings.Fields(got), mark) {
			t.Fatalf("the control did not run %s, so the guard proves nothing for this Git: marks = %q", mark, got)
		}
	}
	t.Logf("control marks: %q", slices.Compact(slices.Sorted(slices.Values(strings.Fields(got)))))
}

func TestNoHookRunsAndNoSigningIsNeeded(t *testing.T) {
	for _, u := range gitsUnderTest(t) {
		for _, tt := range []struct {
			name         string
			useHooksPath bool
			global       bool
		}{
			{"hooks under core.hooksPath", true, false},
			{"hooks in the default directory", false, false},
			{"hooks of the global configuration too", true, true},
		} {
			t.Run(u.name+"/"+tt.name, func(t *testing.T) {
				marks := filepath.Join(t.TempDir(), "marks")
				var extra []string
				if tt.global {
					tools := t.TempDir()
					mark := filepath.Join(tools, "mark.sh")
					writeExecutable(t, mark, "#!/bin/sh\necho \"$1\" >> '"+marks+"'\n")
					global := filepath.Join(tools, "gitconfig")
					writeFile(t, global, hookConfig(mark, "g-", "global:", false, false))
					extra = []string{"GIT_CONFIG_GLOBAL=" + global}
				}
				g := u.git(t, extra...)
				ctx := t.Context()
				repo := gitrepo.New(t)
				base := head(t, repo)
				hostileRepository(t, repo, marks, tt.useHooksPath)

				control := filepath.Join(t.TempDir(), "control")
				u.run(t, u.env(t, extra...), repo, "worktree", "add", "-q", "--detach", control, base)
				requireControl(t, u, marks, tt.global)

				guard := func(name string, f func() error) {
					t.Helper()
					before := readFile(t, marks)
					if err := f(); err != nil {
						t.Fatalf("%s: %v", name, err)
					}
					if after := readFile(t, marks); after != before {
						t.Fatalf("%s ran hooks: %q", name, strings.TrimPrefix(after, before))
					}
				}
				const integration = "refs/bellona/runs/r/integration"
				wt := filepath.Join(t.TempDir(), "wt")
				var cs ChangeSet
				var cand Candidate
				guard("Inspect", func() error { _, err := g.Inspect(ctx, repo); return err })
				guard("CreateRef", func() error { return g.CreateRef(ctx, repo, integration, base) })
				guard("ReadRef", func() error { _, _, err := g.ReadRef(ctx, repo, integration); return err })
				guard("AddWorktree", func() error { return g.AddWorktree(ctx, repo, wt, base) })
				guard("AddWorktree again", func() error { return g.AddWorktree(ctx, repo, wt, base) })
				guard("CheckWorktree", func() error { return g.CheckWorktree(ctx, repo, wt) })
				writeFile(t, filepath.Join(wt, "README.md"), "# Changed\n")
				writeFile(t, filepath.Join(wt, "new.txt"), "new\n")
				guard("Status", func() error { _, err := g.Status(ctx, wt); return err })
				guard("Preservation without a candidate", func() error {
					pr, err := g.Preservation(ctx, wt, "")
					if err == nil && !slices.Equal(pr.Unpreserved, []string{"README.md", "new.txt"}) {
						err = fmt.Errorf("unpreserved = %q", pr.Unpreserved)
					}
					return err
				})
				guard("ChangeSet", func() (err error) { cs, err = g.ChangeSet(ctx, wt, base); return err })
				guard("Snapshot", func() (err error) {
					cand, err = g.Snapshot(ctx, wt, cs, "refs/bellona/runs/r/candidates/a", "candidate", fixedTime())
					return err
				})
				guard("Snapshot again", func() error {
					_, err := g.Snapshot(ctx, wt, cs, "refs/bellona/runs/r/candidates/a", "candidate", fixedTime())
					return err
				})
				guard("Preservation", func() error {
					pr, err := g.Preservation(ctx, wt, cand.Commit)
					if err == nil && (len(pr.Unpreserved) != 0 || len(pr.Changes) != 2 || !pr.HeadPreserved) {
						err = fmt.Errorf("preservation = %+v", pr)
					}
					return err
				})
				guard("UpdateRef", func() error { return g.UpdateRef(ctx, repo, integration, cand.Commit, base) })
				guard("CommitChanges", func() error {
					commits, err := g.CommitChanges(ctx, repo, base, cand.Commit, 10)
					if err == nil && (len(commits) != 1 || commits[0].Commit != cand.Commit || len(commits[0].Changes) != 2) {
						err = fmt.Errorf("commits = %+v", commits)
					}
					return err
				})
				guard("graph queries", func() error {
					if _, err := g.IsAncestor(ctx, repo, base, cand.Commit); err != nil {
						return err
					}
					if _, err := g.TreeOf(ctx, repo, cand.Commit); err != nil {
						return err
					}
					if _, err := g.FirstParent(ctx, repo, cand.Commit); err != nil {
						return err
					}
					_, err := g.Diff(ctx, repo, base, cand.Commit)
					return err
				})

				if hdr := gitrepo.Git(t, repo, "cat-file", "commit", cand.Commit); strings.Contains(hdr, "gpgsig") {
					t.Errorf("the candidate is signed:\n%s", hdr)
				}
				if got := gitrepo.Git(t, repo, "rev-parse", "refs/heads/main"); got != base {
					t.Errorf("the user's branch moved to %s", got)
				}
				if got := gitrepo.Git(t, repo, "rev-parse", integration); got != cand.Commit {
					t.Errorf("the integration ref is at %s, want %s", got, cand.Commit)
				}
			})
		}
	}
}

// A hook that the configuration of one worktree alone defines (the
// per-worktree configuration of extensions.worktreeConfig) is disabled for the
// commands that run in that worktree: the hook names are read for the directory
// of each command, not once for the repository.
func TestHookOfOneWorktreeIsDisabledForCommandsInThatWorktree(t *testing.T) {
	forEachGit(t, func(t *testing.T, u gitUnderTest, g *Git) {
		ctx := t.Context()
		repo := gitrepo.New(t)
		base := head(t, repo)
		marks := filepath.Join(t.TempDir(), "marks")
		mark := filepath.Join(t.TempDir(), "mark.sh")
		writeExecutable(t, mark, "#!/bin/sh\necho \"$1\" >> '"+marks+"'\n")
		wt := newWorktree(t, g, repo, base)
		gitrepo.Git(t, repo, "config", "extensions.worktreeConfig", "true")
		gitrepo.Git(t, wt, "config", "--worktree", "hook.only-here.event", "post-index-change")
		gitrepo.Git(t, wt, "config", "--worktree", "hook.only-here.command", "'"+mark+"' config:only-here")
		writeFile(t, filepath.Join(wt, "new.txt"), "new\n")

		// The control: the hook fires for a command of this Git without the
		// package's neutralisation (a Git without configuration-based hooks
		// has no such hook), and in the other worktrees it does not exist.
		env := u.env(t)
		u.run(t, env, wt, "add", "-A")
		if got := readFile(t, marks); u.hasConfigHooks() && got != "config:only-here\n" {
			t.Fatalf("the control hook fired as %q, so the guard proves nothing for this Git", got)
		}
		u.run(t, env, wt, "reset", "-q")
		before := readFile(t, marks)

		cs, err := g.ChangeSet(ctx, wt, base)
		if err != nil {
			t.Fatal(err)
		}
		wantChanges(t, cs.Changes, Change{Path: "new.txt", Status: Added})
		if _, err := g.Snapshot(ctx, wt, cs, "refs/bellona/runs/r/candidates/a", "candidate", fixedTime()); err != nil {
			t.Fatal(err)
		}
		if _, err := g.Status(ctx, wt); err != nil {
			t.Fatal(err)
		}
		if after := readFile(t, marks); after != before {
			t.Fatalf("a hook of the worktree ran: %q", strings.TrimPrefix(after, before))
		}
	})
}

// The hook names that the read finds become GIT_CONFIG_KEY_<n> and
// GIT_CONFIG_VALUE_<n> of every command but the read itself: whatever bytes a
// name holds, and without the variables of the caller's environment.
func TestHookNamesAreDisabledThroughTheEnvironment(t *testing.T) {
	hostile := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/nonexistent/hooks"}
	g, readLog := recordingGit(t, hostile)
	repo := gitrepo.New(t)
	appendFile(t, filepath.Join(repo, ".git", "config"),
		"[hook \"b-hook\"]\n\tevent = pre-commit\n\tcommand = /bin/true\n"+
			"[hook \"b-hook\"]\n\tenabled = true\n"+
			"[hook \""+subsection.Replace(awkwardHook)+"\"]\n\tevent = post-checkout\n\tcommand = /bin/true\n"+
			"[hook \"a.dotted.name\"]\n\tevent = post-commit\n"+
			"[hook]\n\tstray = 1\n"+ // a key without a name is no hook
			"[hooks \"not-a-hook\"]\n\tevent = post-commit\n")
	if _, err := g.Inspect(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	wantKeys := []string{"hook.a.dotted.name.enabled", "hook.b-hook.enabled", "hook." + awkwardHook + ".enabled"}
	var reads, commands int
	for _, r := range readLog() {
		sub := subcommandOf(r.argv)
		if sub == "config" {
			reads++
			if _, ok := r.env["GIT_CONFIG_COUNT"]; ok {
				t.Errorf("the read of the hooks has GIT_CONFIG_COUNT=%s", r.env["GIT_CONFIG_COUNT"])
			}
			for _, a := range r.argv {
				if strings.HasPrefix(a, "hook.") {
					t.Errorf("the read of the hooks has the setting %q, which would list itself", a)
				}
			}
			continue
		}
		commands++
		if r.env["GIT_CONFIG_COUNT"] != "3" {
			t.Errorf("git %s: GIT_CONFIG_COUNT = %q, want 3 (the caller's 1 must not survive)", sub, r.env["GIT_CONFIG_COUNT"])
		}
		for i, key := range wantKeys {
			if r.env[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)] != key || r.env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)] != "false" {
				t.Errorf("git %s: entry %d is %q = %q, want %q = false", sub, i,
					r.env[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)], r.env[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)], key)
			}
		}
	}
	if reads == 0 || reads != commands {
		t.Errorf("%d reads of the hooks for %d commands, want one read before every command", reads, commands)
	}
}

// subcommandOf returns the subcommand of a logged command line: the first word
// after the -C and -c pairs.
func subcommandOf(argv []string) string {
	i := 0
	for i+1 < len(argv) && (argv[i] == "-C" || argv[i] == "-c") {
		i += 2
	}
	if i < len(argv) {
		return argv[i]
	}
	return ""
}

func TestEveryCommandIsPrecededByAReadOfTheHooks(t *testing.T) {
	// The order of the invocations: the read, then the command, for each call.
	g, readLog := recordingGit(t, nil)
	repo := gitrepo.New(t)
	if _, err := g.Inspect(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	runs := readLog()
	if len(runs)%2 != 0 || len(runs) == 0 {
		t.Fatalf("%d invocations, want pairs", len(runs))
	}
	for i := 0; i < len(runs); i += 2 {
		if !slices.Contains(runs[i].argv, "--get-regexp") || slices.Contains(runs[i+1].argv, "--get-regexp") {
			t.Fatalf("invocation %d is %q and %d is %q, want a read and then a command", i, runs[i].argv, i+1, runs[i+1].argv)
		}
	}
}

// The read of the hooks fails closed: a Git that cannot say what the
// configuration holds runs nothing, and the error names the command and matches
// ErrGit like the command's own.
func TestHookReadFailureStopsTheCommand(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "ran")
	g := rawStubGit(t, []string{"MARK=" + mark}, `for a in "$@"; do
  if [ "$a" = "--get-regexp" ]; then echo 'fatal: bad config line 7' >&2; exit 128; fi
done
echo ran > "$MARK"
`, Options{})
	_, err := g.Inspect(t.Context(), t.TempDir())
	wantIs(t, err, ErrGit)
	for _, want := range []string{"rev-parse", "list the configured hooks", "status 128", "bad config line 7"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if code, ok := exitCode(err); !ok || code != 128 {
		t.Errorf("exit code = %d, %v, want 128", code, ok)
	}
	if got := readFile(t, mark); got != "" {
		t.Errorf("the command ran after the read failed: %q", got)
	}
}

// What the read prints is parsed leniently: a key that is no hook is skipped,
// names are sorted and listed once, and no output is no hook.
func TestHookReadOutputIsParsed(t *testing.T) {
	envLog := filepath.Join(t.TempDir(), "env")
	g := rawStubGit(t, []string{"ENVLOG=" + envLog}, `for a in "$@"; do
  if [ "$a" = "--get-regexp" ]; then
    printf 'hook.zed.event\000hook.zed.command\000hook.a=b.event\000hook.x\000hook.\000hook..event\000hooks.y.z\000other.k\000hook.m.n.o.enabled\000hook.zed.enabled\000'
    exit 0
  fi
done
env | grep '^GIT_CONFIG_' | sort > "$ENVLOG"
echo done
`, Options{})
	if _, err := g.run(t.Context(), t.TempDir(), nil, "status"); err != nil {
		t.Fatal(err)
	}
	want := "GIT_CONFIG_COUNT=3\nGIT_CONFIG_KEY_0=hook.a=b.enabled\nGIT_CONFIG_KEY_1=hook.m.n.o.enabled\nGIT_CONFIG_KEY_2=hook.zed.enabled\n" +
		"GIT_CONFIG_VALUE_0=false\nGIT_CONFIG_VALUE_1=false\nGIT_CONFIG_VALUE_2=false\n"
	got := readFile(t, envLog)
	if got != want {
		t.Errorf("environment entries = %q, want %q", got, want)
	}
}
