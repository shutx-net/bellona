package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
	"github.com/shutx-net/bellona/internal/workspace"
)

// The fixes of the review round that belong to Inspect, Engine.Cancel and the top level of the
// repository (G-F6 and E-F2, E-N2, and the engine part of C-F1; SPEC §13, §15; R-WS-07, R-CLI-08):
// Inspect judges a worktree by content, Engine.Cancel cancels under the lock when the holder
// released the Run while the request was written, and Create refuses a project root that is not the
// top level that Git reports.

// ---------------------------------------------------------------------------
// Inspect: is the work of a worktree preserved by a Bellona ref?
// ---------------------------------------------------------------------------

// inspectedWorktree returns the entry of the Inspection that has the name and the round, and
// fails the test when there is none.
func inspectedWorktree(t testing.TB, in Inspection, name string, round int) WorktreeInfo {
	t.Helper()
	for _, w := range in.Worktrees {
		if w.Name == name && w.Round == round {
			return w
		}
	}
	t.Fatalf("the Inspection lists no worktree %s/%d: %v", name, round, worktreeNames(in))
	return WorktreeInfo{}
}

// inspectRun inspects the Run and fails the test when Inspect fails.
func inspectRun(t testing.TB, p *pipeline, run *Run) Inspection {
	t.Helper()
	in, err := p.engine().Inspect(testCtx(t), run.ID())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	return in
}

// worktreePaths returns the directories of the worktrees that the Inspection lists and that
// exist.
func worktreePaths(in Inspection) []string {
	var out []string
	for _, w := range in.Worktrees {
		if w.Exists {
			out = append(out, w.Path)
		}
	}
	return out
}

// requireInspectionWritesNothing inspects the Run and fails the test unless the call left the
// user's repository (including the administrative files of its worktrees) and every worktree
// byte for byte as they were: Inspect is read-only (SPEC §15.1).
func requireInspectionWritesNothing(t testing.TB, p *pipeline, run *Run) Inspection {
	t.Helper()
	before := markRepo(t, p.repo)
	trees := map[string]map[string][]byte{}
	for _, w := range worktreePaths(inspectRun(t, p, run)) {
		trees[w] = fileSet(t, w)
	}
	in := inspectRun(t, p, run)
	before.requireUnchanged(t, p.repo)
	for w, files := range trees {
		sameFiles(t, "the worktree "+w, files, fileSet(t, w))
	}
	return in
}

// An Implementer that commits out-of-scope work on the detached HEAD of its Phase worktree: the
// scope check refuses it, so there is no candidate and no ref, and only the worktree's HEAD
// reaches the commit. Removing the worktree by hand would lose it (R-WS-07), so Inspect reports
// the worktree as unpreserved although it has no uncommitted change (G-F6, E-F2). The
// integration worktree, which holds nothing of its own, is preserved.
func TestInspectReportsACommittedScopeViolationAsUnpreserved(t *testing.T) {
	act := func(ws string) {
		writeTree(t, ws, map[string]string{"zzz/outside.txt": "x\n"})
		gitrepo.Git(t, ws, "add", "-A")
		gitrepo.Git(t, ws, "commit", "-q", "-m", "out of scope, committed")
	}
	rt := implementing(t, act, nil, nil, nil)
	p := driven(t, rt, withCommands(nil, []string{"unit-tests"}, map[string]config.Command{"unit-tests": inPhaseWorktrees("exit 0")}))
	run := p.create(planBytes(t, independentPlan(phase1)))
	s := execute(t, run)
	if ph := phaseOf(t, s, phase1); ph.RecoveryCause != domain.PhaseRecoveryCauseScopeViolation {
		t.Fatalf("phase-01 is %s with the cause %q, want a scope violation", ph.State, ph.RecoveryCause)
	}
	base := headOf(t, p.repo)

	in := requireInspectionWritesNothing(t, p, run)

	w := inspectedWorktree(t, in, domain.PhaseWorktree(1, phase1), 1)
	if w.Head == "" || w.Head == base {
		t.Fatalf("the HEAD of the Phase worktree is %q, want the Implementer's commit (the base is %s)", w.Head, base)
	}
	if w.HeadPreserved || !w.Unpreserved {
		t.Errorf("HeadPreserved = %v and Unpreserved = %v: the commit %s is reached by no ref, so removing the worktree loses it", w.HeadPreserved, w.Unpreserved, w.Head)
	}
	if len(w.Changes) != 0 || len(w.UnpreservedPaths) != 0 || w.Candidate != "" {
		t.Errorf("the worktree holds %+v with the candidate %q: the work is committed, and nothing was snapshotted", w.Changes, w.Candidate)
	}
	if got := gitrepo.Git(t, p.repo, "for-each-ref", "--contains", string(w.Head), "refs/bellona/"); got != "" {
		t.Errorf("a Bellona ref reaches the commit, so the premise of the test is wrong: %s", got)
	}
	integration := inspectedWorktree(t, in, domain.IntegrationWorktree, 1)
	if !integration.HeadPreserved || integration.Unpreserved || integration.Err != "" {
		t.Errorf("the integration worktree is %+v, want a preserved HEAD and nothing unpreserved", integration)
	}
}

// A commit in the integration worktree, where the Planner works, is no more preserved than an
// Implementer's: nothing but the worktree reaches it. The worktree has no candidate, so every
// changed path counts too (G-F6, E-F2).
func TestInspectReportsACommitInTheIntegrationWorktreeAsUnpreserved(t *testing.T) {
	p := preparing(t)
	run := p.create(nil)
	execute(t, run)
	wt := p.integrationWorktree(run)

	before := inspectedWorktree(t, inspectRun(t, p, run), domain.IntegrationWorktree, 1)
	if !before.HeadPreserved || before.Unpreserved || len(before.Changes) != 0 || before.Err != "" {
		t.Fatalf("the integration worktree is %+v before anyone changed it, want a preserved HEAD and no change", before)
	}

	writeTree(t, wt, map[string]string{"plan-notes.txt": "the Planner's notes\n"})
	gitrepo.Git(t, wt, "add", "-A")
	gitrepo.Git(t, wt, "commit", "-q", "-m", "a commit of the Planner")
	committed := requireInspectionWritesNothing(t, p, run)
	w := inspectedWorktree(t, committed, domain.IntegrationWorktree, 1)
	if w.HeadPreserved || !w.Unpreserved || len(w.Changes) != 0 || len(w.UnpreservedPaths) != 0 {
		t.Errorf("after the commit the worktree is %+v, want an unpreserved HEAD and no uncommitted change", w)
	}
	if w.Head == before.Head {
		t.Errorf("HEAD did not move: %s", w.Head)
	}

	// An uncommitted file in a worktree without a candidate is unpreserved as a whole.
	writeTree(t, wt, map[string]string{"scratch.txt": "not committed\n"})
	w = inspectedWorktree(t, inspectRun(t, p, run), domain.IntegrationWorktree, 1)
	if !w.Unpreserved || !slices.Equal(w.UnpreservedPaths, []string{"scratch.txt"}) || len(w.Changes) != 1 {
		t.Errorf("the worktree is %+v, want scratch.txt unpreserved", w)
	}
}

// A file that was rewritten after the snapshot holds content that no commit has, although the
// candidate names the path: Inspect compares contents and not paths (G-F6). Writing the
// candidate's own content back makes the worktree preserved again.
func TestInspectReportsARewrittenFileAsUnpreserved(t *testing.T) {
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), nil, nil, nil)
	p := driven(t, rt, withCommands(nil, []string{"unit-tests"}, map[string]config.Command{"unit-tests": inPhaseWorktrees("exit 1")}))
	run := p.create(planBytes(t, independentPlan(phase1)))
	s := execute(t, run)
	a := implementerOf(t, s, phase1)
	name := domain.PhaseWorktree(1, phase1)
	file := filepath.Join(p.worktreeRound(run, name, 1), "alpha", "file.txt")

	w := inspectedWorktree(t, requireInspectionWritesNothing(t, p, run), name, 1)
	if w.AttemptID != a.ID || w.Candidate == "" || !w.HeadPreserved || w.Unpreserved || len(w.UnpreservedPaths) != 0 || len(w.Changes) != 1 {
		t.Fatalf("the worktree is %+v before the rewrite, want the candidate of %s to preserve its one change", w, a.ID)
	}

	if err := os.WriteFile(file, []byte("only-in-the-worktree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w = inspectedWorktree(t, requireInspectionWritesNothing(t, p, run), name, 1)
	if !w.Unpreserved || !slices.Equal(w.UnpreservedPaths, []string{"alpha/file.txt"}) || !w.HeadPreserved {
		t.Errorf("the worktree is %+v after the rewrite, want alpha/file.txt unpreserved", w)
	}
	if shown := gitrepo.Git(t, p.repo, "show", string(w.Candidate)+":alpha/file.txt"); shown != "alpha" {
		t.Errorf("the candidate holds %q at alpha/file.txt, want the content that the Implementer wrote", shown)
	}

	if err := os.WriteFile(file, []byte("alpha\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w = inspectedWorktree(t, inspectRun(t, p, run), name, 1)
	if w.Unpreserved || len(w.UnpreservedPaths) != 0 {
		t.Errorf("the worktree is %+v with the candidate's own content restored, want it preserved", w)
	}
}

// What removing a worktree would lose follows from what workspace.Preservation reports: a HEAD
// that no Bellona ref reaches, a path whose content no candidate holds, and, whatever the
// candidate says, a gitlink.
func TestUnpreservedWorkFollowsThePreservation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pr    workspace.Preservation
		paths []string
		lost  bool
	}{
		{"nothing changed and the HEAD is reached", workspace.Preservation{HeadPreserved: true}, nil, false},
		{"nothing changed, the HEAD is not reached", workspace.Preservation{}, nil, true},
		{"every change is in the candidate", workspace.Preservation{
			HeadPreserved: true, Changes: []workspace.Change{{Path: "a.txt", Status: workspace.Added}}, Unpreserved: []string{}}, nil, false},
		{"a path that the candidate does not hold", workspace.Preservation{
			HeadPreserved: true, Changes: []workspace.Change{{Path: "b.txt"}, {Path: "a.txt"}}, Unpreserved: []string{"b.txt"}}, []string{"b.txt"}, true},
		{"a gitlink that the candidate seems to hold", workspace.Preservation{
			HeadPreserved: true, Changes: []workspace.Change{{Path: "sub", Status: workspace.Modified, Gitlink: true}}, Unpreserved: []string{}}, []string{"sub"}, true},
		{"a gitlink that is listed already, and a path", workspace.Preservation{
			HeadPreserved: true, Changes: []workspace.Change{{Path: "z", Gitlink: true}, {Path: "a"}}, Unpreserved: []string{"z", "a"}}, []string{"a", "z"}, true},
	} {
		paths, lost := unpreservedWork(tc.pr)
		if !slices.Equal(paths, tc.paths) || lost != tc.lost || (len(tc.paths) == 0 && paths != nil) {
			t.Errorf("%s: unpreservedWork = %v, %v, want %v, %v", tc.name, paths, lost, tc.paths, tc.lost)
		}
	}
}

// What git cannot judge counts against the worktree: Inspect says why and reports it as
// unpreserved, and it still lists the entry.
func TestInspectReportsAWorktreeThatGitCannotJudgeAsUnpreserved(t *testing.T) {
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), nil, nil, nil)
	p := driven(t, rt, withCommands(nil, []string{"unit-tests"}, map[string]config.Command{"unit-tests": inPhaseWorktrees("exit 1")}))
	run := p.create(planBytes(t, independentPlan(phase1)))
	execute(t, run)
	name := domain.PhaseWorktree(1, phase1)
	// The gitfile of the worktree names a directory that is no Git directory.
	if err := os.WriteFile(filepath.Join(p.worktreeRound(run, name, 1), ".git"), []byte("gitdir: "+t.TempDir()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	w := inspectedWorktree(t, inspectRun(t, p, run), name, 1)

	if !w.Exists || !w.Unpreserved || !strings.Contains(w.Err, "could not be judged") {
		t.Errorf("the worktree is %+v, want an existing worktree that is unpreserved, with the reason", w)
	}
}

// A verification worktree is checked out at the candidate that it checks (domain.VerifyWorktree),
// so its HEAD is the candidate: it is preserved by the candidate ref, a file that a check
// leaves in it or rewrites is unpreserved, and it is listed between the Phase worktrees and the
// final one.
func TestInspectListsAndJudgesVerificationRounds(t *testing.T) {
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), nil, nil, nil)
	p := driven(t, rt, withCommands(nil, []string{"unit-tests"}, map[string]config.Command{"unit-tests": inPhaseWorktrees("exit 1")}))
	run := p.create(planBytes(t, independentPlan(phase1)))
	execute(t, run)
	candidate := inspectedWorktree(t, inspectRun(t, p, run), domain.PhaseWorktree(1, phase1), 1).Candidate
	if candidate == "" {
		t.Fatal("the Phase has no candidate")
	}

	// Another process, or a later phase of the engine, made a verification worktree at the
	// candidate: here the test adds it with Git, at the first free round.
	name := domain.VerifyWorktree(1, phase1)
	dir := filepath.Join(p.workspaceRoot(run), filepath.FromSlash(name))
	round := 1
	for _, e := range readDirOrNone(t, dir) {
		if n, err := strconv.Atoi(e); err == nil && n >= round {
			round = n + 1
		}
	}
	path := filepath.Join(p.workspaceRoot(run), filepath.FromSlash(domain.RoundWorktree(name, round)))
	gitrepo.Git(t, p.repo, "worktree", "add", "-q", "--detach", path, string(candidate))

	in := requireInspectionWritesNothing(t, p, run)
	w := inspectedWorktree(t, in, name, round)
	if !w.Exists || w.Path != path || w.Head != candidate || !w.HeadPreserved || w.Unpreserved || w.Err != "" {
		t.Fatalf("the verification worktree is %+v, want one at the candidate %s that is preserved", w, candidate)
	}
	if w.AttemptID != "" || w.Candidate != "" || len(w.Changes) != 0 {
		t.Errorf("the verification worktree is %+v, want no Attempt of its own and no change", w)
	}
	group := func(n string) int {
		switch {
		case n == domain.IntegrationWorktree:
			return 0
		case strings.HasPrefix(n, "verify/"):
			return 2
		case n == domain.FinalWorktree:
			return 3
		}
		return 1
	}
	var groups []int
	for _, info := range in.Worktrees {
		groups = append(groups, group(info.Name))
	}
	if !slices.IsSorted(groups) {
		t.Errorf("the worktrees are listed as %v: integration, the Phases, the verification rounds, then final", worktreeNames(in))
	}

	// The candidate of a verification round is its own HEAD: a change that leaves the content of
	// a path as the HEAD holds it (here the path is removed from the index and still exists)
	// loses nothing, although Git reports it.
	gitrepo.Git(t, path, "rm", "--cached", "-q", "alpha/file.txt")
	w = inspectedWorktree(t, inspectRun(t, p, run), name, round)
	if len(w.Changes) == 0 || w.Unpreserved || len(w.UnpreservedPaths) != 0 {
		t.Errorf("the verification worktree is %+v after the path left the index, want a change whose content the HEAD holds", w)
	}
	gitrepo.Git(t, path, "reset", "-q", "--", "alpha/file.txt")

	// A byproduct of a check, and a tracked file that a check rewrote, are in no commit.
	writeTree(t, path, map[string]string{"coverage.out": "mode: set\n", "alpha/file.txt": "rewritten by a check\n"})
	w = inspectedWorktree(t, inspectRun(t, p, run), name, round)
	if !w.Unpreserved || !w.HeadPreserved || !slices.Equal(w.UnpreservedPaths, []string{"alpha/file.txt", "coverage.out"}) || len(w.Changes) != 2 {
		t.Errorf("the verification worktree is %+v, want the byproduct and the rewritten file unpreserved", w)
	}
}

// readDirOrNone returns the names in the directory, and none for one that does not exist.
func readDirOrNone(t testing.TB, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// The rounds of the verification worktrees are found on disk and by name: only the canonical
// layout verify/rev-NNNN/<phase-id>/NNNN counts, like the other worktrees.
func TestInspectFindsVerificationRoundsByLayout(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{
		"verify/rev-0001/phase-01/0001", "verify/rev-0001/phase-01/0002", "verify/rev-0002/phase-02/0001",
		"rev-0001/phase-01/0001",
		// Not rounds or not worktrees: left out.
		"verify/rev-0001/phase-01/1", "verify/rev-0001/phase-01/0000", "verify/rev-0001/phase-01/junk",
		"verify/rev-1/phase-01/0001", "verify/rev-0001/Not A Phase/0001", "verify/0001", "verifyx/rev-0001/phase-01/0001",
	} {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(dir)), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "verify", "rev-0001", "phase-01", "0003"), []byte("a file"), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := roundDirectories(root)
	if err != nil {
		t.Fatal(err)
	}
	var rel []string
	for _, p := range found {
		r, err := filepath.Rel(root, p)
		if err != nil {
			t.Fatal(err)
		}
		rel = append(rel, filepath.ToSlash(r))
	}
	slices.Sort(rel)
	want := []string{
		"rev-0001/phase-01/0001",
		"verify/rev-0001/phase-01/0001", "verify/rev-0001/phase-01/0002", "verify/rev-0002/phase-02/0001",
	}
	if !slices.Equal(rel, want) {
		t.Errorf("the rounds on disk are %v, want %v", rel, want)
	}

	for _, tc := range []struct {
		path  string
		name  string
		round int
		ok    bool
	}{
		{"verify/rev-0001/phase-01/0001", "verify/rev-0001/phase-01", 1, true},
		{"verify/rev-0012/phase-03/0007", "verify/rev-0012/phase-03", 7, true},
		{"rev-0001/phase-01/0002", "rev-0001/phase-01", 2, true},
		{"verify/rev-0001/phase-01/1", "", 0, false},
		{"verify/rev-0001/phase-01/0000", "", 0, false},
		{"verify/rev-1/phase-01/0001", "", 0, false},
		{"verify/phase-01/0001", "", 0, false},
		{"verify/rev-0001/0001", "", 0, false},
		{"verify/verify/rev-0001/phase-01/0001", "", 0, false},
	} {
		name, round, ok := parseRound(root, filepath.Join(root, filepath.FromSlash(tc.path)))
		if name != tc.name || round != tc.round || ok != tc.ok {
			t.Errorf("parseRound(%s) = %q, %d, %v, want %q, %d, %v", tc.path, name, round, ok, tc.name, tc.round, tc.ok)
		}
	}
	// The name that domain gives to a verification worktree is the one that Inspect parses.
	if name := domain.VerifyWorktree(3, phase2); !isVerificationRound(name) || !isRound(name, domain.RoundWorktree(name, 4)) {
		t.Errorf("domain.VerifyWorktree gives %q, which Inspect does not read as a verification round", name)
	}
}

// ---------------------------------------------------------------------------
// Engine.Cancel: the holder releases the Run while the request is written
// ---------------------------------------------------------------------------

// closeHandle closes the Run in the way that a holder that ends releases it.
func closeHandle(t testing.TB, run *Run) {
	t.Helper()
	if err := run.Close(testCtx(t)); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// requestFile is the path of the cancellation request of the Run.
func requestFile(p *pipeline, run *Run) string {
	return filepath.Join(p.runDir(run.ID()), domain.CancelRequestPath)
}

// The first attempt to open the Run found it held, so the request was written; the holder is
// gone when Cancel looks again, so it cancels under the lock with the rules of Run.Cancel and
// reports Cancelled. The request file stays (it is never removed), and nobody is left to look at
// it.
func TestEngineCancelCancelsUnderTheLockWhenTheHolderReleasedTheRunMeanwhile(t *testing.T) {
	p, run := blockedByBaseline(t)
	id, runDir := run.ID(), p.runDir(run.ID())
	var calls atomic.Int32

	outcome, err := p.engine().cancel(testCtx(t), id, func() {
		calls.Add(1)
		if _, err := os.Stat(requestFile(p, run)); err != nil {
			t.Errorf("the request file was not written before the second attempt: %v", err)
		}
		closeHandle(t, run) // the holder releases the Run between the two attempts
	})

	if err != nil || outcome != Cancelled {
		t.Fatalf("Cancel = %q, %v, want %q: the lock was free at the second attempt", outcome, err, Cancelled)
	}
	if calls.Load() != 1 {
		t.Errorf("the seam was called %d times, want once", calls.Load())
	}
	s := replayed(t, runDir)
	if s.Run.State != domain.RunStateCancelled || s.Run.CancelReason != domain.CancelReasonUserRequest {
		t.Errorf("the Run is %s (%q), want Cancelled by user_request", s.Run.State, s.Run.CancelReason)
	}
	if lines := journalLines(t, runDir); lines[len(lines)-1] != "RunCancelled" {
		t.Errorf("the journal ends with %v", lines[max(0, len(lines)-2):])
	}
	if _, err := os.Stat(requestFile(p, run)); err != nil {
		t.Errorf("the request file is gone: Bellona never removes it (%v)", err)
	}
	// The lock was released again: the Run opens, and it is terminal.
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	if got := stateOf(t, reopened).Run.State; got != domain.RunStateCancelled {
		t.Errorf("the reopened Run is %s", got)
	}
}

// A holder that is still there at the second attempt gets the request: the answer is
// CancelRequested, and the file is there.
func TestEngineCancelReportsTheRequestWhenTheHolderIsStillThere(t *testing.T) {
	p, run := blockedByBaseline(t)
	var calls atomic.Int32

	outcome, err := p.engine().cancel(testCtx(t), run.ID(), func() { calls.Add(1) })

	if err != nil || outcome != CancelRequested || calls.Load() != 1 {
		t.Fatalf("Cancel = %q, %v after %d calls of the seam, want %q after one", outcome, err, calls.Load(), CancelRequested)
	}
	if _, err := os.Stat(requestFile(p, run)); err != nil {
		t.Errorf("the request file is missing: %v", err)
	}
	if got := stateOf(t, run).Run.State; got != domain.RunStateBlocked {
		t.Errorf("the Run is %s: only the holder's loop cancels it, when it polls", got)
	}
}

// A Run that nobody holds is cancelled at once, and the seam, which belongs to the race, is not
// called; no request file is written.
func TestEngineCancelOfARunThatNobodyHoldsWritesNoRequest(t *testing.T) {
	p, run := blockedByBaseline(t)
	closeHandle(t, run)
	var calls atomic.Int32

	outcome, err := p.engine().cancel(testCtx(t), run.ID(), func() { calls.Add(1) })

	if err != nil || outcome != Cancelled || calls.Load() != 0 {
		t.Fatalf("Cancel = %q, %v after %d calls of the seam, want %q without any", outcome, err, calls.Load(), Cancelled)
	}
	if _, err := os.Stat(requestFile(p, run)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a request file was written for a Run that nobody holds: %v", err)
	}
}

// The second attempt applies the rules of Run.Cancel: a holder that left an Attempt running
// (a crash) makes the Run need reconciliation, and a holder that cancelled the Run itself
// leaves a terminal Run. Neither is reported as Cancelled, and neither commits anything.
func TestEngineCancelAppliesTheRulesOfRunCancelAtTheSecondAttempt(t *testing.T) {
	t.Run("the holder crashed with an Attempt that runs", func(t *testing.T) {
		p, run, done := held(t)
		runDir := p.runDir(run.ID())
		events := len(readEvents(t, runDir))

		outcome, err := p.engine().cancel(testCtx(t), run.ID(), func() {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = run.Close(ctx) // stops the handle at once: the Attempt stays Running in the journal
		})

		requireIs(t, err, ErrNeedsReconciliation)
		if outcome != "" {
			t.Errorf("the outcome is %q, want none", outcome)
		}
		if got := len(readEvents(t, runDir)); got != events {
			t.Errorf("the refused cancellation committed %d events", got-events)
		}
		if _, err := os.Stat(requestFile(p, run)); err != nil {
			t.Errorf("the request file is missing: %v", err)
		}
		if r := <-done; !errors.Is(r.err, ErrClosed) {
			t.Errorf("the Execute that waited returned %v, want ErrClosed", r.err)
		}
	})

	t.Run("the holder cancelled the Run itself", func(t *testing.T) {
		p, run := blockedByBaseline(t)
		runDir := p.runDir(run.ID())

		outcome, err := p.engine().cancel(testCtx(t), run.ID(), func() {
			if err := run.Cancel(testCtx(t)); err != nil {
				t.Errorf("the holder's Cancel: %v", err)
			}
			closeHandle(t, run)
		})

		requireIs(t, err, ErrTerminal)
		if outcome != "" {
			t.Errorf("the outcome is %q, want none: the engine did not cancel the Run", outcome)
		}
		cancelled := 0
		for _, line := range journalLines(t, runDir) {
			if line == "RunCancelled" {
				cancelled++
			}
		}
		if cancelled != 1 {
			t.Errorf("the journal holds %d RunCancelled events, want the holder's one", cancelled)
		}
	})
}

// A Run that cannot be opened at the second attempt is reported with the reason and with the
// fact that the request was written.
func TestEngineCancelSaysThatTheRequestWasWrittenWhenTheSecondOpenFails(t *testing.T) {
	p, run := blockedByBaseline(t)
	runDir := p.runDir(run.ID())

	outcome, err := p.engine().cancel(testCtx(t), run.ID(), func() {
		closeHandle(t, run)
		// The journal ends in a record that cannot be decoded, which Open refuses.
		f, err := os.OpenFile(filepath.Join(runDir, domain.EventsPath), os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = f.Close() }()
		if _, err := f.WriteString("not json\n"); err != nil {
			t.Error(err)
		}
	})

	if err == nil || outcome != "" || !strings.Contains(err.Error(), "cancellation request was written") {
		t.Fatalf("Cancel = %q, %v, want an error that says that the request was written", outcome, err)
	}
}

// ---------------------------------------------------------------------------
// A handle that is closing is cancelled like any other
// ---------------------------------------------------------------------------

// Close waits for the Implementer, which a gate holds; Run.Cancel on the closing handle stops
// it, commits the completion of the Attempt and RunCancelled, and Close returns. Before the fix a
// closing handle answered ErrClosed, so Close waited until the Attempt ended by itself (E-N2,
// phase 19's note). The request for Close is handed to the loop directly, so that the loop is
// closing when Cancel arrives and the test does not depend on how two goroutines are scheduled.
func TestCancelOfAClosingHandleStopsTheRunningAttemptAndCloseReturns(t *testing.T) {
	p, run, done := held(t)
	id := run.ID()

	run.requests <- request{kind: reqClose} // returns once the loop has taken it: it is closing now
	if err := run.Cancel(testCtx(t)); err != nil {
		t.Fatalf("Cancel on a closing handle: %v", err)
	}
	select {
	case <-run.done: // Close returns: nothing is left to wait for
	case <-testCtx(t).Done():
		t.Fatal("the loop is still closing: Close waits for an Attempt that was cancelled")
	}
	if run.exit.err != nil {
		t.Errorf("releasing the Run failed: %v", run.exit.err)
	}
	if r := <-done; !errors.Is(r.err, ErrClosed) {
		t.Errorf("the Execute that waited returned %v, want ErrClosed", r.err)
	}
	s := replayed(t, p.runDir(id))
	requireCancelledWhileImplementing(t, p, run, s)

	// The lock is released, and the Run is Cancelled for good.
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	if got := stateOf(t, reopened).Run.State; got != domain.RunStateCancelled {
		t.Errorf("the reopened Run is %s", got)
	}
	requireIs(t, run.Cancel(testCtx(t)), ErrClosed) // after Close has returned, the handle is gone
}

// A closing handle whose Run cannot be cancelled (an Attempt that no worker of this handle
// runs) answers with the refusal, and still stops its workers: Close need not wait for work that
// nobody can use, and a handle that is not closing leaves them alone.
func TestCancelOfAClosingHandleThatCannotCancelStillStopsItsWorkers(t *testing.T) {
	prepared := func(t *testing.T) (*pipeline, *loop, *attemptWork) {
		t.Helper()
		p := newPipeline(t, nil)
		p.withoutPlanRuntime()
		run := p.env.create()
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		id := domain.AttemptID("attempt-ffffffffffffff07")
		proposeScheduled(t, run, domain.AttemptScheduled{AttemptID: id, Role: domain.RoleImplementer, PhaseID: phase1, Revision: 1})
		mustPropose(t, run, domain.AttemptStarted{AttemptID: id})
		mustPropose(t, run, domain.AttemptOutcomeUnknown{AttemptID: id})
		l := p.loopOf(run)
		w := &attemptWork{cancel: make(chan struct{})}
		l.workers = map[domain.AttemptID]*attemptWork{"attempt-ffffffffffffff08": w}
		l.active = 1
		return p, l, w
	}
	stopped := func(w *attemptWork) bool {
		select {
		case <-w.cancel:
			return true
		default:
			return false
		}
	}

	for _, closing := range []bool{false, true} {
		_, l, w := prepared(t)
		l.closing = closing
		answers := make(chan reply, 1)
		events := l.state.LastSeq

		l.beginCancel(answers)

		select {
		case r := <-answers:
			requireIs(t, r.err, ErrNeedsReconciliation)
		default:
			t.Fatalf("closing = %v: the caller was not answered", closing)
		}
		if got := stopped(w) && w.cancelled; got != closing {
			t.Errorf("closing = %v: the worker was stopped = %v, want %v", closing, got, closing)
		}
		if l.cancel != nil || l.state.LastSeq != events {
			t.Errorf("closing = %v: a refused cancellation started or committed something", closing)
		}
	}
}

// ---------------------------------------------------------------------------
// The top level of the repository, from Git
// ---------------------------------------------------------------------------

// A pipeline whose Runs have no plan, so that Create needs no plan runtime.
func plainPipeline(t *testing.T) *pipeline {
	t.Helper()
	p := newPipeline(t, completing(t))
	p.withoutPlanRuntime()
	return p
}

// RepositoryRoot returns the top level that Git reports, with the links resolved: for the
// top level itself, for a directory inside the working tree, and for a path that a symbolic link
// leads into another repository. A .git entry that is no repository does not count, as for Git.
// It writes nothing.
func TestRepositoryRootIsTheTopLevelThatGitReports(t *testing.T) {
	p := plainPipeline(t)
	top := resolvedPath(t, p.repo)
	other := gitrepo.New(t)
	otherTop := resolvedPath(t, other)
	sub := filepath.Join(p.repo, "sub")
	notRepo := filepath.Join(p.repo, "pkg", "inner")
	linked := filepath.Join(p.repo, "link")
	for _, dir := range []string{sub, filepath.Join(notRepo, ".git"), filepath.Join(other, "deep")} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(other, "deep"), linked); err != nil {
		t.Fatal(err)
	}
	before := markRepo(t, p.repo)
	beforeOther := markRepo(t, other)

	for _, tc := range []struct{ name, dir, want string }{
		{"the top level", p.repo, top},
		{"an unclean spelling of it", p.repo + "/./sub/..", top},
		{"a directory inside", sub, top},
		{"a directory that holds a .git entry that is no repository", notRepo, top},
		{"a symbolic link that leads into another repository", linked, otherTop},
		{"the other repository", other, otherTop},
	} {
		got, err := p.eng.RepositoryRoot(testCtx(t), tc.dir)
		if err != nil || got != tc.want {
			t.Errorf("%s: RepositoryRoot(%s) = %q, %v, want %q", tc.name, tc.dir, got, err, tc.want)
		}
	}

	before.requireUnchanged(t, p.repo)
	beforeOther.requireUnchanged(t, other)
	requireNoBellonaRef(t, p.repo)
	requireNoRunDirectory(t, p.env)
}

// RepositoryRoot fails like the inspection of Create: no Git, no absolute path, no repository, no
// commit and a finished context are errors, and the ones about the repository match
// ErrNoRepository.
func TestRepositoryRootFailures(t *testing.T) {
	p := plainPipeline(t)
	empty := t.TempDir()
	gitrepo.Git(t, empty, "init", "-q", "-b", "main")
	for _, tc := range []struct {
		name string
		eng  *Engine
		dir  string
		want []error
	}{
		{"an engine without Git", p.engine(func(o *Options) { o.GitPath, o.GitEnv = "", nil }), p.repo, []error{ErrNoRepository}},
		{"a relative directory", p.eng, "relative/dir", []error{ErrNoRepository}},
		{"a directory that is no repository", p.eng, t.TempDir(), []error{ErrNoRepository, workspace.ErrGit}},
		{"a repository without a commit", p.eng, empty, []error{ErrNoRepository, workspace.ErrNoCommit}},
	} {
		got, err := tc.eng.RepositoryRoot(testCtx(t), tc.dir)
		if err == nil || got != "" {
			t.Errorf("%s: RepositoryRoot = %q, %v, want an error", tc.name, got, err)
			continue
		}
		for _, w := range tc.want {
			if !errors.Is(err, w) {
				t.Errorf("%s: %v does not match %v", tc.name, err, w)
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.eng.RepositoryRoot(ctx, p.repo); !errors.Is(err, context.Canceled) {
		t.Errorf("a finished context: %v, want context.Canceled", err)
	}
}

// Create refuses a project root that is not the top level of the repository that Git reports,
// before it writes anything: the Run would be frozen under the configuration that was read from
// another directory (C-F1). The two ways of the review are ported: a symbolic link that leads from
// one repository into another, and a .git entry that is not a repository, which a walk up the path
// takes for a top level and Git does not.
func TestCreateRefusesAProjectRootThatIsNotTheTopLevel(t *testing.T) {
	t.Run("a symbolic link that leads into another repository", func(t *testing.T) {
		p := plainPipeline(t)
		other := gitrepo.New(t)
		if err := os.MkdirAll(filepath.Join(other, "deep"), 0o750); err != nil {
			t.Fatal(err)
		}
		linked := filepath.Join(p.repo, "link")
		if err := os.Symlink(filepath.Join(other, "deep"), linked); err != nil {
			t.Fatal(err)
		}
		before := markRepo(t, other)
		params := p.params(nil)
		params.Repository = linked
		params.ProjectRoot = p.repo // what a walk up the path finds: the repository that holds the link

		r := p.refuse(params, ErrProjectRootMismatch)

		r.mentions(p.repo, resolvedPath(t, other))
		before.requireUnchanged(t, other)
		requireNoBellonaRef(t, other)
		requireNoBellonaRef(t, p.repo)

		// The top level that Git reports is accepted: the Run is made in the other repository.
		root, err := p.eng.RepositoryRoot(testCtx(t), linked)
		if err != nil {
			t.Fatal(err)
		}
		params.ProjectRoot = root
		run, err := p.eng.Create(testCtx(t), params)
		if err != nil {
			t.Fatalf("Create with the top level that Git reports: %v", err)
		}
		closeAtEnd(t, run)
		if got := readManifest(t, p.runDir(run.ID())).Repository.Root; got != root {
			t.Errorf("the Run froze the repository %s, want %s", got, root)
		}
	})

	t.Run("a .git entry that is not a repository", func(t *testing.T) {
		p := plainPipeline(t)
		sub := filepath.Join(p.repo, "sub")
		if err := os.MkdirAll(filepath.Join(sub, ".git"), 0o750); err != nil {
			t.Fatal(err)
		}
		params := p.params(nil)
		params.Repository = sub
		params.ProjectRoot = sub // the first directory that holds a .git entry

		p.refuse(params, ErrProjectRootMismatch).mentions(sub, resolvedPath(t, p.repo))

		params.ProjectRoot = resolvedPath(t, p.repo)
		run, err := p.eng.Create(testCtx(t), params)
		if err != nil {
			t.Fatalf("Create with the top level that Git reports: %v", err)
		}
		closeAtEnd(t, run)
	})

	t.Run("anything that is not exactly the top level", func(t *testing.T) {
		p := plainPipeline(t)
		top := resolvedPath(t, p.repo)
		sub := filepath.Join(p.repo, "sub")
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.MkdirAll(sub, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(top, alias); err != nil {
			t.Fatal(err)
		}
		for name, root := range map[string]string{
			"a directory inside the working tree": sub,
			"a relative path":                     "some/dir",
			"a link to the top level":             alias,
			"the parent of the top level":         filepath.Dir(top),
		} {
			params := p.params(nil)
			params.ProjectRoot = root
			t.Run(name, func(t *testing.T) { p.refuse(params, ErrProjectRootMismatch) })
		}
	})

	t.Run("a Run without a repository has no top level", func(t *testing.T) {
		p := plainPipeline(t)
		params := p.params(nil)
		params.Repository = ""
		params.ProjectRoot = p.repo
		p.refuse(params, ErrProjectRootMismatch).mentions("without a repository")
	})
}

// The top level that Git reports is accepted in every spelling that Create can compare by
// path: the one that RepositoryRoot returns, and an unclean spelling of it, for a directory inside
// the working tree as well. An empty ProjectRoot makes no claim, as before.
func TestCreateAcceptsTheProjectRootThatGitReports(t *testing.T) {
	p := plainPipeline(t)
	top := resolvedPath(t, p.repo)
	sub := filepath.Join(p.repo, "sub")
	if err := os.MkdirAll(sub, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ repository, root string }{
		"the top level":              {p.repo, top},
		"an unclean spelling of it":  {p.repo, top + "/./"},
		"a directory inside":         {sub, top},
		"no claim at all":            {p.repo, ""},
		"no claim for a directory":   {sub, ""},
		"the top level, no trailing": {sub, filepath.Clean(top)},
	} {
		t.Run(name, func(t *testing.T) {
			params := p.params(nil)
			params.Repository, params.ProjectRoot = tc.repository, tc.root
			run, err := p.eng.Create(testCtx(t), params)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			closeAtEnd(t, run)
			if got := readManifest(t, p.runDir(run.ID())).Repository.Root; got != top {
				t.Errorf("the Run froze the repository %s, want %s", got, top)
			}
		})
	}
}
