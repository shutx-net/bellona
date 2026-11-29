package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/manifest"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/workspace"
)

// Read-only access for other processes (SPEC §15, §15.1; R-CLI-01). status, inspect and
// logs must work while another process executes the Run, so Read and Inspect take no
// lock, write nothing and never call the runtime. They read the same files that Open
// reads, through the lock-free readers of internal/storage (ReadJournal, ReadArtifactAt,
// ListLogs), and they do not repair anything: an incomplete trailing journal record that
// another process is appending right now is ignored and stays where it is, the snapshot
// (state.json) is not consulted at all, and the state is the replay of the complete
// records. A reader therefore sees the Run as of its last complete record, which may be a
// few events behind a process that is committing, never a state that the journal did not
// produce.
//
// Inspect adds what a person asks for next: the evidence that the events refer to, every
// log with its size, and every worktree of the Run with what it holds and whether Bellona's refs
// preserve it. Its Git calls (workspace.Preservation, which reads the worktree's status, refs and
// file contents, and reads of refs) change nothing in the repository.

// View is the state of a Run as another process may read it.
type View struct {
	RunID domain.RunID
	// Dir is the absolute directory of the Run.
	Dir string
	// State is the state that replaying the complete records of the journal produces.
	State projection.State
	// Manifest is the frozen manifest of the Run, read from manifest.json with its size
	// and hash verified against ManifestFrozen.
	Manifest manifest.Manifest
}

// Read returns the View of the Run id without taking the Run lock, so it works while
// another handle, in this process or in another one, holds the Run and executes it. It
//
//  1. reads the complete records of events.jsonl (storage.ReadJournal): an incomplete
//     trailing record is ignored and left in place, never recovered, and corruption in the
//     middle of the journal, a record that does not decode, a gap or a repeat in the
//     sequence numbers or a record of another Run is an error (storage.ErrJournalCorrupt, a
//     *storage.JournalError), a record of an unsupported event schema ErrIncompatible;
//  2. requires the first two events, RunCreated and ManifestFrozen (ErrIncompleteRun);
//  3. reads manifest.json, verifying its size and hash against ManifestFrozen
//     (storage.ErrArtifactMismatch and the other errors of storage.ReadArtifactAt), and
//     refuses a Run recorded under contracts that this engine does not support
//     (ErrIncompatible);
//  4. replays the records with the reducer.
//
// It writes nothing: no recovery, no snapshot, not even the lock file. A Run that does not
// exist is storage.ErrRunNotFound.
func (e *Engine) Read(ctx context.Context, id domain.RunID) (View, error) {
	if err := ctx.Err(); err != nil {
		return View{}, err
	}
	if err := id.Validate(); err != nil {
		return View{}, err
	}
	dir := storage.RunDir(e.stateRoot, id)
	records, err := storage.ReadJournal(dir)
	if err != nil {
		return View{}, err
	}
	events, err := decodeRecords(id, records)
	if err != nil {
		return View{}, err
	}
	if len(events) < 2 {
		return View{}, fmt.Errorf("%w: the journal holds %d complete event(s), a Run starts with RunCreated and ManifestFrozen",
			ErrIncompleteRun, len(events))
	}
	_, created := events[0].Payload.(domain.RunCreated)
	frozen, isFrozen := events[1].Payload.(domain.ManifestFrozen)
	if !created || !isFrozen {
		return View{}, fmt.Errorf("%w: the journal starts with %s and %s, not with RunCreated and ManifestFrozen",
			ErrIncompleteRun, events[0].Type, events[1].Type)
	}
	data, err := storage.ReadArtifactAt(dir, frozen.Manifest)
	if err != nil {
		return View{}, err
	}
	m, err := manifest.Decode(data)
	if err != nil {
		return View{}, err
	}
	supported := manifest.Current()
	if e.supportedVersions != nil {
		supported = *e.supportedVersions
	}
	if err := manifest.CheckCompatible(m, supported); err != nil {
		return View{}, err
	}
	if m.RunID != id {
		return View{}, fmt.Errorf("%w: the manifest belongs to %s, this Run is %s", ErrInconsistentRun, m.RunID, id)
	}
	state, err := projection.Replay(events)
	if err != nil {
		return View{}, err
	}
	return View{RunID: id, Dir: dir, State: state, Manifest: m}, nil
}

// decodeRecords decodes the records that storage.ReadJournal returned and checks them as
// storage.LoadJournal checks the journal that it loads: every record decodes, the sequence
// numbers run 1, 2, 3 without a gap or a repeat, and every record belongs to the Run. A
// failure is a *storage.JournalError with the line and the byte offset of the record, except
// a record of an unsupported event schema, which is ErrIncompatible.
func decodeRecords(id domain.RunID, records [][]byte) ([]domain.Event, error) {
	events := make([]domain.Event, 0, len(records))
	var offset int64
	for i, record := range records {
		line, at := i+1, offset
		offset += int64(len(record)) + 1
		corrupt := func(reason error) error { return &storage.JournalError{Line: line, Offset: at, Err: reason} }
		ev, err := domain.DecodeEvent(record)
		switch {
		case errors.Is(err, domain.ErrUnsupportedEventSchema):
			return nil, fmt.Errorf("%w: %s line %d (byte offset %d): %w", ErrIncompatible, domain.EventsPath, line, at, err)
		case err != nil:
			return nil, corrupt(err)
		case ev.Seq != uint64(line):
			return nil, corrupt(fmt.Errorf("sequence number %d, want %d", ev.Seq, line))
		case ev.RunID != id:
			return nil, corrupt(fmt.Errorf("the record belongs to %s, this Run is %s", ev.RunID, id))
		}
		events = append(events, ev)
	}
	return events, nil
}

// StateRoot resolves the directory that holds Bellona's per-Run files exactly as
// storage.StateRoot does: $XDG_STATE_HOME/bellona when XDG_STATE_HOME is an absolute path,
// otherwise $HOME/.local/state/bellona, and an error that matches ErrNoStateRoot when
// neither is absolute. getenv looks up an environment variable; nil means os.Getenv. The
// command line calls it, because only the engine imports internal/storage.
func StateRoot(getenv func(string) string) (string, error) { return storage.StateRoot(getenv) }

// ErrNoStateRoot: StateRoot cannot determine the state directory.
var ErrNoStateRoot = storage.ErrNoStateRoot

// ---------------------------------------------------------------------------
// Inspect
// ---------------------------------------------------------------------------

// Inspection is a View with everything that inspect and logs show.
type Inspection struct {
	View
	// Evidence is the decoded evidence of every run of a command that an event refers
	// to, in the order of registration.
	Evidence []EvidenceSummary
	// Logs lists every log file of the Run with its size, sorted by path.
	Logs []LogInfo
	// Worktrees lists every worktree round of the Run: integration, then the Phases, then
	// the verification rounds of the candidates, then final, each in round order.
	Worktrees []WorktreeInfo
}

// EvidenceSummary is one evidence record (artifact.CheckEvidence) in the form that a person
// reads. When the record cannot be read or does not decode, Err says why and the other
// members are empty.
type EvidenceSummary struct {
	// Path is the Run-relative path of evidence.json.
	Path    string
	Kind    artifact.CheckKind
	Command string
	Target  artifact.CheckTarget
	Outcome artifact.CheckOutcome
	// ExitCode is absent when the process did not end by itself.
	ExitCode *int
	// Passed is true only for a process that exited with the code 0.
	Passed bool
	// Logs are the Run-relative paths of the stdout and stderr logs of the run.
	Logs []string
	Err  string
}

// LogInfo is one log file of the Run.
type LogInfo struct {
	// Path is the Run-relative path with slashes: a Turn log or the log of one run of a
	// command.
	Path string
	// Size is the number of bytes that the file holds.
	Size int64
}

// WorktreeChange is one path that a worktree changed relative to its HEAD.
type WorktreeChange struct {
	Path string
	// Status is added, modified, deleted or type_changed (workspace.Status).
	Status string
}

// WorktreeInfo describes one worktree round of the Run (SPEC §13; R-WS-07).
type WorktreeInfo struct {
	// Name is the worktree that the round belongs to: "integration", "final",
	// "rev-<revision>/<phase-id>" (domain.PhaseWorktree) or
	// "verify/rev-<revision>/<phase-id>" (domain.VerifyWorktree, where the checks of a
	// candidate run), and Round its number. Path is the absolute directory.
	Name  string
	Round int
	Path  string
	// Exists is false for a round that an Attempt or an evidence record names and whose
	// directory is not there any more (someone removed it by hand).
	Exists bool
	// Head is the commit that the worktree's HEAD names; empty when it could not be read.
	Head domain.CommitID
	// HeadPreserved is true when a ref below refs/bellona/ (the integration ref, a candidate
	// ref) reaches Head. A commit that nothing but the worktree reaches, such as an Implementer's
	// own commit that was never snapshotted (a scope violation) or a commit made in the
	// integration worktree, is lost when the worktree is removed, even when Changes is empty.
	// It is false when it could not be determined (see Err).
	HeadPreserved bool
	// Changes are the paths that differ from Head: the tracked paths that were modified,
	// deleted or changed in type, and the untracked paths that Git does not ignore.
	Changes []WorktreeChange
	// AttemptID is the Implementer Attempt that worked in a Phase round. Candidate is the
	// commit that the ref of that Attempt's candidate names, which preserves the change set
	// that the Attempt left (SPEC §10.2 step 2); both are empty for the other worktrees and
	// for a round whose Attempt was never snapshotted. A verification round has no Attempt
	// of its own: it is checked out at its candidate, so its HEAD is the candidate.
	AttemptID domain.AttemptID
	Candidate domain.CommitID
	// UnpreservedPaths are the changed paths whose content no candidate holds, sorted: the
	// candidate is the one of the Attempt that worked in a Phase round and the HEAD of a
	// verification round, and there is none for the integration and final rounds and for a
	// Phase round that was never snapshotted, so every changed path is listed there. A path
	// counts when the worktree and the candidate hold something else at it (another content
	// or mode, a file that the candidate lacks or the reverse), so a file that was rewritten
	// after the snapshot is listed although the candidate names the path. A gitlink (a
	// submodule or a repository inside the worktree) is always listed, because the
	// commit that it names says nothing about the repository's own commits and files.
	UnpreservedPaths []string
	// Unpreserved is true when removing the worktree loses work (R-WS-07): Head is not
	// HeadPreserved, or UnpreservedPaths is not empty. When Git could not judge the worktree
	// it is true as well, with the reason in Err.
	Unpreserved bool
	// Err says why a part of this entry could not be determined (Git failed, the engine has
	// no Git); the members that depend on it are then empty, and, when Git could not judge a
	// worktree that exists, Unpreserved is true.
	Err string
}

// Inspect returns the Inspection of the Run id, with the same guarantees as Read: no lock,
// no write, no call of the runtime, and a Run that another process executes can be
// inspected. Evidence that cannot be read or decoded is reported in its entry and does not
// fail the call, and neither does a worktree whose Git state cannot be read: a person who
// inspects a damaged Run needs to see the rest. The errors of Read are returned as they are.
//
// The evidence is every artifact that an event refers to and that lies at the path of the
// evidence of a run of a command, read through the store with its size and hash verified.
// The logs are listed from the directories (storage.ListLogs). The worktrees are the round
// directories that exist below the workspace root, found by reading
// <root>/integration, <root>/rev-NNNN/<phase-id>, <root>/verify/rev-NNNN/<phase-id> and
// <root>/final, and the rounds that an Attempt binding or an evidence record names whose
// directory is gone. For each existing one, workspace.Preservation says what it holds relative
// to its HEAD and whether that work is preserved, by content: whether a Bellona ref reaches
// the HEAD, and which changed paths hold something that the candidate does not. The candidate
// is the one that the ref of the Attempt that worked in a Phase round names, and the HEAD of a
// verification round; the integration and final rounds have none, so everything they hold
// beyond what a Bellona ref reaches is unpreserved. It needs the engine's Git
// (Options.GitPath) for that; without it, every existing worktree reports the reason in Err.
func (e *Engine) Inspect(ctx context.Context, id domain.RunID) (Inspection, error) {
	v, err := e.Read(ctx, id)
	if err != nil {
		return Inspection{}, err
	}
	in := Inspection{View: v}
	for _, ref := range v.State.Artifacts {
		if domain.IsCheckEvidencePath(ref.Path) {
			in.Evidence = append(in.Evidence, e.summarize(v.Dir, ref))
		}
	}
	logs, err := storage.ListLogs(v.Dir)
	if err != nil {
		return Inspection{}, err
	}
	for _, l := range logs {
		in.Logs = append(in.Logs, LogInfo{Path: l.Path, Size: l.Size})
	}
	in.Worktrees, err = e.worktrees(ctx, v)
	if err != nil {
		return Inspection{}, err
	}
	return in, nil
}

// summarize reads and decodes one evidence record.
func (e *Engine) summarize(dir string, ref domain.ArtifactRef) EvidenceSummary {
	data, err := storage.ReadArtifactAt(dir, ref)
	if err != nil {
		return EvidenceSummary{Path: ref.Path, Err: err.Error()}
	}
	ev, err := artifact.DecodeCheckEvidence(data)
	if err != nil {
		return EvidenceSummary{Path: ref.Path, Err: "the evidence does not decode: " + err.Error()}
	}
	s := EvidenceSummary{
		Path: ref.Path, Kind: ev.Kind, Command: ev.Command, Target: ev.Target, Outcome: ev.Outcome,
		Passed: ev.Passed(), Logs: []string{ev.Logs.Stdout.Path, ev.Logs.Stderr.Path},
	}
	if ev.ExitCode != nil {
		code := *ev.ExitCode
		s.ExitCode = &code
	}
	return s
}

// worktreeKey identifies one round of one worktree.
type worktreeKey struct {
	name  string
	round int
}

// worktrees lists the worktree rounds of the Run (see Inspect).
func (e *Engine) worktrees(ctx context.Context, v View) ([]WorktreeInfo, error) {
	root := v.Manifest.Repository.WorkspaceRoot
	if root == "" {
		return nil, nil // a Run without a repository has no worktrees
	}
	found := map[worktreeKey]*WorktreeInfo{}
	add := func(p string, exists bool) {
		name, round, ok := parseRound(root, p)
		if !ok {
			return
		}
		key := worktreeKey{name, round}
		if info, seen := found[key]; seen {
			info.Exists = info.Exists || exists
			return
		}
		found[key] = &WorktreeInfo{Name: name, Round: round, Path: filepath.Join(root, filepath.FromSlash(domain.RoundWorktree(name, round))), Exists: exists}
	}

	// The rounds that exist, found by reading the directories.
	dirs, err := roundDirectories(root)
	if err != nil {
		return nil, err
	}
	for _, p := range dirs {
		add(p, true)
	}

	// The rounds that an Attempt or an evidence record names, which may be gone.
	owners := map[worktreeKey]domain.AttemptID{} // the Implementer Attempt that worked in a Phase round
	for _, a := range v.State.Attempts {
		if a.Binding.IsZero() {
			continue
		}
		data, err := storage.ReadArtifactAt(v.Dir, a.Binding)
		if err != nil {
			continue // the binding is reported by the readers that need it; a worktree list does not fail for it
		}
		b, err := artifact.DecodeAttemptBinding(data)
		if err != nil {
			continue
		}
		name, round, ok := parseRound(root, b.Workspace)
		if !ok {
			continue
		}
		add(b.Workspace, entryExists(b.Workspace))
		if a.Role == domain.RoleImplementer {
			owners[worktreeKey{name, round}] = a.ID
		}
	}
	for _, ref := range v.State.Artifacts {
		if !domain.IsCheckEvidencePath(ref.Path) {
			continue
		}
		data, err := storage.ReadArtifactAt(v.Dir, ref)
		if err != nil {
			continue
		}
		ev, err := artifact.DecodeCheckEvidence(data)
		if err != nil {
			continue
		}
		if _, _, ok := parseRound(root, ev.Workspace); !ok {
			continue
		}
		add(ev.Workspace, entryExists(ev.Workspace))
	}

	infos := make([]WorktreeInfo, 0, len(found))
	for _, info := range found {
		infos = append(infos, *info)
	}
	slices.SortFunc(infos, func(a, b WorktreeInfo) int {
		if ga, gb := worktreeGroup(a.Name), worktreeGroup(b.Name); ga != gb {
			return ga - gb
		}
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return a.Round - b.Round
	})
	for i := range infos {
		e.describeWorktree(ctx, v, &infos[i], owners[worktreeKey{infos[i].Name, infos[i].Round}])
	}
	return infos, nil
}

// entryExists reports whether anything is at p. An entry that cannot be examined counts as
// there: the list says that a worktree is gone only when the file system says so.
func entryExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil || !errors.Is(err, fs.ErrNotExist)
}

// inspectVerifyDir is the directory below the workspace root that holds the verification
// worktrees: the first element of domain.VerifyWorktree.
var inspectVerifyDir = strings.SplitN(domain.VerifyWorktree(1, "phase-01"), "/", 2)[0]

// isVerificationRound reports whether name is the name of a verification worktree
// (domain.VerifyWorktree), where the checks of a candidate run.
func isVerificationRound(name string) bool {
	return strings.HasPrefix(name, inspectVerifyDir+"/")
}

// worktreeGroup orders the worktrees: integration, the Phases, the verification rounds of the
// candidates, final.
func worktreeGroup(name string) int {
	switch {
	case name == domain.IntegrationWorktree:
		return 0
	case isVerificationRound(name):
		return 2
	case name == domain.FinalWorktree:
		return 3
	}
	return 1
}

// describeWorktree fills Head, Changes, the candidate and the preservation members of one
// existing worktree: whether Bellona's refs reach its HEAD, and which of its changes hold
// content that no candidate has (R-WS-07). It changes nothing: workspace.Preservation runs Git
// without optional locks and hashes without writing, and the other calls only read refs.
//
// The candidate that the changes are compared with is the one of the Attempt that worked in a
// Phase round (the commit of its candidate ref), the HEAD of a verification round (it is
// checked out at its candidate), and none for the integration and final rounds and for a
// Phase round that was never snapshotted: then every changed path is unpreserved. What cannot
// be judged counts against the worktree: a failure of Git sets Err and Unpreserved.
func (e *Engine) describeWorktree(ctx context.Context, v View, info *WorktreeInfo, owner domain.AttemptID) {
	if !info.Exists {
		return
	}
	if e.git == nil {
		info.Err = "the engine has no Git (Options.GitPath is empty), so the worktree was not examined"
		return
	}
	repo := v.Manifest.Repository.Root
	candidate := ""
	switch {
	case owner != "":
		info.AttemptID = owner
		commit, ok, err := e.git.ReadRef(ctx, repo, domain.CandidateRef(v.RunID, owner))
		switch {
		case err != nil:
			info.Err = "the candidate ref could not be read: " + oneLine(err)
		case ok:
			info.Candidate = domain.CommitID(commit)
			candidate = commit
		}
	case isVerificationRound(info.Name):
		// A verification worktree is checked out at the commit of its candidate, so the
		// candidate is its own HEAD, which the status gives.
		st, err := e.git.Status(ctx, info.Path)
		if err != nil {
			info.Err = "the status of the worktree could not be read: " + oneLine(err)
			info.Unpreserved = true
			return
		}
		candidate = st.Head
	}
	pr, err := e.git.Preservation(ctx, info.Path, candidate)
	if err != nil {
		// Git could not say what the worktree holds or what is preserved. The listing is kept
		// when the status can still be read, and the worktree counts as unpreserved.
		info.Err = joinReasons(info.Err, "the preservation of the worktree could not be judged: "+oneLine(err))
		info.Unpreserved = true
		if st, serr := e.git.Status(ctx, info.Path); serr == nil {
			info.Head = domain.CommitID(st.Head)
			for _, c := range st.Changes {
				info.Changes = append(info.Changes, WorktreeChange{Path: c.Path, Status: string(c.Status)})
			}
		}
		return
	}
	info.Head = domain.CommitID(pr.Head)
	info.HeadPreserved = pr.HeadPreserved
	for _, c := range pr.Changes {
		info.Changes = append(info.Changes, WorktreeChange{Path: c.Path, Status: string(c.Status)})
	}
	info.UnpreservedPaths, info.Unpreserved = unpreservedWork(pr)
}

// unpreservedWork says what removing a worktree would lose, from what workspace.Preservation
// reports: the changed paths whose content no candidate holds, sorted (nil when there are none),
// and whether anything is lost, which is the case when a path is listed or no Bellona ref
// reaches the HEAD. A gitlink is always listed: Preservation compares it by the commit that the
// nested repository's HEAD names, which proves nothing about that repository's own commits and
// its uncommitted files.
func unpreservedWork(pr workspace.Preservation) (paths []string, unpreserved bool) {
	paths = slices.Clone(pr.Unpreserved)
	for _, c := range pr.Changes {
		if c.Gitlink && !slices.Contains(paths, c.Path) {
			paths = append(paths, c.Path)
		}
	}
	slices.Sort(paths)
	if len(paths) == 0 {
		paths = nil
	}
	return paths, !pr.HeadPreserved || len(paths) > 0
}

// joinReasons joins two reasons for Err.
func joinReasons(first, second string) string {
	if first == "" {
		return second
	}
	return first + "; " + second
}

// roundDirectories returns the paths of the round directories that exist below the
// workspace root, by reading <root>/integration, <root>/rev-NNNN/<phase-id>,
// <root>/verify/rev-NNNN/<phase-id> and <root>/final. A name that is no round, and an entry
// that is not a real directory (a file, a symbolic link), is no worktree and is left out. A
// directory that does not exist yet has no rounds.
func roundDirectories(root string) ([]string, error) {
	var out []string
	rounds := func(dir, name string) error {
		entries, err := os.ReadDir(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil
		case err != nil:
			return fmt.Errorf("read %s: %w", dir, err)
		}
		for _, e := range entries {
			if e.IsDir() && isRound(name, name+"/"+e.Name()) {
				out = append(out, filepath.Join(dir, e.Name()))
			}
		}
		return nil
	}
	for _, name := range []string{domain.IntegrationWorktree, domain.FinalWorktree} {
		if err := rounds(filepath.Join(root, name), name); err != nil {
			return nil, err
		}
	}
	// The Phase worktrees lie in <root>/rev-NNNN/<phase-id>, and the verification worktrees of
	// the candidates in the same layout below <root>/verify.
	for _, group := range []struct{ dir, prefix string }{
		{root, ""},
		{filepath.Join(root, inspectVerifyDir), inspectVerifyDir + "/"},
	} {
		revisions, err := os.ReadDir(group.dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, fmt.Errorf("read %s: %w", group.dir, err)
		}
		for _, rev := range revisions {
			if n, ok := strings.CutPrefix(rev.Name(), "rev-"); !ok || !rev.IsDir() || len(n) != 4 {
				continue
			} else if _, err := strconv.Atoi(n); err != nil {
				continue
			}
			phases, err := os.ReadDir(filepath.Join(group.dir, rev.Name()))
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", filepath.Join(group.dir, rev.Name()), err)
			}
			for _, ph := range phases {
				if !ph.IsDir() || domain.PhaseID(ph.Name()).Validate() != nil {
					continue
				}
				if err := rounds(filepath.Join(group.dir, rev.Name(), ph.Name()), group.prefix+rev.Name()+"/"+ph.Name()); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// parseRound splits the path of a worktree round into the name of its worktree and the
// round: p must lie below root as <name>/<round> in the canonical spelling, with the name
// integration, final, rev-<revision, four digits>/<phase-id>, or the name of a verification
// worktree, verify/rev-<revision, four digits>/<phase-id>.
func parseRound(root, p string) (name string, round int, ok bool) {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return "", 0, false
	}
	rel = filepath.ToSlash(rel)
	name, last := path.Split(rel)
	name = strings.TrimSuffix(name, "/")
	n, err := strconv.Atoi(last)
	if err != nil || !isRound(name, rel) {
		return "", 0, false
	}
	switch name {
	case domain.IntegrationWorktree, domain.FinalWorktree:
		return name, n, true
	}
	revDir, phase, found := strings.Cut(strings.TrimPrefix(name, inspectVerifyDir+"/"), "/")
	if !found || !strings.HasPrefix(revDir, "rev-") || len(revDir) != len("rev-0000") || domain.PhaseID(phase).Validate() != nil {
		return "", 0, false
	}
	if _, err := strconv.Atoi(strings.TrimPrefix(revDir, "rev-")); err != nil {
		return "", 0, false
	}
	return name, n, true
}
