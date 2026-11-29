package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/verification"
)

// The fixes of the review round for the workflow driver: the setup evidence of a Phase
// worktree is referred to by an event (E-F6), the preparation and the dispatch are bounded
// by what one event can refer to (E-F7), a Phase that waits in Recovering holds the one slot
// of a Run with a maxConcurrency of 1 (E-N1), the Planner's result is used only after a
// binding check (E-N4), and a failed driver answers Execute only when nothing runs (E-N6).

// lastPayload returns the payload of the last event of the type T in the journal.
func lastPayload[T domain.Payload](t testing.TB, runDir string) T {
	t.Helper()
	events := readEvents(t, runDir)
	for i := len(events) - 1; i >= 0; i-- {
		if p, ok := events[i].Payload.(T); ok {
			return p
		}
	}
	var zero T
	t.Fatalf("the journal holds no %T", zero)
	return zero
}

// evidenceRefs returns the references of the evidence records that are at the paths, in
// the order of the paths, and fails the test for a path that no reference names.
func evidenceRefs(t testing.TB, refs []domain.ArtifactRef, paths ...string) []domain.ArtifactRef {
	t.Helper()
	var found []domain.ArtifactRef
	for _, path := range paths {
		i := slices.IndexFunc(refs, func(r domain.ArtifactRef) bool { return r.Path == path })
		if i < 0 {
			t.Fatalf("no reference names %s in %+v", path, refs)
		}
		found = append(found, refs[i])
	}
	return found
}

// passedSetupRun is a setup command that passed, as the dispatch job reports it, with the
// logs in dir.
func passedSetupRun(name, dir string) commandRun {
	return commandRun{
		name: name, argv: []string{"sh", "-c", "exit 0"}, dir: dir, timeout: time.Minute,
		result: verification.Result{Outcome: verification.OutcomeExited, StartedAt: pipelineStart, EndedAt: pipelineStart.Add(time.Second)},
	}
}

// executingLoop returns a loop that is not running over a Run in Executing whose Phases are
// Ready, with no repository: the state that a dispatch starts from. The policy of the loop
// is the one of the pipeline after mods.
func executingLoop(t *testing.T, mods []func(*config.Config), phases ...domain.PhaseID) (*pipeline, *loop) {
	t.Helper()
	p := newPipeline(t, nil)
	p.cfg = pipelineConfig(t, mods...)
	p.withoutPlanRuntime()
	run := p.env.create()
	driveToExecuting(t, run, phases...)
	for _, id := range phases {
		readyPhase(t, run, id)
	}
	l := p.loopOf(run)
	l.policy = p.cfg
	return p, l
}

// ---------------------------------------------------------------------------
// E-F6: the setup evidence of a Phase worktree
// ---------------------------------------------------------------------------

// The evidence of the setup of a Phase worktree is finalized with AttemptScheduled, which
// refers to it: it is in the artifacts of the state, Open verifies it (a changed file stops
// the resume) and Inspect lists it. The Planner, which starts in the integration worktree that
// RunPrepared covers, has none.
func TestDispatchSetupEvidenceIsReferredToByAttemptScheduled(t *testing.T) {
	p := driven(t, completing(t), withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{
		"install": shell("echo installed"),
	}))
	run := p.create(planBytes(t, independentPlan(phase1)))
	id, runDir := run.ID(), p.runDir(run.ID())

	s := execute(t, run)

	if s.Run.State != domain.RunStateCompleted {
		t.Fatalf("the Run is %s with %+v, want Completed", s.Run.State, s.Run.Suspensions)
	}
	dir := domain.SetupDir(domain.PhaseWorktree(1, phase1), 1, "install")
	path := domain.CheckEvidencePath(dir)
	var implementer, planner domain.AttemptScheduled
	for _, ev := range readEvents(t, runDir) {
		if sc, ok := ev.Payload.(domain.AttemptScheduled); ok {
			if sc.Role == domain.RoleImplementer {
				implementer = sc
			} else {
				planner = sc
			}
		}
	}
	want := evidenceRefs(t, s.Artifacts, path)
	if !slices.Equal(implementer.Evidence, want) {
		t.Errorf("AttemptScheduled of the Implementer refers to the evidence %+v, want %+v", implementer.Evidence, want)
	}
	if len(planner.Evidence) != 0 {
		t.Errorf("AttemptScheduled of the Planner refers to the evidence %+v, want none", planner.Evidence)
	}
	if ev := readEvidence(t, runDir, dir); ev.Kind != artifact.CheckKindSetup || !ev.Passed() || ev.Target.PhaseID != phase1 {
		t.Errorf("the evidence is %+v, want the passed setup of phase-01", ev)
	}

	// Inspect lists it with the evidence of the other runs of commands.
	in, err := p.eng.Inspect(testCtx(t), id)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(in.Evidence, func(e EvidenceSummary) bool { return e.Path == path }); i < 0 || in.Evidence[i].Err != "" {
		t.Errorf("Inspect lists %+v, want the setup evidence %s without an error", in.Evidence, path)
	}

	// Open verifies it: one changed byte stops the resume.
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(runDir, filepath.FromSlash(path))
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	data[0] ^= 0x01
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.eng.Open(testCtx(t), id, OpenParams{}); !errors.Is(err, storage.ErrArtifactMismatch) {
		t.Errorf("Open of a Run whose setup evidence changed returned %v, want %v", err, storage.ErrArtifactMismatch)
	}
}

// A launch that is refused after the setup passed leaves the setup evidence to the next
// suspension: here the engine that opens the Run has another runtime than the one that the Run
// recorded, the Run is blocked with missing_environment, and RunSuspended refers to the
// evidence, which is then registered.
func TestDispatchSetupEvidenceOfARefusedLaunchIsReferredToBySuspension(t *testing.T) {
	p := driven(t, completing(t), withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{
		"install": shell("echo installed"),
	}))
	p.hold = domain.RunStateExecuting
	run := p.create(planBytes(t, independentPlan(phase1)))
	id, runDir := run.ID(), p.runDir(run.ID())
	if s := execute(t, run); s.Run.State != domain.RunStateExecuting {
		t.Fatalf("the Run is %s, want Executing", s.Run.State)
	}
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}

	d := fakeDescription()
	d.Name = "other"
	p.hold = ""
	reopened, _ := p.open(p.engine(func(o *Options) { o.Runtime = fakeRuntimeFor(d, nil) }), id, OpenParams{})
	s := execute(t, reopened)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateExecuting ||
		!strings.Contains(sus.Detail, "cannot be launched") {
		t.Fatalf("the Run is %s with %+v, want Blocked, missing_environment, resume Executing, for a launch that cannot happen", s.Run.State, sus)
	}
	if len(attemptsOfRole(s, domain.RoleImplementer)) != 0 {
		t.Errorf("an Implementer Attempt was scheduled")
	}
	dir := domain.SetupDir(domain.PhaseWorktree(1, phase1), 1, "install")
	path := domain.CheckEvidencePath(dir)
	evidence := lastPayload[domain.RunSuspended](t, runDir).Evidence
	if want := evidenceRefs(t, s.Artifacts, path); !slices.Equal(evidence, want) {
		t.Errorf("RunSuspended refers to the evidence %+v, want only the setup record %+v", evidence, want)
	}
	if ev := readEvidence(t, runDir, dir); !ev.Passed() || ev.Target.PhaseID != phase1 {
		t.Errorf("the evidence is %+v, want the passed setup of phase-01", ev)
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// The Run time limit refuses a launch whose setup passed, after the setup ended: the
// suspension for the limit (checkRunTime, which commits it inside the launch) refers to the
// evidence of the setup. The setup of phase-02 blocks until the test releases it, and the
// Implementer of phase-01, which holds a slot of the Run's time, is cut at the limit meanwhile.
func TestDispatchSetupEvidenceOfALaunchThatTheRunTimeLimitRefusesIsReferredToBySuspension(t *testing.T) {
	// Shorter than the timeout of a command (an hour), so that the setup that waits is not cut.
	const runLimit = 30 * time.Minute
	scratch := t.TempDir()
	up, release := filepath.Join(scratch, "up"), filepath.Join(scratch, "release")
	for _, fifo := range []string{up, release} {
		if err := syscall.Mkfifo(fifo, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	started := make(chan fake.Call, 2)
	gate := make(chan struct{})
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Gate: gate, Started: started, Output: validOutput(t)}
	})
	install := shell(fmt.Sprintf(`case "$PWD" in */rev-0001/phase-02/*) echo up > '%s'; read line < '%s';; esac`, up, release))
	p := driven(t, rt, withConcurrency(2), withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{"install": install}),
		func(c *config.Config) { c.Execution.Timeout = runLimit.String() })
	run := p.create(planBytes(t, independentPlan(phase1, phase2)))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)

	receiveCall(t, started, "the Implementer of phase-01")
	// The setup of phase-02 runs: it tells the test through the pipe and waits for the release.
	running := make(chan error, 1)
	go func() {
		f, err := os.Open(up)
		if err == nil {
			buf := make([]byte, 8)
			_, err = f.Read(buf)
			_ = f.Close()
		}
		running <- err
	}()
	select {
	case err := <-running:
		if err != nil {
			t.Fatal(err)
		}
	case <-testCtx(t).Done():
		t.Fatal("the setup of phase-02 did not start")
	}
	// The Run time limit cuts the Implementer of phase-01, and then the setup ends.
	if err := p.fc.WaitForDuration(testCtx(t), runLimit); err != nil {
		t.Fatal(err)
	}
	p.fc.Advance(runLimit)
	released := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(release, os.O_WRONLY, 0)
		if err == nil {
			_, err = f.WriteString("go\n")
			_ = f.Close()
		}
		released <- err
	}()
	s := awaitSettled(t, done)
	select {
	case err := <-released:
		if err != nil {
			t.Fatal(err)
		}
	case <-testCtx(t).Done():
		t.Fatal("the setup of phase-02 was not released")
	}

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonLimitReached {
		t.Fatalf("the Run is %s with %+v, want Blocked with limit_reached", s.Run.State, s.Run.Suspensions)
	}
	if got := phaseOf(t, s, phase2).State; got != domain.PhaseStateReady {
		t.Errorf("phase-02 is %s, want Ready: its launch was refused", got)
	}
	for _, a := range attemptsOfRole(s, domain.RoleImplementer) {
		if got, _ := s.Attempt(a); got.PhaseID == phase2 {
			t.Errorf("an Attempt was scheduled for phase-02: %+v", got)
		}
	}
	dir := domain.SetupDir(domain.PhaseWorktree(1, phase2), 1, "install")
	if ev := readEvidence(t, runDir, dir); !ev.Passed() || ev.Target.PhaseID != phase2 {
		t.Fatalf("the evidence is %+v, want the passed setup of phase-02", ev)
	}
	evidence := lastPayload[domain.RunSuspended](t, runDir).Evidence
	if want := evidenceRefs(t, s.Artifacts, domain.CheckEvidencePath(dir)); !slices.Equal(evidence, want) {
		t.Errorf("RunSuspended refers to the evidence %+v, want the setup of phase-02 %+v", evidence, want)
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// A dispatch whose launch does not happen keeps the evidence of its setup in memory: the Run
// changed meanwhile (the head moved), the driver stopped, or an earlier setup stopped the
// dispatch. The evidence is not written. The next RunSuspended that the driver commits refers to
// it, and then it is registered, written and no longer kept.
func TestDispatchKeepsTheEvidenceOfASetupThatIsNotUsed(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(l *loop, prep *dispatching)
	}{
		{"the integration head moved", func(l *loop, prep *dispatching) { prep.base = commitFrom("another head") }},
		{"the driver stopped", func(l *loop, _ *dispatching) { l.driveErr = errors.New("the driver stopped") }},
		{"dispatch stopped by an earlier setup", func(l *loop, _ *dispatching) {
			l.sched.environment = &environmentStop{detail: "an earlier setup failed"}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, l := executingLoop(t, nil, phase1)
			dir := domain.SetupDir(domain.PhaseWorktree(1, phase1), 1, "install")
			path := domain.CheckEvidencePath(dir)
			prep := &dispatching{revision: 1, phase: phase1, worktree: t.TempDir(), base: l.state.Run.IntegrationHead}
			c.setup(l, prep)
			attempts, environment := len(l.state.Attempts), l.sched.environment

			l.finishDispatch(prep, dispatchOutcome{setup: []commandRun{passedSetupRun("install", dir)}})

			if len(l.state.Attempts) != attempts || l.state.Run.State != domain.RunStateExecuting {
				t.Fatalf("an Attempt was launched or the Run moved: %d Attempts, the Run is %s", len(l.state.Attempts), l.state.Run.State)
			}
			// The loop has no runtime, so a launch that was tried would end in a missing environment.
			if l.sched.environment != environment {
				t.Errorf("a launch was tried: the dispatch is stopped with %+v", l.sched.environment)
			}
			if len(l.sched.kept) != 1 || l.sched.kept[0].Path != path {
				t.Fatalf("the kept evidence is %+v, want only %s", l.sched.kept, path)
			}
			file := filepath.Join(l.store.Dir(), filepath.FromSlash(path))
			if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the evidence was written before an event referred to it: %v", err)
			}

			// The driver is back, and the next suspension refers to the evidence.
			want := refOfFile(l.sched.kept[0])
			l.driveErr, l.sched.environment = nil, nil
			if !l.suspendRun(domain.SuspendReasonNoProgress, "nothing can progress") {
				t.Fatal("the suspension was not committed")
			}
			sus := lastSuspension(t, l)
			if !slices.Equal(sus.Evidence, []domain.ArtifactRef{want}) {
				t.Errorf("RunSuspended refers to %+v, want %+v", sus.Evidence, want)
			}
			if len(l.sched.kept) != 0 {
				t.Errorf("the evidence is still kept after the suspension referred to it: %+v", l.sched.kept)
			}
			if _, err := l.store.ReadArtifact(sus.Evidence[0]); err != nil {
				t.Errorf("the evidence cannot be read through the store: %v", err)
			}
		})
	}
}

// lastSuspension returns the payload of the last event of the loop's journal, which must be
// RunSuspended.
func lastSuspension(t *testing.T, l *loop) domain.RunSuspended {
	t.Helper()
	return lastPayload[domain.RunSuspended](t, l.store.Dir())
}

// The kept evidence never makes a suspension fail: at most the newest 256 records are kept, a
// suspension refers to as many, oldest first, as the event holds (its size included), and the
// rest stays kept.
func TestDispatchAttachesOnlyTheKeptEvidenceThatTheSuspensionHolds(t *testing.T) {
	l := bareLoop(t)
	long := strings.Repeat("p", 64)
	name := fmt.Sprintf("s%063d", 7)
	var files []newFile
	for run := 1; run <= 300; run++ {
		files = append(files, newFile{
			Path: domain.CheckEvidencePath(domain.SetupDir(domain.PhaseWorktree(1, domain.PhaseID(long)), run, name)),
			Data: []byte(fmt.Sprintf("record %d", run)),
		})
	}
	l.keepEvidence(files)
	l.keepEvidence(files[299:]) // a record that is kept already is not kept twice
	if len(l.sched.kept) != maxEventEvidence || l.sched.kept[0].Path != files[300-maxEventEvidence].Path || l.sched.kept[maxEventEvidence-1].Path != files[299].Path {
		t.Fatalf("%d records are kept, from %s, want the newest %d", len(l.sched.kept), l.sched.kept[0].Path, maxEventEvidence)
	}

	own := domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonNoProgress, ResumeState: domain.RunStateExecuting, Detail: strings.Repeat("x", domain.MaxTextBytes)}
	got, attached := l.attachKept(own, nil)

	n := len(got.Evidence)
	if n == 0 || n >= maxEventEvidence || len(attached) != n {
		t.Fatalf("%d references and %d files are attached, want some but not all of the %d kept records", n, len(attached), maxEventEvidence)
	}
	if err := l.encodes(got); err != nil {
		t.Errorf("the suspension with the kept evidence does not encode: %v", err)
	}
	for i, ref := range got.Evidence {
		if ref != refOfFile(l.sched.kept[i]) || attached[i].Path != l.sched.kept[i].Path {
			t.Fatalf("reference %d is %+v, want the %dth kept record, oldest first", i, ref, i)
		}
	}
	more := got
	more.Evidence = append(slices.Clone(got.Evidence), refOfFile(l.sched.kept[n]))
	if err := l.encodes(more); !errors.Is(err, domain.ErrEventTooLarge) {
		t.Errorf("one more record encodes with %v, want %v: fewer records were attached than fit", err, domain.ErrEventTooLarge)
	}

	// A suspension that has evidence of its own gets what is left of the 256.
	own.Evidence = make([]domain.ArtifactRef, 250)
	for i := range own.Evidence {
		own.Evidence[i] = domain.ArtifactRef{Path: fmt.Sprintf("verification/baseline/0001/c%03d/evidence.json", i), Size: 1, SHA256: strings.Repeat("a", 64)}
	}
	got, _ = l.attachKept(own, nil)
	if len(got.Evidence) > maxEventEvidence {
		t.Errorf("the suspension refers to %d records, want at most %d", len(got.Evidence), maxEventEvidence)
	}
}

// ---------------------------------------------------------------------------
// E-F7: the bound of the preparation and the dispatch
// ---------------------------------------------------------------------------

// A policy whose workspace.setup and verification.requiredChecks name more commands than an
// event can refer to (256) blocks the Run before anything is created: RunSuspended to Blocked
// with missing_environment, resume Created. The preparation is not tried again in a new round
// (the reviewer's repro: two Executes made two rounds and no suspension), and a resume without
// a change blocks the Run again with the same detail.
func TestPrepareWithMoreThan256CommandsBlocksTheRunOnce(t *testing.T) {
	cmds := map[string]config.Command{}
	var checks []string
	for i := range 257 {
		name := fmt.Sprintf("c%03d", i)
		cmds[name] = config.Command{Argv: []string{"true"}}
		checks = append(checks, name)
	}
	p := driven(t, completing(t), withCommands(nil, checks, cmds))
	run := p.create(planBytes(t, independentPlan(phase1)))
	runDir := p.runDir(run.ID())

	s := execute(t, run)

	sus := suspension(t, s)
	if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateCreated ||
		countEvents(t, runDir, domain.EventRunSuspended) != 1 {
		t.Fatalf("the Run is %s with %+v, want Blocked once, with missing_environment and resume Created", s.Run.State, s.Run.Suspensions)
	}
	for _, text := range []string{"257 commands", "256", "workspace.setup", "verification.requiredChecks"} {
		if !strings.Contains(sus.Detail, text) {
			t.Errorf("the detail %q does not mention %q", sus.Detail, text)
		}
	}
	if len(lastPayload[domain.RunSuspended](t, runDir).Evidence) != 0 {
		t.Errorf("the suspension refers to evidence, but nothing ran")
	}

	// Resumed without a change, the Run is blocked again at once, in no new round.
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateCreated})
	s = execute(t, run)
	if s.Run.State != domain.RunStateBlocked || suspension(t, s).Detail != sus.Detail || countEvents(t, runDir, domain.EventRunSuspended) != 2 {
		t.Errorf("the resumed Run is %s with %+v after %d suspensions, want Blocked again for the same cause",
			s.Run.State, s.Run.Suspensions, countEvents(t, runDir, domain.EventRunSuspended))
	}
	if rounds := p.worktreeRounds(run, domain.IntegrationWorktree); len(rounds) != 0 {
		t.Errorf("the integration worktrees %v exist, want none: nothing is created for a policy that cannot be recorded", rounds)
	}
	if _, err := os.Stat(filepath.Join(runDir, domain.VerificationDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a log or an evidence record was created (%v), want none", err)
	}
	requireNoBellonaRef(t, p.repo)
	for _, typ := range eventTypes(t, runDir) {
		if typ == domain.EventRunPrepared || typ == domain.EventAttemptScheduled {
			t.Errorf("the journal holds %s", typ)
		}
	}
}

// checkEvidenceFits bounds the count of the commands and the size of the events that carry
// their evidence: 256 short commands fit, 257 do not, and 256 commands with the longest names of
// a Phase of the longest ID do not fit in AttemptScheduled.
func TestPrepareEvidenceFitsBoundsTheCountAndTheSizeOfTheEvents(t *testing.T) {
	l := bareLoop(t)
	short := func(n int) []string {
		dirs := make([]string, n)
		for i := range dirs {
			dirs[i] = domain.BaselineCheckDir(maxCheckRun, fmt.Sprintf("c%03d", i))
		}
		return dirs
	}
	long := func(n int) []string {
		dirs := make([]string, n)
		for i := range dirs {
			dirs[i] = domain.SetupDir(domain.PhaseWorktree(1, domain.PhaseID(strings.Repeat("p", 64))), maxCheckRun, fmt.Sprintf("s%063d", i))
		}
		return dirs
	}
	suspended := func(refs []domain.ArtifactRef) domain.Payload {
		return domain.RunSuspended{
			To: domain.RunStateBlocked, Reason: domain.SuspendReasonBaselineFailed, ResumeState: domain.RunStateCreated,
			Detail: strings.Repeat("x", domain.MaxTextBytes), Evidence: refs,
		}
	}
	scheduled := func(refs []domain.ArtifactRef) domain.Payload {
		const id = domain.AttemptID("attempt-ffffffffffffffff")
		return domain.AttemptScheduled{
			AttemptID: id, Role: domain.RoleImplementer, Revision: 1, PhaseID: domain.PhaseID(strings.Repeat("p", 64)),
			SessionID: "ffffffff-ffff-4fff-8fff-ffffffffffff", BaseCommit: commitFrom("base"),
			Binding: worstRef(domain.AttemptBindingPath(id)), Input: worstRef(domain.AttemptInputPath(id)), Evidence: refs,
		}
	}
	for _, c := range []struct {
		name   string
		dirs   []string
		probes []func([]domain.ArtifactRef) domain.Payload
		want   string
		wantIs error
	}{
		{"no command", nil, []func([]domain.ArtifactRef) domain.Payload{suspended}, "", nil},
		{"256 short commands", short(256), []func([]domain.ArtifactRef) domain.Payload{suspended}, "", nil},
		{"257 short commands", short(257), []func([]domain.ArtifactRef) domain.Payload{suspended}, "257 commands", nil},
		{"256 commands of a long Phase in a suspension", long(256), []func([]domain.ArtifactRef) domain.Payload{suspended}, "do not fit", domain.ErrEventTooLarge},
		{"256 commands of a long Phase in AttemptScheduled", long(256), []func([]domain.ArtifactRef) domain.Payload{scheduled}, "do not fit", domain.ErrEventTooLarge},
		{"200 commands of a long Phase in AttemptScheduled", long(200), []func([]domain.ArtifactRef) domain.Payload{scheduled}, "", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := l.checkEvidenceFits(c.dirs, c.probes...)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("checkEvidenceFits refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("checkEvidenceFits = %v, want an error that mentions %q", err, c.want)
			case c.wantIs != nil && !errors.Is(err, c.wantIs):
				t.Errorf("checkEvidenceFits = %v, want it to match %v", err, c.wantIs)
			}
		})
	}
}

// The probe of checkEvidenceFits and attachKept is as long as a committed record can be: the
// time of an event is written with the nanoseconds that it has, so a record that fits only
// when the time has none must not pass the probe. A suspension that is 5 bytes under the limit
// with a time of whole seconds is 5 bytes over it with nanoseconds, and the probe refuses it.
func TestPrepareEvidenceProbeUsesTheLongestTime(t *testing.T) {
	l := bareLoop(t)
	at := func(p domain.Payload, when time.Time) ([]byte, error) {
		return domain.EncodeEvent(domain.Event{
			SchemaVersion: domain.EventSchemaVersion, Seq: math.MaxInt64, Type: p.EventType(), RunID: l.id, Time: when, Payload: p,
		})
	}
	suspended := func(refs int, detail int) domain.RunSuspended {
		list := make([]domain.ArtifactRef, refs)
		for i := range list {
			list[i] = worstRef(domain.CheckEvidencePath(domain.SetupDir(domain.PhaseWorktree(1, domain.PhaseID(strings.Repeat("p", 64))),
				maxCheckRun, fmt.Sprintf("s%063d", i))))
		}
		return domain.RunSuspended{
			To: domain.RunStateBlocked, Reason: domain.SuspendReasonNoProgress, ResumeState: domain.RunStateExecuting,
			Detail: strings.Repeat("x", detail), Evidence: list,
		}
	}
	whole, nanos := pipelineStart, pipelineStart.Add(123456789*time.Nanosecond)
	var p domain.RunSuspended
	for refs := 1; refs <= maxEventEvidence; refs++ {
		rec, err := at(suspended(refs, 1), whole)
		if err != nil {
			t.Fatalf("%d references do not fit with a detail of one byte: %v", refs, err)
		}
		// Each further byte of the detail is one byte of the record.
		if detail := 1 + domain.MaxEventSize - 5 - len(rec); detail >= 1 && detail <= domain.MaxTextBytes {
			p = suspended(refs, detail)
			break
		}
	}
	if len(p.Evidence) == 0 {
		t.Fatal("no suspension was found that is 5 bytes under the limit")
	}
	if rec, err := at(p, whole); err != nil || len(rec) != domain.MaxEventSize-5 {
		t.Fatalf("the suspension has %d bytes with a time of whole seconds (%v), want %d", len(rec), err, domain.MaxEventSize-5)
	}
	if _, err := at(p, nanos); !errors.Is(err, domain.ErrEventTooLarge) {
		t.Fatalf("the suspension with nanoseconds is %v, want %v", err, domain.ErrEventTooLarge)
	}
	if err := l.encodes(p); !errors.Is(err, domain.ErrEventTooLarge) {
		t.Errorf("the probe accepts a suspension that is too long once its time has nanoseconds: %v", err)
	}
}

// A dispatch whose setup evidence one event could not hold is stopped before the worktree, the
// logs or the job exist, with missing_environment, like the preparation: more than 256 setup
// commands, and fewer commands whose records with the longest Phase ID and command names do not
// fit in AttemptScheduled (a policy with 257 commands is refused by the preparation, so the
// count is reached here only by a policy that the loop was handed).
func TestDispatchWithSetupEvidenceThatNoEventHoldsStopsTheDispatch(t *testing.T) {
	long := domain.PhaseID(strings.Repeat("p", 64))
	setup := func(n int) func(*config.Config) {
		cmds := map[string]config.Command{}
		var names []string
		for i := range n {
			name := fmt.Sprintf("s%063d", i)
			cmds[name] = config.Command{Argv: []string{"true"}}
			names = append(names, name)
		}
		return withCommands(names, nil, cmds)
	}
	for _, c := range []struct {
		name   string
		phase  domain.PhaseID
		setup  int
		detail string
	}{
		{"257 setup commands", phase1, 257, "257 commands"},
		{"256 setup commands of a Phase with the longest ID", long, 256, "do not fit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, l := executingLoop(t, nil, c.phase)
			setup(c.setup)(&l.policy)
			rev, _ := l.state.CurrentRevision()
			ph, _ := l.state.Phase(1, c.phase)
			tl, err := l.policy.TimeLimits()
			if err != nil {
				t.Fatal(err)
			}

			if l.startDispatch(rev, ph, tl) {
				t.Error("startDispatch reports progress, want none: it committed nothing")
			}

			stop := l.sched.environment
			if stop == nil || !strings.Contains(stop.detail, c.detail) || !strings.Contains(stop.detail, string(c.phase)) {
				t.Fatalf("the dispatch is stopped with %+v, want a missing environment that mentions %q and the Phase", stop, c.detail)
			}
			if l.job != nil || l.sched.prep != nil {
				t.Error("a job was started")
			}
			if _, err := os.Stat(filepath.Join(l.store.Dir(), domain.VerificationDir)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a log was created (%v), want none", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// E-N1: a Phase that waits holds the slot of Phases
// ---------------------------------------------------------------------------

// With a maxConcurrency of 1 the next Phase is dispatched only after the current one is
// Accepted, Failed or Superseded (SPEC §10): a Phase that waits in Recovering after its
// Implementer failed keeps phase-02 from being dispatched, and the Run is blocked with
// no_progress without another agent. With a maxConcurrency of 2 the independent Phase runs.
func TestScheduleAPhaseThatWaitsInRecoveryKeepsTheNextPhaseWaitingAtMaxConcurrencyOne(t *testing.T) {
	for _, c := range []struct {
		limit  int
		starts int
		second domain.PhaseState
	}{
		{1, 1, domain.PhaseStateReady},
		{2, 2, domain.PhaseStateAccepted},
	} {
		t.Run(fmt.Sprintf("maxConcurrency %d", c.limit), func(t *testing.T) {
			output := validOutput(t)
			rt := fakeRuntime(func(call fake.Call) fake.Behavior {
				if phaseOfCall(call) == phase1 {
					return fake.Behavior{Outcome: domain.OutcomeFailed, Detail: "the build broke"}
				}
				return fake.Behavior{Output: output}
			})
			p := driven(t, rt, withConcurrency(c.limit))
			run := p.create(planBytes(t, independentPlan(phase1, phase2)))

			s := execute(t, run)

			if got := phaseOf(t, s, phase1).State; got != domain.PhaseStateRecovering {
				t.Errorf("phase-01 is %s, want Recovering", got)
			}
			if got := phaseOf(t, s, phase2).State; got != c.second || rt.Starts() != c.starts {
				t.Errorf("phase-02 is %s after %d executions, want %s after %d", got, rt.Starts(), c.second, c.starts)
			}
			sus := suspension(t, s)
			if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNoProgress {
				t.Fatalf("the Run is %s with %+v, want Blocked with no_progress", s.Run.State, sus)
			}
			wantHeld := c.limit == 1
			if held := strings.Contains(sus.Detail, "phase-02 Ready (not dispatched: with a maxConcurrency of 1"); held != wantHeld {
				t.Errorf("the detail %q says that phase-02 is held back: %v, want %v", sus.Detail, held, wantHeld)
			}
			if !strings.Contains(sus.Detail, "phase-01 Recovering (attempt_failed)") {
				t.Errorf("the detail %q does not name the Phase that waits", sus.Detail)
			}
		})
	}
}

// A Phase holds the slot in every state that is not Pending, Ready or over: the states in which
// it is worked on and those in which it waits for a decision that M3 makes. inFlight, which
// keeps the driver idle, does not include the waiting states: a Phase there is stuck.
func TestScheduleInFlightAndTheSlotOfPhases(t *testing.T) {
	for _, c := range []struct {
		state            domain.PhaseState
		holdsTheSlot, in bool
	}{
		{domain.PhaseStatePending, false, false},
		{domain.PhaseStateReady, false, false},
		{domain.PhaseStateRunning, true, true},
		{domain.PhaseStateVerifying, true, true},
		{domain.PhaseStateEvaluating, true, true},
		{domain.PhaseStateIntegrationPending, true, true},
		{domain.PhaseStateIntegrating, true, true},
		{domain.PhaseStateRecovering, true, false},
		{domain.PhaseStateRecoveryRequired, true, false},
		{domain.PhaseStateWaitingForUser, true, false},
		{domain.PhaseStateAccepted, false, false},
		{domain.PhaseStateFailed, false, false},
		{domain.PhaseStateSuperseded, false, false},
	} {
		if got := holdsThePhaseSlot(c.state); got != c.holdsTheSlot {
			t.Errorf("holdsThePhaseSlot(%s) = %v, want %v", c.state, got, c.holdsTheSlot)
		}
		if got := inFlight(c.state); got != c.in {
			t.Errorf("inFlight(%s) = %v, want %v", c.state, got, c.in)
		}
	}
}

// ---------------------------------------------------------------------------
// E-N4: the binding of the Planner's result
// ---------------------------------------------------------------------------

// checkPlannerBinding names every disagreement between the binding and the Planner Attempt.
func TestPlannerBindingChecks(t *testing.T) {
	const workspace = "/work/integration/0001"
	base := commitFrom("base")
	attempt := projection.Attempt{ID: "attempt-aaaaaaaaaaaaaaaa", Role: domain.RolePlanner, BaseCommit: base}
	binding := artifact.AttemptBinding{
		SchemaVersion: artifact.AttemptBindingSchemaVersion, AttemptID: attempt.ID, Role: domain.RolePlanner,
		Workspace: workspace, BaseCommit: base,
	}
	for _, c := range []struct {
		name   string
		mod    func(*artifact.AttemptBinding, *projection.Attempt, *domain.AttemptID, *string)
		wanted []string
	}{
		{"a binding that matches", func(*artifact.AttemptBinding, *projection.Attempt, *domain.AttemptID, *string) {}, nil},
		{"another Attempt", func(b *artifact.AttemptBinding, _ *projection.Attempt, _ *domain.AttemptID, _ *string) {
			b.AttemptID = "attempt-bbbbbbbbbbbbbbbb"
		}, []string{"names the Attempt attempt-bbbbbbbbbbbbbbbb"}},
		{"the role of an Implementer", func(b *artifact.AttemptBinding, _ *projection.Attempt, _ *domain.AttemptID, _ *string) {
			b.Role = domain.RoleImplementer
		}, []string{"not a Planner Attempt"}},
		{"an Attempt of another role", func(_ *artifact.AttemptBinding, a *projection.Attempt, _ *domain.AttemptID, _ *string) {
			a.Role = domain.RoleEvaluator
		}, []string{"is a evaluator Attempt, not a Planner Attempt"}},
		{"a Phase", func(b *artifact.AttemptBinding, _ *projection.Attempt, _ *domain.AttemptID, _ *string) {
			b.PhaseID = "phase-01"
		}, []string{"belongs to no phase"}},
		{"a plan revision", func(b *artifact.AttemptBinding, _ *projection.Attempt, _ *domain.AttemptID, _ *string) {
			b.PlanRevision = 1
		}, []string{"belongs to no plan revision"}},
		{"an Attempt that is not the latest", func(_ *artifact.AttemptBinding, _ *projection.Attempt, latest *domain.AttemptID, _ *string) {
			*latest = "attempt-cccccccccccccccc"
		}, []string{"not the latest Planner Attempt"}},
		{"another workspace", func(b *artifact.AttemptBinding, _ *projection.Attempt, _ *domain.AttemptID, _ *string) {
			b.Workspace = "/work/elsewhere"
		}, []string{`names the workspace "/work/elsewhere", not "` + workspace + `"`}},
		{"another base commit", func(b *artifact.AttemptBinding, _ *projection.Attempt, _ *domain.AttemptID, _ *string) {
			b.BaseCommit = commitFrom("other")
		}, []string{"names the base commit " + string(commitFrom("other"))}},
		{"a base commit that the Attempt did not start from", func(_ *artifact.AttemptBinding, a *projection.Attempt, _ *domain.AttemptID, _ *string) {
			a.BaseCommit = commitFrom("other")
		}, []string{"the Attempt starts from " + string(commitFrom("other"))}},
		{"every disagreement at once", func(b *artifact.AttemptBinding, _ *projection.Attempt, latest *domain.AttemptID, _ *string) {
			b.AttemptID, b.PhaseID, b.Workspace = "attempt-bbbbbbbbbbbbbbbb", "phase-01", "/work/elsewhere"
			*latest = "attempt-cccccccccccccccc"
		}, []string{"names the Attempt", "belongs to no phase", "not the latest", "names the workspace"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, a, latest, ws := binding, attempt, attempt.ID, workspace
			c.mod(&b, &a, &latest, &ws)

			err := checkPlannerBinding(b, a, ws, base, latest)

			if len(c.wanted) == 0 {
				if err != nil {
					t.Errorf("checkPlannerBinding refused a binding that matches: %v", err)
				}
				return
			}
			if !errors.Is(err, errBindingMismatch) {
				t.Fatalf("checkPlannerBinding = %v, want an error that matches errBindingMismatch", err)
			}
			for _, text := range c.wanted {
				if !strings.Contains(err.Error(), text) {
					t.Errorf("the error does not mention %q: %v", text, err)
				}
			}
		})
	}
}

// startedPlanner takes a Run to Planning, launches the Planner by hand in workspace (the
// workspace "" stands for the integration worktree of the Run) and waits for its end. It
// returns the pipeline, the Run and the Attempt. The driver is still held at Planning:
// releaseDriver lets it judge the result.
func startedPlanner(t *testing.T, workspace string) (*pipeline, *Run, projection.Attempt) {
	t.Helper()
	p := planned(t, completing(t))
	p.hold = domain.RunStatePlanning
	run := p.create(planBytes(t, samplePlan()))
	if s := execute(t, run); s.Run.State != domain.RunStatePlanning {
		t.Fatalf("the Run is %s, want Planning", s.Run.State)
	}
	if workspace == "" {
		workspace = p.integrationWorktree(run)
	}
	id, err := run.startAttempt(testCtx(t), AttemptSpec{
		Role: domain.RolePlanner, Instructions: "plan", Workspace: workspace, BaseCommit: headOf(t, p.repo),
	})
	if err != nil {
		t.Fatalf("launching the Planner: %v", err)
	}
	a, err := run.AwaitAttempt(testCtx(t), id)
	if err != nil || a.State != domain.AttemptStateFinished {
		t.Fatalf("the Planner Attempt is %s (%v), want Finished", a.State, err)
	}
	return p, run, a
}

// releaseDriver moves the hold of the driver from Planning to Executing, where the planning
// ends: the driver takes the step that the finished Planner calls for.
func releaseDriver(t *testing.T, run *Run) {
	t.Helper()
	if err := run.holdDriverAt(testCtx(t), domain.RunStateExecuting); err != nil {
		t.Fatal(err)
	}
}

// The Planner's plan is used only after the binding check: a Planner Attempt that ran in another
// workspace than the integration worktree of the Run ends the Planner like an output that its
// contract refuses (Blocked, limit_reached, resume Planning, a detail that names the binding),
// and no plan is generated. Resumed without a change, the Run is blocked again with the same
// detail. A Planner that ran in the integration worktree is accepted as before.
func TestPlanningChecksTheBindingOfThePlannerResult(t *testing.T) {
	t.Run("a Planner that ran elsewhere", func(t *testing.T) {
		elsewhere := t.TempDir()
		p, run, planner := startedPlanner(t, elsewhere)
		runDir := p.runDir(run.ID())
		releaseDriver(t, run)

		s := execute(t, run)

		sus := suspension(t, s)
		if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonLimitReached || sus.ResumeState != domain.RunStatePlanning {
			t.Fatalf("the Run is %s with %+v, want Blocked, limit_reached, resume Planning", s.Run.State, sus)
		}
		for _, text := range []string{"M1b does not retry the Planner", string(planner.ID), "cannot be accepted", "the binding names the workspace", elsewhere} {
			if !strings.Contains(sus.Detail, text) {
				t.Errorf("the detail %q does not mention %q", sus.Detail, text)
			}
		}
		if got := eventTypes(t, runDir); slices.Contains(got, domain.EventPlanGenerated) {
			t.Errorf("a plan was generated: %v", got)
		}
		mustPropose(t, run, domain.RunResumed{To: domain.RunStatePlanning})
		if again := stateOf(t, run); again.Run.State != domain.RunStateBlocked || suspension(t, again).Detail != sus.Detail ||
			countEvents(t, runDir, domain.EventRunSuspended) != 2 {
			t.Errorf("the resumed Run is %s with %+v after %d suspensions, want Blocked again for the same cause",
				again.Run.State, again.Run.Suspensions, countEvents(t, runDir, domain.EventRunSuspended))
		}
	})

	t.Run("a Planner that ran in the integration worktree", func(t *testing.T) {
		p, run, _ := startedPlanner(t, "")
		releaseDriver(t, run)
		s := execute(t, run)
		requireAccepted(t, p.runDir(run.ID()), s, samplePlan(), canonicalPlan(t, planBytes(t, samplePlan())))
	})
}

// A binding that cannot be read from the store (a changed file) is a failure of the storage, not
// a verdict on the Planner: the handle fails, as it does for the files of an Implementer Attempt.
func TestPlanningPlannerBindingThatTheStoreCannotReadFailsTheHandle(t *testing.T) {
	p, run, planner := startedPlanner(t, "")
	file := filepath.Join(p.runDir(run.ID()), filepath.FromSlash(domain.AttemptBindingPath(planner.ID)))
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	data[0] ^= 0x01
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	releaseDriver(t, run)

	_, err = run.Execute(testCtx(t))

	if !errors.Is(err, ErrRunFailed) || !errors.Is(err, storage.ErrArtifactMismatch) {
		t.Fatalf("Execute returned %v, want ErrRunFailed for the changed binding", err)
	}
	if got := eventTypes(t, p.runDir(run.ID())); slices.Contains(got, domain.EventPlanGenerated) || slices.Contains(got, domain.EventRunSuspended) {
		t.Errorf("the journal holds %v: a storage failure is no verdict on the Planner", got)
	}
}

// ---------------------------------------------------------------------------
// E-N6: a failed driver
// ---------------------------------------------------------------------------

// After an error of the driver, advance takes no step and answers the Execute calls that wait
// only when no worker and no job is active: the Attempt that runs is not interrupted, its end is
// committed meanwhile, and the error reaches the caller once nothing runs. The first error is
// kept. With nothing running the answer is immediate.
func TestDriverErrorAnswersExecuteOnlyWhenNothingRuns(t *testing.T) {
	setup := func(t *testing.T) (*loop, domain.AttemptID, chan reply) {
		t.Helper()
		p := newPipeline(t, nil)
		p.cfg = pipelineConfig(t)
		p.withoutPlanRuntime()
		run := p.env.create()
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		id := domain.AttemptID("attempt-ffffffffffffff03")
		proposeScheduled(t, run, domain.AttemptScheduled{AttemptID: id, Role: domain.RoleImplementer, PhaseID: phase1, Revision: 1})
		mustPropose(t, run, domain.AttemptStarted{AttemptID: id})
		l := p.loopOf(run)
		l.policy = p.cfg
		l.workers = map[domain.AttemptID]*attemptWork{id: {cancel: make(chan struct{})}}
		l.active = 1
		l.driving = true
		waiter := make(chan reply, 1)
		l.executing = []chan reply{waiter}
		return l, id, waiter
	}
	errDriver := errors.New("the driver is broken")

	t.Run("a worker still runs", func(t *testing.T) {
		l, id, waiter := setup(t)
		before := len(readEvents(t, l.store.Dir()))
		l.driverFailed(errDriver)
		l.driverFailed(errors.New("a second error")) // the first is kept

		l.advance()

		select {
		case r := <-waiter:
			t.Fatalf("Execute was answered with %v while a worker runs", r.err)
		default:
		}
		if !errors.Is(l.driveErr, errDriver) || !l.driving || len(l.executing) != 1 {
			t.Fatalf("driveErr %v, driving %v, %d waiting: want the first error pending, the driver set and one caller waiting", l.driveErr, l.driving, len(l.executing))
		}
		if got := len(readEvents(t, l.store.Dir())); got != before {
			t.Errorf("the driver committed %d events after its error", got-before)
		}

		// The result of the worker is still committed, and the driver still takes no step: the
		// Phase of the Attempt is not settled.
		l.handleResult(workerResult{
			id: id, kind: resultDone, cancelCause: artifact.CancelCauseRequested,
			result: agent.Result{Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseCancelled},
		})
		l.advance()

		select {
		case r := <-waiter:
			if !errors.Is(r.err, errDriver) {
				t.Errorf("Execute was answered with %v, want the error of the driver", r.err)
			}
			if a, _ := r.state.Attempt(id); a.State != domain.AttemptStateCancelled {
				t.Errorf("the state that answers has the Attempt %s, want Cancelled: its end is committed before the answer", a.State)
			}
		default:
			t.Fatal("Execute was not answered after the last worker ended")
		}
		if l.driveErr != nil || l.driving || len(l.executing) != 0 {
			t.Errorf("driveErr %v, driving %v, %d waiting after the answer, want none", l.driveErr, l.driving, len(l.executing))
		}
		if got := eventTypes(t, l.store.Dir()); got[len(got)-1] != domain.EventAttemptCancelled {
			t.Errorf("the journal ends with %s, want AttemptCancelled: the driver took no step after its error", got[len(got)-1])
		}
	})

	t.Run("nothing runs", func(t *testing.T) {
		l, _, waiter := setup(t)
		l.workers, l.active = nil, 0
		l.driverFailed(errDriver)

		l.advance()

		select {
		case r := <-waiter:
			if !errors.Is(r.err, errDriver) {
				t.Errorf("Execute was answered with %v, want the error of the driver", r.err)
			}
		default:
			t.Fatal("Execute was not answered at once, although nothing runs")
		}
		if l.driveErr != nil || l.driving {
			t.Errorf("driveErr %v, driving %v after the answer, want the driver stopped", l.driveErr, l.driving)
		}
	})
}
