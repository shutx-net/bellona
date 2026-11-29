package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/strictjson"
)

const (
	phase1 domain.PhaseID = "phase-01"
	phase2 domain.PhaseID = "phase-02"

	// plannerAttempt is the ID of the planner Attempt that driveToExecuting
	// proposes. The engine draws its own Attempt IDs at random, so no clash.
	plannerAttempt domain.AttemptID = "attempt-ffffffffffffff01"

	testRequest = "implement the requested change"

	// testBase is the base commit of the Runs and Attempts of the tests: 40
	// lowercase hex digits. No test needs a repository, so the engine never reads
	// it from Git.
	testBase domain.CommitID = "0123456789abcdef0123456789abcdef01234567"
)

// preparedPayload is the payload of RunPrepared that the tests commit.
func preparedPayload() domain.RunPrepared {
	return domain.RunPrepared{BaseCommit: testBase, Evidence: []domain.ArtifactRef{}}
}

// commitFrom returns a commit ID derived from the label: 40 lowercase hex digits.
// The tests commit the events of the integration pipeline without a repository,
// so the commits are made up.
func commitFrom(label string) domain.CommitID {
	sum := sha256.Sum256([]byte(label))
	return domain.CommitID(hex.EncodeToString(sum[:])[:40])
}

// candidateOf, treeOf and targetOf are the candidate commit and tree that the
// tests give an Implementer Attempt, and the integration commit that results
// from integrating that candidate.
func candidateOf(id domain.AttemptID) domain.CommitID {
	return commitFrom("candidate of " + string(id))
}
func treeOf(id domain.AttemptID) domain.TreeID {
	return domain.TreeID(commitFrom("tree of " + string(id)))
}
func targetOf(id domain.AttemptID) domain.CommitID { return commitFrom("integration of " + string(id)) }

// completedAt is the payload of RunCompleted at the integration commit.
func completedAt(commit domain.CommitID) domain.RunCompleted {
	return domain.RunCompleted{IntegrationCommit: commit, Evidence: []domain.ArtifactRef{}}
}

// queuedFor returns the PhaseIntegrationQueued payload for the candidate of the
// Implementer Attempt of the Phase, with the scope report and the evidence of one
// check, and the files that the commit needs for those references.
func queuedFor(t testing.TB, phase domain.PhaseID, id domain.AttemptID) (domain.PhaseIntegrationQueued, []newFile) {
	t.Helper()
	files := []newFile{
		{Path: domain.ScopeReportPath(id, 1), Data: []byte("{\"scope\":\"report\"}\n")},
		{Path: domain.CheckEvidencePath(domain.CandidateCheckDir(id, 1, "unit-tests")), Data: []byte("{\"check\":\"evidence\"}\n")},
	}
	return domain.PhaseIntegrationQueued{
		Revision: 1, PhaseID: phase, AttemptID: id, Candidate: candidateOf(id), Tree: treeOf(id),
		Evidence: []domain.ArtifactRef{refOf(t, files[0]), refOf(t, files[1])},
	}, files
}

// integrationSteps returns the events that take a Phase of revision 1 whose
// Implementer Attempt id Finished through verification, queueing, the
// integration intent from the head, and acceptance, each with its files. The
// integration commit of the Phase is targetOf(id).
func integrationSteps(t testing.TB, phase domain.PhaseID, id domain.AttemptID, head domain.CommitID) []struct {
	payload domain.Payload
	files   []newFile
} {
	t.Helper()
	queued, files := queuedFor(t, phase, id)
	return []struct {
		payload domain.Payload
		files   []newFile
	}{
		{domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase, AttemptID: id}, nil},
		{queued, files},
		{domain.PhaseIntegrationStarted{Revision: 1, PhaseID: phase, Candidate: candidateOf(id), Expected: head, Target: targetOf(id)}, nil},
		{domain.PhaseAccepted{Revision: 1, PhaseID: phase, AttemptID: id, IntegrationCommit: targetOf(id)}, nil},
	}
}

// integrate commits the events of integrationSteps from the base commit of the
// tests.
func integrate(t testing.TB, run *Run, phase domain.PhaseID, id domain.AttemptID) {
	t.Helper()
	for _, step := range integrationSteps(t, phase, id, testBase) {
		mustPropose(t, run, step.payload, step.files...)
	}
}

// ---------------------------------------------------------------------------
// Environment
// ---------------------------------------------------------------------------

// testClock returns strictly increasing UTC times and is safe for concurrent
// use, because the control loops of several Runs call it.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 11, 28, 0, 0, 0, 123456789, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(time.Second)
	return c.now
}

// detRand is a deterministic source of random bytes. The engine serializes the
// reads, so it needs no locking here.
func detRand(seed byte) io.Reader {
	var key [32]byte
	key[0] = seed
	return rand.NewChaCha8(key)
}

// env is an Engine on a temporary state root with a fake runtime.
type env struct {
	t    *testing.T
	root string
	rt   *fake.Runtime
	eng  *Engine
	cfg  config.Config
}

// newEnv makes an engine whose state root is a fresh temporary directory. The
// environment variables that name the state directory are redirected too, so
// that nothing can reach the real one. rt may be nil.
func newEnv(t *testing.T, rt *fake.Runtime, mods ...func(*Options)) *env {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	root := filepath.Join(t.TempDir(), "state")
	opts := Options{StateRoot: root, Clock: newTestClock().Now, Rand: detRand(1)}
	if rt != nil {
		opts.Runtime = rt
	}
	for _, mod := range mods {
		mod(&opts)
	}
	eng, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Resolve(config.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, root: root, rt: rt, eng: eng, cfg: cfg}
}

// another returns an engine on the same state root with its own options.
func (v *env) another(mods ...func(*Options)) *Engine {
	v.t.Helper()
	opts := Options{StateRoot: v.root, Clock: newTestClock().Now, Rand: detRand(2)}
	if v.rt != nil {
		opts.Runtime = v.rt
	}
	for _, mod := range mods {
		mod(&opts)
	}
	eng, err := New(opts)
	if err != nil {
		v.t.Fatal(err)
	}
	return eng
}

func (v *env) runDir(id domain.RunID) string { return storage.RunDir(v.root, id) }

// create makes a Run and closes it when the test ends.
func (v *env) create() *Run {
	v.t.Helper()
	return v.createWith(v.eng)
}

func (v *env) createWith(eng *Engine) *Run {
	v.t.Helper()
	run, err := eng.Create(testCtx(v.t), CreateParams{Request: testRequest, Config: v.cfg})
	if err != nil {
		v.t.Fatalf("Create: %v", err)
	}
	closeAtEnd(v.t, run)
	return run
}

// open opens a Run and closes it when the test ends.
func (v *env) open(eng *Engine, id domain.RunID, p OpenParams) (*Run, OpenReport) {
	v.t.Helper()
	run, rep, err := eng.Open(testCtx(v.t), id, p)
	if err != nil {
		v.t.Fatalf("Open: %v", err)
	}
	closeAtEnd(v.t, run)
	return run, rep
}

// closeAtEnd releases the Run when the test ends. The context is already done,
// so a Run that still has a running execution is stopped at once.
func closeAtEnd(t testing.TB, run *Run) {
	t.Cleanup(func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_ = run.Close(ctx)
	})
}

// testCtx returns a context that bounds the whole test, so that a deadlock
// fails the test instead of hanging it.
func testCtx(t testing.TB) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// ---------------------------------------------------------------------------
// The fake runtime
// ---------------------------------------------------------------------------

// fakeDescription is the description of the fake runtime of the tests: name
// fake, version 1.0.0, a long and a short owned option, one owned and two
// baseline variables, and every capability that the engine looks at.
func fakeDescription() agent.Description {
	return agent.Description{
		Name:        "fake",
		HostVersion: "1.0.0",
		Capabilities: agent.Capabilities{
			SessionIDBeforeLaunch: true, Resume: true, StructuredOutput: true, GracefulInterrupt: true,
			LaunchReceipt: true, RefusedCalls: true, UsageReport: true, StepCap: true, CostCap: true,
			Isolation: true, DelegationRemoval: true,
		},
		OwnedArgs:   []string{"--fake-owned", "-f"},
		OwnedEnv:    []string{"FAKE_OWNED"},
		BaselineEnv: []string{"HOME", "PATH"},
		UsageForm:   domain.UsageFormSessionCumulative,
	}
}

// fakeRuntime is a fake runtime with the description of fakeDescription.
func fakeRuntime(script func(fake.Call) fake.Behavior) *fake.Runtime {
	return fakeRuntimeFor(fakeDescription(), script)
}

// fakeRuntimeFor is a fake runtime with the given description, for the tests of
// capabilities and names.
func fakeRuntimeFor(desc agent.Description, script func(fake.Call) fake.Behavior) *fake.Runtime {
	return fake.New(desc, script)
}

// implementerSpec returns the AttemptSpec of an Implementer Attempt for the
// Phase, with a fresh temporary directory as its workspace and the base commit
// of the tests, which every launch requires. The agent of a fake runtime never
// touches the workspace.
func implementerSpec(t testing.TB, phase domain.PhaseID) AttemptSpec {
	t.Helper()
	return AttemptSpec{Role: domain.RoleImplementer, PhaseID: phase, Workspace: t.TempDir(), BaseCommit: testBase}
}

// repairNote is the text that the engine puts into the detail of a Turn record
// that it had to rebuild without the report of the runtime.
const repairNote = "left out of this record"

// readTurnRecord decodes the Turn record of the first Turn of an Attempt from
// the Run directory and fails the test when the engine had to repair it, which
// a test of the engine's own record does not expect. It reads the file directly
// and uses no storage code.
func readTurnRecord(t testing.TB, runDir string, id domain.AttemptID) artifact.TurnRecord {
	t.Helper()
	rec := readRepairedTurnRecord(t, runDir, id)
	if strings.Contains(rec.Detail, repairNote) {
		t.Errorf("the Turn record of %s had to be repaired: %q", id, rec.Detail)
	}
	return rec
}

// readRepairedTurnRecord is readTurnRecord for a test that expects the repair.
func readRepairedTurnRecord(t testing.TB, runDir string, id domain.AttemptID) artifact.TurnRecord {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.TurnRecordPath(id, 1))))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := artifact.DecodeTurnRecord(data)
	if err != nil {
		t.Fatalf("turn.json of %s does not decode: %v\n%s", id, err, data)
	}
	return rec
}

// readTurnLog returns the bytes of one log of the first Turn of an Attempt.
func readTurnLog(t testing.TB, runDir string, id domain.AttemptID, name domain.LogName) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.TurnLogPath(id, 1, name))))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// eventLines decodes the lines of events.jsonl of the first Turn of an Attempt.
// Each line is one JSON object; the members are checked by the caller.
func eventLines(t testing.TB, runDir string, id domain.AttemptID) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for i, line := range strings.Split(strings.TrimSuffix(string(readTurnLog(t, runDir, id, domain.LogEvents)), "\n"), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("events.jsonl line %d is not a JSON object: %v\n%s", i+1, err, line)
		}
		lines = append(lines, m)
	}
	return lines
}

// validOutput returns the bytes of a valid Implementation result.
func validOutput(t testing.TB) []byte {
	t.Helper()
	b, err := strictjson.Encode(artifact.ImplementationResult{
		SchemaVersion:        artifact.ImplementationResultSchemaVersion,
		Status:               artifact.StatusImplemented,
		Summary:              "implemented the requested change",
		ReportedChangedFiles: []string{"internal/a.go", "README.md"},
		Issues:               []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// completing returns a fake runtime whose every execution completes at once
// with a valid Implementation result.
func completing(t testing.TB) *fake.Runtime {
	out := validOutput(t)
	return fakeRuntime(func(fake.Call) fake.Behavior { return fake.Behavior{Output: out} })
}

// ---------------------------------------------------------------------------
// Driving a Run
// ---------------------------------------------------------------------------

// refOf returns the reference of a file.
func refOf(t testing.TB, f newFile) domain.ArtifactRef {
	t.Helper()
	ref, err := domain.NewArtifactRef(f.Path, f.Data)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// withBinding returns p with its binding reference set, and the binding file
// that must be committed with it: the canonical encoding of an
// artifact.AttemptBinding for the same Attempt, role, revision, Phase and
// session and base commit. A proposal of AttemptScheduled needs both. The binding
// is not validated here, so that a test can propose a payload that is invalid on
// purpose.
func withBinding(t testing.TB, p domain.AttemptScheduled) (domain.AttemptScheduled, newFile) {
	t.Helper()
	data, err := strictjson.EncodeIndent(artifact.AttemptBinding{
		SchemaVersion: artifact.AttemptBindingSchemaVersion,
		AttemptID:     p.AttemptID,
		Role:          p.Role,
		PlanRevision:  p.Revision,
		PhaseID:       p.PhaseID,
		SessionID:     p.SessionID,
		BaseCommit:    p.BaseCommit,
	})
	if err != nil {
		t.Fatal(err)
	}
	f := newFile{Path: domain.AttemptBindingPath(p.AttemptID), Data: data}
	p.Binding = refOf(t, f)
	return p, f
}

// proposeScheduled commits AttemptScheduled for p with its binding file. A
// payload without a base commit gets the one of the tests.
func proposeScheduled(t testing.TB, run *Run, p domain.AttemptScheduled) domain.Event {
	t.Helper()
	if p.BaseCommit == "" {
		p.BaseCommit = testBase
	}
	p, f := withBinding(t, p)
	return mustPropose(t, run, p, f)
}

// mustPropose commits p and fails the test when it is rejected.
func mustPropose(t testing.TB, run *Run, p domain.Payload, files ...newFile) domain.Event {
	t.Helper()
	ev, err := run.propose(testCtx(t), p, files...)
	if err != nil {
		t.Fatalf("propose %s: %v", p.EventType(), err)
	}
	return ev
}

// stateOf returns the state of the Run.
func stateOf(t testing.TB, run *Run) projection.State {
	t.Helper()
	s, err := run.State(testCtx(t))
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	return s
}

// driveToExecuting takes a Created Run to Executing with plan revision 1 whose
// Phases have no dependencies: RunPrepared, StrategySelected, a planner
// Attempt that is scheduled, started and finished with a plan candidate,
// PlanGenerated, and PlanAccepted. Every event goes through the commit path.
func driveToExecuting(t testing.TB, run *Run, phaseIDs ...domain.PhaseID) {
	t.Helper()
	mustPropose(t, run, preparedPayload())
	mustPropose(t, run, domain.StrategySelected{})
	proposeScheduled(t, run, domain.AttemptScheduled{AttemptID: plannerAttempt, Role: domain.RolePlanner})
	mustPropose(t, run, domain.AttemptStarted{AttemptID: plannerAttempt})
	candidate := newFile{Path: domain.AttemptOutputPath(plannerAttempt, 1), Data: []byte("{\"candidate\":true}\n")}
	candidateRef := refOf(t, candidate)
	mustPropose(t, run, domain.AttemptFinished{AttemptID: plannerAttempt, Output: candidateRef}, candidate)
	mustPropose(t, run, domain.PlanGenerated{AttemptID: plannerAttempt, Artifact: candidateRef})
	defs := make([]domain.PhaseDefinition, len(phaseIDs))
	for i, id := range phaseIDs {
		defs[i] = domain.PhaseDefinition{ID: id, DependsOn: []domain.PhaseID{}}
	}
	plan := newFile{Path: domain.PlanPath(1), Data: []byte("{\"plan\":1}\n")}
	mustPropose(t, run, domain.PlanAccepted{Revision: 1, Plan: refOf(t, plan), Phases: defs}, plan)
}

// readyPhase proposes PhaseReady for a Phase of revision 1.
func readyPhase(t testing.TB, run *Run, id domain.PhaseID) {
	t.Helper()
	mustPropose(t, run, domain.PhaseReady{Revision: 1, PhaseID: id})
}

// readEvents decodes events.jsonl of a Run directory line by line. It reads the
// file directly and uses no storage code, so it checks what the engine wrote.
func readEvents(t testing.TB, runDir string) []domain.Event {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, domain.EventsPath))
	if err != nil {
		t.Fatal(err)
	}
	var events []domain.Event
	for i, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		ev, err := domain.DecodeEvent([]byte(line))
		if err != nil {
			t.Fatalf("events.jsonl line %d: %v", i+1, err)
		}
		events = append(events, ev)
	}
	return events
}

// replayed returns the state that the events of a Run directory produce.
func replayed(t testing.TB, runDir string) projection.State {
	t.Helper()
	s, err := projection.Replay(readEvents(t, runDir))
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	return s
}

// snapshotOf decodes state.json of a Run directory.
func snapshotOf(t testing.TB, runDir string) projection.State {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, domain.SnapshotPath))
	if err != nil {
		t.Fatal(err)
	}
	s, err := projection.DecodeSnapshot(data)
	if err != nil {
		t.Fatalf("DecodeSnapshot: %v", err)
	}
	return s
}

// fileSet returns every file of dir with its bytes, for the byte-identity and
// no-deletion checks. It does not follow symbolic links: a link is recorded
// with its target, and a directory under a key that ends in a slash.
func fileSet(t testing.TB, dir string) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case rel == ".":
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = []byte("symlink to " + target)
		case d.IsDir():
			out[rel+"/"] = nil
		case d.Type().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = data
		default:
			out[rel] = []byte("irregular file " + d.Type().String())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// sameFiles fails the test unless the two file sets are identical.
func sameFiles(t testing.TB, what string, before, after map[string][]byte) {
	t.Helper()
	for p, b := range before {
		a, ok := after[p]
		switch {
		case !ok:
			t.Errorf("%s: %s disappeared", what, p)
		case !bytes.Equal(a, b):
			t.Errorf("%s: %s changed", what, p)
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			t.Errorf("%s: %s appeared", what, p)
		}
	}
}

// equalStates fails the test unless the two states are equal under
// projection.Equal.
func equalStates(t testing.TB, what string, want, got projection.State) {
	t.Helper()
	if projection.Equal(want, got) {
		return
	}
	w, _ := projection.Canonical(want)
	g, _ := projection.Canonical(got)
	t.Errorf("%s: the states differ\nwant %s\ngot  %s", what, w, g)
}

// requireIs fails the test unless err matches want.
func requireIs(t testing.TB, err, want error) {
	t.Helper()
	if err == nil || !errors.Is(err, want) {
		t.Fatalf("error %v does not match %v", err, want)
	}
}

// pollDelay returns the pause before the next poll of a condition: 1ms at first,
// doubling to at most 10ms. A poll that spins without a pause would burn a core for
// every test that waits, and the pause is the interval of a poll, not an
// assumption about timing: the wait ends when the condition holds, and the
// deadline of the test context bounds it.
func pollDelay(previous time.Duration) time.Duration {
	if previous <= 0 {
		return time.Millisecond
	}
	return min(2*previous, 10*time.Millisecond)
}

// waitFor polls cond, with a pause that grows from 1ms to 10ms between the polls
// (pollDelay), until it holds or the test context ends. cond must take part in
// the synchronization that it waits for, for example by asking the control loop.
func waitFor(t testing.TB, what string, cond func() bool) {
	t.Helper()
	ctx := testCtx(t)
	var delay time.Duration
	for !cond() {
		if ctx.Err() != nil {
			t.Fatalf("timed out waiting for %s", what)
		}
		delay = pollDelay(delay)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
		}
	}
}

// waitForAttempt waits until the Attempt of the Run is in the state.
func waitForAttempt(t testing.TB, run *Run, id domain.AttemptID, state domain.AttemptState) {
	t.Helper()
	ctx := testCtx(t)
	waitFor(t, "attempt "+string(id)+" to be "+string(state), func() bool {
		s, err := run.State(ctx)
		if err != nil {
			t.Fatalf("State: %v", err)
		}
		a, ok := s.Attempt(id)
		return ok && a.State == state
	})
}

// attemptsOfRole returns the IDs of the Attempts with the role, in order.
func attemptsOfRole(s projection.State, role domain.Role) []domain.AttemptID {
	var ids []domain.AttemptID
	for _, a := range s.Attempts {
		if a.Role == role {
			ids = append(ids, a.ID)
		}
	}
	return ids
}

// eventTypes returns the types of the events of a Run directory.
func eventTypes(t testing.TB, runDir string) []domain.EventType {
	t.Helper()
	var types []domain.EventType
	for _, ev := range readEvents(t, runDir) {
		types = append(types, ev.Type)
	}
	return types
}

// copyDir copies a directory tree of regular files and directories.
func copyDir(t testing.TB, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}
