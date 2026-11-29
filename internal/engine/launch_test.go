package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/fsm"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/roles"
)

// The launch path of the engine with the fake runtime: the request that
// StartAttempt builds from the frozen sources, the Turn logs, the Turn records,
// cancellation, usage and retries (SPEC §10, §11, §12; R-RUN-02, R-RUN-05 to
// R-RUN-07, R-RUN-10, R-RUN-20, R-PROC-05, R-PER-08, R-PER-09, R-REC-01,
// R-REC-05, R-CTX-01, R-MAN-03, R-MAN-04, R-ERR-05, R-BUD-02, R-BUD-03, R-CLI-05,
// R-CLI-06, R-WS-05; T-05, T-08).

// readyRun creates a Run in Executing whose Phases are Ready, so that
// StartAttempt can launch for them.
func readyRun(t *testing.T, v *env, phases ...domain.PhaseID) *Run {
	t.Helper()
	run := v.create()
	driveToExecuting(t, run, phases...)
	for _, p := range phases {
		readyPhase(t, run, p)
	}
	return run
}

// startAndAwait starts the Attempt and waits for its end.
func startAndAwait(t *testing.T, run *Run, spec AttemptSpec) (domain.AttemptID, projection.Attempt) {
	t.Helper()
	id, err := run.startAttempt(testCtx(t), spec)
	if err != nil {
		t.Fatalf("StartAttempt: %v", err)
	}
	a, err := run.AwaitAttempt(testCtx(t), id)
	if err != nil {
		t.Fatalf("AwaitAttempt: %v", err)
	}
	return id, a
}

// onlyCall returns the one call that the runtime saw.
func onlyCall(t *testing.T, rt *fake.Runtime) fake.Call {
	t.Helper()
	calls := rt.Calls()
	if len(calls) != 1 {
		t.Fatalf("the runtime saw %d calls, want 1", len(calls))
	}
	return calls[0]
}

// readBinding decodes attempt.json of an Attempt.
func readBinding(t *testing.T, runDir string, id domain.AttemptID) artifact.AttemptBinding {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.AttemptBindingPath(id))))
	if err != nil {
		t.Fatal(err)
	}
	b, err := artifact.DecodeAttemptBinding(data)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func agentSettings(settings string) string {
	return agentsJSON(map[domain.Role]string{domain.RoleImplementer: settings})
}

// ---------------------------------------------------------------------------
// The request
// ---------------------------------------------------------------------------

func TestLaunchRequestComesFromTheFrozenSources(t *testing.T) {
	t.Run("the spec decides the model and the effort, else the policy", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		v.cfg = configWith(t, agentSettings(`"model": "policy-model", "effort": {"mode": "fixed", "value": "high"}`))
		run := readyRun(t, v, phase1, phase2)

		first, _ := startAndAwait(t, run, implementerSpec(t, phase1))
		spec := implementerSpec(t, phase2)
		spec.Model, spec.Effort = "spec-model", "low"
		second, _ := startAndAwait(t, run, spec)

		calls := rt.Calls()
		if len(calls) != 2 {
			t.Fatalf("%d calls", len(calls))
		}
		if r := calls[0].Request; r.Model != "policy-model" || r.Effort != "high" {
			t.Errorf("without a spec the request has model %q and effort %q", r.Model, r.Effort)
		}
		if r := calls[1].Request; r.Model != "spec-model" || r.Effort != "low" {
			t.Errorf("the spec's model %q and effort %q did not win", r.Model, r.Effort)
		}
		// The binding records what was resolved, because that is what the Attempt ran with.
		runDir := v.runDir(run.ID())
		if b := readBinding(t, runDir, first); b.Model != "policy-model" || b.Effort != "high" || b.Runtime != "fake" {
			t.Errorf("binding of the first Attempt %+v", b)
		}
		if b := readBinding(t, runDir, second); b.Model != "spec-model" || b.Effort != "low" {
			t.Errorf("binding of the second Attempt %+v", b)
		}
		if rec := readTurnRecord(t, runDir, first); rec.Request.Model != "policy-model" || rec.Request.Effort != "high" {
			t.Errorf("the Turn record has the request %+v", rec.Request)
		}
	})

	t.Run("an adaptive effort and an unset model leave the choice to the host", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		v.cfg = configWith(t, agentSettings(`"effort": {"mode": "adaptive", "decidedBy": "planner"}`))
		run := readyRun(t, v, phase1)
		startAndAwait(t, run, implementerSpec(t, phase1))
		if r := onlyCall(t, rt).Request; r.Model != "" || r.Effort != "" {
			t.Errorf("the request has model %q and effort %q, want the host's defaults", r.Model, r.Effort)
		}
	})

	t.Run("the role definition is the frozen copy, not the embedded one", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		defs := roles.Definitions()
		for i, d := range defs {
			defs[i].Content = fmt.Appendf(nil, "# frozen %s\r\n役割\nno trailing newline", d.Role)
		}
		run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: v.cfg, Roles: defs})
		if err != nil {
			t.Fatal(err)
		}
		closeAtEnd(t, run)
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		startAndAwait(t, run, implementerSpec(t, phase1))

		got := onlyCall(t, rt).Request.RoleDefinition
		want := []byte("# frozen implementer\r\n役割\nno trailing newline")
		if !bytes.Equal(got, want) {
			t.Errorf("the request carries the role definition %q, want %q", got, want)
		}
		frozen, err := os.ReadFile(filepath.Join(v.runDir(run.ID()), filepath.FromSlash(domain.RoleDefinitionPath(domain.RoleImplementer))))
		if err != nil || !bytes.Equal(frozen, got) {
			t.Errorf("the frozen copy is %q (%v)", frozen, err)
		}
		for _, other := range roles.Definitions() {
			if other.Role == domain.RoleImplementer && bytes.Equal(other.Content, got) {
				t.Error("the request carries the embedded definition")
			}
		}
	})

	t.Run("a frozen role definition that was changed is refused, with nothing committed", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := readyRun(t, v, phase1)
		runDir := v.runDir(run.ID())
		path := filepath.Join(runDir, filepath.FromSlash(domain.RoleDefinitionPath(domain.RoleImplementer)))
		if err := os.WriteFile(path, []byte("# edited behind the engine's back\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := fileSet(t, runDir)
		_, err := run.startAttempt(testCtx(t), implementerSpec(t, phase1))
		requireIs(t, err, storage.ErrArtifactMismatch)
		sameFiles(t, "a refused StartAttempt", before, fileSet(t, runDir))
		if rt.Starts() != 0 {
			t.Errorf("the runtime was started %d times", rt.Starts())
		}
		if ph, _ := stateOf(t, run).Phase(1, phase1); ph.State != domain.PhaseStateReady {
			t.Errorf("the Phase is %s, want Ready", ph.State)
		}
	})

	t.Run("the output schema is the contract of the Implementer", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := readyRun(t, v, phase1)
		startAndAwait(t, run, implementerSpec(t, phase1))
		if got := onlyCall(t, rt).Request.OutputSchema; got != artifact.ImplementationResultSchema || got == "" {
			t.Errorf("the request carries the schema %q", got)
		}
	})

	t.Run("the timeouts come from the frozen policy", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		v.cfg = configWith(t, `"execution": {"turnTimeout": "20m", "startupTimeout": "30s", "cancelGracePeriod": "3s"}`)
		run := readyRun(t, v, phase1)
		id, _ := startAndAwait(t, run, implementerSpec(t, phase1))
		want := agent.Timeouts{Turn: 20 * time.Minute, Startup: 30 * time.Second, Grace: 3 * time.Second}
		if got := onlyCall(t, rt).Request.Timeouts; got != want {
			t.Errorf("the request carries the timeouts %+v, want %+v", got, want)
		}
		if r := readTurnRecord(t, v.runDir(run.ID()), id).Request; r.TurnTimeout != "20m0s" || r.StartupTimeout != "30s" || r.GracePeriod != "3s" {
			t.Errorf("the Turn record has the request %+v", r)
		}
	})

	t.Run("the customization comes from the manifest, and the role may not delegate", func(t *testing.T) {
		for _, tc := range []struct {
			name, settings string
			want           domain.Customization
		}{
			{"the default", ``, domain.CustomizationInherit},
			{"isolated", `"hostCustomization": "isolated"`, domain.CustomizationIsolated},
			{"inherit", `"hostCustomization": "inherit"`, domain.CustomizationInherit},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rt := completing(t)
				v := newEnv(t, rt)
				if tc.settings != "" {
					v.cfg = configWith(t, agentSettings(tc.settings))
				}
				run := readyRun(t, v, phase1)
				id, _ := startAndAwait(t, run, implementerSpec(t, phase1))
				r := onlyCall(t, rt).Request
				if r.Customization != tc.want || r.MayDelegate {
					t.Errorf("the request has customization %q and MayDelegate %v", r.Customization, r.MayDelegate)
				}
				m := readManifest(t, v.runDir(run.ID()))
				if got := agentRecord(t, m, domain.RoleImplementer).HostCustomization; got != tc.want {
					t.Errorf("the manifest records %q", got)
				}
				rec := readTurnRecord(t, v.runDir(run.ID()), id)
				if rec.Request.Customization != tc.want || !slices.Equal(rec.Request.DelegationToolsRemoved, []string{"fake-delegate"}) {
					t.Errorf("the Turn record has the request %+v", rec.Request)
				}
			})
		}
	})

	t.Run("the variables and the arguments come from agents.<role>", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		v.cfg = configWith(t, agentSettings(`"env": ["LAUNCH_VAR_B", "LAUNCH_VAR_A"], "args": ["--fake-extra", "--fake-more", "x"]`))
		run := readyRun(t, v, phase1)
		id, _ := startAndAwait(t, run, implementerSpec(t, phase1))
		r := onlyCall(t, rt).Request
		if !slices.Equal(r.Env, []string{"LAUNCH_VAR_B", "LAUNCH_VAR_A"}) || !slices.Equal(r.ExtraArgs, []string{"--fake-extra", "--fake-more", "x"}) {
			t.Errorf("the request has Env %v and ExtraArgs %v", r.Env, r.ExtraArgs)
		}
		// The Turn record keeps the names, sorted, which the record requires.
		if rec := readTurnRecord(t, v.runDir(run.ID()), id); !slices.Equal(rec.Request.Environment, []string{"LAUNCH_VAR_A", "LAUNCH_VAR_B"}) {
			t.Errorf("the Turn record has the environment %v", rec.Request.Environment)
		}
	})

	t.Run("the workspace and the session are the ones that the Attempt was given", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := readyRun(t, v, phase1)
		spec := implementerSpec(t, phase1)
		spec.Instructions = "do the thing"
		id, a := startAndAwait(t, run, spec)
		r := onlyCall(t, rt).Request
		if r.Workspace != spec.Workspace || r.Instructions != "do the thing" || r.Role != domain.RoleImplementer ||
			r.SessionID == "" || r.SessionID != a.SessionID {
			t.Errorf("the request %+v for the Attempt %+v", r, a)
		}
		if b := readBinding(t, v.runDir(run.ID()), id); b.Workspace != spec.Workspace || b.SessionID != r.SessionID {
			t.Errorf("the binding %+v", b)
		}
	})
}

func TestLaunchMayDelegate(t *testing.T) {
	agentWith := func(subagents string) *config.Agent { return &config.Agent{Subagents: subagents} }
	for _, tc := range []struct {
		role     domain.Role
		settings *config.Agent
		want     bool
	}{
		{domain.RoleImplementer, nil, false},
		{domain.RoleImplementer, agentWith(""), false},
		{domain.RoleImplementer, agentWith("none"), false},
		{domain.RoleImplementer, agentWith("readOnly"), false}, // validation refuses it; the check agrees
		{domain.RoleCoordinator, agentWith("readOnly"), false},
		{domain.RolePlanner, nil, false},
		{domain.RolePlanner, agentWith("none"), false},
		{domain.RolePlanner, agentWith("readOnly"), true},
		{domain.RoleEvaluator, agentWith("readOnly"), true},
		{domain.RoleEvaluator, agentWith("none"), false},
	} {
		if got := mayDelegate(tc.role, tc.settings); got != tc.want {
			t.Errorf("mayDelegate(%s, %+v) = %v, want %v", tc.role, tc.settings, got, tc.want)
		}
	}
}

// R-BUD-02: the per-Turn caps are passed from the limits in force, and the Turn
// record says which of them the host applied.
func TestLaunchCapsAreRecordedWithTheirAppliedFlags(t *testing.T) {
	noCaps := fakeDescription()
	noCaps.Capabilities.StepCap, noCaps.Capabilities.CostCap = false, false
	stepsOnly := fakeDescription()
	stepsOnly.Capabilities.CostCap = false

	tests := []struct {
		name     string
		desc     agent.Description
		settings string
		limits   agent.TurnLimits
		caps     []artifact.CapRecord
	}{
		{"both supported", fakeDescription(), `"execution": {"maxAgentSteps": 5, "maxTurnCostUsd": 0.5}`,
			agent.TurnLimits{MaxAgentSteps: 5, MaxTurnCostUSD: 0.5}, []artifact.CapRecord{
				{Limit: domain.LimitMaxAgentSteps, Value: "5", Applied: true},
				{Limit: domain.LimitMaxTurnCostUSD, Value: "0.5", Applied: true},
			}},
		{"only the step cap supported", stepsOnly, `"execution": {"maxAgentSteps": 5, "maxTurnCostUsd": 0.5}`,
			agent.TurnLimits{MaxAgentSteps: 5, MaxTurnCostUSD: 0.5}, []artifact.CapRecord{
				{Limit: domain.LimitMaxAgentSteps, Value: "5", Applied: true},
				{Limit: domain.LimitMaxTurnCostUSD, Value: "0.5", Applied: false},
			}},
		{"neither supported", noCaps, `"execution": {"maxAgentSteps": 5, "maxTurnCostUsd": 0.5}`,
			agent.TurnLimits{MaxAgentSteps: 5, MaxTurnCostUSD: 0.5}, []artifact.CapRecord{
				{Limit: domain.LimitMaxAgentSteps, Value: "5", Applied: false},
				{Limit: domain.LimitMaxTurnCostUSD, Value: "0.5", Applied: false},
			}},
		{"only the cost cap set", fakeDescription(), `"execution": {"maxTurnCostUsd": 2}`,
			agent.TurnLimits{MaxTurnCostUSD: 2}, []artifact.CapRecord{
				{Limit: domain.LimitMaxTurnCostUSD, Value: "2", Applied: true},
			}},
		{"no cap set", fakeDescription(), `"execution": {"maxPhaseRetries": 3}`, agent.TurnLimits{}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			output := validOutput(t)
			rt := fakeRuntimeFor(tc.desc, func(fake.Call) fake.Behavior { return fake.Behavior{Output: output} })
			v := newEnv(t, rt)
			v.cfg = configWith(t, tc.settings)
			run := readyRun(t, v, phase1)
			id, _ := startAndAwait(t, run, implementerSpec(t, phase1))
			if got := onlyCall(t, rt).Request.Limits; got != tc.limits {
				t.Errorf("the request carries the limits %+v, want %+v", got, tc.limits)
			}
			if got := readTurnRecord(t, v.runDir(run.ID()), id).Request.Caps; !reflect.DeepEqual(got, tc.caps) {
				t.Errorf("the Turn record has the caps %+v, want %+v", got, tc.caps)
			}
		})
	}
}

// A policy amendment applies to the next Attempt: the limits come from the
// projected state, not from the frozen policy (SPEC §6.3).
func TestLaunchLimitsFollowAPolicyAmendment(t *testing.T) {
	rt := completing(t)
	v := newEnv(t, rt)
	run := readyRun(t, v, phase1, phase2)
	runDir := v.runDir(run.ID())
	startAndAwait(t, run, implementerSpec(t, phase1))
	before := fileSet(t, runDir)

	mustPropose(t, run, domain.RunSuspended{To: domain.RunStateBlocked, Reason: domain.SuspendReasonLimitReached, ResumeState: domain.RunStateExecuting})
	mustPropose(t, run, domain.PolicyAmended{Changes: []domain.LimitChange{
		{Limit: domain.LimitMaxAgentSteps, Previous: "unlimited", New: "7"},
		{Limit: domain.LimitMaxTurnCostUSD, Previous: "unlimited", New: "0.25"},
	}})
	mustPropose(t, run, domain.RunResumed{To: domain.RunStateExecuting})
	second, _ := startAndAwait(t, run, implementerSpec(t, phase2))

	calls := rt.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls", len(calls))
	}
	if got := calls[0].Request.Limits; got != (agent.TurnLimits{}) {
		t.Errorf("before the amendment the limits are %+v", got)
	}
	if got, want := calls[1].Request.Limits, (agent.TurnLimits{MaxAgentSteps: 7, MaxTurnCostUSD: 0.25}); got != want {
		t.Errorf("after the amendment the limits are %+v, want %+v", got, want)
	}
	wantCaps := []artifact.CapRecord{
		{Limit: domain.LimitMaxAgentSteps, Value: "7", Applied: true},
		{Limit: domain.LimitMaxTurnCostUSD, Value: "0.25", Applied: true},
	}
	if got := readTurnRecord(t, runDir, second).Request.Caps; !reflect.DeepEqual(got, wantCaps) {
		t.Errorf("the Turn record has the caps %+v, want %+v", got, wantCaps)
	}
	// The frozen policy stays as it was written.
	after := fileSet(t, runDir)
	if !bytes.Equal(before[domain.PolicyPath], after[domain.PolicyPath]) {
		t.Error("the amendment rewrote policy.json")
	}
}

// ---------------------------------------------------------------------------
// The workspace
// ---------------------------------------------------------------------------

func TestLaunchRefusesAnInvalidWorkspace(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "a-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, workspace string
	}{
		{"none", ""},
		{"a relative path", "relative/dir"},
		{"the current directory", "."},
		{"a missing directory", filepath.Join(base, "missing")},
		{"a path that is not clean (dot-dot)", base + "/sub/../"},
		{"a path that is not clean (trailing slash)", base + "/"},
		{"a path that is not clean (double slash)", strings.Replace(base, "/", "//", 1)},
		{"a regular file", file},
		{"a path below a regular file", filepath.Join(file, "dir")},
		{"invalid UTF-8", base + "/\xff"},
		{"a path that is too long", "/" + strings.Repeat("d", maxWorkspaceBytes)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := completing(t)
			v := newEnv(t, rt)
			run := readyRun(t, v, phase1)
			runDir := v.runDir(run.ID())
			before := fileSet(t, runDir)
			events := len(readEvents(t, runDir))
			spec := implementerSpec(t, phase1)
			spec.Workspace = tc.workspace
			_, err := run.startAttempt(testCtx(t), spec)
			requireIs(t, err, ErrInvalidAttemptSpec)
			sameFiles(t, "a refused StartAttempt", before, fileSet(t, runDir))
			if got := len(readEvents(t, runDir)); got != events {
				t.Errorf("the journal has %d events, was %d", got, events)
			}
			if rt.Starts() != 0 {
				t.Errorf("the runtime was started %d times", rt.Starts())
			}
			if ph, _ := stateOf(t, run).Phase(1, phase1); ph.State != domain.PhaseStateReady {
				t.Errorf("the Phase is %s, want Ready", ph.State)
			}
		})
	}

	t.Run("a missing directory also reports the operating-system error", func(t *testing.T) {
		v := newEnv(t, completing(t))
		run := readyRun(t, v, phase1)
		spec := implementerSpec(t, phase1)
		spec.Workspace = filepath.Join(base, "missing")
		_, err := run.startAttempt(testCtx(t), spec)
		requireIs(t, err, fs.ErrNotExist)
	})

	t.Run("a symbolic link to a directory is a directory", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := readyRun(t, v, phase1)
		link := filepath.Join(base, "link")
		if err := os.Symlink(t.TempDir(), link); err != nil {
			t.Fatal(err)
		}
		spec := implementerSpec(t, phase1)
		spec.Workspace = link
		startAndAwait(t, run, spec)
		if got := onlyCall(t, rt).Request.Workspace; got != link {
			t.Errorf("the request carries the workspace %q, want %q", got, link)
		}
	})
}

// ---------------------------------------------------------------------------
// The Turn logs
// ---------------------------------------------------------------------------

// R-PER-08: the cap of a log is explicit in the Turn record, and the bytes
// beyond it are counted.
func TestLogCapIsExplicitInTheTurnRecord(t *testing.T) {
	stdout := bytes.Repeat([]byte("0123456789"), 10)
	output := validOutput(t)
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Output: output, Stdout: stdout, Stderr: []byte("short")}
	})
	v := newEnv(t, rt, func(o *Options) { o.MaxLogBytes = 16 })
	run := readyRun(t, v, phase1)
	runDir := v.runDir(run.ID())
	id, a := startAndAwait(t, run, implementerSpec(t, phase1))
	if a.State != domain.AttemptStateFinished {
		t.Fatalf("the Attempt is %s: a full log must not fail the Turn", a.State)
	}
	rec := readTurnRecord(t, runDir, id)
	if l := rec.Logs.Stdout; l.Bytes != 16 || l.Dropped != 84 {
		t.Errorf("stdout.log: %+v, want 16 bytes and 84 dropped", l)
	}
	if l := rec.Logs.Stderr; l.Bytes != 5 || l.Dropped != 0 {
		t.Errorf("stderr.log: %+v, want 5 bytes and none dropped", l)
	}
	if got := readTurnLog(t, runDir, id, domain.LogStdout); !bytes.Equal(got, stdout[:16]) {
		t.Errorf("stdout.log holds %q, want the first 16 bytes", got)
	}
}

// The logs are created after AttemptScheduled is committed and before the
// runtime is called, and they are not artifacts (R-REC-01, R-CTX-01).
func TestLogsExistBeforeTheRuntimeIsCalled(t *testing.T) {
	var runDir string
	type observation struct {
		lastEvent  string
		logs       []string
		writers    bool
		bindingSet bool
	}
	var seen observation
	output := validOutput(t)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior {
		journal, _ := os.ReadFile(filepath.Join(runDir, domain.EventsPath))
		lines := strings.Split(strings.TrimSuffix(string(journal), "\n"), "\n")
		if i := strings.Index(lines[len(lines)-1], `"type":"`); i >= 0 {
			seen.lastEvent = strings.SplitN(lines[len(lines)-1][i+len(`"type":"`):], `"`, 2)[0]
		}
		entries, _ := os.ReadDir(filepath.Join(runDir, "attempts"))
		for _, e := range entries {
			if domain.AttemptID(e.Name()) == plannerAttempt {
				continue
			}
			dir := filepath.Join(runDir, "attempts", e.Name(), "turns", "0001")
			logs, _ := os.ReadDir(dir)
			for _, l := range logs {
				seen.logs = append(seen.logs, l.Name())
			}
			_, err := os.Stat(filepath.Join(runDir, "attempts", e.Name(), "attempt.json"))
			seen.bindingSet = err == nil
		}
		seen.writers = c.Request.Stdout != nil && c.Request.Stderr != nil
		return fake.Behavior{Output: output}
	})
	v := newEnv(t, rt)
	run := readyRun(t, v, phase1)
	runDir = v.runDir(run.ID())
	startAndAwait(t, run, implementerSpec(t, phase1))
	if seen.lastEvent != "AttemptScheduled" {
		t.Errorf("the last event when the runtime was called is %q, want AttemptScheduled", seen.lastEvent)
	}
	slices.Sort(seen.logs)
	if !slices.Equal(seen.logs, []string{"events.jsonl", "stderr.log", "stdout.log"}) || !seen.writers || !seen.bindingSet {
		t.Errorf("when the runtime was called: logs %v, writers %v, binding %v", seen.logs, seen.writers, seen.bindingSet)
	}

	// No log is an artifact: no event refers to one and the state registers none.
	for _, ref := range stateOf(t, run).Artifacts {
		if domain.IsTurnLogPath(ref.Path) {
			t.Errorf("the log %s is registered as an artifact", ref.Path)
		}
	}
}

// A log that cannot be created stops the Run handle, with the Attempt still
// Scheduled and nothing launched (the Attempt is reported as uncertain by the
// next Open).
func TestLogCreationFailureStopsTheRunHandle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failing string
		created []string
	}{
		{"the first log", "stdout.log", nil},
		{"the last log", "events.jsonl", []string{"stderr.log", "stdout.log"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := completing(t)
			v := newEnv(t, rt, func(o *Options) {
				o.createLogErr = func(rel string) error {
					if strings.HasSuffix(rel, "/"+tc.failing) {
						return errors.New("the disk is full")
					}
					return nil
				}
			})
			run := readyRun(t, v, phase1)
			runDir := v.runDir(run.ID())
			_, err := run.startAttempt(testCtx(t), implementerSpec(t, phase1))
			requireIs(t, err, ErrRunFailed)
			if rt.Starts() != 0 {
				t.Errorf("the runtime was started %d times", rt.Starts())
			}
			if _, err := run.State(testCtx(t)); !errors.Is(err, ErrRunFailed) {
				t.Errorf("State after the failure: %v", err)
			}
			if _, err := run.startAttempt(testCtx(t), implementerSpec(t, phase1)); !errors.Is(err, ErrRunFailed) {
				t.Errorf("a second StartAttempt: %v", err)
			}
			if err := run.Close(testCtx(t)); err != nil {
				t.Fatal(err)
			}

			// The journal holds the launch intent and nothing after it.
			types := eventTypes(t, runDir)
			if last := types[len(types)-1]; last != domain.EventAttemptScheduled {
				t.Errorf("the last event is %s, want AttemptScheduled", last)
			}
			reopened, rep := v.open(v.another(), run.ID(), OpenParams{})
			ids := attemptsOfRole(stateOf(t, reopened), domain.RoleImplementer)
			if len(ids) != 1 || !slices.Equal(rep.UncertainAttempts, ids) {
				t.Fatalf("the Implementer Attempts are %v and the uncertain ones %v", ids, rep.UncertainAttempts)
			}
			if a, _ := stateOf(t, reopened).Attempt(ids[0]); a.State != domain.AttemptStateScheduled {
				t.Errorf("the Attempt is %s, want Scheduled", a.State)
			}
			turnDir := filepath.Join(runDir, filepath.FromSlash(domain.TurnDir(ids[0], 1)))
			entries, err := os.ReadDir(turnDir)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			if !slices.Equal(names, tc.created) {
				t.Errorf("the Turn directory holds %v, want %v", names, tc.created)
			}
			if rt.Starts() != 0 {
				t.Errorf("Open launched something: %d starts", rt.Starts())
			}
		})
	}
}

// Agent events are lines of events.jsonl whatever the runtime sends as data: a
// value that is not a JSON object is left out of the line, and the line stays
// one line.
func TestLogEventLinesAreAlwaysOneLine(t *testing.T) {
	at := time.Date(2026, 11, 28, 9, 30, 0, 0, time.UTC)
	output := validOutput(t)
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Output: output, Events: []agent.Event{
			{Kind: agent.EventLaunched, Time: at, Data: []byte("{\n  \"pid\": 1,\n  \"nested\": {\"a\": [1, 2]}\n}\n")},
			{Kind: agent.EventToolUse, Time: at, Data: []byte(`"not an object"`)},
			{Kind: agent.EventResult, Time: at, Data: []byte(`{"broken":`)},
			{Kind: agent.EventAPIRetry, Time: at, Data: []byte(`{"a":1,"a":2}`)},
			{Kind: agent.EventHostRecord, Time: at},
			{Kind: agent.EventKind("bad\xffkind"), Time: at, Data: []byte(`{"x":true}`)},
			{Kind: agent.EventSessionStarted, Time: at, Data: []byte(`{"sessionId":"host-reported-1"}`)},
			{Kind: agent.EventExited, Time: at, Data: []byte(`{"exitCode":0}`)},
		}}
	})
	v := newEnv(t, rt)
	run := readyRun(t, v, phase1)
	id, a := startAndAwait(t, run, implementerSpec(t, phase1))
	raw := readTurnLog(t, v.runDir(run.ID()), id, domain.LogEvents)
	if got := bytes.Count(raw, []byte("\n")); got != 8 || raw[len(raw)-1] != '\n' {
		t.Fatalf("events.jsonl has %d lines, want 8:\n%s", got, raw)
	}
	lines := eventLines(t, v.runDir(run.ID()), id)
	wantData := []any{
		map[string]any{"pid": float64(1), "nested": map[string]any{"a": []any{float64(1), float64(2)}}},
		nil, nil, nil, nil,
		map[string]any{"x": true},
		map[string]any{"sessionId": "host-reported-1"},
		map[string]any{"exitCode": float64(0)},
	}
	for i, line := range lines {
		if !reflect.DeepEqual(line["data"], wantData[i]) {
			t.Errorf("line %d has the data %#v, want %#v", i+1, line["data"], wantData[i])
		}
		if _, has := line["data"]; has != (wantData[i] != nil) {
			t.Errorf("line %d: the data member is present: %v", i+1, has)
		}
		wantSession := string(a.SessionID)
		if i >= 6 { // after the host reported its session
			wantSession = "host-reported-1"
		}
		if line["sessionId"] != wantSession {
			t.Errorf("line %d has the session %v, want %v", i+1, line["sessionId"], wantSession)
		}
	}
	if kind, _ := lines[5]["kind"].(string); !strings.Contains(kind, "kind") || strings.Contains(kind, "\xff") {
		t.Errorf("the kind with invalid UTF-8 became %q", kind)
	}
}

// A Turn log is never read back and never verified: Open accepts a Run whose
// logs were changed or removed, because nothing in the state depends on them.
func TestLogsAreNeverVerifiedByOpen(t *testing.T) {
	output := validOutput(t)
	rt := fakeRuntime(func(fake.Call) fake.Behavior { return fake.Behavior{Output: output, Stdout: []byte("raw output\n")} })
	v := newEnv(t, rt)
	run := readyRun(t, v, phase1)
	runDir := v.runDir(run.ID())
	id, _ := startAndAwait(t, run, implementerSpec(t, phase1))
	live := stateOf(t, run)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	turnDir := filepath.Join(runDir, filepath.FromSlash(domain.TurnDir(id, 1)))
	if err := os.Remove(filepath.Join(turnDir, "stdout.log")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(turnDir, "stderr.log"), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(turnDir, "events.jsonl")); err != nil {
		t.Fatal(err)
	}
	reopened, rep := v.open(v.eng, run.ID(), OpenParams{})
	if rep.SnapshotRebuilt || len(rep.UncertainAttempts) != 0 {
		t.Errorf("Open reports %+v", rep)
	}
	equalStates(t, "the reopened state against the live state", live, stateOf(t, reopened))
	if rt.Starts() != 1 {
		t.Errorf("the runtime was started %d times", rt.Starts())
	}
}

// ---------------------------------------------------------------------------
// Retries
// ---------------------------------------------------------------------------

// R-ERR-05 and R-REC-05: a per-Turn cap ends the Attempt as failed with
// TurnLimitReached while the Run stays where it is; a retry is a new Attempt
// with its own ID, directory and logs, and nothing of the first Attempt changes.
func TestRetryAfterATurnLimitCreatesAnotherAttemptAndKeepsTheFirst(t *testing.T) {
	output := validOutput(t)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior {
		if c.Seq == 1 {
			return fake.Behavior{Outcome: domain.OutcomeLimitReached, Stdout: []byte("first attempt output\n"), Stderr: []byte("max turns\n")}
		}
		return fake.Behavior{Output: output, Stdout: []byte("second attempt output\n")}
	})
	v := newEnv(t, rt)
	v.cfg = configWith(t, `"execution": {"maxAgentSteps": 3}`)
	run := readyRun(t, v, phase1)
	runDir := v.runDir(run.ID())

	first, a1 := startAndAwait(t, run, implementerSpec(t, phase1))
	if a1.State != domain.AttemptStateFailed || a1.ErrorClass != domain.ErrorClassTurnLimitReached || a1.Outcome != domain.OutcomeLimitReached {
		t.Fatalf("the first Attempt is %s with class %q", a1.State, a1.ErrorClass)
	}
	s := stateOf(t, run)
	if s.Run.State != domain.RunStateExecuting || len(s.Run.Suspensions) != 0 {
		t.Errorf("the Run is %s with %d suspensions: a per-Turn cap is not a Run-wide stop", s.Run.State, len(s.Run.Suspensions))
	}
	if ph, _ := s.Phase(1, phase1); ph.State != domain.PhaseStateRunning {
		t.Errorf("the Phase is %s, want Running (the engine decides nothing about it)", ph.State)
	}
	if caps := readTurnRecord(t, runDir, first).Request.Caps; len(caps) != 1 || caps[0].Limit != domain.LimitMaxAgentSteps || !caps[0].Applied {
		t.Errorf("the Turn record of the capped Turn has the caps %+v", caps)
	}
	firstDir := filepath.Join(runDir, "attempts", string(first))
	before := fileSet(t, firstDir)

	// The retry decision belongs to the driver of M1b and M3; the test makes it.
	mustPropose(t, run, domain.PhaseRecovering{Revision: 1, PhaseID: phase1, Cause: domain.PhaseRecoveryCauseAttemptFailed})
	mustPropose(t, run, domain.PhaseRetryAuthorized{Revision: 1, PhaseID: phase1})
	second, a2 := startAndAwait(t, run, implementerSpec(t, phase1))

	if a2.State != domain.AttemptStateFinished || second == first || a2.SessionID == a1.SessionID {
		t.Errorf("the second Attempt %s is %s with the session %s; the first was %s with %s", second, a2.State, a2.SessionID, first, a1.SessionID)
	}
	secondDir := filepath.Join(runDir, "attempts", string(second))
	if secondDir == firstDir {
		t.Fatal("the Attempts share a directory")
	}
	if got := readTurnLog(t, runDir, second, domain.LogStdout); string(got) != "second attempt output\n" {
		t.Errorf("the second stdout.log holds %q", got)
	}
	if got := readTurnLog(t, runDir, first, domain.LogStdout); string(got) != "first attempt output\n" {
		t.Errorf("the first stdout.log holds %q", got)
	}
	// Every file of the first Attempt is byte-identical.
	sameFiles(t, "the retry", before, fileSet(t, firstDir))
	if ph, _ := stateOf(t, run).Phase(1, phase1); ph.State != domain.PhaseStateRunning || len(ph.Attempts) != 2 {
		t.Errorf("the Phase is %s with the Attempts %v", ph.State, ph.Attempts)
	}
	if rt.Starts() != 2 {
		t.Errorf("the runtime was started %d times, want 2", rt.Starts())
	}
}

// ---------------------------------------------------------------------------
// Cancellation
// ---------------------------------------------------------------------------

func TestCancelAttemptHook(t *testing.T) {
	valid := validOutput(t)

	t.Run("a requested cancellation ends the Attempt Cancelled and discards its output", func(t *testing.T) {
		gate := make(chan struct{}) // never closed: only Cancel ends the execution
		rt := fakeRuntime(func(fake.Call) fake.Behavior {
			return fake.Behavior{Gate: gate, CancelOutput: valid, Stdout: []byte("interrupt result\n")}
		})
		v := newEnv(t, rt)
		run := readyRun(t, v, phase1)
		runDir := v.runDir(run.ID())
		id, err := run.startAttempt(testCtx(t), implementerSpec(t, phase1))
		if err != nil {
			t.Fatal(err)
		}
		waitForAttempt(t, run, id, domain.AttemptStateRunning)
		for range 2 { // asking twice is harmless
			if err := run.cancelAttempt(testCtx(t), id); err != nil {
				t.Fatalf("cancelAttempt: %v", err)
			}
		}
		a, err := run.AwaitAttempt(testCtx(t), id)
		if err != nil {
			t.Fatal(err)
		}
		if a.State != domain.AttemptStateCancelled || !a.Output.IsZero() || a.Turn.IsZero() {
			t.Fatalf("the Attempt is %s with output %+v and Turn record %+v", a.State, a.Output, a.Turn)
		}
		rec := readTurnRecord(t, runDir, id)
		if rec.Stop != domain.StopCauseCancelled || rec.CancelCause != artifact.CancelCauseRequested || !rec.OutputDiscarded ||
			rec.Outcome != domain.OutcomeInterrupted {
			t.Errorf("record %+v", rec)
		}
		if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.AttemptOutputPath(id, 1)))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a cancelled Attempt has an output file: %v", err)
		}
		if got := readTurnLog(t, runDir, id, domain.LogStdout); string(got) != "interrupt result\n" {
			t.Errorf("the raw output is not kept in stdout.log: %q", got)
		}
		equalStates(t, "Replay against the live state", stateOf(t, run), replayed(t, runDir))

		// The Attempt has ended in this handle.
		requireIs(t, run.cancelAttempt(testCtx(t), id), ErrAttemptNotRunning)
		requireIs(t, run.cancelAttempt(testCtx(t), "attempt-0000000000000000"), ErrUnknownAttempt)
	})

	t.Run("an Attempt that a crash left uncertain is not cancelled by a later handle", func(t *testing.T) {
		gate := make(chan struct{})
		rt := fakeRuntime(func(fake.Call) fake.Behavior { return fake.Behavior{Gate: gate} })
		v := newEnv(t, rt)
		run := readyRun(t, v, phase1)
		id, err := run.startAttempt(testCtx(t), implementerSpec(t, phase1))
		if err != nil {
			t.Fatal(err)
		}
		waitForAttempt(t, run, id, domain.AttemptStateRunning)
		// Close with a context that is done: the loop stops at once and drops the result.
		done, cancel := context.WithCancel(context.Background())
		cancel()
		if err := run.Close(done); !errors.Is(err, context.Canceled) {
			t.Fatalf("Close: %v", err)
		}
		reopened, rep := v.open(v.eng, run.ID(), OpenParams{})
		if !slices.Equal(rep.UncertainAttempts, []domain.AttemptID{id}) {
			t.Fatalf("the uncertain Attempts are %v", rep.UncertainAttempts)
		}
		requireIs(t, reopened.cancelAttempt(testCtx(t), id), ErrAttemptNotRunning)
		if a, _ := stateOf(t, reopened).Attempt(id); a.State != domain.AttemptStateRunning {
			t.Errorf("the Attempt is %s, want it left alone", a.State)
		}
		if rt.Starts() != 1 {
			t.Errorf("Open started the runtime again: %d starts", rt.Starts())
		}
	})

	t.Run("a cancellation that loses the race to the process's own end leaves no cause", func(t *testing.T) {
		slow := newSlowRuntime(t, valid)
		v := newEnv(t, nil, func(o *Options) { o.Runtime = slow })
		run := readyRun(t, v, phase1)
		id, err := run.startAttempt(testCtx(t), implementerSpec(t, phase1))
		if err != nil {
			t.Fatal(err)
		}
		waitForAttempt(t, run, id, domain.AttemptStateRunning)
		if err := run.cancelAttempt(testCtx(t), id); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the worker to cancel the execution", func() bool { return slow.cancels.Load() == 1 })
		close(slow.release) // the process ends on its own, with no stop cause
		a, err := run.AwaitAttempt(testCtx(t), id)
		if err != nil {
			t.Fatal(err)
		}
		if a.State != domain.AttemptStateFinished {
			t.Fatalf("the Attempt is %s: the host completed, so the Attempt is Finished", a.State)
		}
		// The record is as the engine built it: a record that had to be repaired would
		// say so in its detail.
		if rec := readTurnRecord(t, v.runDir(run.ID()), id); rec.Stop != "" || rec.CancelCause != "" || rec.OutputDiscarded || rec.Detail != "" {
			t.Errorf("record %+v: a cancel cause is allowed only for a stop that happened", rec)
		}
	})
}

// slowRuntime is a runtime whose executions end only when release is closed and
// that takes no notice of Cancel, like a process that ends on its own while the
// engine is asking it to stop.
type slowRuntime struct {
	desc    agent.Description
	output  []byte
	release chan struct{}
	cancels atomic.Int32
}

func newSlowRuntime(t *testing.T, output []byte) *slowRuntime {
	t.Helper()
	r := &slowRuntime{desc: fakeDescription(), output: output, release: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-r.release:
		default:
			close(r.release) // never leave a worker behind
		}
	})
	return r
}

func (r *slowRuntime) Describe(context.Context) (agent.Description, error) { return r.desc, nil }

func (r *slowRuntime) Start(_ context.Context, req agent.Request) (agent.Execution, error) {
	events := make(chan agent.Event)
	close(events)
	return &slowExecution{rt: r, req: req, events: events}, nil
}

func (r *slowRuntime) Resume(context.Context, domain.SessionID, agent.Request) (agent.Execution, error) {
	return nil, agent.ErrNotSupported
}

type slowExecution struct {
	rt     *slowRuntime
	req    agent.Request
	events chan agent.Event
}

func (e *slowExecution) Events() <-chan agent.Event { return e.events }

func (e *slowExecution) Wait() (agent.Result, error) {
	<-e.rt.release
	return agent.Result{
		SessionID: e.req.SessionID,
		Outcome:   domain.OutcomeCompleted,
		Output:    e.rt.output,
		Launch:    agent.Launch{Workspace: e.req.Workspace, SessionID: e.req.SessionID, Customization: e.req.Customization},
	}, nil
}

func (e *slowExecution) Cancel(context.Context) error {
	e.rt.cancels.Add(1)
	return nil
}

// ---------------------------------------------------------------------------
// Usage
// ---------------------------------------------------------------------------

func i64(v int64) *int64 { return &v }

func f64(v float64) *float64 { return &v }

// completionUsage returns the usage of the completion event of an Attempt, and
// whether the event has the member at all.
func completionUsage(t *testing.T, runDir string, id domain.AttemptID) domain.Usage {
	t.Helper()
	var found bool
	var usage domain.Usage
	for _, e := range readEvents(t, runDir) {
		switch p := e.Payload.(type) {
		case domain.AttemptFinished:
			if p.AttemptID == id {
				usage, found = p.Usage, true
			}
		case domain.AttemptFailed:
			if p.AttemptID == id {
				usage, found = p.Usage, true
			}
		case domain.AttemptTimedOut:
			if p.AttemptID == id {
				usage, found = p.Usage, true
			}
		case domain.AttemptCancelled:
			if p.AttemptID == id {
				usage, found = p.Usage, true
			}
		}
	}
	if !found {
		t.Fatalf("no completion event for %s", id)
	}
	return usage
}

// R-BUD-03 and R-RUN-20: a host that reports no usage leaves every member
// absent in the event, in the record and in the aggregate, never 0.
func TestUsageIsAbsentWhenTheHostReportsNone(t *testing.T) {
	v := newEnv(t, completing(t))
	run := readyRun(t, v, phase1)
	runDir := v.runDir(run.ID())
	id, _ := startAndAwait(t, run, implementerSpec(t, phase1))
	if u := completionUsage(t, runDir, id); !u.IsZero() {
		t.Errorf("the completion event carries the usage %+v", u)
	}
	if rec := readTurnRecord(t, runDir, id); !rec.Usage.IsZero() {
		t.Errorf("the Turn record carries the usage %+v", rec.Usage)
	}
	raw, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.TurnRecordPath(id, 1))))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("usage")) || bytes.Contains(raw, []byte("costUsd")) {
		t.Errorf("turn.json has a usage member:\n%s", raw)
	}
	total := stateOf(t, run).RunUsage()
	if total.CostUSD != nil || total.InputTokens != nil || total.OutputTokens != nil ||
		total.CacheCreationInputTokens != nil || total.CacheReadInputTokens != nil {
		t.Errorf("the usage of the Run is %+v, want every member absent", total)
	}
}

func TestUsageAggregatesAcrossAttempts(t *testing.T) {
	usages := []domain.Usage{
		{InputTokens: i64(100), OutputTokens: i64(20), CacheCreationInputTokens: i64(0), CacheReadInputTokens: i64(5), CostUSD: f64(0.01), Form: domain.UsageFormSessionCumulative},
		{InputTokens: i64(200), OutputTokens: i64(40), CacheCreationInputTokens: i64(7), CacheReadInputTokens: i64(10), CostUSD: f64(0.02), Form: domain.UsageFormSessionCumulative},
	}
	output := validOutput(t)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior { return fake.Behavior{Output: output, Usage: usages[c.Seq-1]} })
	v := newEnv(t, rt)
	run := readyRun(t, v, phase1, phase2)
	runDir := v.runDir(run.ID())
	first, a1 := startAndAwait(t, run, implementerSpec(t, phase1))
	second, a2 := startAndAwait(t, run, implementerSpec(t, phase2))

	for i, id := range []domain.AttemptID{first, second} {
		if got := completionUsage(t, runDir, id); !reflect.DeepEqual(got, usages[i]) {
			t.Errorf("the completion event of Attempt %d carries %+v, want %+v", i+1, got, usages[i])
		}
		if got := readTurnRecord(t, runDir, id).Usage; !reflect.DeepEqual(got, usages[i]) {
			t.Errorf("the Turn record of Attempt %d carries %+v, want %+v", i+1, got, usages[i])
		}
	}
	// A reported zero stays a zero.
	if rec := readTurnRecord(t, runDir, first); rec.Usage.CacheCreationInputTokens == nil || *rec.Usage.CacheCreationInputTokens != 0 {
		t.Errorf("a reported zero was lost: %+v", rec.Usage)
	}

	// Each Attempt has a session of its own, and a session reports its latest
	// cumulative values. The planner Attempt that driveToExecuting proposes has no
	// usage, so the usage of the Run has no member: an unknown value is never
	// counted as 0 in an aggregate.
	s := stateOf(t, run)
	bySession := make(map[domain.SessionID]projection.UsageTotals)
	for _, su := range s.SessionUsage() {
		bySession[su.SessionID] = su.Totals
	}
	for i, a := range []projection.Attempt{a1, a2} {
		got, ok := bySession[a.SessionID]
		u := usages[i]
		if !ok || !reflect.DeepEqual(got.InputTokens, u.InputTokens) || !reflect.DeepEqual(got.OutputTokens, u.OutputTokens) ||
			!reflect.DeepEqual(got.CacheCreationInputTokens, u.CacheCreationInputTokens) ||
			!reflect.DeepEqual(got.CacheReadInputTokens, u.CacheReadInputTokens) || !reflect.DeepEqual(got.CostUSD, u.CostUSD) {
			t.Errorf("the session of Attempt %d has the usage %+v (listed: %v), want %+v", i+1, got, ok, u)
		}
	}
	if total := s.RunUsage(); total.InputTokens != nil || total.CostUSD != nil {
		t.Errorf("the usage of the Run is %+v, want every member absent while an Attempt reported none", total)
	}
	equalStates(t, "Replay against the live state", s, replayed(t, runDir))
}

// A usage that does not validate is logged and left out, as if the host had
// reported none: the Attempt still ends with its outcome.
func TestUsageThatDoesNotValidateIsLeftOut(t *testing.T) {
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	output := validOutput(t)
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Output: output, Usage: domain.Usage{InputTokens: i64(-5), Form: domain.UsageFormTurn}}
	})
	v := newEnv(t, rt, func(o *Options) { o.Logger = logger })
	run := readyRun(t, v, phase1)
	runDir := v.runDir(run.ID())
	id, a := startAndAwait(t, run, implementerSpec(t, phase1))
	if a.State != domain.AttemptStateFinished {
		t.Fatalf("the Attempt is %s", a.State)
	}
	if u := completionUsage(t, runDir, id); !u.IsZero() {
		t.Errorf("the completion event carries %+v", u)
	}
	if u := readTurnRecord(t, runDir, id).Usage; !u.IsZero() {
		t.Errorf("the Turn record carries %+v", u)
	}
	if out := logs.String(); !strings.Contains(out, "usage that the agent reported is invalid") || !strings.Contains(out, "level=WARN") {
		t.Errorf("the invalid usage was not logged:\n%s", out)
	}
}

// ---------------------------------------------------------------------------
// What the engine records and logs
// ---------------------------------------------------------------------------

// R-RUN-07 and R-WS-05: the engine records names of environment variables,
// never their values; neither a Run file nor a log line holds a value.
func TestLaunchNeverRecordsEnvironmentValues(t *testing.T) {
	const name, value = "LAUNCH_CANARY_NAME", "canary-value-5d2f9a7c1e"
	t.Setenv(name, value)
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rt := completing(t)
	v := newEnv(t, rt, func(o *Options) { o.Logger = logger })
	v.cfg = configWith(t, agentSettings(fmt.Sprintf(`"env": [%q]`, name)))
	run := readyRun(t, v, phase1)
	runDir := v.runDir(run.ID())
	id, _ := startAndAwait(t, run, implementerSpec(t, phase1))
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}

	if got := onlyCall(t, rt).Request.Env; !slices.Equal(got, []string{name}) {
		t.Errorf("the request names the variables %v", got)
	}
	if got := readTurnRecord(t, runDir, id).Request.Environment; !slices.Equal(got, []string{name}) {
		t.Errorf("the Turn record names the variables %v", got)
	}
	found := false
	for p, data := range fileSet(t, runDir) {
		if bytes.Contains(data, []byte(value)) {
			t.Errorf("%s holds the value of an environment variable", p)
		}
		found = found || strings.HasSuffix(p, "turn.json")
	}
	if !found {
		t.Error("no turn.json was found")
	}
	if out := logs.String(); strings.Contains(out, value) {
		t.Errorf("the logger output holds the value of an environment variable:\n%s", out)
	}
}

// The engine logs no instructions, no output and no tool input.
func TestLaunchLogsNeitherInstructionsNorOutput(t *testing.T) {
	const secret = "instruction-secret-8c41"
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{Outcome: domain.OutcomeOutputInvalid, Output: []byte("output-secret-77ab"), Stdout: []byte("stdout-secret-12cd"),
			Events: []agent.Event{{Kind: agent.EventToolUse, Time: time.Now(), Data: []byte(`{"tool":"Bash","input":"tool-input-secret-99ef"}`)}}}
	})
	v := newEnv(t, rt, func(o *Options) { o.Logger = logger })
	run := readyRun(t, v, phase1)
	spec := implementerSpec(t, phase1)
	spec.Instructions = secret
	startAndAwait(t, run, spec)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{secret, "output-secret-77ab", "stdout-secret-12cd", "tool-input-secret-99ef"} {
		if strings.Contains(logs.String(), s) {
			t.Errorf("the logger output holds %q", s)
		}
	}
}

// What the runtime reports is sanitized as it is copied into the Turn record,
// and a record that does not validate anyway is rebuilt without the runtime's
// report. Either way the Attempt ends: no result may leave an Attempt Running.
func TestLaunchSanitizesWhatTheRuntimeReports(t *testing.T) {
	valid := validOutput(t)
	t.Run("detail, exit code, environment names and tools", func(t *testing.T) {
		long := strings.Repeat("d", 5000) + "\xff" + strings.Repeat("e", 10)
		rt := fakeRuntime(func(c fake.Call) fake.Behavior {
			return fake.Behavior{
				Outcome: domain.OutcomeFailed, ExitCode: 999, Detail: long,
				Launch: &agent.Launch{
					Workspace: c.Request.Workspace, SessionID: c.Request.SessionID,
					Environment:   []string{"B_VAR", "A_VAR", "A_VAR", "not valid", "1BAD", ""},
					RemovedTools:  []string{"Task", "", "Task"},
					Customization: "bogus",
				},
			}
		})
		v := newEnv(t, rt)
		run := readyRun(t, v, phase1)
		runDir := v.runDir(run.ID())
		id, a := startAndAwait(t, run, implementerSpec(t, phase1))
		if a.State != domain.AttemptStateFailed || a.Outcome != domain.OutcomeFailed || a.Turn.IsZero() {
			t.Fatalf("the Attempt is %s with outcome %q and the Turn record %+v", a.State, a.Outcome, a.Turn)
		}
		if len(a.Detail) > domain.MaxTextBytes || !strings.HasPrefix(a.Detail, "ddd") {
			t.Errorf("the event detail has %d bytes", len(a.Detail))
		}
		rec := readTurnRecord(t, runDir, id)
		if rec.ExitCode != nil {
			t.Errorf("an exit status of 999 was recorded: %d", *rec.ExitCode)
		}
		if !slices.Equal(rec.Request.Environment, []string{"A_VAR", "B_VAR"}) ||
			!slices.Equal(rec.Request.DelegationToolsRemoved, []string{"Task", "Task"}) ||
			rec.Request.Customization != domain.CustomizationInherit {
			t.Errorf("the request summary is %+v", rec.Request)
		}
		if len(rec.Detail) > 4096 || len(rec.Detail) < 4000 {
			t.Errorf("the record detail has %d bytes", len(rec.Detail))
		}
	})

	t.Run("a signal means no exit code", func(t *testing.T) {
		rt := fakeRuntime(func(fake.Call) fake.Behavior {
			return fake.Behavior{Outcome: domain.OutcomeFailed, ExitCode: 0, Signal: "SIGKILL"}
		})
		v := newEnv(t, rt)
		run := readyRun(t, v, phase1)
		id, _ := startAndAwait(t, run, implementerSpec(t, phase1))
		if rec := readTurnRecord(t, v.runDir(run.ID()), id); rec.ExitCode != nil || rec.Signal != "SIGKILL" {
			t.Errorf("record %+v", rec)
		}
	})

	t.Run("a report that does not validate is left out of the record, and the Attempt still ends", func(t *testing.T) {
		var logs syncBuffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		models := make([]string, 65)
		for i := range models {
			models[i] = fmt.Sprintf("model-%d", i)
		}
		rt := fakeRuntime(func(fake.Call) fake.Behavior {
			return fake.Behavior{
				Output: valid, Models: models,
				Receipt:           &domain.LaunchReceipt{Model: "m", PermissionMode: "default"},
				PermissionDenials: []domain.PermissionDenial{{Tool: "Bash"}},
				Detail:            "kept in the detail",
			}
		})
		v := newEnv(t, rt, func(o *Options) { o.Logger = logger })
		run := readyRun(t, v, phase1)
		runDir := v.runDir(run.ID())
		id, a := startAndAwait(t, run, implementerSpec(t, phase1))
		if a.State != domain.AttemptStateFinished || a.Turn.IsZero() {
			t.Fatalf("the Attempt is %s with the Turn record %+v", a.State, a.Turn)
		}
		rec := readRepairedTurnRecord(t, runDir, id)
		if rec.Models != nil || !rec.Receipt.IsZero() || rec.PermissionDenials != nil ||
			!strings.Contains(rec.Detail, repairNote) || !strings.Contains(rec.Detail, "kept in the detail") {
			t.Errorf("record %+v", rec)
		}
		if rec.Request.Model != "" || rec.Logs.Stdout.Path == "" || rec.Outcome != domain.OutcomeCompleted {
			t.Errorf("the engine's own members were lost: %+v", rec)
		}
		if out := logs.String(); !strings.Contains(out, "does not validate") || !strings.Contains(out, "level=WARN") {
			t.Errorf("the failed validation was not logged:\n%s", out)
		}
	})
}

// classify is pure and holds the whole precedence, so the table can name the
// cases that the lifecycle tests reach only through a runtime.
func TestLaunchClassifyPrecedence(t *testing.T) {
	contract, ok := contractFor(domain.RoleImplementer)
	if !ok {
		t.Fatal("the Implementer has no output contract")
	}
	timeouts := agent.Timeouts{Turn: time.Hour, Startup: 2 * time.Minute, Grace: 10 * time.Second}
	valid := validOutput(t)
	denial := []domain.PermissionDenial{{Tool: "Bash"}}
	launch := agent.Launch{Workspace: "/work", SessionID: "session-1", RemovedTools: []string{"Task"}}
	contradicting := &domain.LaunchReceipt{WorkingDirectory: "/elsewhere"}
	agreeing := &domain.LaunchReceipt{WorkingDirectory: "/work", SessionID: "session-1", Tools: []string{"Read"}}

	tests := []struct {
		name    string
		res     agent.Result
		kind    verdictKind
		outcome domain.ExecutionOutcome
		class   domain.ErrorClass
	}{
		{"an unknown outcome", agent.Result{Outcome: "mystery"}, verdictUnknown, "", ""},
		{"an unknown outcome outranks a stop", agent.Result{Outcome: "mystery", Stop: domain.StopCauseTurnTimeout}, verdictUnknown, "", ""},
		{"an unknown stop cause", agent.Result{Outcome: domain.OutcomeInterrupted, Stop: "mystery"}, verdictUnknown, "", ""},
		{"a contradicting receipt outranks a Turn timeout", agent.Result{
			Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseTurnTimeout, Launch: launch, Receipt: contradicting, Output: valid,
		}, verdictFailed, domain.OutcomeInterrupted, domain.ErrorClassMissingEnvironment},
		{"a contradicting receipt outranks cancellation", agent.Result{
			Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseCancelled, Launch: launch, Receipt: contradicting,
		}, verdictFailed, domain.OutcomeInterrupted, domain.ErrorClassMissingEnvironment},
		{"a contradicting receipt turns completed into failed", agent.Result{
			Outcome: domain.OutcomeCompleted, Launch: launch, Receipt: contradicting, Output: valid,
		}, verdictFailed, domain.OutcomeFailed, domain.ErrorClassMissingEnvironment},
		{"a contradicting receipt outranks refused calls and the step cap", agent.Result{
			Outcome: domain.OutcomeLimitReached, Launch: launch, Receipt: contradicting, PermissionDenials: denial,
		}, verdictFailed, domain.OutcomeLimitReached, domain.ErrorClassMissingEnvironment},
		{"a receipt stop without a receipt", agent.Result{
			Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseReceiptMismatch,
		}, verdictFailed, domain.OutcomeInterrupted, domain.ErrorClassMissingEnvironment},
		{"a Turn timeout outranks a valid output", agent.Result{
			Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseTurnTimeout, Output: valid, Launch: launch, Receipt: agreeing,
		}, verdictTimedOut, domain.OutcomeInterrupted, ""},
		{"cancellation outranks refused calls", agent.Result{
			Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseCancelled, PermissionDenials: denial,
		}, verdictCancelled, domain.OutcomeInterrupted, ""},
		{"a startup timeout has no class", agent.Result{
			Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseStartupTimeout, PermissionDenials: denial,
		}, verdictFailed, domain.OutcomeInterrupted, ""},
		{"valid output is accepted with refused calls", agent.Result{
			Outcome: domain.OutcomeCompleted, Output: valid, PermissionDenials: denial, Launch: launch, Receipt: agreeing,
		}, verdictFinished, domain.OutcomeCompleted, ""},
		{"invalid output with refused calls is invalid output", agent.Result{
			Outcome: domain.OutcomeCompleted, Output: []byte("{}"), PermissionDenials: denial,
		}, verdictFailed, domain.OutcomeOutputInvalid, domain.ErrorClassInvalidAgentOutput},
		{"the step cap with refused calls", agent.Result{
			Outcome: domain.OutcomeLimitReached, PermissionDenials: denial,
		}, verdictFailed, domain.OutcomeLimitReached, domain.ErrorClassTurnLimitReached},
		{"the host's invalid output", agent.Result{Outcome: domain.OutcomeOutputInvalid, PermissionDenials: denial},
			verdictFailed, domain.OutcomeOutputInvalid, domain.ErrorClassInvalidAgentOutput},
		{"failed with refused calls", agent.Result{Outcome: domain.OutcomeFailed, PermissionDenials: denial},
			verdictFailed, domain.OutcomeFailed, domain.ErrorClassMissingEnvironment},
		{"interrupted with refused calls", agent.Result{Outcome: domain.OutcomeInterrupted, PermissionDenials: denial},
			verdictFailed, domain.OutcomeInterrupted, domain.ErrorClassMissingEnvironment},
		{"failed with an empty list of refused calls", agent.Result{Outcome: domain.OutcomeFailed, PermissionDenials: []domain.PermissionDenial{}},
			verdictFailed, domain.OutcomeFailed, ""},
		{"failed with no report of refused calls", agent.Result{Outcome: domain.OutcomeFailed},
			verdictFailed, domain.OutcomeFailed, ""},
		{"a receipt that agrees with the launch", agent.Result{
			Outcome: domain.OutcomeCompleted, Output: valid, Launch: launch, Receipt: agreeing,
		}, verdictFinished, domain.OutcomeCompleted, ""},
		// R-RUN-05: the session in the result is compared with the one that was set,
		// with no receipt needed.
		{"a session in the result that differs from the launch, with no receipt", agent.Result{
			Outcome: domain.OutcomeCompleted, Output: valid, Launch: launch, SessionID: "session-2",
		}, verdictFailed, domain.OutcomeFailed, domain.ErrorClassMissingEnvironment},
		{"a session in the result that differs outranks a Turn timeout", agent.Result{
			Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseTurnTimeout, Launch: launch, SessionID: "session-2", Output: valid,
		}, verdictFailed, domain.OutcomeInterrupted, domain.ErrorClassMissingEnvironment},
		{"a session in the result that differs outranks cancellation", agent.Result{
			Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseCancelled, Launch: launch, SessionID: "session-2",
		}, verdictFailed, domain.OutcomeInterrupted, domain.ErrorClassMissingEnvironment},
		{"a session in the result that differs outranks the step cap", agent.Result{
			Outcome: domain.OutcomeLimitReached, Launch: launch, SessionID: "session-2",
		}, verdictFailed, domain.OutcomeLimitReached, domain.ErrorClassMissingEnvironment},
		{"the same session in the result", agent.Result{
			Outcome: domain.OutcomeCompleted, Output: valid, Launch: launch, SessionID: "session-1",
		}, verdictFinished, domain.OutcomeCompleted, ""},
		{"a session in the result when the host chose none at launch", agent.Result{
			Outcome: domain.OutcomeCompleted, Output: valid, Launch: agent.Launch{Workspace: "/work"}, SessionID: "session-9",
		}, verdictFinished, domain.OutcomeCompleted, ""},
		{"no session in the result", agent.Result{
			Outcome: domain.OutcomeCompleted, Output: valid, Launch: launch,
		}, verdictFinished, domain.OutcomeCompleted, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			v := classify(tc.res, contract, timeouts)
			if v.kind != tc.kind || v.outcome != tc.outcome || v.errorClass != tc.class {
				t.Errorf("classify = kind %d, outcome %q, class %q; want kind %d, %q, %q",
					v.kind, v.outcome, v.errorClass, tc.kind, tc.outcome, tc.class)
			}
			if v.kind == verdictFinished && len(v.stored) == 0 {
				t.Error("a finished verdict carries no stored output")
			}
			if v.kind != verdictFinished && v.stored != nil {
				t.Error("a verdict that is not finished carries stored output")
			}
			if v.kind == verdictFailed && v.outcome == domain.OutcomeCompleted {
				t.Error("a failed Attempt cannot have the outcome completed")
			}
		})
	}

	t.Run("the details", func(t *testing.T) {
		v := classify(agent.Result{Outcome: domain.OutcomeInterrupted, Stop: domain.StopCauseStartupTimeout}, contract, timeouts)
		if !strings.Contains(v.detail, "startup timeout of 2m0s") {
			t.Errorf("startup detail %q", v.detail)
		}
		v = classify(agent.Result{Outcome: domain.OutcomeCompleted, Launch: launch, Receipt: contradicting}, contract, timeouts)
		if !strings.Contains(v.detail, `workingDirectory: expected "/work", reported "/elsewhere"`) || len(v.mismatches) != 1 {
			t.Errorf("receipt detail %q, mismatches %+v", v.detail, v.mismatches)
		}
		v = classify(agent.Result{Outcome: domain.OutcomeCompleted, Launch: launch, Receipt: &domain.LaunchReceipt{Tools: []string{"Task"}}}, contract, timeouts)
		if !strings.Contains(v.detail, `the removed tool "Task" is still listed`) {
			t.Errorf("tool detail %q", v.detail)
		}
	})

	t.Run("the session of the result", func(t *testing.T) {
		want := domain.ReceiptMismatch{Field: domain.ReceiptFieldSessionID, Expected: "session-1", Reported: "session-2"}
		v := classify(agent.Result{Outcome: domain.OutcomeCompleted, Output: valid, Launch: launch, SessionID: "session-2"}, contract, timeouts)
		if !slices.Equal(v.mismatches, []domain.ReceiptMismatch{want}) ||
			!strings.Contains(v.detail, `sessionId: expected "session-1", reported "session-2"`) {
			t.Errorf("mismatches %+v, detail %q", v.mismatches, v.detail)
		}
		// The receipt and the result report the same other session: listed once.
		same := &domain.LaunchReceipt{SessionID: "session-2"}
		v = classify(agent.Result{Outcome: domain.OutcomeCompleted, Launch: launch, Receipt: same, SessionID: "session-2"}, contract, timeouts)
		if !slices.Equal(v.mismatches, []domain.ReceiptMismatch{want}) {
			t.Errorf("the same contradiction is listed %d times: %+v", len(v.mismatches), v.mismatches)
		}
		// Two different sessions are two facts.
		other := &domain.LaunchReceipt{SessionID: "session-3"}
		v = classify(agent.Result{Outcome: domain.OutcomeCompleted, Launch: launch, Receipt: other, SessionID: "session-2"}, contract, timeouts)
		if len(v.mismatches) != 2 || v.mismatches[0].Reported != "session-3" || v.mismatches[1] != want {
			t.Errorf("mismatches %+v, want the receipt's and then the result's", v.mismatches)
		}
		// A receipt mismatch of another field and the session of the result are both listed.
		v = classify(agent.Result{Outcome: domain.OutcomeCompleted, Launch: launch, Receipt: contradicting, SessionID: "session-2"}, contract, timeouts)
		if len(v.mismatches) != 2 || v.mismatches[0].Field != domain.ReceiptFieldWorkingDirectory || v.mismatches[1] != want {
			t.Errorf("mismatches %+v", v.mismatches)
		}
	})
}

// R-RUN-05: a result whose session differs from the launch fails the Attempt with
// MissingEnvironment although the runtime reported no receipt and valid output.
// The Turn record lists the mismatch, keeps the session that the host reported,
// and discards the output (no output.json).
func TestLaunchResultSessionThatDiffersFailsTheAttempt(t *testing.T) {
	output := validOutput(t)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior {
		// The fake reports the session of the call in the result; the Launch says
		// that another one was set.
		l := agent.Launch{Workspace: c.Request.Workspace, SessionID: "session-set-at-launch", Customization: c.Request.Customization}
		return fake.Behavior{Output: output, Launch: &l}
	})
	v := newEnv(t, rt)
	run := readyRun(t, v, phase1)
	runDir := v.runDir(run.ID())
	id, a := startAndAwait(t, run, implementerSpec(t, phase1))
	if a.State != domain.AttemptStateFailed || a.ErrorClass != domain.ErrorClassMissingEnvironment || !a.Output.IsZero() {
		t.Fatalf("the Attempt is %s with the error class %q and output %+v, want Failed with MissingEnvironment", a.State, a.ErrorClass, a.Output)
	}
	if !strings.Contains(a.Detail, "sessionId") {
		t.Errorf("the detail %q does not name the session", a.Detail)
	}
	if outputExists(t, runDir, id) {
		t.Error("output.json was written for a Turn whose session contradicts the launch")
	}
	rec := readTurnRecord(t, runDir, id)
	call := rt.Calls()[0]
	if len(rec.ReceiptMismatches) != 1 || rec.ReceiptMismatches[0] != (domain.ReceiptMismatch{
		Field: domain.ReceiptFieldSessionID, Expected: "session-set-at-launch", Reported: string(call.SessionID),
	}) || !rec.Receipt.IsZero() || !rec.OutputDiscarded || rec.Stop != "" {
		t.Errorf("the Turn record has the mismatches %+v, receipt %+v, outputDiscarded %v and stop %q", rec.ReceiptMismatches, rec.Receipt, rec.OutputDiscarded, rec.Stop)
	}
}

// R-MAN-03: the Turn record keeps the receipt, which holds the version of the
// host that served the Turn, so that a runtime update shows per Turn.
func TestLaunchTurnRecordKeepsTheReceipt(t *testing.T) {
	output := validOutput(t)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior {
		return fake.Behavior{Output: output, Receipt: &domain.LaunchReceipt{
			Model: "served-model", WorkingDirectory: c.Request.Workspace, SessionID: string(c.Request.SessionID),
			HostVersion: "1.0.1", PermissionMode: "default", Tools: []string{"Read", "Edit"},
		}, Models: []string{"served-model"}, SubagentsSpawned: new(int)}
	})
	v := newEnv(t, rt)
	run := readyRun(t, v, phase1)
	id, a := startAndAwait(t, run, implementerSpec(t, phase1))
	if a.State != domain.AttemptStateFinished {
		t.Fatalf("the Attempt is %s", a.State)
	}
	rec := readTurnRecord(t, v.runDir(run.ID()), id)
	if rec.Receipt.HostVersion != "1.0.1" || rec.Receipt.Model != "served-model" || !slices.Equal(rec.Models, []string{"served-model"}) ||
		rec.SubagentsSpawned == nil || *rec.SubagentsSpawned != 0 {
		t.Errorf("record %+v", rec)
	}
	m := readManifest(t, v.runDir(run.ID()))
	if m.Runtimes[0].Version != "1.0.0" {
		t.Errorf("the manifest records the host version %q", m.Runtimes[0].Version)
	}
}

// Replay of the journal equals the live state and the snapshot after these
// Attempts, and opening the Run launches nothing (invariants 11 and 13).
func TestLaunchReplayEqualsLiveStateAndReopeningLaunchesNothing(t *testing.T) {
	output := validOutput(t)
	rt := fakeRuntime(func(c fake.Call) fake.Behavior {
		switch c.Seq {
		case 1:
			return fake.Behavior{Output: output, Usage: domain.Usage{InputTokens: i64(10), Form: domain.UsageFormTurn}}
		case 2:
			return fake.Behavior{Outcome: domain.OutcomeFailed, PermissionDenials: []domain.PermissionDenial{{Tool: "Bash"}}}
		default:
			return fake.Behavior{Stop: domain.StopCauseTurnTimeout, Outcome: domain.OutcomeInterrupted, Output: output}
		}
	})
	v := newEnv(t, rt)
	run := readyRun(t, v, phase1, phase2, "phase-03")
	runDir := v.runDir(run.ID())
	var ids []domain.AttemptID
	for _, p := range []domain.PhaseID{phase1, phase2, "phase-03"} {
		id, _ := startAndAwait(t, run, implementerSpec(t, p))
		ids = append(ids, id)
	}
	live := stateOf(t, run)
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	equalStates(t, "Replay against the live state", live, replayed(t, runDir))
	equalStates(t, "state.json against the live state", live, snapshotOf(t, runDir))

	before := fileSet(t, runDir)
	reopened, rep := v.open(v.eng, run.ID(), OpenParams{})
	if rep.SnapshotRebuilt || rep.RecoveredTail != nil || len(rep.UncertainAttempts) != 0 {
		t.Errorf("Open reports %+v", rep)
	}
	equalStates(t, "the reopened state against the live state", live, stateOf(t, reopened))
	if err := reopened.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	sameFiles(t, "Open and Close", before, fileSet(t, runDir))
	if rt.Starts() != 3 || rt.Resumes() != 0 {
		t.Errorf("the runtime was started %d times and resumed %d times, want 3 and 0", rt.Starts(), rt.Resumes())
	}
	for _, id := range ids {
		a, _ := live.Attempt(id)
		if a.Turn.IsZero() || a.Binding.IsZero() {
			t.Errorf("Attempt %s lacks its Turn record or binding", id)
		}
	}
}

// StartAttempt is refused for the reasons that the reducer decides without
// touching the logs: nothing is created for a Phase that is not Ready.
func TestLaunchRefusedAttemptCreatesNoLogs(t *testing.T) {
	rt := completing(t)
	v := newEnv(t, rt)
	run := v.create()
	driveToExecuting(t, run, phase1) // the Phase is Pending
	runDir := v.runDir(run.ID())
	before := fileSet(t, runDir)
	_, err := run.startAttempt(testCtx(t), implementerSpec(t, phase1))
	requireIs(t, err, fsm.ErrIllegalTransition)
	sameFiles(t, "a refused StartAttempt", before, fileSet(t, runDir))
	if rt.Starts() != 0 {
		t.Errorf("the runtime was started %d times", rt.Starts())
	}
	// The tests never leave a worker behind.
	waitFor(t, "no active execution", func() bool { return rt.Active() == 0 })
	runtime.Gosched()
}
