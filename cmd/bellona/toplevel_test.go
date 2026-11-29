package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shutx-net/bellona/internal/engine"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// The project configuration that run reads and the repository that the Run is created for must
// be the same one (SPEC §14, review finding C-F1). The command used to walk up to a .git entry
// by itself and compared the result with Git's top level only after the Run had been created,
// which left a Run in Created behind, and "bellona resume" then executed it under the
// configuration that the check had refused. The tests here make the top level come from the
// engine's Git before anything is read, and the engine refuse a disagreement before anything is
// written.

// evalPath resolves the symbolic links of path when it can: the repository that a test creates
// lives under t.TempDir(), which may itself be reached through a link.
func evalPath(path string) string {
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	return filepath.Clean(path)
}

// markerEnv names the environment variable that the command of markerConfig appends a line to
// the file of.
const markerEnv = "BELLONA_TEST_A_MARKER"

// markerConfig is a committed bellona.json whose only check records that it ran, in the file
// that markerEnv names, which lies outside every repository. It stands for the configuration
// of the repository that a Run must never be executed under.
const markerConfig = `{
  "schemaVersion": 2,
  "execution": {"requirePlanApproval": false},
  "commands": {"unit-tests": {"argv": ["sh", "-c", "echo ran >> \"$` + markerEnv + `\"; exit 0"]}},
  "verification": {"independentReview": "none", "requiredChecks": ["unit-tests"]}
}
`

// repoOfFiles returns a Git repository with one commit that holds the given files.
func repoOfFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	src := t.TempDir()
	for name, content := range files {
		path := filepath.Join(src, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return gitrepo.FromDir(t, src)
}

// linkedRepositories is the scenario of the review: repository A holds a symbolic link, link,
// that leads into the directory sub of repository B. A directory that is reached through the
// link is in B, whatever the path says, so Git's top level for it is B. A has the configuration
// of markerConfig and B the project configuration with the check no-alpha, which fails for the
// plan that the tests run.
type linkedRepositories struct {
	a, b string // the repositories
	link string // a/link, which leads to b/sub
}

func newLinkedRepositories(t *testing.T) linkedRepositories {
	t.Helper()
	a := repoOfFiles(t, map[string]string{"README.md": "# a\n", "bellona.json": markerConfig})
	b := repoOfFiles(t, map[string]string{
		"README.md":    "# b\n",
		"bellona.json": projectConfig("no-alpha"),
		"sub/keep.txt": "keep\n",
	})
	link := filepath.Join(a, "link")
	if err := os.Symlink(filepath.Join(b, "sub"), link); err != nil {
		t.Fatal(err)
	}
	return linkedRepositories{a: a, b: b, link: link}
}

// runDirectories lists the Run directories under the state root of the world.
func runDirectories(t *testing.T, w *world) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(w.stateRoot(), "runs"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// requireNoRun fails the test when a Run directory or a ref of Bellona exists: a command that was
// refused must have left nothing that "bellona resume" could execute.
func requireNoRun(t *testing.T, w *world, repos ...string) {
	t.Helper()
	if dirs := runDirectories(t, w); len(dirs) != 0 {
		t.Errorf("the refused command left Run directories behind: %v", dirs)
	}
	for _, repo := range repos {
		if refs := bellonaRefs(t, repo); refs != "" {
			t.Errorf("refs of Bellona were created in %s:\n%s", repo, refs)
		}
	}
}

// requireNoMarker fails the test when the check of markerConfig ran.
func requireNoMarker(t *testing.T, w *world) {
	t.Helper()
	if _, err := os.Stat(w.get(markerEnv)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the check of the other repository's configuration ran (%v)", err)
	}
}

// A directory that a symbolic link of repository A leads into repository B belongs to B. The
// command asks Git for the top level before it reads the project configuration, so the Run is
// created for B under B's configuration, with the working directory a link and with --repo a
// link, and A's trusted commands never run.
func TestRunReadsTheProjectConfigurationOfTheRepositoryThatGitReports(t *testing.T) {
	tests := []struct {
		name string
		// cwd and repo of the command, given the scenario.
		cwd, repo func(linkedRepositories) string
	}{
		{"--repo is the link, the working directory is repository A",
			func(l linkedRepositories) string { return l.a },
			func(l linkedRepositories) string { return l.link }},
		{"the working directory is the link and --repo is not given",
			func(l linkedRepositories) string { return l.link },
			func(linkedRepositories) string { return "" }},
		{"--repo is a relative path through the link",
			func(l linkedRepositories) string { return l.a },
			func(linkedRepositories) string { return "link" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			marker := filepath.Join(t.TempDir(), "a-marker")
			w.setenv(markerEnv, marker)
			l := newLinkedRepositories(t)
			w.cwd = tt.cwd(l)
			args := []string{"run", "--plan", planFile(t, alpha), "--trust-project"}
			if repo := tt.repo(l); repo != "" {
				args = append(args, "--repo", repo)
			}
			r := w.cli(append(args, "Add the alpha file")...)

			// B's no-alpha check fails for the plan: the Run is suspended in Recovering.
			// Under A's configuration it would have completed, and the marker would exist.
			id := requireState(t, r, 3, "Blocked")
			if got := fact(t, r.stdout, "phase phase-01"); got != "Recovering (checks_failed)" {
				t.Errorf("phase-01 = %q, want Recovering (checks_failed): the Run did not use B's configuration\n%s", got, r.stderr)
			}
			if got := fact(t, r.stdout, "repository"); got != evalPath(l.b) {
				t.Errorf("repository = %q, want repository B, %q", got, evalPath(l.b))
			}
			requireNoMarker(t, w)
			if dirs := runDirectories(t, w); len(dirs) != 1 || dirs[0] != string(id) {
				t.Errorf("the Run directories are %v, want only %s", dirs, id)
			}
			if refs := bellonaRefs(t, l.a); refs != "" {
				t.Errorf("repository A got refs of Bellona:\n%s", refs)
			}
			if refs := bellonaRefs(t, l.b); !strings.Contains(refs, string(id)) {
				t.Errorf("repository B has no ref of the Run:\n%s", refs)
			}
		})
	}
}

// Without --trust-project the refusal names the project file of the repository that the Run is
// for, B's, which is the file that the user would have to trust, and nothing is created.
func TestRunRefusesTheProjectConfigurationOfTheRepositoryThatGitReportsWithoutTrust(t *testing.T) {
	w := newWorld(t)
	w.setenv(markerEnv, filepath.Join(t.TempDir(), "a-marker"))
	l := newLinkedRepositories(t)
	w.cwd = l.a
	r := w.cli("run", "--plan", planFile(t, alpha), "--repo", l.link, "Add the alpha file")
	if r.code != 1 || r.stdout != "" {
		t.Fatalf("status = %d, stdout %q, want 1 and nothing\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	if want := filepath.Join(evalPath(l.b), "bellona.json"); !strings.Contains(r.stderr, want) {
		t.Errorf("stderr does not name %s:\n%s", want, r.stderr)
	}
	if other := filepath.Join(l.a, "bellona.json"); strings.Contains(r.stderr, other) {
		t.Errorf("stderr names the file of the other repository, %s:\n%s", other, r.stderr)
	}
	requireNoRun(t, w, l.a, l.b)
}

// A directory that holds a .git entry which is no repository is not a top level: Git skips it
// and goes on upwards, and so does the command, because it asks Git. The review's repro used it:
// the walk to a .git entry stopped in sub, did not find the project file at the top, and the Run
// that the guard refused afterwards was executable with "bellona resume" under the user file.
func TestRunUsesTheTopLevelThatGitAcceptsNotTheFirstGitEntry(t *testing.T) {
	w := newWorld(t)
	userFile, _ := userConfigPath(w.get)
	if err := os.MkdirAll(filepath.Dir(userFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(userFile, []byte(projectConfig("unit-tests")), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := repoWith(t, projectConfig("no-alpha")) // the project file that the walk missed
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(filepath.Join(sub, ".git"), 0o750); err != nil {
		t.Fatal(err)
	}
	r := w.cli("run", "--plan", planFile(t, alpha), "--repo", sub, "--trust-project", "request")
	id := requireState(t, r, 3, "Blocked")
	if got := fact(t, r.stdout, "phase phase-01"); got != "Recovering (checks_failed)" {
		t.Errorf("phase-01 = %q, want Recovering (checks_failed): the no-alpha check of the project file did not apply\n%s", got, r.stderr)
	}
	if got := fact(t, r.stdout, "repository"); got != evalPath(repo) {
		t.Errorf("repository = %q, want %q", got, evalPath(repo))
	}
	// Nothing in the state can be executed under another configuration: the one Run is the
	// Blocked one, and resume does not start anything that was refused.
	if dirs := runDirectories(t, w); len(dirs) != 1 || dirs[0] != string(id) {
		t.Errorf("the Run directories are %v, want only %s", dirs, id)
	}
}

// The project configuration is the one at Git's top level, also when the command starts in a
// subdirectory of the repository.
func TestRunFindsTheProjectConfigurationFromASubdirectory(t *testing.T) {
	w := newWorld(t)
	repo := repoOfFiles(t, map[string]string{
		"README.md":      "# fixture\n",
		"bellona.json":   projectConfig("no-alpha"),
		"deep/down/x.go": "package x\n",
	})
	r := w.cli("run", "--plan", planFile(t, alpha), "--repo", filepath.Join(repo, "deep", "down"), "--trust-project", "request")
	requireState(t, r, 3, "Blocked")
	if got := fact(t, r.stdout, "phase phase-01"); got != "Recovering (checks_failed)" {
		t.Errorf("phase-01 = %q, want Recovering (checks_failed)\n%s", got, r.stderr)
	}
}

// What is not a directory of a repository is refused before anything is created, and the
// message says which directory it is.
func TestRunRefusesAnUnusableRepositoryDirectory(t *testing.T) {
	repo := repoWith(t, projectConfig("unit-tests"))
	tests := []struct {
		name string
		dir  string
		want string
	}{
		{"a directory that does not exist", filepath.Join(repo, "missing"), "the repository directory: "},
		{"a file", filepath.Join(repo, "README.md"), "README.md is not a directory"},
		{"a directory outside every repository", t.TempDir(), "not inside a Git repository"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)
			r := w.cli("run", "--plan", planFile(t, alpha), "--repo", tt.dir, "--trust-project", "request")
			if r.code != 1 || r.stdout != "" {
				t.Fatalf("status = %d, stdout %q, want 1 and nothing\nstderr:\n%s", r.code, r.stdout, r.stderr)
			}
			for _, want := range []string{tt.want, tt.dir} {
				if !strings.Contains(r.stderr, want) {
					t.Errorf("stderr does not mention %q:\n%s", want, r.stderr)
				}
			}
			requireNoRun(t, w, repo)
		})
	}
}

// startRunWith runs the command of run with a finder of the top level of the test's own, in
// place of the engine's, as the tests of a disagreement need: Git gives the same answer to the
// command and to Create, so the only way to make the two differ is to put another answer in
// between.
func startRunWith(t *testing.T, w *world, topLevel func(ctx context.Context, dir string) (string, error), repo string) result {
	t.Helper()
	var stdout, stderr strings.Builder
	d := w.deps(&stdout, &stderr)
	gitPath, err := w.lookPath("git")
	if err != nil {
		t.Skip("git is not on PATH")
	}
	eng, err := newEngine(d, d.environ(), w.claude, gitPath)
	if err != nil {
		t.Fatal(err)
	}
	code := startRun(d, eng, topLevel, runRequest{
		request:      "Add the alpha file",
		repoDir:      repo,
		plan:         readTestFile(t, planFile(t, alpha)),
		cli:          cliLayer(runOptions{}, map[string]bool{}),
		trustProject: true,
	})
	return result{code, stdout.String(), stderr.String()}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The command reads the configuration from the directory that its finder answers, and Create
// compares that directory with the top level that Git reports for the Run's repository. When the
// two differ, which only the comparison of Create can find out (here the finder answers a
// directory that leads to the right top level through a link, as a link that changed between
// the two questions would), Create refuses the Run before it writes anything: the command ends
// with an error, no Run directory exists for "bellona resume" to execute, and no ref was made.
func TestRunStopsWhenCreateFindsAnotherTopLevelThanTheCommand(t *testing.T) {
	w := newWorld(t)
	repo := repoWith(t, projectConfig("unit-tests"))
	viaLink := filepath.Join(t.TempDir(), "top")
	if err := os.Symlink(repo, viaLink); err != nil {
		t.Fatal(err)
	}
	asked := 0
	r := startRunWith(t, w, func(_ context.Context, dir string) (string, error) {
		asked++
		return viaLink, nil
	}, repo)
	if asked != 1 {
		t.Errorf("the finder was asked %d times, want once", asked)
	}
	if r.code != 1 || r.stdout != "" {
		t.Fatalf("status = %d, stdout %q, want 1 and nothing\nstderr:\n%s", r.code, r.stdout, r.stderr)
	}
	for _, want := range []string{engine.ErrProjectRootMismatch.Error(), viaLink, evalPath(repo)} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr does not mention %q:\n%s", want, r.stderr)
		}
	}
	if strings.Contains(r.stderr, "created run") {
		t.Errorf("a Run was announced:\n%s", r.stderr)
	}
	requireNoRun(t, w, repo)
}
