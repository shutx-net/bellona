package engine

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// Read-only access for other processes (SPEC §15, §15.1): Engine.Read and Engine.Inspect
// work while another handle holds the Run, take no lock, write nothing and recover nothing.

// fileTimes returns the modification time of every file and directory below dir.
func fileTimes(t testing.TB, dir string) map[string]time.Time {
	t.Helper()
	out := map[string]time.Time{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = fi.ModTime()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// requireUntouched fails the test unless the Run directory is as the marks recorded it: the
// same files with the same bytes and the same modification times.
func requireUntouched(t testing.TB, dir string, files map[string][]byte, times map[string]time.Time) {
	t.Helper()
	sameFiles(t, "the Run directory", files, fileSet(t, dir))
	now := fileTimes(t, dir)
	for name, mod := range times {
		if got, ok := now[name]; !ok || !got.Equal(mod) {
			t.Errorf("the modification time of %s moved from %s to %s", name, mod, got)
		}
	}
}

// Read and Inspect while another handle holds the Run and has a record that is only partly
// written at the end of its journal (appended by the test): the partial record is ignored and
// left in place, the state is that of the complete records, and nothing in the Run directory
// is written, created or touched: no lock file, no recovery under logs/, no snapshot.
func TestReadAndInspectWhileAnotherHandleHoldsTheRun(t *testing.T) {
	p, run, _ := held(t)
	id, runDir := run.ID(), p.runDir(run.ID())
	journal := filepath.Join(runDir, domain.EventsPath)
	data, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	records := bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n"))
	partial := records[len(records)-1][:len(records[len(records)-1])/2]
	f, err := os.OpenFile(journal, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(partial); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	live := stateOf(t, run) // the holder is idle: its Implementer waits for a cancellation
	files, times := fileSet(t, runDir), fileTimes(t, runDir)
	other := p.engine()

	view, err := other.Read(testCtx(t), id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	in, err := other.Inspect(testCtx(t), id)
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}

	if view.RunID != id || view.Dir != runDir {
		t.Errorf("the View is of %s in %s, want %s in %s", view.RunID, view.Dir, id, runDir)
	}
	equalStates(t, "the View and the state of the holder", live, view.State)
	if want := readManifest(t, runDir); !reflect.DeepEqual(view.Manifest, want) {
		t.Errorf("the manifest of the View differs from manifest.json")
	}
	equalStates(t, "the Inspection's View and the View", view.State, in.State)
	requireUntouched(t, runDir, files, times)
	if got, _ := os.ReadFile(journal); !bytes.HasSuffix(got, partial) || len(got) != len(data)+len(partial) {
		t.Error("the partial record was not left in place")
	}
	if _, err := os.Stat(filepath.Join(runDir, domain.LogsDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a recovery was made: %v", err)
	}

	// What the holder is doing is visible: its baseline evidence, the logs of its Attempts and
	// the worktrees that it made, with what they hold.
	if len(in.Evidence) != 1 || in.Evidence[0].Kind != artifact.CheckKindBaseline || in.Evidence[0].Command != "unit-tests" || !in.Evidence[0].Passed {
		t.Errorf("the evidence is %+v, want the one passed baseline check", in.Evidence)
	}
	implementer := implementerOf(t, live, phase1)
	for _, name := range []domain.LogName{domain.LogStdout, domain.LogStderr, domain.LogEvents} {
		if !slices.ContainsFunc(in.Logs, func(l LogInfo) bool { return l.Path == domain.TurnLogPath(implementer.ID, 1, name) }) {
			t.Errorf("the log %s of the running Implementer is not listed", name)
		}
	}
	names := worktreeNames(in)
	if want := []string{"integration/1", "rev-0001/phase-01/1"}; !slices.Equal(names, want) {
		t.Errorf("the worktrees are %v, want %v", names, want)
	}
	for _, w := range in.Worktrees {
		if !w.Exists || w.Head == "" || !w.HeadPreserved || len(w.Changes) != 0 || len(w.UnpreservedPaths) != 0 || w.Unpreserved || w.Err != "" {
			t.Errorf("the worktree %s/%d is %+v, want an existing worktree without changes, whose HEAD a Bellona ref reaches", w.Name, w.Round, w)
		}
	}
	if got := in.Worktrees[1].AttemptID; got != implementer.ID {
		t.Errorf("the Phase worktree is attributed to %q, want the running Implementer %s", got, implementer.ID)
	}
}

// worktreeNames lists the worktrees of the Inspection as "<name>/<round>".
func worktreeNames(in Inspection) []string {
	var out []string
	for _, w := range in.Worktrees {
		out = append(out, w.Name+"/"+strconv.Itoa(w.Round))
	}
	return out
}

// Read refuses what is not a readable Run, and says what: corruption in the middle of the
// journal (a record that does not decode, a gap, a record of another Run), a journal that
// holds no manifest event, a manifest that is missing or no more what ManifestFrozen says, a
// record of an event schema that this engine does not know, and a Run that does not exist. An
// incomplete trailing record is no corruption, and nothing is recovered.
func TestReadRefusesWhatIsNotAReadableRun(t *testing.T) {
	// freshRun returns a Run that was prepared (RunCreated to StrategySelected and then the
	// Planner is held at Planning), closed, and its pipeline.
	freshRun := func(t *testing.T) (*pipeline, domain.RunID, string, [][]byte) {
		t.Helper()
		p := preparing(t)
		run := p.create(nil)
		execute(t, run)
		id, runDir := run.ID(), p.runDir(run.ID())
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(runDir, domain.EventsPath))
		if err != nil {
			t.Fatal(err)
		}
		records := bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n"))
		if len(records) < 4 {
			t.Fatalf("the journal has %d records", len(records))
		}
		return p, id, runDir, records
	}
	write := func(t *testing.T, runDir string, records [][]byte, tail string) {
		t.Helper()
		data := append(bytes.Join(records, []byte("\n")), '\n')
		data = append(data, tail...)
		if err := os.WriteFile(filepath.Join(runDir, domain.EventsPath), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	corrupt := func(t *testing.T, err error, line int) {
		t.Helper()
		var je *storage.JournalError
		if !errors.Is(err, storage.ErrJournalCorrupt) || !errors.As(err, &je) || je.Line != line {
			t.Errorf("Read = %v, want a journal error for line %d", err, line)
		}
	}

	t.Run("a record that does not decode in the middle", func(t *testing.T) {
		p, id, runDir, records := freshRun(t)
		records[2] = []byte("garbage")
		write(t, runDir, records, "")
		_, err := p.engine().Read(testCtx(t), id)
		corrupt(t, err, 3)
	})
	t.Run("a gap in the sequence numbers", func(t *testing.T) {
		p, id, runDir, records := freshRun(t)
		write(t, runDir, slices.Delete(records, 2, 3), "")
		_, err := p.engine().Read(testCtx(t), id)
		corrupt(t, err, 3)
	})
	t.Run("a record of another Run", func(t *testing.T) {
		p, id, runDir, records := freshRun(t)
		records[2] = bytes.Replace(records[2], []byte(`"runId":"`+string(id)+`"`), []byte(`"runId":"run-0000000000000000"`), 1)
		write(t, runDir, records, "")
		_, err := p.engine().Read(testCtx(t), id)
		corrupt(t, err, 3)
	})
	t.Run("an event schema that this engine does not know", func(t *testing.T) {
		p, id, runDir, records := freshRun(t)
		records[0] = regexp.MustCompile(`"schemaVersion":\d+`).ReplaceAll(records[0], []byte(`"schemaVersion":99`))
		write(t, runDir, records, "")
		_, err := p.engine().Read(testCtx(t), id)
		requireIs(t, err, ErrIncompatible)
	})
	t.Run("an incomplete trailing record is ignored and left in place", func(t *testing.T) {
		p, id, runDir, records := freshRun(t)
		tail := string(records[3][:len(records[3])/2])
		write(t, runDir, records, tail)
		before := fileSet(t, runDir)
		view, err := p.engine().Read(testCtx(t), id)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		if view.State.LastSeq != uint64(len(records)) {
			t.Errorf("the state is at event %d, want the %d complete records", view.State.LastSeq, len(records))
		}
		sameFiles(t, "the Run directory", before, fileSet(t, runDir))
	})
	t.Run("a journal without the manifest event", func(t *testing.T) {
		p, id, runDir, records := freshRun(t)
		write(t, runDir, records[:1], "")
		_, err := p.engine().Read(testCtx(t), id)
		requireIs(t, err, ErrIncompleteRun)
	})
	t.Run("a manifest that was changed", func(t *testing.T) {
		p, id, runDir, _ := freshRun(t)
		path := filepath.Join(runDir, domain.ManifestPath)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, bytes.Replace(data, []byte("fake"), []byte("fakf"), 1), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = p.engine().Read(testCtx(t), id)
		requireIs(t, err, storage.ErrArtifactMismatch)
	})
	t.Run("a manifest that is missing", func(t *testing.T) {
		p, id, runDir, _ := freshRun(t)
		if err := os.Remove(filepath.Join(runDir, domain.ManifestPath)); err != nil {
			t.Fatal(err)
		}
		_, err := p.engine().Read(testCtx(t), id)
		requireIs(t, err, storage.ErrArtifactMissing)
	})
	t.Run("a Run that does not exist, and an invalid ID", func(t *testing.T) {
		p := newPipeline(t, nil)
		_, err := p.eng.Read(testCtx(t), "run-0123456789abcdef")
		requireIs(t, err, storage.ErrRunNotFound)
		if _, err := p.eng.Inspect(testCtx(t), "run-0123456789abcdef"); !errors.Is(err, storage.ErrRunNotFound) {
			t.Errorf("Inspect of a missing Run = %v", err)
		}
		if _, err := p.eng.Read(testCtx(t), "not-a-run"); err == nil {
			t.Error("Read accepted an invalid Run ID")
		}
	})
}

// Inspect of a Run that went through the whole pipeline: every evidence record that an event
// refers to, in the order of registration, with its outcome and its logs; every log with the
// size that the file has; every worktree round with its HEAD, what it holds and the candidate
// that preserves it, and nothing unpreserved.
func TestInspectShowsTheEvidenceTheLogsAndTheWorktreesOfACompletedRun(t *testing.T) {
	p := driven(t, writing(t, chainFiles(), nil, nil))
	run := p.create(planBytes(t, samplePlan()))
	base := headOf(t, p.repo)
	s := execute(t, run)
	finalCommit := requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1, phase2})
	runDir := p.runDir(run.ID())

	in, err := p.engine().Inspect(testCtx(t), run.ID()) // the first handle still holds the Run
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	// The verification rounds, where the engine checks the candidates in a worktree of their own,
	// lie between the Phase worktrees and the final one; each is checked out at a candidate that a
	// ref holds. The list below is the rest.
	var verifications []WorktreeInfo
	in.Worktrees = slices.DeleteFunc(slices.Clone(in.Worktrees), func(w WorktreeInfo) bool {
		if isVerificationRound(w.Name) {
			verifications = append(verifications, w)
			return true
		}
		return false
	})
	for _, w := range verifications {
		if !w.Exists || w.Head == "" || !w.HeadPreserved || w.Err != "" {
			t.Errorf("the verification worktree %s/%d is %+v, want an existing worktree at a candidate that a ref holds", w.Name, w.Round, w)
		}
	}

	// The evidence: the baseline check, the candidate checks of each Phase (the required check
	// and the references of the plan), and the final checks.
	var got []string
	for _, e := range in.Evidence {
		got = append(got, string(e.Kind)+":"+e.Command)
		if e.Err != "" || !e.Passed || e.ExitCode == nil || *e.ExitCode != 0 || e.Outcome != artifact.CheckOutcomeExited ||
			e.Target.Commit == "" || len(e.Logs) != 2 {
			t.Errorf("the evidence %s is %+v, want a passed check with an exit code of 0, a commit and two logs", e.Path, e)
		}
		for _, l := range e.Logs {
			if !slices.ContainsFunc(in.Logs, func(info LogInfo) bool { return info.Path == l }) {
				t.Errorf("the log %s of %s is not listed", l, e.Path)
			}
		}
	}
	want := []string{
		"baseline:unit-tests",
		"candidate:unit-tests", "candidate:lint", "candidate:unit-tests", "candidate:lint",
		"final:unit-tests", "final:lint",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the evidence is %v, want %v", got, want)
	}
	for _, e := range in.Evidence {
		if e.Kind == artifact.CheckKindCandidate && (e.Target.AttemptID == "" || e.Target.PhaseID == "" || e.Target.Tree == "") {
			t.Errorf("the candidate evidence %s names no Attempt, Phase or tree: %+v", e.Path, e.Target)
		}
		if e.Kind == artifact.CheckKindFinal && e.Target.Commit != finalCommit {
			t.Errorf("the final evidence %s targets %s, want the final commit %s", e.Path, e.Target.Commit, finalCommit)
		}
	}

	// The logs: every log file of the Run, with its size.
	var onDisk []string
	err = filepath.WalkDir(runDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(runDir, path)
		if rel = filepath.ToSlash(rel); domain.IsTurnLogPath(rel) || domain.IsCheckLogPath(rel) {
			onDisk = append(onDisk, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, l := range in.Logs {
		listed = append(listed, l.Path)
		fi, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(l.Path)))
		if err != nil || fi.Size() != l.Size {
			t.Errorf("the log %s is listed with %d bytes, the file has %v (%v)", l.Path, l.Size, fi, err)
		}
	}
	slices.Sort(onDisk)
	if !slices.Equal(listed, onDisk) || len(listed) != 3*len(s.Attempts)+2*len(in.Evidence) {
		t.Errorf("the logs are %v, want the %d files of the Run (%v)", listed, len(onDisk), onDisk)
	}

	// The worktrees.
	if names := worktreeNames(in); !slices.Equal(names, []string{"integration/1", "rev-0001/phase-01/1", "rev-0001/phase-02/1", "final/1"}) {
		t.Fatalf("the worktrees are %v", names)
	}
	heads := []domain.CommitID{base, base, phaseOf(t, s, phase1).IntegrationCommit, finalCommit}
	for i, w := range in.Worktrees {
		if !w.Exists || w.Head != heads[i] || !w.HeadPreserved || w.Unpreserved || len(w.UnpreservedPaths) != 0 || w.Err != "" || w.Path != p.worktreeRound(run, w.Name, w.Round) {
			t.Errorf("the worktree %s/%d is %+v, want an existing worktree at %s", w.Name, w.Round, w, heads[i])
		}
	}
	for i, id := range []domain.PhaseID{phase1, phase2} {
		w, ph := in.Worktrees[i+1], phaseOf(t, s, id)
		if w.AttemptID != ph.Candidate.AttemptID || w.Candidate != ph.Candidate.Commit {
			t.Errorf("the worktree of %s is attributed to %s with the candidate %s, want %s and %s", id, w.AttemptID, w.Candidate, ph.Candidate.AttemptID, ph.Candidate.Commit)
		}
		dir := map[domain.PhaseID]string{phase1: "alpha/file.txt", phase2: "beta/file.txt"}[id]
		if len(w.Changes) != 1 || w.Changes[0] != (WorktreeChange{Path: dir, Status: "added"}) {
			t.Errorf("the worktree of %s holds %+v, want the one file that the Implementer wrote", id, w.Changes)
		}
	}
	for _, w := range []WorktreeInfo{in.Worktrees[0], in.Worktrees[3]} {
		if w.AttemptID != "" || w.Candidate != "" || len(w.Changes) != 0 {
			t.Errorf("the worktree %s is %+v, want no Attempt, candidate or change", w.Name, w)
		}
	}
}

// A Phase worktree that holds changes is Unpreserved unless a candidate covers every one of
// them (R-WS-07): a scope violation is never snapshotted, so its changes are unpreserved; a
// candidate whose checks failed is preserved on its ref; and a file that someone left in the
// worktree after the snapshot is no part of the candidate, so it is unpreserved although the
// candidate exists. The file is written by the test after the Run, so that the case does not
// depend on where the engine runs the checks.
func TestInspectReportsWhichChangesOfAWorktreeAreUnpreserved(t *testing.T) {
	type outcome struct {
		unpreserved bool
		candidate   bool
		changes     []string
		paths       []string // the changed paths that the candidate does not hold
	}
	for _, tc := range []struct {
		name  string
		files map[string]string
		check string
		after map[string]string // written into the Phase worktree after the Run
		want  outcome
	}{
		{"a scope violation is not snapshotted", map[string]string{"zzz/outside.txt": "x\n"}, "exit 0", nil,
			outcome{unpreserved: true, changes: []string{"zzz/outside.txt"}, paths: []string{"zzz/outside.txt"}}},
		{"a candidate whose checks failed is preserved", map[string]string{"alpha/file.txt": "alpha\n"}, "exit 1", nil,
			outcome{candidate: true, changes: []string{"alpha/file.txt"}}},
		{"a file left after the snapshot is not covered by the candidate", map[string]string{"alpha/file.txt": "alpha\n"}, "exit 1",
			map[string]string{"byproduct.txt": "x\n"},
			outcome{unpreserved: true, candidate: true, changes: []string{"alpha/file.txt", "byproduct.txt"}, paths: []string{"byproduct.txt"}}},
		{"an integrated Phase is preserved by its candidate", map[string]string{"alpha/file.txt": "alpha\n"}, "exit 0", nil,
			outcome{candidate: true, changes: []string{"alpha/file.txt"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := implementing(t, writesFiles(t, tc.files), nil, nil, nil)
			p := driven(t, rt, withCommands(nil, []string{"unit-tests"}, map[string]config.Command{"unit-tests": inPhaseWorktrees(tc.check)}))
			run := p.create(planBytes(t, independentPlan(phase1)))
			s := execute(t, run)
			a := implementerOf(t, s, phase1)
			writeTree(t, p.worktreeRound(run, domain.PhaseWorktree(1, phase1), 1), tc.after)

			in, err := p.engine().Inspect(testCtx(t), run.ID())
			if err != nil {
				t.Fatalf("Inspect: %v", err)
			}

			var w WorktreeInfo
			for _, info := range in.Worktrees {
				if info.Name == domain.PhaseWorktree(1, phase1) {
					w = info
				}
			}
			var paths []string
			for _, c := range w.Changes {
				paths = append(paths, c.Path)
			}
			if w.Path == "" || w.AttemptID != a.ID || w.Unpreserved != tc.want.unpreserved || (w.Candidate != "") != tc.want.candidate || !slices.Equal(paths, tc.want.changes) {
				t.Errorf("the worktree is %+v, want attempt %s, unpreserved %v, candidate %v and the changes %v", w, a.ID, tc.want.unpreserved, tc.want.candidate, tc.want.changes)
			}
			if !slices.Equal(w.UnpreservedPaths, tc.want.paths) || !w.HeadPreserved {
				t.Errorf("the worktree has the unpreserved paths %v and HeadPreserved %v, want %v and true", w.UnpreservedPaths, w.HeadPreserved, tc.want.paths)
			}
			if tc.want.candidate {
				if ref := gitrepo.Git(t, p.repo, "rev-parse", domain.CandidateRef(run.ID(), a.ID)); string(w.Candidate) != ref {
					t.Errorf("the candidate is %s, want the commit of the ref, %s", w.Candidate, ref)
				}
			}
			if w.Err != "" {
				t.Errorf("the worktree could not be examined: %s", w.Err)
			}
		})
	}
}

// A worktree that was removed by hand is still listed, as one that does not exist: the
// Attempt that worked in it names it.
func TestInspectListsAWorktreeThatWasRemovedByHand(t *testing.T) {
	p := driven(t, writing(t, chainFiles(), nil, nil))
	run := p.create(planBytes(t, samplePlan()))
	if s := execute(t, run); s.Run.State != domain.RunStateCompleted {
		t.Fatalf("the Run is %s", s.Run.State)
	}
	gone := p.worktreeRound(run, domain.PhaseWorktree(1, phase1), 1)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	in, err := p.engine().Inspect(testCtx(t), run.ID())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}

	var found bool
	for _, w := range in.Worktrees {
		if w.Path != gone {
			if !w.Exists {
				t.Errorf("the worktree %s/%d is reported as missing", w.Name, w.Round)
			}
			continue
		}
		found = true
		if w.Exists || w.Head != "" || len(w.Changes) != 0 || w.Unpreserved || w.Err != "" {
			t.Errorf("the removed worktree is %+v, want one that does not exist and nothing else", w)
		}
	}
	if !found {
		t.Errorf("the removed worktree %s is not listed: %v", gone, worktreeNames(in))
	}
}

// Without Git the worktrees are still listed, each with the reason why it was not examined;
// Inspect does not fail for it.
func TestInspectWithoutGitListsTheWorktreesWithoutExaminingThem(t *testing.T) {
	p := driven(t, completing(t))
	p.withoutPlanRuntime()
	p.hold = domain.RunStatePlanning
	run := p.create(nil)
	execute(t, run)

	in, err := p.engine(func(o *Options) { o.GitPath = "" }).Inspect(testCtx(t), run.ID())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if len(in.Worktrees) != 1 || !in.Worktrees[0].Exists || !strings.Contains(in.Worktrees[0].Err, "no Git") || in.Worktrees[0].Head != "" {
		t.Errorf("the worktrees are %+v, want the integration worktree with the reason", in.Worktrees)
	}
	if len(in.Evidence) == 0 {
		t.Error("the evidence is missing without Git")
	}
}

// Evidence that cannot be read is reported in its entry and does not fail the Inspection.
func TestInspectReportsEvidenceThatCannotBeRead(t *testing.T) {
	p := preparing(t)
	run := p.create(nil)
	execute(t, run)
	runDir := p.runDir(run.ID())
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(runDir, filepath.FromSlash(domain.CheckEvidencePath(domain.BaselineCheckDir(1, "unit-tests"))))
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	in, err := p.engine().Inspect(testCtx(t), run.ID())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if len(in.Evidence) != 1 || in.Evidence[0].Err == "" || in.Evidence[0].Path != domain.CheckEvidencePath(domain.BaselineCheckDir(1, "unit-tests")) {
		t.Errorf("the evidence is %+v, want one entry with the reason", in.Evidence)
	}
}

// engine.StateRoot resolves the state directory like storage.StateRoot.
func TestStateRootResolvesLikeStorage(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
		err  error
	}{
		{"XDG_STATE_HOME", map[string]string{"XDG_STATE_HOME": "/x/state", "HOME": "/h"}, "/x/state/bellona", nil},
		{"HOME", map[string]string{"HOME": "/h"}, "/h/.local/state/bellona", nil},
		{"a relative XDG_STATE_HOME is ignored", map[string]string{"XDG_STATE_HOME": "state", "HOME": "/h"}, "/h/.local/state/bellona", nil},
		{"neither", map[string]string{"HOME": "relative"}, "", ErrNoStateRoot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := StateRoot(env(tc.env))
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Errorf("StateRoot = %q, %v, want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}
