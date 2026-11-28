package agent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
)

// testDescription is a runtime with every capability, a long option, a short
// option and a variable of its own.
func testDescription() agent.Description {
	return agent.Description{
		Name:        "fake",
		HostVersion: "1.0.0",
		Capabilities: agent.Capabilities{
			SessionIDBeforeLaunch: true, Resume: true, StructuredOutput: true, GracefulInterrupt: true,
			StartupDetection: true, LaunchReceipt: true, RefusedCalls: true, UsageReport: true,
			StepCap: true, CostCap: true, Isolation: true, DelegationRemoval: true,
			ReadOnlySubagents: true, ScopeRules: true,
		},
		OwnedArgs:   []string{"--fake-owned", "-f"},
		OwnedEnv:    []string{"FAKE_OWNED"},
		BaselineEnv: []string{"HOME", "PATH"},
		UsageForm:   domain.UsageFormSessionCumulative,
	}
}

func TestOwnsArgument(t *testing.T) {
	owned := []string{"--fake-owned", "-f", "--other", ""}
	tests := []struct {
		name string
		arg  string
		want bool
	}{
		{"long option", "--fake-owned", true},
		{"long option with a value", "--fake-owned=x", true},
		{"long option with an empty value", "--fake-owned=", true},
		{"another long option", "--other", true},
		{"short option", "-f", true},
		{"short option with an attached value", "-fvalue", true},
		{"short option in a group of flags", "-fx", true},
		{"a longer name that only starts like the long option", "--fake-owned-too", false},
		{"a long option that only starts like the short one", "--fast", false},
		{"unrelated long option", "--unrelated", false},
		{"unrelated short option", "-x", false},
		{"unrelated value", "value", false},
		{"a value that equals an owned option is rejected too", "--other", true},
		{"a bare hyphen", "-", false},
		{"the empty argument", "", false},
		{"a short option owned by name only in the middle", "x-f", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := agent.OwnsArgument(owned, tt.arg); got != tt.want {
				t.Errorf("OwnsArgument(%q) = %v, want %v", tt.arg, got, tt.want)
			}
		})
	}
	if agent.OwnsArgument(nil, "--fake-owned") {
		t.Error("an empty list owns nothing")
	}
	// An owned name that is neither long nor short is matched like a long one.
	if !agent.OwnsArgument([]string{"-print"}, "-print=1") || agent.OwnsArgument([]string{"-print"}, "-printer") {
		t.Error("a single-hyphen name of several characters is matched like a long option")
	}
	// A short option whose character is not ASCII is still one character.
	if !agent.OwnsArgument([]string{"-é"}, "-éx") {
		t.Error("a short option of one multi-byte character is matched with an attached value")
	}
}

func TestValidateRole(t *testing.T) {
	d := testDescription()
	tests := []struct {
		name     string
		desc     func(*agent.Description)
		settings agent.RoleSettings
		kinds    []error // each must match; an empty list means no error
		mention  []string
	}{
		{name: "nothing set"},
		{name: "the runtime by its name", settings: agent.RoleSettings{Runtime: "fake"}},
		{
			name:     "another runtime",
			settings: agent.RoleSettings{Runtime: "codex"},
			kinds:    []error{agent.ErrRuntimeUnavailable},
			mention:  []string{"agents.implementer.runtime", `"codex"`},
		},
		{
			name:     "an owned long option",
			settings: agent.RoleSettings{Args: []string{"--keep", "--fake-owned"}},
			kinds:    []error{agent.ErrOwnedArgument},
			mention:  []string{"agents.implementer.args[1]", "--fake-owned"},
		},
		{
			name:     "an owned option with a value",
			settings: agent.RoleSettings{Args: []string{"--fake-owned=x"}},
			kinds:    []error{agent.ErrOwnedArgument},
			mention:  []string{"args[0]"},
		},
		{
			name:     "an owned short option",
			settings: agent.RoleSettings{Args: []string{"-f"}},
			kinds:    []error{agent.ErrOwnedArgument},
		},
		{
			name:     "a group of flags that starts with another flag is not matched",
			settings: agent.RoleSettings{Args: []string{"-vf"}},
		},
		{
			name:     "an owned short option with an attached value",
			settings: agent.RoleSettings{Args: []string{"-fx"}},
			kinds:    []error{agent.ErrOwnedArgument},
		},
		{name: "an option that is not owned", settings: agent.RoleSettings{Args: []string{"--other"}}},
		{
			name:     "an owned variable",
			settings: agent.RoleSettings{Env: []string{"KEEP", "FAKE_OWNED"}},
			kinds:    []error{agent.ErrOwnedEnvironment},
			mention:  []string{"agents.implementer.env[1]", "FAKE_OWNED"},
		},
		{name: "a baseline variable is not owned", settings: agent.RoleSettings{Env: []string{"HOME"}}},
		{
			name:     "isolated without the capability",
			desc:     func(d *agent.Description) { d.Capabilities.Isolation = false },
			settings: agent.RoleSettings{Customization: domain.CustomizationIsolated},
			kinds:    []error{agent.ErrCapabilityMissing},
			mention:  []string{"agents.implementer.hostCustomization"},
		},
		{
			name:     "isolated with the capability",
			settings: agent.RoleSettings{Customization: domain.CustomizationIsolated},
		},
		{
			name:     "inherit without the capability",
			desc:     func(d *agent.Description) { d.Capabilities.Isolation = false },
			settings: agent.RoleSettings{Customization: domain.CustomizationInherit},
		},
		{
			name:     "no customization without the capability",
			desc:     func(d *agent.Description) { d.Capabilities.Isolation = false },
			settings: agent.RoleSettings{},
		},
		{
			name:     "read-only subagents without the capability",
			desc:     func(d *agent.Description) { d.Capabilities.ReadOnlySubagents = false },
			settings: agent.RoleSettings{Subagents: agent.SubagentsReadOnly},
			kinds:    []error{agent.ErrCapabilityMissing},
			mention:  []string{"agents.implementer.subagents"},
		},
		{
			name:     "no subagents without the capability",
			desc:     func(d *agent.Description) { d.Capabilities.ReadOnlySubagents = false },
			settings: agent.RoleSettings{Subagents: agent.SubagentsNone},
		},
		{
			name:     "host scope enforcement without the capability",
			desc:     func(d *agent.Description) { d.Capabilities.ScopeRules = false },
			settings: agent.RoleSettings{ScopeEnforcement: agent.ScopeHost},
			kinds:    []error{agent.ErrCapabilityMissing},
			mention:  []string{"agents.implementer.scopeEnforcement"},
		},
		{
			name:     "detected scope enforcement without the capability",
			desc:     func(d *agent.Description) { d.Capabilities.ScopeRules = false },
			settings: agent.RoleSettings{ScopeEnforcement: agent.ScopeDetect},
		},
		{
			name:     "a definition over the limit",
			desc:     func(d *agent.Description) { d.MaxRoleDefinitionBytes = 8 },
			settings: agent.RoleSettings{Definition: []byte("123456789")},
			kinds:    []error{agent.ErrRoleDefinitionTooLarge},
			mention:  []string{"9 bytes", "at most 8"},
		},
		{
			name:     "a definition at the limit",
			desc:     func(d *agent.Description) { d.MaxRoleDefinitionBytes = 8 },
			settings: agent.RoleSettings{Definition: []byte("12345678")},
		},
		{
			name:     "no limit on the definition",
			settings: agent.RoleSettings{Definition: []byte(strings.Repeat("x", 1<<20))},
		},
		{
			name: "caps without support are not role settings and are not errors",
			desc: func(d *agent.Description) {
				d.Capabilities.StepCap = false
				d.Capabilities.CostCap = false
				d.Capabilities.DelegationRemoval = false
			},
			settings: agent.RoleSettings{},
		},
		{
			name: "several violations are all reported",
			desc: func(d *agent.Description) {
				d.Capabilities.Isolation = false
				d.MaxRoleDefinitionBytes = 1
			},
			settings: agent.RoleSettings{
				Runtime: "codex", Customization: domain.CustomizationIsolated, Subagents: agent.SubagentsReadOnly,
				ScopeEnforcement: agent.ScopeHost, Args: []string{"--fake-owned", "-f"}, Env: []string{"FAKE_OWNED"},
				Definition: []byte("ab"),
			},
			kinds: []error{
				agent.ErrRuntimeUnavailable, agent.ErrOwnedArgument, agent.ErrOwnedEnvironment,
				agent.ErrCapabilityMissing, agent.ErrRoleDefinitionTooLarge,
			},
			mention: []string{"args[0]", "args[1]", "env[0]", "hostCustomization", "runtime", "role definition"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			desc := d
			if tt.desc != nil {
				tt.desc(&desc)
			}
			err := agent.ValidateRole(desc, domain.RoleImplementer, tt.settings)
			if len(tt.kinds) == 0 {
				if err != nil {
					t.Fatalf("ValidateRole = %v, want no error", err)
				}
				return
			}
			if err == nil {
				t.Fatal("ValidateRole = nil, want an error")
			}
			if !errors.Is(err, agent.ErrInvalidRoleSettings) {
				t.Errorf("the error does not match ErrInvalidRoleSettings: %v", err)
			}
			for _, kind := range tt.kinds {
				if !errors.Is(err, kind) {
					t.Errorf("the error does not match %v: %v", kind, err)
				}
			}
			for _, frag := range tt.mention {
				if !strings.Contains(err.Error(), frag) {
					t.Errorf("the message does not mention %q: %v", frag, err)
				}
			}
		})
	}
}

// R-RUN-04, R-RUN-09: args are extra options for the host, and the prompt is
// passed separately. The list must begin with an option, and no element may hold
// a NUL byte, which a command line cannot carry. These violations match
// ErrInvalidRoleSettings and none of the specific sentinels.
func TestValidateRoleChecksTheShapeOfArgs(t *testing.T) {
	d := testDescription()
	specific := []error{
		agent.ErrRuntimeUnavailable, agent.ErrOwnedArgument, agent.ErrOwnedEnvironment,
		agent.ErrCapabilityMissing, agent.ErrRoleDefinitionTooLarge,
	}
	tests := []struct {
		name    string
		args    []string
		mention []string // empty: the args are valid
	}{
		{name: "no args"},
		{name: "an option first, with its value after it", args: []string{"--model-hint", "value", "--other"}},
		{name: "a short option first", args: []string{"-x", "value"}},
		{name: "an option with an attached value first", args: []string{"--level=3"}},
		{name: "a value first", args: []string{"value", "--other"}, mention: []string{"agents.implementer.args[0]", `"value"`, "begin with an option"}},
		{name: "a bare hyphen first", args: []string{"-", "--other"}, mention: []string{"agents.implementer.args[0]", `"-"`}},
		{name: "a negative number first", args: []string{"-1", "--other"}, mention: []string{"agents.implementer.args[0]", `"-1"`}},
		{name: "a hyphen and a digit as a long form", args: []string{"--1"}, mention: []string{"args[0]"}},
		{name: "a value first is refused although an option follows", args: []string{"foo", "--bar", "baz"}, mention: []string{"args[0]"}},
		{name: "a lone value", args: []string{"value"}, mention: []string{"args[0]"}},
		{name: "an empty first element", args: []string{"", "--other"}, mention: []string{"args[0]"}},
		{name: "a NUL byte in the only element", args: []string{"-\x00"}, mention: []string{"agents.implementer.args[0]", "NUL"}},
		{name: "a NUL byte in a later element", args: []string{"--other", "a\x00b"}, mention: []string{"agents.implementer.args[1]", "NUL"}},
		{name: "a NUL byte as a whole element", args: []string{"--other", "\x00"}, mention: []string{"args[1]", "NUL"}},
		{name: "a NUL byte in the first element of a value-first list", args: []string{"v\x00"}, mention: []string{"args[0]", "NUL", "begin with an option"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := agent.ValidateRole(d, domain.RoleImplementer, agent.RoleSettings{Args: tt.args})
			if len(tt.mention) == 0 {
				if err != nil {
					t.Fatalf("ValidateRole = %v, want no error", err)
				}
				return
			}
			if err == nil {
				t.Fatal("ValidateRole = nil, want an error")
			}
			if !errors.Is(err, agent.ErrInvalidRoleSettings) {
				t.Errorf("the error does not match ErrInvalidRoleSettings: %v", err)
			}
			for _, kind := range specific {
				if errors.Is(err, kind) {
					t.Errorf("the error matches the specific sentinel %v: %v", kind, err)
				}
			}
			for _, frag := range tt.mention {
				if !strings.Contains(err.Error(), frag) {
					t.Errorf("the message does not mention %q: %v", frag, err)
				}
			}
		})
	}

	// The shape is reported together with the other violations, and the name of
	// the role comes from the call.
	err := agent.ValidateRole(d, domain.RolePlanner, agent.RoleSettings{Args: []string{"value", "--fake-owned"}})
	if !errors.Is(err, agent.ErrOwnedArgument) || !errors.Is(err, agent.ErrInvalidRoleSettings) {
		t.Errorf("ValidateRole = %v, want the owned argument and the invalid setting reported together", err)
	}
	for _, frag := range []string{"agents.planner.args[0]", "agents.planner.args[1]"} {
		if err == nil || !strings.Contains(err.Error(), frag) {
			t.Errorf("the message does not mention %q: %v", frag, err)
		}
	}
}

// Each violation matches the general sentinel, and only its own specific one.
func TestValidateRoleKindsAreSeparate(t *testing.T) {
	d := testDescription()
	err := agent.ValidateRole(d, domain.RolePlanner, agent.RoleSettings{Args: []string{"--fake-owned"}})
	for _, other := range []error{
		agent.ErrRuntimeUnavailable, agent.ErrOwnedEnvironment, agent.ErrCapabilityMissing, agent.ErrRoleDefinitionTooLarge,
	} {
		if errors.Is(err, other) {
			t.Errorf("an owned argument matches %v: %v", other, err)
		}
	}
	if !strings.Contains(err.Error(), "agents.planner.args[0]") {
		t.Errorf("the message does not name the role of the call: %v", err)
	}
}

func TestResolveCustomization(t *testing.T) {
	with, without := testDescription(), testDescription()
	without.Capabilities.Isolation = false
	type tc struct {
		name        string
		desc        agent.Description
		role        domain.Role
		requested   domain.Customization
		want        domain.Customization
		unavailable bool
	}
	tests := []tc{
		{"evaluator default with isolation", with, domain.RoleEvaluator, "", domain.CustomizationIsolated, false},
		{"evaluator default without isolation", without, domain.RoleEvaluator, "", domain.CustomizationInherit, true},
		{"evaluator explicit inherit with isolation", with, domain.RoleEvaluator, domain.CustomizationInherit, domain.CustomizationInherit, false},
		{"evaluator explicit inherit without isolation", without, domain.RoleEvaluator, domain.CustomizationInherit, domain.CustomizationInherit, false},
		{"evaluator explicit isolated with isolation", with, domain.RoleEvaluator, domain.CustomizationIsolated, domain.CustomizationIsolated, false},
		{"evaluator explicit isolated without isolation is returned as asked", without, domain.RoleEvaluator, domain.CustomizationIsolated, domain.CustomizationIsolated, false},
	}
	for _, role := range []domain.Role{domain.RoleCoordinator, domain.RolePlanner, domain.RoleImplementer} {
		for _, d := range []struct {
			name string
			desc agent.Description
		}{{"with isolation", with}, {"without isolation", without}} {
			tests = append(tests,
				tc{string(role) + " default " + d.name, d.desc, role, "", domain.CustomizationInherit, false},
				tc{string(role) + " explicit isolated " + d.name, d.desc, role, domain.CustomizationIsolated, domain.CustomizationIsolated, false},
				tc{string(role) + " explicit inherit " + d.name, d.desc, role, domain.CustomizationInherit, domain.CustomizationInherit, false},
			)
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, unavailable := agent.ResolveCustomization(tt.desc, tt.role, tt.requested)
			if got != tt.want || unavailable != tt.unavailable {
				t.Errorf("ResolveCustomization = %q, %v; want %q, %v", got, unavailable, tt.want, tt.unavailable)
			}
		})
	}
}

func TestCheckReceipt(t *testing.T) {
	launch := agent.Launch{
		Workspace:    "/work/space",
		SessionID:    "11111111-2222-4333-8444-555555555555",
		RemovedTools: []string{"Agent", "Delegate"},
	}
	tests := []struct {
		name    string
		launch  agent.Launch
		receipt domain.LaunchReceipt
		want    []domain.ReceiptMismatch
	}{
		{"an empty receipt", launch, domain.LaunchReceipt{}, nil},
		{
			"equal values",
			launch,
			domain.LaunchReceipt{
				WorkingDirectory: "/work/space", SessionID: "11111111-2222-4333-8444-555555555555",
				Tools: []string{"Read", "Edit"},
			},
			nil,
		},
		{
			"a trailing slash is the same directory",
			launch,
			domain.LaunchReceipt{WorkingDirectory: "/work/space/"},
			nil,
		},
		{
			"a dot segment is the same directory",
			launch,
			domain.LaunchReceipt{WorkingDirectory: "/work/./space"},
			nil,
		},
		{
			"another working directory",
			launch,
			domain.LaunchReceipt{WorkingDirectory: "/work/other"},
			[]domain.ReceiptMismatch{{Field: domain.ReceiptFieldWorkingDirectory, Expected: "/work/space", Reported: "/work/other"}},
		},
		{
			"another session ID",
			launch,
			domain.LaunchReceipt{SessionID: "99999999-2222-4333-8444-555555555555"},
			[]domain.ReceiptMismatch{{
				Field: domain.ReceiptFieldSessionID, Expected: "11111111-2222-4333-8444-555555555555",
				Reported: "99999999-2222-4333-8444-555555555555",
			}},
		},
		{
			"one removed tool is still listed",
			launch,
			domain.LaunchReceipt{Tools: []string{"Read", "Agent"}},
			[]domain.ReceiptMismatch{{Field: domain.ReceiptFieldTools, Reported: "Agent"}},
		},
		{
			"two removed tools are still listed",
			launch,
			domain.LaunchReceipt{Tools: []string{"Delegate", "Read", "Agent"}},
			[]domain.ReceiptMismatch{
				{Field: domain.ReceiptFieldTools, Reported: "Agent"},
				{Field: domain.ReceiptFieldTools, Reported: "Delegate"},
			},
		},
		{
			"a tool that was not removed is not compared",
			launch,
			domain.LaunchReceipt{Tools: []string{"Read", "Bash", "agent"}},
			nil,
		},
		{
			"a launch without a session ID has nothing to contradict",
			agent.Launch{Workspace: "/work/space"},
			domain.LaunchReceipt{SessionID: "chosen-by-the-host"},
			nil,
		},
		{
			"a launch without a workspace has nothing to contradict",
			agent.Launch{SessionID: "s"},
			domain.LaunchReceipt{WorkingDirectory: "/anywhere"},
			nil,
		},
		{
			"a launch that removed no tool",
			agent.Launch{Workspace: "/work/space"},
			domain.LaunchReceipt{Tools: []string{"Agent"}},
			nil,
		},
		{
			"the permission mode is never compared",
			launch,
			domain.LaunchReceipt{PermissionMode: "anything", Model: "m", HostVersion: "9"},
			nil,
		},
		{
			"every kind of contradiction at once",
			launch,
			domain.LaunchReceipt{WorkingDirectory: "/x", SessionID: "other", Tools: []string{"Agent"}},
			[]domain.ReceiptMismatch{
				{Field: domain.ReceiptFieldWorkingDirectory, Expected: "/work/space", Reported: "/x"},
				{Field: domain.ReceiptFieldSessionID, Expected: "11111111-2222-4333-8444-555555555555", Reported: "other"},
				{Field: domain.ReceiptFieldTools, Reported: "Agent"},
			},
		},
		{
			"a removed tool that is listed twice in the launch is reported once",
			agent.Launch{RemovedTools: []string{"Agent", "Agent"}},
			domain.LaunchReceipt{Tools: []string{"Agent", "Agent"}},
			[]domain.ReceiptMismatch{{Field: domain.ReceiptFieldTools, Reported: "Agent"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := agent.CheckReceipt(tt.launch, tt.receipt)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("CheckReceipt = %+v, want %+v", got, tt.want)
			}
			for _, m := range got {
				if err := m.Validate(); err != nil {
					t.Errorf("mismatch %+v does not validate: %v", m, err)
				}
			}
		})
	}
}

func TestEventKindsAreDistinct(t *testing.T) {
	kinds := []agent.EventKind{
		agent.EventLaunched, agent.EventSessionStarted, agent.EventAPIRetry, agent.EventRateLimit,
		agent.EventToolUse, agent.EventResult, agent.EventStopStage, agent.EventExited,
		agent.EventRecordDiscarded, agent.EventHostRecord,
	}
	seen := map[agent.EventKind]bool{}
	for _, k := range kinds {
		if k == "" || seen[k] {
			t.Errorf("event kind %q is empty or repeated", k)
		}
		seen[k] = true
	}
}
