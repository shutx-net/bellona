package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// Tests of the re-review fixes N-2, N-5 and N-6 (phase 28): the end of a verification that
// stopped without a verdict, the bounds that PlanValidation checks, a verification whose time is
// used up before it begins, and the verdict that settleFinished remembers.

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// signalLog is a slog handler that closes a channel when a record has a message with the text.
// It lets a test wait for something that the control loop does without a change of the state that
// the test could ask for, with no pause and no poll.
type signalLog struct {
	text string
	once sync.Once
	seen chan struct{}
}

func newSignalLog(text string) *signalLog { return &signalLog{text: text, seen: make(chan struct{})} }

func (h *signalLog) Enabled(context.Context, slog.Level) bool { return true }

func (h *signalLog) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, h.text) {
		h.once.Do(func() { close(h.seen) })
	}
	return nil
}

func (h *signalLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *signalLog) WithGroup(string) slog.Handler      { return h }

// await waits until a record with the text was logged.
func (h *signalLog) await(t testing.TB) {
	t.Helper()
	select {
	case <-h.seen:
	case <-testCtx(t).Done():
		t.Fatalf("timed out waiting for the log record %q", h.text)
	}
}

// implementedPhase takes phase-01 of a Run that is held in Executing to the point where its
// Implementer Attempt has Finished with the status implemented: the Phase is Running with its
// finished Attempt, which is where it waits for the command lane. The events go through the
// commit path, with the files of the Attempt. It returns the pipeline, the Run and the Attempt.
func implementedPhase(t *testing.T) (*pipeline, *Run, domain.AttemptID) {
	t.Helper()
	const id domain.AttemptID = "attempt-eeeeeeeeeeeeee02"
	p := planned(t, completing(t))
	run := p.create(planBytes(t, independentPlan(phase1)))
	s := execute(t, run) // the planning ends in Executing, where the driver is held
	base := s.Run.IntegrationHead
	worktree := p.worktreeRound(run, domain.PhaseWorktree(1, phase1), 1)
	input := newFile{Path: domain.AttemptInputPath(id), Data: mustEncodeInput(t, worktree, base)}
	binding := newFile{Path: domain.AttemptBindingPath(id), Data: mustEncodeBinding(t, id, worktree, base)}
	output := newFile{Path: domain.AttemptOutputPath(id, 1), Data: validOutput(t)}
	mustPropose(t, run, domain.PhaseReady{Revision: 1, PhaseID: phase1})
	mustPropose(t, run, domain.AttemptScheduled{
		AttemptID: id, Role: domain.RoleImplementer, PhaseID: phase1, Revision: 1, BaseCommit: base,
		Binding: refOf(t, binding), Input: refOf(t, input),
	}, binding, input)
	mustPropose(t, run, domain.AttemptStarted{AttemptID: id})
	mustPropose(t, run, domain.AttemptFinished{AttemptID: id, Output: refOf(t, output)}, output)
	return p, run, id
}

// manualLoop returns the loop of a Run that is closed and opened again by hand (loopOf), made
// ready to commit: nothing of the real control loop runs, so a test calls its steps directly.
func manualLoop(t *testing.T, p *pipeline, run *Run) *loop {
	t.Helper()
	l := p.loopOf(run)
	l.policy = p.cfg
	l.cancelWork = func() {}
	return l
}

// ---------------------------------------------------------------------------
// N-2: a Phase is not charged after its verification job ended without a verdict
// ---------------------------------------------------------------------------

// The reviewer's reproduction, ported (zz_rr_residual_test.go) without its pause. With a
// maxConcurrency of 2, a Phase time limit of 29 minutes and phase-01's workspace setup failing
// in its verification worktree, the Run cannot be suspended until phase-02's Implementer
// ends. The clock advances 30 minutes meanwhile, and nothing runs for phase-01. The suspension
// names phase-01 and the time at which its job ended, so the 30 minutes are not charged to it
// and, once the setup is fixed, phase-01 is verified and accepted instead of failing its
// checks because its time is used up.
func TestVerifyingPhaseIsNotChargedForTheWaitOfASuspension(t *testing.T) {
	const limit = 29 * time.Minute
	fifo := newFifo(t)
	fixed := filepath.Join(t.TempDir(), "fixed")
	install := shell(fmt.Sprintf(`case "$PWD" in */verify/rev-0001/phase-01/*) [ -e '%s' ] || { echo up > '%s'; exit 1; };; esac; exit 0`, fixed, fifo))
	g1, g2 := make(chan struct{}), make(chan struct{})
	started := make(chan fake.Call, 4)
	rt := writing(t, independentFiles(), []chan struct{}{g1, g2}, started)
	p := driven(t, rt, withConcurrency(2),
		withCommands([]string{"install"}, []string{"unit-tests"}, map[string]config.Command{"install": install}),
		func(c *config.Config) { c.Execution.PhaseTimeout = limit.String() })
	stopped := newSignalLog("dispatch stopped by a missing environment")
	p.eng = p.engine(func(o *Options) { o.Logger = slog.New(stopped) })
	run := p.create(planBytes(t, independentPlan(phase1, phase2)))
	runDir := p.runDir(run.ID())
	done := executeAsync(t, run)
	receiveCall(t, started, "the first Implementer")
	receiveCall(t, started, "the second Implementer")

	close(g1) // phase-01's Implementer ends; its verification starts and its setup fails
	awaitFifo(t, fifo)
	stopped.await(t) // the loop took the result of the job: nothing about phase-01 changes any more
	p.fc.Advance(limit + time.Minute)
	close(g2)
	s1 := awaitSettled(t, done)

	sus := suspension(t, s1)
	if s1.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment {
		t.Fatalf("the Run is %s (%s), want Blocked with missing_environment: %+v", s1.Run.State, sus.Reason, sus)
	}
	if ph := phaseOf(t, s1, phase1); ph.State != domain.PhaseStateVerifying {
		t.Fatalf("phase-01 is %s, want Verifying: its setup failed, which is no verdict", ph.State)
	}
	// The interval of phase-01 ends at the end of the job, which is the time at which it began (the
	// clock stood still), and not at the suspension, 30 minutes later.
	var intervals []projection.VerificationInterval
	for _, v := range s1.Verifications {
		if v.PhaseID == phase1 {
			intervals = append(intervals, v)
		}
	}
	if len(intervals) != 1 || intervals[0].End.IsZero() || !intervals[0].End.Equal(intervals[0].Start) {
		t.Fatalf("the verification intervals of phase-01 are %+v, want one that ended when it began", intervals)
	}
	if !sus.Since.After(intervals[0].End.Add(limit)) {
		t.Errorf("the suspension is at %s, want it more than %s after the end of the job %s", sus.Since, limit, intervals[0].End)
	}
	tl, err := p.cfg.TimeLimits()
	if err != nil {
		t.Fatal(err)
	}
	if used := s1.PhaseActiveTime(1, phase1, p.fc.Now(), tl.Turn); used != 0 {
		t.Errorf("phase-01 is charged %s, want nothing: no process ran for it after its setup failed", used)
	}
	// The journal says so, and its replay gives the state that the handle holds.
	events := readEvents(t, runDir)
	var suspended domain.RunSuspended
	for _, ev := range events {
		if rs, ok := ev.Payload.(domain.RunSuspended); ok {
			suspended = rs
		}
	}
	if got := suspended.VerificationStopped; len(got) != 1 || got[0].Revision != 1 || got[0].PhaseID != phase1 || !got[0].At.Equal(intervals[0].End) {
		t.Errorf("the suspension names %+v, want phase-01 stopped at %s", got, intervals[0].End)
	}
	if !projection.Equal(replayed(t, runDir), s1) {
		t.Error("the replay of the journal differs from the state of the handle")
	}

	// With the setup fixed the Phase is verified, and accepted: it was not charged for the wait.
	if err := os.WriteFile(fixed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run.Resume(testCtx(t)); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	s2 := execute(t, run)
	if ph := phaseOf(t, s2, phase1); ph.State != domain.PhaseStateAccepted {
		t.Errorf("phase-01 is %s (%s) after the resume, want Accepted", ph.State, ph.RecoveryCause)
	}
	for _, ev := range readEvents(t, runDir) {
		if rec, ok := ev.Payload.(domain.PhaseRecovering); ok && rec.PhaseID == phase1 {
			t.Errorf("phase-01 went to Recovering (%s): %s", rec.Cause, rec.Detail)
		}
	}
	if !projection.Equal(replayed(t, runDir), s2) {
		t.Error("the replay of the journal differs from the state after the resume")
	}
}

// A suspension that the driver commits names the Phases whose verification job ended without a
// verdict, with the time of the end moved into the range that the reducer accepts, and the loop
// forgets them once the suspension closed the intervals. The steps are called by hand on the
// loop of a Run whose phase-01 is Verifying, with a clock that the test moves.
func TestSuspensionNamesThePhasesWhoseVerificationStopped(t *testing.T) {
	// verifying returns a loop whose phase-01 is Verifying since the start of the pipeline clock.
	verifying := func(t *testing.T) (*pipeline, *loop, time.Time) {
		t.Helper()
		p, run, id := implementedPhase(t)
		mustPropose(t, run, domain.PhaseVerificationStarted{Revision: 1, PhaseID: phase1, AttemptID: id})
		start := p.fc.Now()
		return p, manualLoop(t, p, run), start
	}
	stopsOf := func(t *testing.T, l *loop) []domain.VerificationStop {
		t.Helper()
		events := readEvents(t, l.store.Dir())
		for i := len(events) - 1; i >= 0; i-- {
			if rs, ok := events[i].Payload.(domain.RunSuspended); ok {
				return rs.VerificationStopped
			}
		}
		t.Fatal("the journal holds no RunSuspended")
		return nil
	}

	t.Run("the time of the end of the job", func(t *testing.T) {
		p, l, start := verifying(t)
		p.fc.Advance(10 * time.Minute)
		l.noteVerificationStopped(1, phase1)
		l.noteVerificationStopped(1, phase1) // the first time of a Phase is kept
		p.fc.Advance(20 * time.Minute)
		if !l.suspendRun(domain.SuspendReasonMissingEnvironment, "the setup failed") {
			t.Fatal("the suspension was not committed")
		}
		want := []domain.VerificationStop{{Revision: 1, PhaseID: phase1, At: start.Add(10 * time.Minute)}}
		if got := stopsOf(t, l); !slices.Equal(got, want) {
			t.Errorf("the suspension names %+v, want %+v", got, want)
		}
		got := l.state.Verifications[len(l.state.Verifications)-1]
		if !got.End.Equal(start.Add(10*time.Minute)) || l.state.Run.Suspensions[0].Since != start.Add(30*time.Minute) {
			t.Errorf("the interval is %+v and the suspension is at %s, want the end of the job and the suspension 20 minutes later", got, l.state.Run.Suspensions[0].Since)
		}
		if len(l.sched.stopped) != 0 {
			t.Errorf("the loop still holds %+v after the suspension closed the interval", l.sched.stopped)
		}
		if !projection.Equal(replayed(t, l.store.Dir()), l.state) {
			t.Error("the replay of the journal differs from the state")
		}
	})

	t.Run("a time before the start of the interval is moved to the start", func(t *testing.T) {
		p, l, start := verifying(t)
		p.eng.clock = func() time.Time { return start.Add(-time.Hour) } // a clock that stepped back
		l.noteVerificationStopped(1, phase1)
		p.eng.clock = func() time.Time { return start.Add(time.Minute) }
		if !l.suspendRun(domain.SuspendReasonMissingEnvironment, "x") {
			t.Fatal("the suspension was not committed")
		}
		if got := stopsOf(t, l); len(got) != 1 || !got[0].At.Equal(start) {
			t.Errorf("the suspension names %+v, want phase-01 stopped at the start %s", got, start)
		}
	})

	t.Run("a time after the suspension is moved to the suspension", func(t *testing.T) {
		p, l, start := verifying(t)
		p.eng.clock = func() time.Time { return start.Add(time.Hour) }
		l.noteVerificationStopped(1, phase1)
		p.eng.clock = func() time.Time { return start.Add(time.Minute) } // stepped back since
		if !l.suspendRun(domain.SuspendReasonMissingEnvironment, "x") {
			t.Fatal("the suspension was not committed")
		}
		if got := stopsOf(t, l); len(got) != 1 || !got[0].At.Equal(start.Add(time.Minute)) {
			t.Errorf("the suspension names %+v, want phase-01 stopped at %s", got, start.Add(time.Minute))
		}
	})

	t.Run("a clock that is behind the interval leaves the member out and the suspension valid", func(t *testing.T) {
		p, l, start := verifying(t)
		p.fc.Advance(10 * time.Minute)
		l.noteVerificationStopped(1, phase1)
		p.eng.clock = func() time.Time { return start.Add(-time.Hour) }
		if !l.suspendRun(domain.SuspendReasonMissingEnvironment, "x") {
			t.Fatal("the suspension was not committed: a clock that stepped back must not make it fail")
		}
		if got := stopsOf(t, l); len(got) != 0 {
			t.Errorf("the suspension names %+v, want none: no time is in range", got)
		}
		if l.driveErr != nil || l.failed != nil {
			t.Errorf("the driver failed: %v %v", l.driveErr, l.failed)
		}
	})

	t.Run("a Phase that has no open interval is not named, and is forgotten", func(t *testing.T) {
		p, l, _ := verifying(t)
		l.noteVerificationStopped(1, phase1)
		if !l.suspendRun(domain.SuspendReasonMissingEnvironment, "first") {
			t.Fatal("the first suspension was not committed")
		}
		// An entry that outlived its interval (a suspension of another kind, or a cancellation).
		l.sched.stopped = []stoppedVerification{{revision: 1, phase: phase1, at: p.fc.Now()}}
		if p := l.withVerificationStops(domain.RunSuspended{To: domain.RunStateRecoveryRequired}); len(p.VerificationStopped) != 0 {
			t.Errorf("a Phase of a suspended Run is named: %+v", p.VerificationStopped)
		}
		l.pruneKept()
		if len(l.sched.stopped) != 0 {
			t.Errorf("the loop still holds %+v for a Phase with no open interval", l.sched.stopped)
		}
	})

	t.Run("a verification that cannot start is a stop too", func(t *testing.T) {
		// startVerify refuses the Phase before any job exists (here: the frozen policy has more checks
		// than an event can refer to, which PlanValidation would have refused): the Phase is Verifying and
		// nothing runs for it, and the suspension waits for the Attempts that run.
		p, l, start := verifying(t)
		checks, cmds := evidenceCommands("c", 256)
		withCommands(nil, checks, cmds)(&l.policy)
		p.fc.Advance(10 * time.Minute)
		rev, _ := l.state.CurrentRevision()
		ph, _ := l.state.Phase(1, phase1)
		l.startVerify(rev, ph)
		if l.sched.environment == nil || l.job != nil {
			t.Fatalf("startVerify left the environment %+v and the job %v, want a stop for the environment and no job", l.sched.environment, l.job)
		}
		p.fc.Advance(20 * time.Minute)
		if !l.suspendRunWith(domain.SuspendReasonMissingEnvironment, l.sched.environment.detail, nil, nil) {
			t.Fatal("the suspension was not committed")
		}
		want := []domain.VerificationStop{{Revision: 1, PhaseID: phase1, At: start.Add(10 * time.Minute)}}
		if got := stopsOf(t, l); !slices.Equal(got, want) {
			t.Errorf("the suspension names %+v, want %+v", got, want)
		}
	})

	t.Run("a Phase that is not Verifying is not named", func(t *testing.T) {
		p, run, _ := implementedPhase(t) // phase-01 is Running with its finished Attempt
		l := manualLoop(t, p, run)
		l.noteVerificationStopped(1, phase1)
		if got := l.withVerificationStops(domain.RunSuspended{To: domain.RunStateBlocked}); len(got.VerificationStopped) != 0 {
			t.Errorf("a Phase that is Running is named: %+v", got.VerificationStopped)
		}
		l.pruneKept()
		if len(l.sched.stopped) != 0 {
			t.Errorf("the loop still holds %+v for a Phase that is not Verifying", l.sched.stopped)
		}
	})
}

// ---------------------------------------------------------------------------
// N-5: PlanValidation refuses a plan whose verification could not record its evidence
// ---------------------------------------------------------------------------

// evidenceCommands returns n command names, from the prefix and the number, and the commands
// that define them. A command is `true`: nothing here runs it.
func evidenceCommands(prefix string, n int) ([]string, map[string]config.Command) {
	names := make([]string, n)
	cmds := make(map[string]config.Command, n)
	for i := range names {
		names[i] = fmt.Sprintf("%s%03d", prefix, i)
		cmds[names[i]] = config.Command{Argv: []string{"true"}}
	}
	return names, cmds
}

// planChecking returns the plan of independent Phases, in order, whose Phases name the
// verificationRefs of refs (a Phase that refs does not list names none).
func planChecking(refs map[domain.PhaseID][]string, ids ...domain.PhaseID) artifact.Plan {
	plan := independentPlan(ids...)
	for i := range plan.Phases {
		plan.Phases[i].VerificationRefs = slices.Clone(refs[plan.Phases[i].ID])
		if plan.Phases[i].VerificationRefs == nil {
			plan.Phases[i].VerificationRefs = []string{}
		}
	}
	return plan
}

// The reviewer's reproduction, ported (zz_rr_bound_test.go): with 256 required checks the
// preparation passes (setup and required checks make 256 references) and the Implementer used
// to run, and then every candidate needed a 257th reference, the scope report, so the Phase
// stayed Verifying and the Run was blocked on every resume. PlanValidation refuses the plan
// before any Implementer runs: needs_user, with the resume state PlanValidation, and the detail
// names the Phase and the counts. A resume without a change is refused again.
func TestPlanValidationRefusesAPlanWhoseCandidateCouldNotRecordItsEvidence(t *testing.T) {
	checks, cmds := evidenceCommands("c", 256)
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil)
	p := driven(t, rt, withCommands(nil, checks, cmds))
	run := p.create(planBytes(t, planChecking(nil, phase1)))

	for round := 1; round <= 2; round++ {
		if round == 2 {
			if err := run.Resume(testCtx(t)); err != nil {
				t.Fatalf("Resume: %v", err)
			}
		}
		s := execute(t, run)
		sus := suspension(t, s)
		if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNeedsUser || sus.ResumeState != domain.RunStatePlanValidation {
			t.Fatalf("round %d: the Run is %s (%s, resume %s), want Blocked with needs_user and the resume state PlanValidation", round, s.Run.State, sus.Reason, sus.ResumeState)
		}
		for _, want := range []string{"the plan is invalid", "phase phase-01", "256 mandatory checks and 0 workspace setup commands", "at most 256 references"} {
			if !strings.Contains(sus.Detail, want) {
				t.Errorf("round %d: the detail does not say %q: %s", round, want, sus.Detail)
			}
		}
		if n := rt.Starts(); n != 0 {
			t.Fatalf("round %d: %d Implementers ran, want none: the plan is refused first", round, n)
		}
		if n := countEvents(t, p.runDir(run.ID()), domain.EventPlanAccepted); n != 0 {
			t.Errorf("round %d: %d PlanAccepted events", round, n)
		}
	}
}

// checkPlan is the measure of PlanValidation: a Phase counts its workspace setup, the mandatory
// checks (the required checks and its own verificationRefs, each name once) and the scope report,
// and the final verification counts the setup and the final checks (the required checks and every
// verificationRef of the plan, each name once). A plan at the bound is accepted, also with the
// longest command names, and the error of one over it names the Phase or the final verification.
func TestPlanValidationBoundsOfTheEvidence(t *testing.T) {
	// longNames are command names of 64 characters, the longest that a name can have.
	longNames := func(prefix string, n int) ([]string, map[string]config.Command) {
		names := make([]string, n)
		cmds := make(map[string]config.Command, n)
		for i := range names {
			names[i] = fmt.Sprintf("%s%0*d", prefix, 64-len(prefix), i)
			cmds[names[i]] = config.Command{Argv: []string{"true"}}
		}
		return names, cmds
	}
	required, requiredCmds := evidenceCommands("r", 130)
	refs1, refs1Cmds := evidenceCommands("p", 64)
	refs2, refs2Cmds := evidenceCommands("q", 64)
	setup, setupCmds := evidenceCommands("s", 10)
	long255, long255Cmds := longNames("l", 255)
	long256, long256Cmds := longNames("l", 256)
	extra, extraCmds := evidenceCommands("x", 56)
	merged := func(maps ...map[string]config.Command) map[string]config.Command {
		out := map[string]config.Command{}
		for _, m := range maps {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	r200, r200Cmds := evidenceCommands("r", 200)
	r255, r255Cmds := evidenceCommands("r", 255)
	r256, r256Cmds := evidenceCommands("r", 256)
	r246, r246Cmds := evidenceCommands("r", 246)

	for _, c := range []struct {
		name     string
		setup    []string
		required []string
		cmds     map[string]config.Command
		refs     map[domain.PhaseID][]string
		want     []string // texts of the error, none when the plan is accepted
	}{
		{"255 required checks with the longest names", nil, long255, long255Cmds, nil, nil},
		{"256 required checks with the longest names", nil, long256, long256Cmds, nil,
			[]string{"phase phase-01", "256 mandatory checks and 0 workspace setup commands"}},
		{"255 required checks", nil, r255, r255Cmds, nil, nil},
		{"256 required checks", nil, r256, r256Cmds, nil,
			[]string{"phase phase-01", "256 mandatory checks and 0 workspace setup commands"}},
		{"the setup counts", setup, r246, merged(setupCmds, r246Cmds), nil,
			[]string{"phase phase-01", "246 mandatory checks and 10 workspace setup commands"}},
		{"the setup at the bound", setup[:9], r246, merged(setupCmds, r246Cmds), nil, nil},
		{"the verificationRefs of one Phase push it over", nil, r200, merged(r200Cmds, extraCmds), map[domain.PhaseID][]string{phase2: extra},
			[]string{"phase phase-02", "256 mandatory checks and 0 workspace setup commands"}},
		{"a name that is both required and referenced counts once", nil, r255, r255Cmds, map[domain.PhaseID][]string{phase1: r255[:64]}, nil},
		{"the final verification counts every Phase's refs", nil, required, merged(requiredCmds, refs1Cmds, refs2Cmds),
			map[domain.PhaseID][]string{phase1: refs1, phase2: refs2},
			[]string{"the final verification", "258 final checks and 0 workspace setup commands"}},
		{"the final verification counts the setup too", setup, required, merged(setupCmds, requiredCmds, refs1Cmds, refs2Cmds),
			map[domain.PhaseID][]string{phase1: refs1[:59], phase2: refs2[:59]},
			[]string{"the final verification", "248 final checks and 10 workspace setup commands"}},
		{"the same refs in two Phases count once for the final verification", nil, required, merged(requiredCmds, refs1Cmds),
			map[domain.PhaseID][]string{phase1: refs1, phase2: refs1}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := driven(t, completing(t), withCommands(c.setup, c.required, c.cmds))
			l := &loop{eng: p.eng, id: "run-0123456789abcdef", policy: p.cfg}
			l.state.Run.PlanRevision = 0
			plan := planChecking(c.refs, phase1, phase2)
			_, _, err := l.checkPlan(planBytes(t, plan))
			if len(c.want) == 0 {
				if err != nil {
					t.Fatalf("the plan is refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("the plan is accepted")
			}
			for _, want := range c.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error does not say %q: %v", want, err)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// N-6b: a verification whose time is used up adds no worktree and runs no setup
// ---------------------------------------------------------------------------

// A limit that is used up before the verification begins leaves nothing to start, so no
// verification worktree is added and the workspace setup does not run (it would run in a worktree
// that nothing needs, for as long as it takes: it is not cut by the deadline). Every setup command and
// every check is reported as not started, with the reason, and the Phase goes to
// Recovering with checks_failed, as before. The candidate stays on its ref.
func TestVerifyWithTheTimeUsedUpAddsNoWorktreeAndRunsNoSetup(t *testing.T) {
	const limit = 29 * time.Minute // below the Turn timeout of 1h, which bounds an open interval
	fifo := newFifo(t)
	marks := newRecorder(t)
	cmds := map[string]config.Command{
		"install":    shell(fmt.Sprintf(`case "$PWD" in */verify/rev-0001/*) %s;; esac`, marks.line("setup-in-a-verification-worktree"))),
		"unit-tests": inPhaseWorktrees(fmt.Sprintf("echo up > '%s'; exec sleep 3600", fifo)),
	}
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), nil, nil, nil),
		withCommands([]string{"install"}, []string{"unit-tests"}, cmds), func(cfg *config.Config) { cfg.Execution.PhaseTimeout = limit.String() })
	run := p.create(planBytes(t, independentPlan(phase1)))
	id, runDir := run.ID(), p.runDir(run.ID())
	waiting := executeAsync(t, run)
	awaitFifo(t, fifo) // the first round: the setup ran in its verification worktree, and the check runs
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("the Execute that waited returned %v, want ErrClosed", r.err)
	}
	a := implementerOf(t, replayed(t, runDir), phase1)
	if got := marks.lines(t); len(got) != 1 {
		t.Fatalf("the setup ran %d times in the first round, want once: %v", len(got), got)
	}
	commit := candidateCommit(t, p.repo, id, a.ID)

	p.fc.Advance(90 * time.Minute) // the interrupted verification is charged up to the Turn timeout: more than the limit
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	if ph := phaseOf(t, s, phase1); ph.State != domain.PhaseStateRecovering || ph.RecoveryCause != domain.PhaseRecoveryCauseChecksFailed {
		t.Fatalf("the Phase is %s (cause %q), want Recovering with checks_failed", ph.State, ph.RecoveryCause)
	}
	if got := marks.lines(t); len(got) != 1 {
		t.Errorf("the setup ran again with the time used up: %v", got)
	}
	if rounds := p.worktreeRounds(run, domain.VerifyWorktree(1, phase1)); !slices.Equal(rounds, []int{1}) {
		t.Errorf("the verification worktrees are %v, want only the one of the first round: none is added with the time used up", rounds)
	}
	for _, dir := range []string{domain.CandidateSetupDir(a.ID, 2, "install"), domain.CandidateCheckDir(a.ID, 2, "unit-tests")} {
		ev := readEvidence(t, runDir, dir)
		if ev.Outcome != artifact.CheckOutcomeNotStarted || ev.Passed() || string(ev.Target.Commit) != commit ||
			!strings.Contains(ev.Detail, "deadline was reached before the command started") || !strings.Contains(ev.Detail, "before the verification worktree was added") {
			t.Errorf("the evidence in %s is %+v, want not_started on the preserved candidate %s, with the reason", dir, ev, commit)
		}
	}
	events := readEvents(t, runDir)
	recovering, ok := events[len(events)-2].Payload.(domain.PhaseRecovering) // the last event is the suspension of the Run
	if !ok || !strings.Contains(recovering.Detail, "the time limit was used up") {
		t.Errorf("the event before the suspension is %T %+v, want PhaseRecovering whose detail says that the time limit was used up", events[len(events)-2].Payload, events[len(events)-2].Payload)
	}
	if refs := candidateRefs(t, p.repo, id); !slices.Equal(refs, []string{domain.CandidateRef(id, a.ID)}) {
		t.Errorf("the candidate refs are %v, want the preserved candidate", refs)
	}
	if got := suspension(t, s).Reason; s.Run.State != domain.RunStateBlocked || got != domain.SuspendReasonNoProgress {
		t.Errorf("the Run is %s with %s, want Blocked with no_progress", s.Run.State, got)
	}
}

// A Phase that has no check is not judged by a limit that is used up: there is nothing that the limit
// stops from starting, and its workspace setup runs, as it always did (it is not cut by the deadline).
// The candidate passes when the setup does. The first round is interrupted in its setup, so that the
// Phase is Verifying with an interval that the Turn timeout bounds when the Run is opened again.
func TestVerifyWithTheTimeUsedUpAndNoCheckRunsTheSetup(t *testing.T) {
	const limit = 29 * time.Minute
	fifo := newFifo(t)
	marks := newRecorder(t)
	passed := filepath.Join(t.TempDir(), "second-round")
	cmds := map[string]config.Command{
		"install": shell(fmt.Sprintf(`case "$PWD" in */verify/rev-0001/*) %s; [ -e '%s' ] || { : > '%s'; echo up > '%s'; exec sleep 3600; };; esac`,
			marks.line("setup-in-a-verification-worktree"), passed, passed, fifo)),
	}
	p := driven(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), nil, nil, nil),
		withCommands([]string{"install"}, []string{}, cmds), func(cfg *config.Config) {
			cfg.Execution.PhaseTimeout = limit.String()
		})
	run := p.create(planBytes(t, planChecking(nil, phase1))) // no verificationRefs either: no check at all
	id := run.ID()
	waiting := executeAsync(t, run)
	awaitFifo(t, fifo)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if r := <-waiting; !errors.Is(r.err, ErrClosed) {
		t.Fatalf("the Execute that waited returned %v, want ErrClosed", r.err)
	}

	p.fc.Advance(90 * time.Minute)
	reopened, _ := p.open(p.engine(), id, OpenParams{})
	s := execute(t, reopened)

	if ph := phaseOf(t, s, phase1); ph.State != domain.PhaseStateAccepted {
		t.Fatalf("the Phase is %s (%s), want Accepted: it has no check for the limit to stop", ph.State, ph.RecoveryCause)
	}
	if got := marks.lines(t); len(got) != 2 {
		t.Errorf("the setup ran %d times, want once in each round: %v", len(got), got)
	}
	if rounds := p.worktreeRounds(reopened, domain.VerifyWorktree(1, phase1)); !slices.Equal(rounds, []int{1, 2}) {
		t.Errorf("the verification worktrees are %v, want one for each round", rounds)
	}
}

// candidateCommit returns the commit that the candidate ref of the Attempt names.
func candidateCommit(t testing.TB, repo string, run domain.RunID, attempt domain.AttemptID) string {
	t.Helper()
	return gitrepo.Git(t, repo, "rev-parse", domain.CandidateRef(run, attempt))
}

// ---------------------------------------------------------------------------
// N-6d: settleFinished reads a finished Attempt once
// ---------------------------------------------------------------------------

// A Phase whose Implementer finished waits in Running while the command lane is busy, and every
// step looks at it again. The output, the binding and the input of its Attempt are read and judged
// once for the handle: the verdict is remembered, so the next steps read nothing. The test shows
// it through a file that changes after the first look: a step that reads it again would find the
// store's hash check failing and stop the handle (E-N3), and the steps that do not read it notice
// nothing. Without the remembered verdict the same damage stops the handle.
func TestSettleFinishedReadsAWaitingAttemptOnce(t *testing.T) {
	p, run, id := implementedPhase(t)
	l := manualLoop(t, p, run)
	l.job = &laneJob{kind: jobVerify, cancel: func() {}} // the command lane is busy: the verification cannot start
	settle := func() bool {
		t.Helper()
		ph, ok := l.state.Phase(1, phase1)
		if !ok {
			t.Fatal("no phase-01")
		}
		a, ok := l.latestImplementer(ph)
		if !ok || a.ID != id {
			t.Fatalf("the latest Implementer is %v (found %v), want %s", a.ID, ok, id)
		}
		return l.settleFinished(1, ph, a)
	}
	before := l.state.LastSeq
	for range 3 {
		if settle() {
			t.Fatal("the Phase moved on while the lane is busy")
		}
	}
	if l.failed != nil || l.state.LastSeq != before {
		t.Fatalf("the first looks failed the handle (%v) or committed (%d events)", l.failed, l.state.LastSeq-before)
	}
	if !l.sched.judged[id] {
		t.Fatal("the verdict on the Attempt is not remembered")
	}

	// Damage the output of the Attempt: the store would refuse it (its hash differs).
	if err := rewrite(filepath.Join(l.store.Dir(), filepath.FromSlash(domain.AttemptOutputPath(id, 1))), "{}\n"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if settle() {
			t.Fatal("the Phase moved on while the lane is busy")
		}
	}
	if l.failed != nil {
		t.Fatalf("the handle failed on a file that was read once already: %v", l.failed)
	}
	if _, err := l.store.ReadArtifact(attemptOutputRef(t, l.state, id)); err == nil {
		t.Fatal("the damaged output is read without an error: the test proves nothing")
	}

	// Forget the verdict, and the damage is found: that is the read that the verdict saves.
	delete(l.sched.judged, id)
	settle()
	if l.failed == nil || !strings.Contains(l.failed.Error(), storage.ErrArtifactMismatch.Error()) {
		t.Errorf("the handle is %v, want a failure for the output whose hash differs", l.failed)
	}
}

// attemptOutputRef returns the reference to the output of the Attempt.
func attemptOutputRef(t testing.TB, s projection.State, id domain.AttemptID) domain.ArtifactRef {
	t.Helper()
	a, ok := s.Attempt(id)
	if !ok {
		t.Fatalf("no Attempt %s", id)
	}
	return a.Output
}
