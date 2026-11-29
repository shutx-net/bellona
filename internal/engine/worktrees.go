package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
)

// Worktree rounds (SPEC §9, §13; R-WS-02, R-WS-07). Every worktree that the engine
// creates is fresh: <workspace root>/<name>/<round>, where name is
// domain.IntegrationWorktree, domain.FinalWorktree, domain.PhaseWorktree or
// domain.VerifyWorktree (the worktree in which the checks of a candidate run) and the
// round (domain.RoundWorktree) is the smallest number from 1 whose path does not
// exist. A round is never reused by a later round, never cleaned or reset, and
// never deleted: the rounds of an earlier preparation, dispatch or final
// verification stay on disk, exactly as they were.
//
// Why a round is never reused. A setup command or a check can leave a byproduct
// in the worktree that it ran in, a file that Git does not ignore (a generated
// file, a log, a lock file). internal/workspace.AddWorktree accepts an existing
// path only when it is a clean worktree at the commit, so a worktree with such a
// byproduct could never be used again: every later preparation of the Run ended
// Blocked with missing_environment, and the Run could only be cancelled, because
// Bellona deletes nothing. The two ways around that are both wrong. To tolerate
// the byproducts, or to run over them, would let a baseline or a final check run
// in a tree that an earlier round polluted, where a byproduct could mask a failure
// (SPEC §9; R-VER-05, which records and ignores byproducts of baseline checks, is
// M2). To clean, reset or check out over the worktree would delete files (R-WS-07,
// §13). A fresh worktree needs neither: its checks see exactly the commit, and the
// byproducts of the earlier round stay where they are, for the user to read and,
// when the user wants to, to remove by hand. The cost is disk space for rounds that
// are rare: a re-preparation after a failed baseline, after Close or after a crash,
// an interrupted dispatch of a Phase, a repeated final verification.
//
// The round is chosen by the control loop before it starts the job that creates
// the worktree (freshWorktree). The loop and its command lane create the worktrees
// of the Run, one job at a time, and the Run lock keeps every other Bellona process
// out, but that does not make the choice free of races: the Implementers run
// concurrently with the loop, up to execution.maxConcurrency of them, as external
// processes with Bellona's own privileges, and nothing keeps one of them from
// creating a path below the workspace root between the choice and the job that adds
// the worktree. The safety of a round rests on internal/workspace.AddWorktree, which
// accepts an existing path only when it is a clean worktree of this repository at the
// commit and refuses every other entry (ErrWorktreeConflict), and on the checks that
// follow it, not on the choice. A path that exists when the round is chosen, a
// directory, a file or a symbolic link that someone placed there, is skipped and never
// touched.
//
// The round number of a worktree and the run number of the logs and the evidence
// of a command (createCheckLogs) are two counters. Each is the smallest free
// number of its own namespace, so they can differ: a round whose Git call failed
// took a log number and no worktree, and a path that was taken by something else
// moves the worktree on and not the logs. Nothing derives the one from the other.
// The evidence of a run records the worktree that it ran in as its workspace, and
// that record is the way back to a worktree (preparedWorktree).

// maxWorktreeRound is the highest round of a worktree: the round has four digits
// (domain.RoundWorktree).
const maxWorktreeRound = 9999

// workspaceRoot returns the directory that holds the worktrees of the Run, from
// the repository record of the manifest.
func (l *loop) workspaceRoot() (string, error) {
	root := l.manifest.Repository.WorkspaceRoot
	if root == "" {
		return "", errors.New("the Run froze no workspace root")
	}
	return root, nil
}

// freshWorktree picks the next round of the worktree that name names and returns
// the path and the round n: <workspace root>/domain.RoundWorktree(name, n) for the
// smallest n from 1 whose path does not exist. Existence is asked with os.Lstat, so any
// entry, a directory, a file, a symbolic link (also a dangling one) or a worktree,
// takes its round, is skipped and is never touched. It creates nothing, and in
// particular not the parent directories, which Git creates when it adds the
// worktree. A path that cannot be inspected (a file where the name's directory
// should be, a directory that cannot be read) is an error, and so is a name whose
// 9999 rounds are all taken.
//
// It is called on the control loop's goroutine, before the job that creates the
// worktree starts; see the comment of this file for why the choice is free of
// races.
func (l *loop) freshWorktree(name string) (string, int, error) {
	root, err := l.workspaceRoot()
	if err != nil {
		return "", 0, err
	}
	for n := 1; n <= maxWorktreeRound; n++ {
		p := filepath.Join(root, filepath.FromSlash(domain.RoundWorktree(name, n)))
		_, err := os.Lstat(p)
		switch {
		case err == nil:
			continue // taken: never reuse it, never touch it
		case errors.Is(err, fs.ErrNotExist):
			return p, n, nil
		default:
			return "", 0, fmt.Errorf("inspect %s: %w", p, err)
		}
	}
	return "", 0, fmt.Errorf("every round of the worktree %s, from 1 to %d, is taken", name, maxWorktreeRound)
}

// preparedWorktree returns the integration worktree of a prepared Run: the
// worktree of the preparation round that committed RunPrepared, where the Planner
// Attempt runs. No preparation round follows RunPrepared, so it is the last
// round, and it is found in two ways.
//
// When the Run's policy has setup commands or required checks, RunPrepared lists
// their evidence, and the evidence of a command records the worktree that it ran
// in as its workspace. The projected state does not keep which references an event
// listed, so the evidence of the last round is taken from State.Artifacts, which
// holds every registered artifact: the references that lie at the evidence path of
// a setup command of the integration worktree or of a baseline check
// (domain.SetupDir and domain.BaselineCheckDir, rebuilt from the path so that only
// the canonical spelling counts), and among them the ones with the highest run
// number. A round gives all its commands one run number (createCheckLogs), and
// evidence is committed only with the event that refers to it, so the highest run
// number is the round of RunPrepared. The evidence is read through the store,
// which verifies its hash, and decoded with artifact.DecodeCheckEvidence; every
// entry must name the same workspace, and a disagreement is an error. The
// workspace must be a round of the integration worktree below the workspace root.
//
// With no setup command and no required check there is no evidence. Then the
// worktree is the highest-numbered existing directory <workspace root>/integration/
// NNNN: the round that committed RunPrepared created it last, and an entry that
// someone placed at a higher number and that is not a directory does not count.
//
// A Run that is not prepared, a Run whose evidence does not agree, and a Run whose
// integration worktree no longer exists get an error. The driver turns it into
// a missing_environment suspension of the Planner's launch: Bellona neither creates
// the worktree again nor guesses another one. A RunPrepared that was proposed with no evidence by a test
// leaves no worktree, so it ends in the error too.
func (l *loop) preparedWorktree() (string, error) {
	if l.state.Run.BaseCommit == "" {
		return "", fmt.Errorf("the Run is %s and has not been prepared, so it has no integration worktree", l.state.Run.State)
	}
	root, err := l.workspaceRoot()
	if err != nil {
		return "", err
	}
	path, err := l.evidencedWorktree(root, lastPreparationEvidence(l.state))
	if err != nil {
		return "", err
	}
	if path == "" {
		if path, err = highestRound(root, domain.IntegrationWorktree); err != nil {
			return "", err
		}
	}
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("the integration worktree %s of the prepared Run no longer exists", path)
	case err != nil:
		return "", fmt.Errorf("inspect the integration worktree %s: %w", path, err)
	case !fi.IsDir():
		return "", fmt.Errorf("the integration worktree %s of the prepared Run is not a directory", path)
	}
	return path, nil
}

// lastPreparationEvidence returns the references of the evidence records of the
// last preparation round: of the setup commands of the integration worktree and of
// the baseline checks, those with the highest run number, in registration order.
// It is empty when the state registers none.
func lastPreparationEvidence(s projection.State) []domain.ArtifactRef {
	var last []domain.ArtifactRef
	highest := 0
	for _, ref := range s.Artifacts {
		run, ok := preparationEvidenceRun(ref.Path)
		switch {
		case !ok || run < highest:
		case run > highest:
			last, highest = []domain.ArtifactRef{ref}, run
		default:
			last = append(last, ref)
		}
	}
	return last
}

// preparationEvidenceRun reports whether p is the evidence record of a setup
// command of the integration worktree, or of a baseline check, and returns its run
// number. Only the canonical spelling is accepted: the path must equal the one that
// the domain functions build for the number and the name.
func preparationEvidenceRun(p string) (run int, ok bool) {
	dir, found := strings.CutSuffix(p, "/"+domain.CheckEvidenceName)
	if !found {
		return 0, false
	}
	parts := strings.Split(dir, "/")
	var number, name string
	switch {
	case len(parts) == 4 && parts[0] == domain.VerificationDir && parts[1] == "baseline":
		number, name = parts[2], parts[3]
	case len(parts) == 5 && parts[0] == domain.VerificationDir && parts[1] == "setup" && parts[2] == domain.IntegrationWorktree:
		number, name = parts[3], parts[4]
	default:
		return 0, false
	}
	n, err := strconv.Atoi(number)
	if err != nil || n < 1 || n > maxCheckRun {
		return 0, false
	}
	if p != domain.CheckEvidencePath(domain.BaselineCheckDir(n, name)) && p != domain.CheckEvidencePath(domain.SetupDir(domain.IntegrationWorktree, n, name)) {
		return 0, false
	}
	return n, true
}

// evidencedWorktree returns the workspace that the evidence records name, or ""
// when refs is empty. Every record must name the same workspace, which must be a
// round of the integration worktree below root, and be a record of a setup command
// or a baseline check.
func (l *loop) evidencedWorktree(root string, refs []domain.ArtifactRef) (string, error) {
	var workspace string
	for _, ref := range refs {
		data, err := l.store.ReadArtifact(ref)
		if err != nil {
			return "", fmt.Errorf("read the evidence of the preparation: %w", err)
		}
		ev, err := artifact.DecodeCheckEvidence(data)
		if err != nil {
			return "", fmt.Errorf("decode the evidence %s: %w", ref.Path, err)
		}
		if ev.Kind != artifact.CheckKindSetup && ev.Kind != artifact.CheckKindBaseline {
			return "", fmt.Errorf("the evidence %s is of kind %s, not of a setup command or a baseline check", ref.Path, ev.Kind)
		}
		switch {
		case workspace == "":
			workspace = ev.Workspace
		case ev.Workspace != workspace:
			return "", fmt.Errorf("the evidence of the preparation names two workspaces, %s and %s (in %s)", workspace, ev.Workspace, ref.Path)
		}
	}
	if workspace == "" {
		return "", nil
	}
	rel, err := filepath.Rel(root, workspace)
	if err != nil || !isRound(domain.IntegrationWorktree, filepath.ToSlash(rel)) {
		return "", fmt.Errorf("the evidence of the preparation names the workspace %s, which is not a round of the integration worktree below %s", workspace, root)
	}
	return workspace, nil
}

// isRound reports whether rel is domain.RoundWorktree(name, n) for a round n from
// 1 to 9999, in the canonical spelling.
func isRound(name, rel string) bool {
	number, found := strings.CutPrefix(rel, name+"/")
	if !found {
		return false
	}
	n, err := strconv.Atoi(number)
	return err == nil && n >= 1 && n <= maxWorktreeRound && domain.RoundWorktree(name, n) == rel
}

// highestRound returns the path of the highest-numbered existing round of the
// worktree that name names: the directory <root>/<name>/NNNN with the largest
// NNNN. Only a real directory counts (not a file, and not a symbolic link, which
// freshWorktree skips for its number but which is no worktree), and an entry whose
// name is not a round number is ignored. A name without rounds is an error.
func highestRound(root, name string) (string, error) {
	dir := filepath.Join(root, filepath.FromSlash(name))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s does not exist, so the Run has no worktree %s", dir, name)
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", dir, err)
	}
	best := 0
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if n, err := strconv.Atoi(e.Name()); err == nil && isRound(name, name+"/"+e.Name()) && n > best {
			best = n
		}
	}
	if best == 0 {
		return "", fmt.Errorf("%s holds no round of the worktree %s", dir, name)
	}
	return filepath.Join(root, filepath.FromSlash(domain.RoundWorktree(name, best))), nil
}
