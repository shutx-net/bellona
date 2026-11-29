package engine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
	"github.com/shutx-net/bellona/internal/verification"
)

// The fixes of the review of the integration and the final verification (SPEC §10.2 steps 5
// and 6; R-INT-09, R-INT-10, R-INT-12, R-VER-01, R-FSM-05):
//
//   - each Git call of the integration has a context of its own, bounded by
//     integrationGitTimeout, and a ref that cannot be read before any update leaves the ref as
//     it was (the Run is blocked for the environment, not for recovery);
//   - the final verification reads the integration ref after the checks and completes the Run
//     only when the ref still names the final commit;
//   - the evidence of the final verification passes a gate like the one of a candidate before
//     the Run completes;
//   - the final worktree must still hold the final commit after the workspace setup and after
//     each check: a tracked file that differs, or a HEAD that moved, ends the round.

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// integrationTimerLog records the durations of the timers that the engine arms on
// Options.After. It is safe for concurrent use: the loop, the adapters and the Git runner arm
// timers from several goroutines.
type integrationTimerLog struct {
	mu        sync.Mutex
	durations []time.Duration
}

// option returns the Options modification that makes the engine arm its timers through the log,
// on the fake clock of the pipeline.
func (l *integrationTimerLog) option() func(*Options) {
	return func(o *Options) {
		arm := o.After
		o.After = func(d time.Duration) <-chan time.Time {
			l.mu.Lock()
			l.durations = append(l.durations, d)
			l.mu.Unlock()
			return arm(d)
		}
	}
}

// count returns how many timers of the duration were armed.
func (l *integrationTimerLog) count(d time.Duration) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, got := range l.durations {
		if got == d {
			n++
		}
	}
	return n
}

// reconcileGitWrapper writes a Git that runs script before every call, as /bin/sh code that may
// exit, and then the real Git. It returns the path of the wrapper, which a test gives to
// Options.GitPath.
func reconcileGitWrapper(t *testing.T, script string) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not on PATH")
	}
	wrapper := filepath.Join(t.TempDir(), "git")
	body := fmt.Sprintf("#!/bin/sh\n%s\nexec '%s' \"$@\"\n", script, realGit)
	if err := os.WriteFile(wrapper, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

// finalRefPipeline is a pipeline for one Phase that changes alpha/file.txt, with the required
// check "mover" and the options. The plans of its tests use withoutRefs, so that mover is the
// only check of a candidate and of the final verification.
func finalRefPipeline(t *testing.T, check config.Command, opts ...func(*Options)) *pipeline {
	t.Helper()
	rt := implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil)
	return drivenWith(t, rt, opts, withCommands(nil, []string{"mover"}, map[string]config.Command{"mover": check}))
}

// requireRunNotCompleted fails the test when the journal holds a RunCompleted event.
func requireRunNotCompleted(t *testing.T, p *pipeline, run *Run) {
	t.Helper()
	if n := countEvents(t, p.runDir(run.ID()), domain.EventRunCompleted); n != 0 {
		t.Errorf("the journal holds %d RunCompleted events, want none", n)
	}
}

// ---------------------------------------------------------------------------
// The integration step: the bound of each Git call
// ---------------------------------------------------------------------------

// Every Git call of the integration has a context of its own, bounded by integrationGitTimeout
// on Options.After: the read of the ref, the check of the ancestry, the update and the read-back,
// and the read of the final verification. One shared context, as before, arms one timer for all.
func TestReconcileIntegrationGitCallsArmATimerOfTheirOwn(t *testing.T) {
	var log integrationTimerLog
	p := finalRefPipeline(t, shell("exit 0"), log.option())
	run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
	base := headOf(t, p.repo)

	s := execute(t, run)

	requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1})
	if got := log.count(integrationGitTimeout); got != 5 {
		t.Errorf("%d timers of %s were armed, want 5: the read, the check of the ancestry, the update and the read-back of the integration, and the read of the final verification", got, integrationGitTimeout)
	}
}

// The deadline of an update that runs out of time must not stop the read-back that decides what
// the ref holds: the read-back starts with a fresh context. The update hangs, and the fake clock
// passes the bound; the ref is read back at the expected commit (the real update never ran), so
// nothing was changed and the Run is blocked for the environment, not suspended to
// RecoveryRequired, which a read-back that shares the expired context would have caused. The
// resume concludes the integration from the intent.
func TestReconcileReadBackAfterAnUpdateThatRanOutOfTimeStartsFresh(t *testing.T) {
	fifo, marker := newFifo(t), filepath.Join(t.TempDir(), "hang")
	wrapper := reconcileGitWrapper(t, fmt.Sprintf(`if [ -e '%[1]s' ]; then for a in "$@"; do case "$a" in update-ref) echo up > '%[2]s'; exec sleep 3600;; esac; done; fi`, marker, fifo))
	hook := func(at integrationStage, _ domain.PhaseID) error {
		if _, err := os.Stat(marker); at == stageIntent && err != nil {
			return os.WriteFile(marker, nil, 0o600)
		}
		return nil
	}
	p := finalRefPipeline(t, shell("exit 0"), func(o *Options) { o.integrationHook = hook; o.GitPath = wrapper })
	run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)
	done := executeAsync(t, run)

	awaitFifo(t, fifo) // the update runs and does not return
	p.fc.Advance(integrationGitTimeout)
	s := awaitSettled(t, done)

	ph := phaseOf(t, s, phase1)
	sus := suspension(t, s)
	if ph.State != domain.PhaseStateIntegrating || s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment ||
		sus.ResumeState != domain.RunStateExecuting || !strings.Contains(sus.Detail, "updating the integration ref failed") {
		t.Fatalf("phase-01 is %s and the Run is %s with %+v, want Integrating and Blocked with missing_environment, resume Executing, naming the failed update", ph.State, s.Run.State, sus)
	}
	if got := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID())); got != string(base) {
		t.Errorf("the integration ref is at %s, want the base %s", got, base)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	s = execute(t, run)
	requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1})
	if n := countEvents(t, runDir, domain.EventPhaseIntegrationStarted); n != 1 {
		t.Errorf("%d intents were committed, want 1: the one that stands is concluded, not repeated", n)
	}
}

// ---------------------------------------------------------------------------
// The final verification: the integration ref
// ---------------------------------------------------------------------------

// R-INT-12: RunCompleted names the integration head, so the final job reads the integration
// ref after the checks. A final check (anything that shares the repository could) moves the ref
// back to the base commit: the Run is not completed. The ref names another commit than the one
// that was verified, an outcome that is not known: the Run is suspended to RecoveryRequired with
// unknown_outcome and the resume state FinalVerification, the detail names both commits, the
// evidence of the passed checks is recorded with the suspension, and the ref stays where the
// check put it.
func TestFinalRefMovedByACheckDoesNotCompleteTheRun(t *testing.T) {
	mover := shell(`case "$PWD" in */final/*) ref=$(git for-each-ref --format='%(refname)' 'refs/bellona/runs/*/integration'); git update-ref "$ref" "$(git rev-parse HEAD~1)";; esac`)
	p := finalRefPipeline(t, mover)
	run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
	runDir := p.runDir(run.ID())
	base := headOf(t, p.repo)

	s := execute(t, run)

	ref := gitrepo.Git(t, p.repo, "rev-parse", domain.IntegrationRef(run.ID()))
	final := s.Run.IntegrationHead
	sus := suspension(t, s)
	if s.Run.State != domain.RunStateRecoveryRequired || sus.Reason != domain.SuspendReasonUnknownOutcome || sus.ResumeState != domain.RunStateFinalVerification {
		t.Fatalf("the Run is %s with %+v, want RecoveryRequired with unknown_outcome, resume FinalVerification (the integration ref is at %s, the final commit %s)", s.Run.State, sus, ref, final)
	}
	for _, text := range []string{string(final), ref} {
		if !strings.Contains(sus.Detail, text) {
			t.Errorf("the detail %q does not name the commit %s", sus.Detail, text)
		}
	}
	if ref != string(base) {
		t.Errorf("the integration ref is at %s, want the base %s where the check put it: the ref is left as it is", ref, base)
	}
	requireRunNotCompleted(t, p, run)
	suspended := lastEventOf[domain.RunSuspended](t, runDir)
	if len(suspended.Evidence) != 1 {
		t.Fatalf("the suspension lists the evidence %+v, want the one of the final check", suspended.Evidence)
	}
	if ev := readEvidence(t, runDir, evidenceDir(suspended.Evidence[0])); ev.Kind != artifact.CheckKindFinal || !ev.Passed() || ev.Command != "mover" {
		t.Errorf("the evidence is %+v, want a passed final check mover", ev)
	}
}

// A final verification whose checks passed but whose integration ref cannot be confirmed does
// not complete the Run, and does not call it unknown either: a ref that cannot be read, or that
// is not there, says nothing about where it is. The Run is blocked with missing_environment and
// resume FinalVerification, with the evidence, and a resume verifies again in a new round and
// completes once the ref can be read. The check breaks Git (a wrapper that fails rev-parse with
// the exit status of a failure, or with 1, which is what rev-parse --verify -q answers for a ref
// that does not exist) unless the test has fixed it.
func TestFinalRefThatCannotBeConfirmedBlocksTheRun(t *testing.T) {
	for _, c := range []struct {
		name string
		exit int
		want string
	}{
		{"the read fails", 128, "cannot be read"},
		{"the ref is not there", 1, "does not exist"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			broken, fixed := filepath.Join(dir, "broken"), filepath.Join(dir, "fixed")
			wrapper := reconcileGitWrapper(t, fmt.Sprintf(`if [ -e '%s' ]; then for a in "$@"; do case "$a" in rev-parse) echo 'simulated failure of rev-parse' >&2; exit %d;; esac; done; fi`, broken, c.exit))
			breaker := shell(fmt.Sprintf(`case "$PWD" in */final/*) [ -e '%s' ] || touch '%s';; esac`, fixed, broken))
			p := finalRefPipeline(t, breaker, func(o *Options) { o.GitPath = wrapper })
			run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
			runDir := p.runDir(run.ID())
			base := headOf(t, p.repo)

			s := execute(t, run)

			sus := suspension(t, s)
			final := s.Run.IntegrationHead
			if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateFinalVerification ||
				!strings.Contains(sus.Detail, c.want) || !strings.Contains(sus.Detail, string(final)) {
				t.Fatalf("the Run is %s with %+v, want Blocked with missing_environment, resume FinalVerification, whose detail says %q and names %s", s.Run.State, sus, c.want, final)
			}
			requireRunNotCompleted(t, p, run)
			if suspended := lastEventOf[domain.RunSuspended](t, runDir); len(suspended.Evidence) != 1 {
				t.Errorf("the suspension lists the evidence %+v, want the one of the final check", suspended.Evidence)
			}

			if err := os.WriteFile(fixed, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(broken); err != nil {
				t.Fatal(err)
			}
			mustPropose(t, run, domain.RunResumed{To: domain.RunStateFinalVerification})
			s = execute(t, run)
			requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1})
			if rounds := p.worktreeRounds(run, domain.FinalWorktree); !slices.Equal(rounds, []int{1, 2}) {
				t.Errorf("the final worktrees are %v, want rounds 1 and 2", rounds)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The final verification: the evidence gate
// ---------------------------------------------------------------------------

// passedFinalEvidence returns passed evidence records for the setup commands and the final checks of a
// final verification at the commit and the tree.
func passedFinalEvidence(setup, checks []string, commit domain.CommitID, tree domain.TreeID) (setupEv, checkEv []artifact.CheckEvidence) {
	code := 0
	record := func(kind artifact.CheckKind, name string, target artifact.CheckTarget) artifact.CheckEvidence {
		return artifact.CheckEvidence{Kind: kind, Command: name, Target: target, Outcome: artifact.CheckOutcomeExited, ExitCode: &code}
	}
	for _, name := range setup {
		setupEv = append(setupEv, record(artifact.CheckKindSetup, name, artifact.CheckTarget{Commit: commit}))
	}
	for _, name := range checks {
		checkEv = append(checkEv, record(artifact.CheckKindFinal, name, artifact.CheckTarget{Commit: commit, Tree: tree}))
	}
	return setupEv, checkEv
}

// The gate lets a verification through only when the evidence covers every setup command and
// every final check once, in order, passed, and bound to the final commit and tree, and it names
// every disagreement otherwise.
func TestGateFinalRequiresPassedEvidenceBoundToTheFinalCommitAndTree(t *testing.T) {
	const commit, tree = domain.CommitID("c0ffee"), domain.TreeID("7ee")
	setupNames, names := []string{"install"}, []string{"unit-tests", "lint"}
	good := func() (s, c []artifact.CheckEvidence) { return passedFinalEvidence(setupNames, names, commit, tree) }
	if s, c := good(); gateFinal(setupNames, s, names, c, commit, tree) != nil {
		t.Fatalf("the gate refuses good evidence: %v", gateFinal(setupNames, s, names, c, commit, tree))
	}
	if err := gateFinal(nil, nil, nil, nil, commit, tree); err != nil {
		t.Errorf("the gate refuses a verification without commands: %v", err)
	}

	failedCode := 1
	for _, c := range []struct {
		name   string
		mutate func(setup, checks []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence)
		want   string
	}{
		{"a check has no evidence", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			return s, c[:1]
		}, `the final check "lint" has no evidence`},
		{"a setup command has no evidence", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			return nil, c
		}, `the setup command "install" has no evidence`},
		{"a check ran twice", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			return s, append(c, c[1])
		}, `the evidence of "lint" is not for a final check`},
		{"the checks are out of order", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			return s, []artifact.CheckEvidence{c[1], c[0]}
		}, `the final check evidence at position 0 is for "lint", want "unit-tests"`},
		{"a check failed", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			c[0].ExitCode = &failedCode
			return s, c
		}, `the final check "unit-tests" did not pass`},
		{"a setup command timed out", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			s[0].Outcome = artifact.CheckOutcomeTimedOut
			return s, c
		}, `the setup command "install" did not pass (timed_out)`},
		{"a check is bound to another tree", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			c[1].Target.Tree = "bad"
			return s, c
		}, `the evidence of the final check "lint" targets`},
		{"a check is bound to another commit", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			c[0].Target.Commit = "bad"
			return s, c
		}, `the evidence of the final check "unit-tests" targets`},
		{"a setup command is bound to a tree", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			s[0].Target.Tree = tree
			return s, c
		}, `the evidence of the setup command "install" targets`},
		{"a check is of the kind candidate", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			c[0].Kind = artifact.CheckKindCandidate
			return s, c
		}, `the evidence of the final check "unit-tests" is of kind candidate, not final`},
		{"a check is named differently", func(s, c []artifact.CheckEvidence) ([]artifact.CheckEvidence, []artifact.CheckEvidence) {
			c[1].Command = "deps"
			return s, c
		}, `the final check evidence at position 1 is for "deps", want "lint"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, ch := good()
			s, ch = c.mutate(s, ch)
			err := gateFinal(setupNames, s, names, ch, commit, tree)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("the gate answers %v, want an error that says %q", err, c.want)
			}
		})
	}
}

// A verification whose commands all passed, and whose evidence nevertheless fails the gate, is
// a bug, and it never completes the Run: the Run is blocked with needs_user, resume
// FinalVerification, with the gate's message, and the evidence that was made is recorded. The
// control, a result that the gate allows for the same Run, completes it. The job's result is
// handed to finishFinal of a loop over the Run that a Close left in FinalVerification.
func TestFinishFinalDoesNotCompleteTheRunWhenTheEvidenceFailsTheGate(t *testing.T) {
	for _, c := range []struct {
		name   string
		checks []string // the checks that the round is to cover; the job ran only mover
		want   string   // the message of the gate, empty for the control
	}{
		{"the evidence misses a check", []string{"mover", "ghost"}, `the final check "ghost" has no evidence`},
		{"the control", []string{"mover"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			fifo := newFifo(t)
			block := shell(fmt.Sprintf(`case "$PWD" in */final/*) echo up > '%s'; exec sleep 3600;; esac`, fifo))
			p := finalRefPipeline(t, block)
			run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
			runDir := p.runDir(run.ID())
			waiting := executeAsync(t, run)
			awaitFifo(t, fifo)
			l := p.loopOf(run) // closes the Run in its final verification: the result of the job is dropped
			<-waiting
			l.policy, l.workCtx = p.cfg, testCtx(t)
			final := l.state.Run.IntegrationHead
			if l.state.Run.State != domain.RunStateFinalVerification {
				t.Fatalf("the Run is %s, want FinalVerification", l.state.Run.State)
			}
			tree := gitrepo.Git(t, p.repo, "rev-parse", string(final)+"^{tree}")
			start := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
			passed := commandRun{
				name: "mover", argv: []string{"sh", "-c", "exit 0"}, dir: domain.FinalCheckDir(1, "mover"), timeout: time.Minute,
				result: verification.Result{Outcome: verification.OutcomeExited, StartedAt: start, EndedAt: start.Add(time.Second)},
			}
			fin := &finalizing{commit: final, worktree: p.worktreeRound(run, domain.FinalWorktree, 1), checks: c.checks}

			l.finishFinal(fin, finalOutcome{tree: tree, checks: []commandRun{passed}})

			if c.want == "" {
				if l.state.Run.State != domain.RunStateCompleted {
					t.Errorf("the Run is %s with %+v, want Completed: the gate allows the evidence", l.state.Run.State, l.state.Run.Suspensions)
				}
				return
			}
			sus := suspension(t, l.state)
			if l.state.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNeedsUser || sus.ResumeState != domain.RunStateFinalVerification ||
				!strings.Contains(sus.Detail, c.want) {
				t.Errorf("the Run is %s with %+v, want Blocked with needs_user, resume FinalVerification, whose detail says %q", l.state.Run.State, sus, c.want)
			}
			requireRunNotCompleted(t, p, run)
			if suspended := lastEventOf[domain.RunSuspended](t, runDir); len(suspended.Evidence) != 1 {
				t.Errorf("the suspension lists the evidence %+v, want the one of the check that ran", suspended.Evidence)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// The final verification: the final worktree keeps the final commit
// ---------------------------------------------------------------------------

// finalWorktreeScript is a shell script that runs body in a final worktree, unless the file
// fixed exists, and does nothing anywhere else: the baseline, the Phase worktrees and the
// verification worktrees run the commands of the configuration first.
func finalWorktreeScript(fixed, body string) config.Command {
	return shell(fmt.Sprintf(`case "$PWD" in */final/*) [ -e '%s' ] || { %s; };; esac`, fixed, body))
}

// The two ways to leave a final worktree other than at the final commit, and one that is
// tolerated: a tracked file that differs, a HEAD that moved (a commit, made with an identity
// and without signing or hooks, so that nothing of the machine's Git configuration matters),
// and an untracked byproduct.
const (
	rewriteTracked = `echo changed > alpha/file.txt`
	moveHead       = `git -c commit.gpgsign=false -c core.hooksPath=/dev/null -c user.name=t -c user.email=t@example.com commit --allow-empty -q -m moved`
	leaveByproduct = `echo byproduct > byproduct.txt`
)

// R-VER-01: the evidence of the final verification names the final commit and its tree, so the
// worktree must hold them while the checks run. A workspace setup that changes a tracked file
// of the final worktree, or moves its HEAD, ends the round before any check runs: the Run is
// blocked with missing_environment, resume FinalVerification, with the evidence of the setup
// and a detail that names the change, and a resume verifies again in a new round and completes
// once the setup leaves the commit alone. An untracked byproduct of the setup is no change.
func TestFinalSetupThatChangesTheFinalWorktreeBlocksTheRun(t *testing.T) {
	for _, c := range []struct {
		name, body string
		blocked    bool
		want       string
	}{
		{"it rewrites a tracked file", rewriteTracked, true, `changed tracked files (1): "alpha/file.txt"`},
		{"it moves HEAD", moveHead, true, "moved HEAD to"},
		{"it leaves an untracked byproduct", leaveByproduct, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			fixed, ran := filepath.Join(dir, "fixed"), filepath.Join(dir, "ran")
			p := drivenWith(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil), nil,
				withCommands([]string{"prepare"}, []string{"checker"}, map[string]config.Command{
					"prepare": finalWorktreeScript(fixed, c.body),
					"checker": shell(fmt.Sprintf(`case "$PWD" in */final/*) touch '%s';; esac`, ran)),
				}))
			run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
			runDir := p.runDir(run.ID())
			base := headOf(t, p.repo)

			s := execute(t, run)

			if !c.blocked {
				requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1})
				if !fileExistsAt(ran) {
					t.Error("the final check did not run after a setup that left only an untracked byproduct")
				}
				return
			}
			sus := suspension(t, s)
			if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonMissingEnvironment || sus.ResumeState != domain.RunStateFinalVerification ||
				!strings.Contains(sus.Detail, "the workspace setup") || !strings.Contains(sus.Detail, c.want) {
				t.Fatalf("the Run is %s with %+v, want Blocked with missing_environment, resume FinalVerification, naming the workspace setup and %q", s.Run.State, sus, c.want)
			}
			requireRunNotCompleted(t, p, run)
			if fileExistsAt(ran) {
				t.Error("a final check ran although the setup changed the final worktree")
			}
			suspended := lastEventOf[domain.RunSuspended](t, runDir)
			if len(suspended.Evidence) != 1 {
				t.Fatalf("the suspension lists the evidence %+v, want the one of the setup", suspended.Evidence)
			}
			if ev := readEvidence(t, runDir, evidenceDir(suspended.Evidence[0])); ev.Kind != artifact.CheckKindSetup || !ev.Passed() || ev.Command != "prepare" {
				t.Errorf("the evidence is %+v, want a passed setup command prepare", ev)
			}

			if err := os.WriteFile(fixed, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			mustPropose(t, run, domain.RunResumed{To: domain.RunStateFinalVerification})
			s = execute(t, run)
			requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1})
			if !fileExistsAt(ran) {
				t.Error("the final check did not run in the round after the resume")
			}
			if rounds := p.worktreeRounds(run, domain.FinalWorktree); !slices.Equal(rounds, []int{1, 2}) {
				t.Errorf("the final worktrees are %v, want rounds 1 and 2", rounds)
			}
		})
	}
}

// A final check that changes a tracked file of the final worktree, or moves its HEAD, fails the
// round whatever its exit status: the check after it is not started, its evidence says why (a
// run that did not start, never a pass), and the Run is not completed. It is blocked with
// needs_user and resume FinalVerification, like a final check that fails, with the evidence of
// both checks and a detail that names the change. A resume verifies again once the check leaves
// the commit alone. An untracked byproduct of a check is no change.
func TestFinalCheckThatChangesTheFinalWorktreeFailsTheRound(t *testing.T) {
	for _, c := range []struct {
		name, body string
		failed     bool
		want       string
	}{
		{"it rewrites a tracked file", rewriteTracked, true, `the check "rewriter" changed tracked files (1): "alpha/file.txt"`},
		{"it moves HEAD", moveHead, true, `the check "rewriter" moved HEAD to`},
		{"it leaves an untracked byproduct", leaveByproduct, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			fixed, ran := filepath.Join(dir, "fixed"), filepath.Join(dir, "ran")
			p := drivenWith(t, implementing(t, writesFiles(t, map[string]string{"alpha/file.txt": "alpha\n"}), []string{"alpha/file.txt"}, nil, nil), nil,
				withCommands(nil, []string{"rewriter", "second"}, map[string]config.Command{
					"rewriter": finalWorktreeScript(fixed, c.body),
					"second":   shell(fmt.Sprintf(`case "$PWD" in */final/*) touch '%s';; esac`, ran)),
				}))
			run := p.create(planBytes(t, withoutRefs(independentPlan(phase1))))
			runDir := p.runDir(run.ID())
			base := headOf(t, p.repo)

			s := execute(t, run)

			if !c.failed {
				requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1})
				if !fileExistsAt(ran) {
					t.Error("the second final check did not run after a check that left only an untracked byproduct")
				}
				return
			}
			sus := suspension(t, s)
			if s.Run.State != domain.RunStateBlocked || sus.Reason != domain.SuspendReasonNeedsUser || sus.ResumeState != domain.RunStateFinalVerification ||
				!strings.Contains(sus.Detail, c.want) || !strings.Contains(sus.Detail, `second was not started`) {
				t.Fatalf("the Run is %s with %+v, want Blocked with needs_user, resume FinalVerification, naming %q and the check that was not started", s.Run.State, sus, c.want)
			}
			requireRunNotCompleted(t, p, run)
			if fileExistsAt(ran) {
				t.Error("the second final check ran after the first changed the final worktree")
			}
			suspended := lastEventOf[domain.RunSuspended](t, runDir)
			if len(suspended.Evidence) != 2 {
				t.Fatalf("the suspension lists the evidence %+v, want the one of each check", suspended.Evidence)
			}
			first, second := readEvidence(t, runDir, evidenceDir(suspended.Evidence[0])), readEvidence(t, runDir, evidenceDir(suspended.Evidence[1]))
			if first.Command != "rewriter" || first.Kind != artifact.CheckKindFinal || !first.Passed() {
				t.Errorf("the first evidence is %+v, want the final check rewriter, which exited 0", first)
			}
			if second.Command != "second" || second.Passed() || second.Outcome != artifact.CheckOutcomeNotStarted || !strings.Contains(second.Detail, "rewriter") {
				t.Errorf("the second evidence is %+v, want a check that was not started and names the check that ended the round", second)
			}

			if err := os.WriteFile(fixed, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			mustPropose(t, run, domain.RunResumed{To: domain.RunStateFinalVerification})
			s = execute(t, run)
			requireCompleted(t, p, run, s, base, []domain.PhaseID{phase1})
			if !fileExistsAt(ran) {
				t.Error("the second final check did not run in the round after the resume")
			}
		})
	}
}

// fileExistsAt reports whether the path exists.
func fileExistsAt(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
