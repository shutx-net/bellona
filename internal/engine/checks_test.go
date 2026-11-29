package engine

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/verification"
)

// The helpers of the command lane (checks.go) that the later phases of M1b use
// too: the run number of the logs, the evidence of every outcome, and the
// resolution of command names.

// bareLoop returns a loop with only a store and an engine, enough for the helpers
// of the command lane that read nothing else.
func bareLoop(t *testing.T, mods ...func(*Options)) *loop {
	t.Helper()
	v := newEnv(t, nil, mods...)
	id, err := domain.NewRunID(detRand(9))
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.CreateRun(storage.RunDir(v.root, id), storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &loop{eng: v.eng, id: id, store: store}
}

func TestPrepareCheckLogsTakeTheSmallestFreeRunNumber(t *testing.T) {
	setup := func(run int) string { return domain.SetupDir(domain.IntegrationWorktree, run, "install") }
	baseline := func(run int) string { return domain.BaselineCheckDir(run, "unit-tests") }

	t.Run("without a command nothing is created", func(t *testing.T) {
		l := bareLoop(t)
		run, logs, err := l.createCheckLogs(nil)
		if err != nil || run != 1 || len(logs) != 0 {
			t.Errorf("createCheckLogs() = %d, %d logs, %v", run, len(logs), err)
		}
		if _, err := os.Stat(filepath.Join(l.store.Dir(), domain.VerificationDir)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("verification/ was made: %v", err)
		}
	})

	t.Run("a taken number moves to the next, and the files of the earlier round stay", func(t *testing.T) {
		l := bareLoop(t)
		var all [][]checkLogs
		for want := 1; want <= 3; want++ {
			run, logs, err := l.createCheckLogs([]func(int) string{setup, baseline})
			if err != nil || run != want || len(logs) != 2 {
				t.Fatalf("round %d: createCheckLogs = %d, %d logs, %v", want, run, len(logs), err)
			}
			if logs[0].dir != setup(want) || logs[1].dir != baseline(want) {
				t.Errorf("round %d: the directories are %q and %q", want, logs[0].dir, logs[1].dir)
			}
			if _, err := logs[0].stdout.Write([]byte("round output\n")); err != nil {
				t.Fatal(err)
			}
			for _, c := range logs {
				c.close()
			}
			all = append(all, logs)
		}
		for i, round := range all {
			data, err := os.ReadFile(filepath.Join(l.store.Dir(), filepath.FromSlash(domain.CheckLogPath(round[0].dir, domain.LogStdout))))
			if err != nil || string(data) != "round output\n" {
				t.Errorf("round %d: stdout.log holds %q, %v", i+1, data, err)
			}
			for _, c := range round {
				for _, name := range []domain.LogName{domain.LogStdout, domain.LogStderr} {
					if _, err := os.Stat(filepath.Join(l.store.Dir(), filepath.FromSlash(domain.CheckLogPath(c.dir, name)))); err != nil {
						t.Errorf("round %d: %v", i+1, err)
					}
				}
			}
		}
	})

	t.Run("a log that cannot be created is an error, not a next number", func(t *testing.T) {
		boom := errors.New("the disk is full")
		l := bareLoop(t, func(o *Options) {
			o.createLogErr = func(rel string) error {
				if strings.Contains(rel, "/baseline/") {
					return boom
				}
				return nil
			}
		})
		_, _, err := l.createCheckLogs([]func(int) string{setup, baseline})
		if !errors.Is(err, boom) {
			t.Fatalf("createCheckLogs: %v, want the error of the log", err)
		}
		// The first round is taken by what was created before the failure, so a
		// retry that does not fail starts at the next number.
		l.eng.createLogErr = nil
		run, logs, err := l.createCheckLogs([]func(int) string{setup, baseline})
		if err != nil || run != 2 {
			t.Errorf("the retry: createCheckLogs = %d, %v", run, err)
		}
		for _, c := range logs {
			c.close()
		}
	})
}

func TestPrepareCommandsForResolvesNamesAndCopiesTheArgv(t *testing.T) {
	cfg := pipelineConfig(t, func(c *config.Config) {
		c.Commands["many"] = config.Command{Argv: make([]string, maxCommandArgv+1)}
		c.Commands["nul"] = config.Command{Argv: []string{"sh", "-c", "a\x00b"}}
		c.Commands["bad-utf8"] = config.Command{Argv: []string{"sh", "-c", "a\xffb"}}
	})
	for i := range cfg.Commands["many"].Argv {
		cfg.Commands["many"].Argv[i] = "x"
	}
	l := &loop{policy: cfg}

	got, err := l.commandsFor([]string{"lint", "unit-tests"})
	if err != nil || len(got) != 2 || got[0].name != "lint" || got[1].name != "unit-tests" {
		t.Fatalf("commandsFor = %+v, %v", got, err)
	}
	got[0].argv[0] = "changed"
	if cfg.Commands["lint"].Argv[0] != "sh" {
		t.Error("the argument vector of the policy was changed through the copy")
	}
	if got, err := l.commandsFor(nil); err != nil || len(got) != 0 {
		t.Errorf("commandsFor(nil) = %+v, %v", got, err)
	}

	_, err = l.commandsFor([]string{"missing", "many", "nul", "bad-utf8", "lint"})
	if err == nil {
		t.Fatal("commandsFor accepted commands that cannot be run")
	}
	for _, text := range []string{`no command "missing"`, `"many" cannot be run`, "257 elements", `"nul"`, "NUL byte", `"bad-utf8"`, "not valid UTF-8"} {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("the error does not mention %q:\n%v", text, err)
		}
	}
}

// evidenceFile records every way that a command can end in a record that
// validates, and refuses a record that cannot be valid.
func TestPrepareEvidenceFileRecordsEveryOutcome(t *testing.T) {
	const dir = "verification/baseline/0001/unit-tests"
	start := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	end := start.Add(3 * time.Second)
	base := domain.CommitID(strings.Repeat("a", 40))
	input := func(res verification.Result) evidenceInput {
		return evidenceInput{
			kind: artifact.CheckKindBaseline, workspace: "/work/integration",
			target: artifact.CheckTarget{Commit: base, Tree: domain.TreeID(strings.Repeat("b", 40))},
			run: commandRun{
				name: "unit-tests", argv: []string{"sh", "-c", "exit 0"}, dir: dir, timeout: time.Hour, result: res,
				stdout: storage.LogStats{Bytes: 12}, stderr: storage.LogStats{Bytes: 3, Dropped: 4},
			},
		}
	}
	ran := verification.Result{StartedAt: start, EndedAt: end, ExitCode: -1}
	for _, c := range []struct {
		name   string
		mod    func(*verification.Result, *evidenceInput)
		want   artifact.CheckOutcome
		passed bool
		check  func(*testing.T, artifact.CheckEvidence)
	}{
		{"exited 0", func(r *verification.Result, _ *evidenceInput) { r.Outcome, r.ExitCode = verification.OutcomeExited, 0 }, artifact.CheckOutcomeExited, true,
			func(t *testing.T, e artifact.CheckEvidence) {
				if e.ExitCode == nil || *e.ExitCode != 0 {
					t.Errorf("exit code %v, want a recorded 0", e.ExitCode)
				}
			}},
		{"exited 3", func(r *verification.Result, _ *evidenceInput) { r.Outcome, r.ExitCode = verification.OutcomeExited, 3 }, artifact.CheckOutcomeExited, false, nil},
		{"signaled", func(r *verification.Result, _ *evidenceInput) {
			r.Outcome, r.Signal = verification.OutcomeSignaled, "SIGSEGV"
		}, artifact.CheckOutcomeSignaled, false,
			func(t *testing.T, e artifact.CheckEvidence) {
				if e.ExitCode != nil || e.Signal != "SIGSEGV" {
					t.Errorf("exit code %v, signal %q", e.ExitCode, e.Signal)
				}
			}},
		{"timed out after exiting 0 on the stop", func(r *verification.Result, _ *evidenceInput) {
			r.Outcome, r.ExitCode = verification.OutcomeTimedOut, 0
		}, artifact.CheckOutcomeTimedOut, false, nil},
		{"cut by the Phase limit", func(r *verification.Result, in *evidenceInput) {
			r.Outcome, r.Signal = verification.OutcomeCut, "SIGKILL"
			in.cutBy = artifact.CancelCausePhaseTimeLimit
		}, artifact.CheckOutcomeCut, false,
			func(t *testing.T, e artifact.CheckEvidence) {
				if e.CutBy != string(artifact.CancelCausePhaseTimeLimit) {
					t.Errorf("cutBy %q", e.CutBy)
				}
			}},
		{"cancelled", func(r *verification.Result, _ *evidenceInput) {
			r.Outcome, r.Signal = verification.OutcomeCancelled, "SIGINT"
		}, artifact.CheckOutcomeCancelled, false, nil},
		{"not started", func(r *verification.Result, _ *evidenceInput) {
			*r = verification.Result{Outcome: verification.OutcomeNotStarted, ExitCode: -1, Detail: "the command could not be started"}
		}, artifact.CheckOutcomeNotStarted, false,
			func(t *testing.T, e artifact.CheckEvidence) {
				if !e.StartedAt.IsZero() || !e.EndedAt.IsZero() || e.ExitCode != nil {
					t.Errorf("times %s %s, exit code %v", e.StartedAt, e.EndedAt, e.ExitCode)
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			res := ran
			in := input(res)
			c.mod(&res, &in)
			in.run.result = res
			f, err := evidenceFile(in)
			if err != nil {
				t.Fatal(err)
			}
			if f.Path != dir+"/evidence.json" {
				t.Errorf("the path is %s", f.Path)
			}
			ev, err := artifact.DecodeCheckEvidence(f.Data)
			if err != nil {
				t.Fatalf("the record does not decode: %v\n%s", err, f.Data)
			}
			if ev.Outcome != c.want || ev.Passed() != c.passed || ev.Command != "unit-tests" || ev.Timeout != "1h0m0s" {
				t.Errorf("outcome %s, passed %v, command %s, timeout %s", ev.Outcome, ev.Passed(), ev.Command, ev.Timeout)
			}
			if ev.Logs.Stdout.Bytes != 12 || ev.Logs.Stderr.Bytes != 3 || ev.Logs.Stderr.Dropped != 4 ||
				ev.Logs.Stdout.Path != dir+"/stdout.log" || ev.Logs.Stderr.Path != dir+"/stderr.log" {
				t.Errorf("the logs are %+v", ev.Logs)
			}
			if c.check != nil {
				c.check(t, ev)
			}
		})
	}

	t.Run("a cut command without the limit that cut it is refused", func(t *testing.T) {
		res := ran
		res.Outcome = verification.OutcomeCut
		if _, err := evidenceFile(input(res)); err == nil || !strings.Contains(err.Error(), "unit-tests") {
			t.Errorf("evidenceFile: %v", err)
		}
	})
	t.Run("a command that cannot be recorded is refused", func(t *testing.T) {
		res := ran
		res.Outcome, res.ExitCode = verification.OutcomeExited, 0
		in := input(res)
		in.run.argv = slices.Repeat([]string{"x"}, maxCommandArgv+1)
		if _, err := evidenceFile(in); err == nil {
			t.Error("evidenceFile accepted an argument vector that is too long")
		}
	})
}
