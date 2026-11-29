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
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/config"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/manifest"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/roles"
)

// Run-start validation through the port (R-RUN-04, R-RUN-09, R-CFG-03, R-MAN-04),
// the agreement between the manifest and the runtime at launch, and the count
// of Describe calls.

// configWith resolves a configuration from a user layer that holds the given
// members, written as the inside of the top-level object of bellona.json.
func configWith(t testing.TB, members string) config.Config {
	t.Helper()
	layer, err := config.Decode(fmt.Appendf(nil, `{"schemaVersion": %d, %s}`, config.SchemaVersion, members))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Resolve(config.Inputs{User: &layer})
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// agentsJSON is the agents member of a layer with the same settings for the
// roles that are named in settings, by role name.
func agentsJSON(settings map[domain.Role]string) string {
	var parts []string
	for _, r := range domain.Roles() { // a fixed order
		if s, ok := settings[r]; ok {
			parts = append(parts, fmt.Sprintf(`%q: {%s}`, string(r), s))
		}
	}
	return `"agents": {` + strings.Join(parts, ", ") + `}`
}

// requireNoRunDirectory fails the test when the state root holds a Run
// directory.
func requireNoRunDirectory(t testing.TB, v *env) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(v.root, "runs"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("the refused Create left %d entries under runs/", len(entries))
	}
}

// refuseCreate creates a Run that Create must refuse, and checks the
// guarantees of every refusal: the error matches config.ErrInvalidConfig and
// agent.ErrInvalidRoleSettings (unless the failure is not a settings error), no
// Run directory exists, the runtime was never started, and it was described
// once.
func refuseCreate(t *testing.T, v *env, params CreateParams, kinds ...error) error {
	t.Helper()
	_, err := v.eng.Create(testCtx(t), params)
	if err == nil {
		t.Fatal("Create succeeded, want it to refuse the Run")
	}
	for _, kind := range kinds {
		requireIs(t, err, kind)
	}
	requireNoRunDirectory(t, v)
	if v.rt.Starts() != 0 || v.rt.Resumes() != 0 {
		t.Errorf("the runtime was started: %d starts, %d resumes", v.rt.Starts(), v.rt.Resumes())
	}
	if v.rt.Describes() != 1 {
		t.Errorf("the runtime was described %d times, want once", v.rt.Describes())
	}
	return err
}

func settingsKinds(specific ...error) []error {
	return append([]error{config.ErrInvalidConfig, agent.ErrInvalidRoleSettings}, specific...)
}

func readManifest(t testing.TB, runDir string) manifest.Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, domain.ManifestPath))
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Decode(data)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func agentRecord(t testing.TB, m manifest.Manifest, role domain.Role) manifest.AgentRecord {
	t.Helper()
	for _, a := range m.Agents {
		if a.Role == role {
			return a
		}
	}
	t.Fatalf("the manifest has no agent record for %s", role)
	return manifest.AgentRecord{}
}

// R-RUN-09 (T-08): adapter-owned arguments are refused at Run start.
func TestCreateRefusesAdapterOwnedArguments(t *testing.T) {
	for _, arg := range []string{"--fake-owned", "--fake-owned=x", "-f"} {
		t.Run(arg, func(t *testing.T) {
			v := newEnv(t, completing(t))
			cfg := configWith(t, agentsJSON(map[domain.Role]string{
				domain.RoleImplementer: fmt.Sprintf(`"args": ["--keep", %q]`, arg),
			}))
			err := refuseCreate(t, v, CreateParams{Request: testRequest, Config: cfg},
				settingsKinds(agent.ErrOwnedArgument)...)
			if !strings.Contains(err.Error(), "agents.implementer.args[1]") || !strings.Contains(err.Error(), arg) {
				t.Errorf("the error does not name the role, the index and the argument: %v", err)
			}
		})
	}

	t.Run("an option that is not owned is accepted", func(t *testing.T) {
		v := newEnv(t, completing(t))
		cfg := configWith(t, agentsJSON(map[domain.Role]string{
			domain.RoleImplementer: `"args": ["--other"]`,
		}))
		run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: cfg})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		closeAtEnd(t, run)
	})
}

// R-RUN-04, R-RUN-09: args that no launch could use are refused at Run start,
// before anything is written: an element with a NUL byte (exec would refuse the
// command line every time) and a first element that is not an option (args are
// extra options, and the prompt is passed separately). The error names the role
// and the index.
func TestCreateRefusesArgsThatCannotBeUsed(t *testing.T) {
	for _, tc := range []struct {
		name string
		args string // the inside of the JSON list
		want []string
	}{
		{"a NUL byte in a later element", `"--keep", "a\u0000b"`, []string{"agents.implementer.args[1]", "NUL"}},
		{"a NUL byte in the only element", `"-\u0000"`, []string{"agents.implementer.args[0]", "NUL"}},
		{"a value first", `"value", "--keep"`, []string{"agents.implementer.args[0]", `"value"`, "begin with an option"}},
		{"a value first, alone", `"value"`, []string{"agents.implementer.args[0]", "begin with an option"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newEnv(t, completing(t))
			cfg := configWith(t, agentsJSON(map[domain.Role]string{
				domain.RoleImplementer: `"args": [` + tc.args + `]`,
			}))
			err := refuseCreate(t, v, CreateParams{Request: testRequest, Config: cfg}, settingsKinds()...)
			for _, frag := range tc.want {
				if !strings.Contains(err.Error(), frag) {
					t.Errorf("the error does not mention %q: %v", frag, err)
				}
			}
		})
	}

	t.Run("an option first, with a value after it, is accepted", func(t *testing.T) {
		v := newEnv(t, completing(t))
		cfg := configWith(t, agentsJSON(map[domain.Role]string{
			domain.RoleImplementer: `"args": ["--other", "value", "-x"]`,
		}))
		run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: cfg})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		closeAtEnd(t, run)
	})
}

// R-RUN-04: a role definition with a NUL byte is refused by Create before the
// runtime is described and before anything is written.
func TestCreateRefusesARoleDefinitionWithANULByte(t *testing.T) {
	for i, role := range domain.Roles() {
		t.Run(string(role), func(t *testing.T) {
			v := newEnv(t, completing(t))
			defs := roles.Definitions()
			defs[i].Content = append(defs[i].Content, 0)
			_, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: v.cfg, Roles: defs})
			requireIs(t, err, domain.ErrInvalidRoleDefinition)
			if !strings.Contains(err.Error(), string(role)) || !strings.Contains(err.Error(), "NUL") {
				t.Errorf("the error does not name the role and the NUL byte: %v", err)
			}
			requireNoRunDirectory(t, v)
			if v.rt.Describes() != 0 || v.rt.Starts() != 0 {
				t.Errorf("the runtime was described %d times and started %d times", v.rt.Describes(), v.rt.Starts())
			}
		})
	}
}

// R-RUN-04 (T-10): a role setting that needs an absent capability is refused.
func TestCreateRefusesSettingsThatNeedAnAbsentCapability(t *testing.T) {
	t.Run("hostCustomization isolated, for each role", func(t *testing.T) {
		for _, role := range domain.Roles() {
			t.Run(string(role), func(t *testing.T) {
				desc := fakeDescription()
				desc.Capabilities.Isolation = false
				v := newEnv(t, fakeRuntimeFor(desc, nil))
				cfg := configWith(t, agentsJSON(map[domain.Role]string{role: `"hostCustomization": "isolated"`}))
				err := refuseCreate(t, v, CreateParams{Request: testRequest, Config: cfg},
					settingsKinds(agent.ErrCapabilityMissing)...)
				if !strings.Contains(err.Error(), "agents."+string(role)+".hostCustomization") {
					t.Errorf("the error does not name the setting: %v", err)
				}
			})
		}
	})

	t.Run("the implementer's scopeEnforcement host", func(t *testing.T) {
		v := newEnv(t, completing(t)) // the fake has no ScopeRules
		cfg := configWith(t, agentsJSON(map[domain.Role]string{domain.RoleImplementer: `"scopeEnforcement": "host"`}))
		refuseCreate(t, v, CreateParams{Request: testRequest, Config: cfg}, settingsKinds(agent.ErrCapabilityMissing)...)
	})

	t.Run("the planner's subagents readOnly", func(t *testing.T) {
		v := newEnv(t, completing(t)) // the fake has no ReadOnlySubagents
		cfg := configWith(t, agentsJSON(map[domain.Role]string{domain.RolePlanner: `"subagents": "readOnly"`}))
		refuseCreate(t, v, CreateParams{Request: testRequest, Config: cfg}, settingsKinds(agent.ErrCapabilityMissing)...)
	})

	t.Run("the same settings with the capabilities are accepted", func(t *testing.T) {
		desc := fakeDescription()
		desc.Capabilities.ReadOnlySubagents = true
		desc.Capabilities.ScopeRules = true
		v := newEnv(t, fakeRuntimeFor(desc, nil))
		cfg := configWith(t, agentsJSON(map[domain.Role]string{
			domain.RolePlanner:     `"subagents": "readOnly"`,
			domain.RoleImplementer: `"scopeEnforcement": "host", "hostCustomization": "isolated"`,
		}))
		run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: cfg})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		closeAtEnd(t, run)
		m := readManifest(t, v.runDir(run.ID()))
		if got := agentRecord(t, m, domain.RoleImplementer).HostCustomization; got != domain.CustomizationIsolated {
			t.Errorf("the implementer's customization is %q, want isolated", got)
		}
	})

	t.Run("per-Turn caps without support are accepted and recorded as unsupported", func(t *testing.T) {
		desc := fakeDescription()
		desc.Capabilities.StepCap = false
		desc.Capabilities.CostCap = false
		v := newEnv(t, fakeRuntimeFor(desc, nil))
		cfg := configWith(t, `"execution": {"maxAgentSteps": 50, "maxTurnCostUsd": 2.5}`)
		run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: cfg})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		closeAtEnd(t, run)
		m := readManifest(t, v.runDir(run.ID()))
		for _, role := range domain.Roles() {
			if a := agentRecord(t, m, role); a.StepCap || a.CostCap {
				t.Errorf("%s: stepCap %v and costCap %v, want false and false", role, a.StepCap, a.CostCap)
			}
		}
	})
}

// The other refusals of Run start, and a runtime that cannot be described.
func TestCreateRefusesOtherRoleSettings(t *testing.T) {
	t.Run("a role that names another runtime", func(t *testing.T) {
		v := newEnv(t, completing(t))
		cfg := configWith(t, agentsJSON(map[domain.Role]string{domain.RoleEvaluator: `"runtime": "codex"`}))
		err := refuseCreate(t, v, CreateParams{Request: testRequest, Config: cfg}, settingsKinds(agent.ErrRuntimeUnavailable)...)
		if !strings.Contains(err.Error(), "agents.evaluator.runtime") {
			t.Errorf("the error does not name the setting: %v", err)
		}
	})

	t.Run("a role that names this runtime", func(t *testing.T) {
		v := newEnv(t, completing(t))
		cfg := configWith(t, agentsJSON(map[domain.Role]string{domain.RoleEvaluator: `"runtime": "fake"`}))
		run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: cfg})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		closeAtEnd(t, run)
	})

	t.Run("an owned environment variable", func(t *testing.T) {
		v := newEnv(t, completing(t))
		cfg := configWith(t, agentsJSON(map[domain.Role]string{domain.RoleCoordinator: `"env": ["KEEP", "FAKE_OWNED"]`}))
		err := refuseCreate(t, v, CreateParams{Request: testRequest, Config: cfg}, settingsKinds(agent.ErrOwnedEnvironment)...)
		if !strings.Contains(err.Error(), "agents.coordinator.env[1]") {
			t.Errorf("the error does not name the setting: %v", err)
		}
	})

	t.Run("a baseline variable may be named", func(t *testing.T) {
		v := newEnv(t, completing(t))
		cfg := configWith(t, agentsJSON(map[domain.Role]string{domain.RoleCoordinator: `"env": ["HOME"]`}))
		run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: cfg})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		closeAtEnd(t, run)
	})

	t.Run("a role definition over the limit of the runtime", func(t *testing.T) {
		desc := fakeDescription()
		desc.MaxRoleDefinitionBytes = 16
		v := newEnv(t, fakeRuntimeFor(desc, nil))
		defs := make([]domain.RoleDefinition, 0, 4)
		for _, r := range domain.Roles() {
			content := "short " + string(r)[:3]
			if r == domain.RolePlanner {
				content = strings.Repeat("p", 17)
			}
			defs = append(defs, domain.RoleDefinition{Role: r, Content: []byte(content)})
		}
		err := refuseCreate(t, v, CreateParams{Request: testRequest, Config: v.cfg, Roles: defs},
			settingsKinds(agent.ErrRoleDefinitionTooLarge)...)
		if !strings.Contains(err.Error(), "agents.planner") || strings.Contains(err.Error(), "agents.coordinator") {
			t.Errorf("the error does not name exactly the planner: %v", err)
		}
		// A definition of exactly the limit is accepted.
		defs[1].Content = []byte(strings.Repeat("p", 16))
		run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: v.cfg, Roles: defs})
		if err != nil {
			t.Fatalf("Create with a definition at the limit: %v", err)
		}
		closeAtEnd(t, run)
	})

	t.Run("a runtime that cannot be described", func(t *testing.T) {
		boom := errors.New("the host cannot be reached")
		inner := fakeRuntime(nil)
		v := newEnv(t, nil, func(o *Options) { o.Runtime = describeFails{Runtime: inner, err: boom} })
		_, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: v.cfg})
		requireIs(t, err, boom)
		requireNoRunDirectory(t, v)
		if inner.Starts() != 0 {
			t.Errorf("the runtime was started %d times", inner.Starts())
		}
	})

	t.Run("violations in two roles are both reported", func(t *testing.T) {
		v := newEnv(t, completing(t))
		cfg := configWith(t, agentsJSON(map[domain.Role]string{
			domain.RoleImplementer: `"args": ["--fake-owned"]`,
			domain.RolePlanner:     `"env": ["FAKE_OWNED"], "runtime": "codex"`,
		}))
		err := refuseCreate(t, v, CreateParams{Request: testRequest, Config: cfg},
			settingsKinds(agent.ErrOwnedArgument, agent.ErrOwnedEnvironment, agent.ErrRuntimeUnavailable)...)
		for _, frag := range []string{"agents.implementer.args[0]", "agents.planner.env[0]", "agents.planner.runtime"} {
			if !strings.Contains(err.Error(), frag) {
				t.Errorf("the error does not mention %q: %v", frag, err)
			}
		}
	})
}

// describeFails is a runtime whose Describe fails.
type describeFails struct {
	agent.Runtime
	err error
}

func (d describeFails) Describe(context.Context) (agent.Description, error) {
	return agent.Description{}, d.err
}

// R-CFG-03, R-MAN-04: the resolved customization and the launch settings of
// every role are recorded.
func TestCreateRecordsTheRuntimeAndTheLaunchSettingsOfEveryRole(t *testing.T) {
	t.Run("the runtime record", func(t *testing.T) {
		v := newEnv(t, completing(t))
		run := v.create()
		m := readManifest(t, v.runDir(run.ID()))
		want := []manifest.RuntimeRecord{{Name: "fake", Version: "1.0.0", Environment: []string{"FAKE_OWNED", "HOME", "PATH"}}}
		if len(m.Runtimes) != 1 || m.Runtimes[0].Name != want[0].Name || m.Runtimes[0].Version != want[0].Version ||
			!slices.Equal(m.Runtimes[0].Environment, want[0].Environment) {
			t.Errorf("runtimes = %+v, want %+v", m.Runtimes, want)
		}
		if len(m.Agents) != 4 {
			t.Fatalf("the manifest has %d agent records, want one per role", len(m.Agents))
		}
		for i, role := range domain.Roles() {
			a := m.Agents[i]
			if a.Role != role || a.Runtime != "fake" {
				t.Errorf("agent %d = %+v, want the %s on the runtime fake", i, a, role)
			}
			if !a.DelegationEnforced || !a.StepCap || !a.CostCap {
				t.Errorf("%s: delegationEnforced %v, stepCap %v, costCap %v; want all true", role, a.DelegationEnforced, a.StepCap, a.CostCap)
			}
		}
	})

	t.Run("names are sorted and unique whatever the description lists", func(t *testing.T) {
		desc := fakeDescription()
		desc.BaselineEnv = []string{"PATH", "HOME", "HOME", "LANG"}
		desc.OwnedEnv = []string{"ZED", "LANG"}
		v := newEnv(t, fakeRuntimeFor(desc, nil))
		run := v.create()
		m := readManifest(t, v.runDir(run.ID()))
		if want := []string{"HOME", "LANG", "PATH", "ZED"}; !slices.Equal(m.Runtimes[0].Environment, want) {
			t.Errorf("environment = %v, want %v", m.Runtimes[0].Environment, want)
		}
		if desc.BaselineEnv[0] != "PATH" {
			t.Error("Create sorted the list of the description in place")
		}
	})

	t.Run("an empty host version is absent", func(t *testing.T) {
		desc := fakeDescription()
		desc.HostVersion = ""
		v := newEnv(t, fakeRuntimeFor(desc, nil))
		run := v.create()
		data, err := os.ReadFile(filepath.Join(v.runDir(run.ID()), domain.ManifestPath))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte(`"version"`)) {
			t.Errorf("manifest.json holds an empty version:\n%s", data)
		}
	})

	t.Run("the evaluator is isolated by default where the runtime can isolate", func(t *testing.T) {
		v := newEnv(t, completing(t))
		run := v.create()
		m := readManifest(t, v.runDir(run.ID()))
		for _, role := range domain.Roles() {
			a := agentRecord(t, m, role)
			want := domain.CustomizationInherit
			if role == domain.RoleEvaluator {
				want = domain.CustomizationIsolated
			}
			if a.HostCustomization != want || a.IsolationUnavailable {
				t.Errorf("%s: customization %q, isolationUnavailable %v; want %q and false", role, a.HostCustomization, a.IsolationUnavailable, want)
			}
		}
	})

	t.Run("without isolation the evaluator is inherit and the record says so", func(t *testing.T) {
		desc := fakeDescription()
		desc.Capabilities.Isolation = false
		v := newEnv(t, fakeRuntimeFor(desc, nil))
		run := v.create()
		m := readManifest(t, v.runDir(run.ID()))
		for _, role := range domain.Roles() {
			a := agentRecord(t, m, role)
			if a.HostCustomization != domain.CustomizationInherit || a.IsolationUnavailable != (role == domain.RoleEvaluator) {
				t.Errorf("%s: customization %q, isolationUnavailable %v", role, a.HostCustomization, a.IsolationUnavailable)
			}
		}
	})

	t.Run("an explicit inherit for the evaluator is not an unavailable isolation", func(t *testing.T) {
		desc := fakeDescription()
		desc.Capabilities.Isolation = false
		for name, d := range map[string]agent.Description{"without isolation": desc, "with isolation": fakeDescription()} {
			t.Run(name, func(t *testing.T) {
				v := newEnv(t, fakeRuntimeFor(d, nil))
				cfg := configWith(t, agentsJSON(map[domain.Role]string{domain.RoleEvaluator: `"hostCustomization": "inherit"`}))
				run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: cfg})
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				closeAtEnd(t, run)
				a := agentRecord(t, readManifest(t, v.runDir(run.ID())), domain.RoleEvaluator)
				if a.HostCustomization != domain.CustomizationInherit || a.IsolationUnavailable {
					t.Errorf("evaluator: customization %q, isolationUnavailable %v; want inherit and false", a.HostCustomization, a.IsolationUnavailable)
				}
			})
		}
	})

	t.Run("an explicit isolated for another role", func(t *testing.T) {
		v := newEnv(t, completing(t))
		cfg := configWith(t, agentsJSON(map[domain.Role]string{domain.RoleCoordinator: `"hostCustomization": "isolated"`}))
		run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: cfg})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		closeAtEnd(t, run)
		if a := agentRecord(t, readManifest(t, v.runDir(run.ID())), domain.RoleCoordinator); a.HostCustomization != domain.CustomizationIsolated {
			t.Errorf("coordinator: customization %q, want isolated", a.HostCustomization)
		}
	})

	t.Run("delegation removal is recorded per role (R-RUN-15)", func(t *testing.T) {
		withSubagents := fakeDescription()
		withSubagents.Capabilities.ReadOnlySubagents = true
		without := fakeDescription()
		without.Capabilities.DelegationRemoval = false
		tests := []struct {
			name string
			desc agent.Description
			cfg  string
			want map[domain.Role]bool
		}{
			{
				"removal, no subagents", fakeDescription(), `"execution": {"maxPhaseRetries": 3}`,
				map[domain.Role]bool{domain.RoleCoordinator: true, domain.RolePlanner: true, domain.RoleImplementer: true, domain.RoleEvaluator: true},
			},
			{
				"removal, the planner and the evaluator may delegate read-only", withSubagents,
				agentsJSON(map[domain.Role]string{domain.RolePlanner: `"subagents": "readOnly"`, domain.RoleEvaluator: `"subagents": "readOnly"`}),
				map[domain.Role]bool{domain.RoleCoordinator: true, domain.RolePlanner: false, domain.RoleImplementer: true, domain.RoleEvaluator: false},
			},
			{
				"an explicit none still enforces", fakeDescription(),
				agentsJSON(map[domain.Role]string{domain.RolePlanner: `"subagents": "none"`}),
				map[domain.Role]bool{domain.RoleCoordinator: true, domain.RolePlanner: true, domain.RoleImplementer: true, domain.RoleEvaluator: true},
			},
			{
				"no removal capability: the contract is not enforced", without, `"execution": {"maxPhaseRetries": 3}`,
				map[domain.Role]bool{domain.RoleCoordinator: false, domain.RolePlanner: false, domain.RoleImplementer: false, domain.RoleEvaluator: false},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				v := newEnv(t, fakeRuntimeFor(tt.desc, nil))
				run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: configWith(t, tt.cfg)})
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				closeAtEnd(t, run)
				m := readManifest(t, v.runDir(run.ID()))
				for role, want := range tt.want {
					if got := agentRecord(t, m, role).DelegationEnforced; got != want {
						t.Errorf("%s: delegationEnforced = %v, want %v", role, got, want)
					}
				}
			})
		}
	})

	t.Run("an engine without a runtime records empty lists", func(t *testing.T) {
		v := newEnv(t, nil)
		run := v.create()
		m := readManifest(t, v.runDir(run.ID()))
		if m.Runtimes == nil || len(m.Runtimes) != 0 || m.Agents == nil || len(m.Agents) != 0 {
			t.Errorf("runtimes %#v and agents %#v, want empty lists", m.Runtimes, m.Agents)
		}
	})
}

// The manifest and the runtime must agree at launch.
func TestStartAttemptRefusesAnotherRuntime(t *testing.T) {
	// setup creates a Run with a Ready Phase through the engine of the env and
	// closes it, so that the tests open it with another engine.
	setup := func(t *testing.T) (*env, domain.RunID) {
		t.Helper()
		v := newEnv(t, completing(t))
		run := v.create()
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		return v, run.ID()
	}

	t.Run("a runtime with another name", func(t *testing.T) {
		v, id := setup(t)
		desc := fakeDescription()
		desc.Name = "other"
		other := fakeRuntimeFor(desc, nil)
		eng := v.another(func(o *Options) { o.Runtime = other })
		run, _ := v.open(eng, id, OpenParams{})
		before := fileSet(t, v.runDir(id))
		events := len(readEvents(t, v.runDir(id)))

		_, err := run.startAttempt(testCtx(t), implementerSpec(t, phase1))
		requireIs(t, err, ErrRuntimeMismatch)
		if !strings.Contains(err.Error(), `"fake"`) || !strings.Contains(err.Error(), `"other"`) {
			t.Errorf("the error names neither runtime: %v", err)
		}
		sameFiles(t, "a refused StartAttempt", before, fileSet(t, v.runDir(id)))
		if got := len(readEvents(t, v.runDir(id))); got != events {
			t.Errorf("the journal has %d events, was %d", got, events)
		}
		if other.Starts() != 0 || v.rt.Starts() != 0 {
			t.Errorf("a runtime was started: %d and %d", other.Starts(), v.rt.Starts())
		}
		// The refusal is repeatable and the Run is not stopped by it.
		_, err = run.startAttempt(testCtx(t), implementerSpec(t, phase1))
		requireIs(t, err, ErrRuntimeMismatch)
		if _, err := run.State(testCtx(t)); err != nil {
			t.Errorf("State after a refused StartAttempt: %v", err)
		}
	})

	t.Run("a Run created without a runtime records no launch settings", func(t *testing.T) {
		bare := newEnv(t, nil)
		run := bare.create()
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		id := run.ID()
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		rt := completing(t)
		reopened, _ := bare.open(bare.another(func(o *Options) { o.Runtime = rt }), id, OpenParams{})
		before := fileSet(t, bare.runDir(id))
		_, err := reopened.startAttempt(testCtx(t), implementerSpec(t, phase1))
		requireIs(t, err, ErrRuntimeMismatch)
		sameFiles(t, "a refused StartAttempt", before, fileSet(t, bare.runDir(id)))
		if rt.Starts() != 0 {
			t.Errorf("the runtime was started %d times", rt.Starts())
		}
	})

	t.Run("the same runtime is accepted after an Open", func(t *testing.T) {
		v, id := setup(t)
		run, _ := v.open(v.eng, id, OpenParams{})
		attempt, err := run.startAttempt(testCtx(t), implementerSpec(t, phase1))
		if err != nil {
			t.Fatalf("StartAttempt: %v", err)
		}
		if _, err := run.AwaitAttempt(testCtx(t), attempt); err != nil {
			t.Fatal(err)
		}
	})
}

// A host version that differs from the recorded one is a runtime update: it is
// logged once per Run handle, and the launch goes ahead.
func TestStartAttemptLogsARuntimeUpdate(t *testing.T) {
	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	v := newEnv(t, completing(t), func(o *Options) { o.Logger = logger })
	run := v.create()
	driveToExecuting(t, run, phase1, phase2)
	readyPhase(t, run, phase1)
	readyPhase(t, run, phase2)
	id := run.ID()
	if _, err := run.AwaitAttempt(testCtx(t), startImplementer(t, run, phase1)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "host version differs") {
		t.Errorf("a created Run logged a runtime update:\n%s", logs.String())
	}
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}

	newer := fakeDescription()
	newer.HostVersion = "1.1.0"
	output := validOutput(t)
	rt := fakeRuntimeFor(newer, func(fake.Call) fake.Behavior { return fake.Behavior{Output: output} })
	eng := v.another(func(o *Options) { o.Runtime = rt; o.Logger = logger })
	reopened, _ := v.open(eng, id, OpenParams{})
	if _, err := reopened.AwaitAttempt(testCtx(t), startImplementer(t, reopened, phase2)); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if n := strings.Count(out, "host version differs"); n != 1 {
		t.Fatalf("logged %d runtime updates, want 1:\n%s", n, out)
	}
	if !strings.Contains(out, "recorded=1.0.0") || !strings.Contains(out, "current=1.1.0") || !strings.Contains(out, "level=WARN") {
		t.Errorf("the warning does not name both versions:\n%s", out)
	}
	if rt.Starts() != 1 {
		t.Errorf("the runtime was started %d times, want the launch to go ahead", rt.Starts())
	}
}

// startImplementer starts an Implementer Attempt for the Phase.
func startImplementer(t testing.TB, run *Run, phase domain.PhaseID) domain.AttemptID {
	t.Helper()
	id, err := run.startAttempt(testCtx(t), implementerSpec(t, phase))
	if err != nil {
		t.Fatalf("StartAttempt: %v", err)
	}
	return id
}

// syncBuffer is a bytes.Buffer that the control loop may write to while a test
// reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Describe is called once for a created Run and once more for a Run that Open
// resumed, however many Attempts start (SPEC §11, Describe at Create and at the
// first launch, never at Open).
func TestRuntimeIsDescribedOncePerRunHandle(t *testing.T) {
	rt := completing(t)
	v := newEnv(t, rt)
	run := v.create()
	if rt.Describes() != 1 {
		t.Fatalf("Create described the runtime %d times, want once", rt.Describes())
	}
	phases := []domain.PhaseID{phase1, phase2, "phase-03", "phase-04"}
	driveToExecuting(t, run, phases...)
	for _, phase := range phases {
		readyPhase(t, run, phase)
	}
	for _, phase := range phases[:2] {
		if _, err := run.AwaitAttempt(testCtx(t), startImplementer(t, run, phase)); err != nil {
			t.Fatal(err)
		}
	}
	if rt.Describes() != 1 {
		t.Errorf("Create and two StartAttempt calls described the runtime %d times, want once in total", rt.Describes())
	}
	if rt.Starts() != 2 {
		t.Fatalf("the runtime was started %d times, want 2", rt.Starts())
	}

	id := run.ID()
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	reopened, _ := v.open(v.eng, id, OpenParams{})
	if rt.Describes() != 1 {
		t.Errorf("Open described the runtime: %d calls, want it to stay at 1", rt.Describes())
	}
	for _, phase := range phases[2:] {
		if _, err := reopened.AwaitAttempt(testCtx(t), startImplementer(t, reopened, phase)); err != nil {
			t.Fatal(err)
		}
	}
	if rt.Describes() != 2 {
		t.Errorf("an opened Run and two StartAttempt calls described the runtime %d times in total, want 2", rt.Describes())
	}
}

// The session ID is drawn only where the runtime lets the engine choose it
// (R-RUN-10), and it is recorded with the launch intent.
func TestSessionIDIsDrawnOnlyWhereTheRuntimeAssignsIt(t *testing.T) {
	run := func(t *testing.T, desc agent.Description) (*env, *fake.Runtime, domain.AttemptID, *Run) {
		t.Helper()
		output := validOutput(t)
		rt := fakeRuntimeFor(desc, func(fake.Call) fake.Behavior { return fake.Behavior{Output: output} })
		v := newEnv(t, rt)
		r := v.create()
		driveToExecuting(t, r, phase1)
		readyPhase(t, r, phase1)
		id := startImplementer(t, r, phase1)
		if _, err := r.AwaitAttempt(testCtx(t), id); err != nil {
			t.Fatal(err)
		}
		return v, rt, id, r
	}
	bindingOf := func(t *testing.T, v *env, run *Run, id domain.AttemptID) artifact.AttemptBinding {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(v.runDir(run.ID()), filepath.FromSlash(domain.AttemptBindingPath(id))))
		if err != nil {
			t.Fatal(err)
		}
		b, err := artifact.DecodeAttemptBinding(data)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	t.Run("with the capability", func(t *testing.T) {
		v, rt, id, r := run(t, fakeDescription())
		call := rt.Calls()[0]
		if call.Request.SessionID == "" {
			t.Fatal("no session ID was drawn for a runtime that accepts one")
		}
		a, _ := stateOf(t, r).Attempt(id)
		if a.SessionID != call.Request.SessionID || bindingOf(t, v, r, id).SessionID != call.Request.SessionID {
			t.Errorf("the session ID of the request %q is not the one recorded: event %q, binding %q",
				call.Request.SessionID, a.SessionID, bindingOf(t, v, r, id).SessionID)
		}
	})

	t.Run("without the capability", func(t *testing.T) {
		desc := fakeDescription()
		desc.Capabilities.SessionIDBeforeLaunch = false
		v, rt, id, r := run(t, desc)
		if got := rt.Calls()[0].Request.SessionID; got != "" {
			t.Errorf("a session ID %q was drawn for a runtime that cannot accept one", got)
		}
		a, _ := stateOf(t, r).Attempt(id)
		if a.SessionID != "" || bindingOf(t, v, r, id).SessionID != "" {
			t.Errorf("a session ID was recorded with the launch intent: event %q, binding %q", a.SessionID, bindingOf(t, v, r, id).SessionID)
		}
	})
}
