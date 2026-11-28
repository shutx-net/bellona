package claudecode

import (
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
)

// fullRequest sets every field that buildArgs and buildEnv read.
func fullRequest() agent.Request {
	return agent.Request{
		Role:           domain.RoleImplementer,
		Model:          "claude-test-model",
		Effort:         "high",
		RoleDefinition: []byte("# The role\n\nDo the work."),
		Instructions:   "SECRET-PROMPT-TEXT: implement the task",
		Workspace:      "/work",
		OutputSchema:   `{"type":"object"}`,
		SessionID:      "11111111-2222-4333-8444-555555555555",
		Limits:         agent.TurnLimits{MaxAgentSteps: 12, MaxTurnCostUSD: 0.5},
		Timeouts:       agent.Timeouts{Turn: 90 * time.Second, Startup: time.Minute, Grace: 5 * time.Second},
		Customization:  domain.CustomizationIsolated,
		MayDelegate:    false,
		Env:            []string{"EXTRA_ONE"},
		ExtraArgs:      []string{"--tools", "Read,Grep", "--some-user-flag"},
	}
}

func TestBuildArgsHoldsTheFullRequestInOrder(t *testing.T) {
	got := buildArgs(fullRequest())
	want := []string{
		"-p", "--output-format", "stream-json", "--verbose",
		"--session-id", "11111111-2222-4333-8444-555555555555",
		"--model", "claude-test-model",
		"--effort", "high",
		"--max-turns", "12",
		"--max-budget-usd", "0.5",
		"--json-schema", `{"type":"object"}`,
		"--append-system-prompt", "# The role\n\nDo the work.",
		"--safe-mode",
		"--disallowedTools", "Task,Workflow,RemoteTrigger,SendMessage",
		"--tools", "Read,Grep", "--some-user-flag",
	}
	if !slices.Equal(got, want) {
		t.Errorf("buildArgs =\n%q\nwant\n%q", got, want)
	}
}

func TestBuildArgsOmitsEveryOptionalFieldThatIsNotSet(t *testing.T) {
	req := agent.Request{Role: domain.RoleImplementer, MayDelegate: true}
	got := buildArgs(req)
	want := []string{"-p", "--output-format", "stream-json", "--verbose"}
	if !slices.Equal(got, want) {
		t.Errorf("buildArgs of an empty request = %q, want %q", got, want)
	}

	// Each field on its own adds exactly its option.
	cases := []struct {
		name string
		set  func(*agent.Request)
		want []string
	}{
		{"session ID", func(r *agent.Request) { r.SessionID = "sid" }, []string{"--session-id", "sid"}},
		{"model", func(r *agent.Request) { r.Model = "m" }, []string{"--model", "m"}},
		{"effort", func(r *agent.Request) { r.Effort = "low" }, []string{"--effort", "low"}},
		{"step cap", func(r *agent.Request) { r.Limits.MaxAgentSteps = 3 }, []string{"--max-turns", "3"}},
		{"cost cap", func(r *agent.Request) { r.Limits.MaxTurnCostUSD = 2 }, []string{"--max-budget-usd", "2"}},
		{"schema", func(r *agent.Request) { r.OutputSchema = "{}" }, []string{"--json-schema", "{}"}},
		{"role definition", func(r *agent.Request) { r.RoleDefinition = []byte("def") }, []string{"--append-system-prompt", "def"}},
		{"isolated", func(r *agent.Request) { r.Customization = domain.CustomizationIsolated }, []string{"--safe-mode"}},
		{"extra args", func(r *agent.Request) { r.ExtraArgs = []string{"--x-flag"} }, []string{"--x-flag"}},
	}
	for _, c := range cases {
		req := agent.Request{MayDelegate: true}
		c.set(&req)
		if got, want := buildArgs(req)[4:], c.want; !slices.Equal(got, want) {
			t.Errorf("%s: the options after the fixed four = %q, want %q", c.name, got, want)
		}
	}
}

func TestBuildArgsFormatsTheCostCapWithoutAnExponentOrTrailingZeros(t *testing.T) {
	for _, c := range []struct {
		cost float64
		want string
	}{{5, "5"}, {0.5, "0.5"}, {0.25, "0.25"}, {1e-7, "0.0000001"}, {1234567.5, "1234567.5"}} {
		req := agent.Request{Limits: agent.TurnLimits{MaxTurnCostUSD: c.cost}, MayDelegate: true}
		got := buildArgs(req)
		i := slices.Index(got, "--max-budget-usd")
		if i < 0 || got[i+1] != c.want {
			t.Errorf("cost %v: arguments %q, want the value %q", c.cost, got, c.want)
		}
	}
}

func TestBuildArgsMapsTheCustomizationScope(t *testing.T) {
	for _, c := range []struct {
		scope domain.Customization
		want  bool
	}{{domain.CustomizationIsolated, true}, {domain.CustomizationInherit, false}, {"", false}} {
		req := agent.Request{Customization: c.scope, MayDelegate: true}
		if got := slices.Contains(buildArgs(req), "--safe-mode"); got != c.want {
			t.Errorf("customization %q: --safe-mode present = %v, want %v", c.scope, got, c.want)
		}
	}
}

func TestBuildArgsRemovesTheDelegationToolsOnlyForARoleThatMayNotDelegate(t *testing.T) {
	deny := buildArgs(agent.Request{MayDelegate: false})
	i := slices.Index(deny, "--disallowedTools")
	if i < 0 {
		t.Fatalf("a role that may not delegate: no --disallowedTools in %q", deny)
	}
	removed := strings.Split(deny[i+1], ",")
	if want := []string{"Task", "Workflow", "RemoteTrigger", "SendMessage"}; !slices.Equal(removed, want) {
		t.Errorf("removed tools = %q, want %q", removed, want)
	}
	for _, kept := range []string{"ListAgents", "CronCreate", "ScheduleWakeup"} {
		if slices.Contains(removed, kept) {
			t.Errorf("%s starts no other agent and must not be removed", kept)
		}
	}
	if allow := buildArgs(agent.Request{MayDelegate: true}); slices.Contains(allow, "--disallowedTools") {
		t.Errorf("a role that may delegate: --disallowedTools in %q", allow)
	}
}

func TestBuildArgsPutsTheRolesOwnArgumentsLastAndUnchanged(t *testing.T) {
	extra := []string{"--tools", "Read", "--disallowedTools", "Edit", "--zeta", "--alpha=1"}
	req := fullRequest()
	req.ExtraArgs = slices.Clone(extra)
	got := buildArgs(req)
	if tail := got[len(got)-len(extra):]; !slices.Equal(tail, extra) {
		t.Errorf("the tail of the arguments = %q, want the role's arguments %q", tail, extra)
	}
	if !slices.Equal(req.ExtraArgs, extra) {
		t.Errorf("buildArgs changed the role's arguments: %q", req.ExtraArgs)
	}
}

func TestBuildArgsNeverHoldsThePrompt(t *testing.T) {
	req := fullRequest()
	for _, a := range buildArgs(req) {
		if strings.Contains(a, "SECRET-PROMPT-TEXT") {
			t.Fatalf("the prompt is in the argument %q; it goes to standard input", a)
		}
	}
}

func TestEveryOptionThatBuildArgsEmitsIsOwnedExceptTheToolRemoval(t *testing.T) {
	req := fullRequest()
	req.ExtraArgs = nil
	got := buildArgs(req)
	seen := 0
	for _, a := range got {
		if !strings.HasPrefix(a, "-") || a == "--disallowedTools" {
			continue
		}
		seen++
		if !agent.OwnsArgument(ownedArgs, a) {
			t.Errorf("the adapter emits %q, which is not in the owned list", a)
		}
	}
	if seen < 10 {
		t.Errorf("only %d options checked in %q", seen, got)
	}
	if agent.OwnsArgument(ownedArgs, "--disallowedTools") {
		t.Error("--disallowedTools is owned, but a user may use it too (R-WS-08)")
	}
}

func TestTheOwnedListHoldsEveryOptionTheAdapterSetsOrMustProtect(t *testing.T) {
	for _, name := range []string{
		"-p", "--print", "--output-format", "--input-format", "--json-schema",
		"--session-id", "-r", "--resume", "-c", "--continue", "--fork-session", "--no-session-persistence",
		"--model", "--effort", "--max-turns", "--max-budget-usd", "--verbose", "--append-system-prompt",
		"--safe-mode", "--bare",
	} {
		if !slices.Contains(ownedArgs, name) {
			t.Errorf("%s is missing from the owned arguments", name)
		}
		if !agent.OwnsArgument(ownedArgs, name) {
			t.Errorf("OwnsArgument does not recognise %s", name)
		}
	}
	if !agent.OwnsArgument(ownedArgs, "--model=other") {
		t.Error("the name=value form of an owned option is not recognised")
	}
	if agent.OwnsArgument(ownedArgs, "--tools") {
		t.Error("--tools must stay available to a role")
	}
}

func TestBuildArgsNeverGrantsPermissionsOrTouchesTheSandbox(t *testing.T) {
	forbidden := []string{
		"--permission-mode", "--allowedTools", "--allowed-tools", "--dangerously-skip-permissions", "--settings", "--add-dir",
	}
	for _, mod := range []func(*agent.Request){
		func(*agent.Request) {},
		func(r *agent.Request) { r.MayDelegate = true },
		func(r *agent.Request) { r.Customization = domain.CustomizationInherit },
	} {
		req := fullRequest()
		req.ExtraArgs = nil
		mod(&req)
		for _, a := range buildArgs(req) {
			if slices.Contains(forbidden, a) || strings.Contains(strings.ToLower(a), "sandbox") {
				t.Errorf("the adapter emits %q, which grants permissions or touches the sandbox", a)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// The environment
// ---------------------------------------------------------------------------

// lookupOf returns a lookup that reads a map, so that a test does not depend on
// the environment of the process that runs it.
func lookupOf(env map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	}
}

func TestBuildEnvPassesOnlySetBaselineVariablesAndTheNamedOnes(t *testing.T) {
	lookup := lookupOf(map[string]string{
		"HOME":                  "/home/tester",
		"PATH":                  "/usr/bin",
		"LANG":                  "C.UTF-8",
		"EMPTY_BUT_SET":         "",
		"NAMED_VARIABLE":        "named-value",
		"NOT_NAMED_CANARY":      "canary-value",
		"ANTHROPIC_API_KEY":     "key-value",
		"CLAUDE_CODE_SOMETHING": "x",
		"http_proxy":            "http://proxy",
	})
	req := agent.Request{Env: []string{"NAMED_VARIABLE", "EMPTY_BUT_SET", "NAMED_BUT_UNSET"}}
	env, names := buildEnv(req, lookup)

	wantNames := []string{"EMPTY_BUT_SET", "HOME", "LANG", "NAMED_VARIABLE", "PATH", "http_proxy"}
	if !slices.Equal(names, wantNames) {
		t.Errorf("names = %q, want %q", names, wantNames)
	}
	wantEnv := []string{
		"EMPTY_BUT_SET=", "HOME=/home/tester", "LANG=C.UTF-8", "NAMED_VARIABLE=named-value",
		"PATH=/usr/bin", "http_proxy=http://proxy",
	}
	if !slices.Equal(env, wantEnv) {
		t.Errorf("env = %q, want %q", env, wantEnv)
	}
	joined := strings.Join(env, "\n")
	for _, absent := range []string{"canary-value", "key-value", "NOT_NAMED_CANARY", "ANTHROPIC_API_KEY", "CLAUDE_CODE_SOMETHING"} {
		if strings.Contains(joined, absent) {
			t.Errorf("%q reached the environment of the host, although nothing names it", absent)
		}
	}
}

func TestBuildEnvSetsTheWaitCeilingToTheTurnTimeout(t *testing.T) {
	lookup := lookupOf(map[string]string{"HOME": "/h"})
	for _, c := range []struct {
		turn time.Duration
		want string
	}{{90 * time.Second, "90000"}, {time.Hour, "3600000"}, {1500 * time.Microsecond, "1"}, {time.Nanosecond, "1"}} {
		env, names := buildEnv(agent.Request{Timeouts: agent.Timeouts{Turn: c.turn}}, lookup)
		if want := "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS=" + c.want; !slices.Contains(env, want) {
			t.Errorf("Turn %s: env %q lacks %q", c.turn, env, want)
		}
		if !slices.Contains(names, "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS") {
			t.Errorf("Turn %s: the wait ceiling is passed but its name is not listed: %q", c.turn, names)
		}
	}
	env, names := buildEnv(agent.Request{}, lookup)
	if slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, "CLAUDE_CODE_PRINT_BG_WAIT") }) ||
		slices.Contains(names, "CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS") {
		t.Errorf("without a Turn timeout the wait ceiling is left to the host: env %q", env)
	}
}

func TestBuildEnvListsEachNameOnceAndSorted(t *testing.T) {
	lookup := lookupOf(map[string]string{"HOME": "/h", "PATH": "/p", "Z_VAR": "z", "A_VAR": "a"})
	req := agent.Request{
		Env:      []string{"Z_VAR", "HOME", "A_VAR", "Z_VAR"},
		Timeouts: agent.Timeouts{Turn: time.Minute},
	}
	env, names := buildEnv(req, lookup)
	if !sort.StringsAreSorted(names) {
		t.Errorf("names are not sorted: %q", names)
	}
	if len(slices.Compact(slices.Clone(names))) != len(names) {
		t.Errorf("a name is listed twice: %q", names)
	}
	if len(env) != len(names) {
		t.Errorf("%d entries for %d names", len(env), len(names))
	}
	for i, e := range env {
		if name, _, _ := strings.Cut(e, "="); name != names[i] {
			t.Errorf("entry %d is %q, want the variable %q", i, e, names[i])
		}
	}
}

func TestTheAdapterSetValueOfTheWaitCeilingBeatsARequestThatNamesIt(t *testing.T) {
	lookup := lookupOf(map[string]string{"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS": "1"})
	req := agent.Request{Env: []string{"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS"}, Timeouts: agent.Timeouts{Turn: 2 * time.Second}}
	env, _ := buildEnv(req, lookup)
	if want := []string{"CLAUDE_CODE_PRINT_BG_WAIT_CEILING_MS=2000"}; !slices.Equal(env, want) {
		t.Errorf("env = %q, want %q", env, want)
	}
	// Without a Turn timeout, a value from Bellona's environment must not leak in
	// either: the adapter owns the variable.
	env, _ = buildEnv(agent.Request{Env: req.Env}, lookup)
	if len(env) != 0 {
		t.Errorf("env = %q, want none", env)
	}
}

func TestBaselineDoesNotInheritHostOverrides(t *testing.T) {
	for _, name := range baselineEnv {
		if strings.HasPrefix(name, "ANTHROPIC_") || strings.HasPrefix(name, "CLAUDE_CODE_") {
			t.Errorf("%s is in the baseline; it could override the model, the effort or the credentials", name)
		}
	}
	for _, name := range []string{"HOME", "PATH", "LANG", "XDG_STATE_HOME", "CLAUDE_CONFIG_DIR", "HTTPS_PROXY", "no_proxy", "SSL_CERT_FILE"} {
		if !slices.Contains(baselineEnv, name) {
			t.Errorf("%s is missing from the baseline", name)
		}
	}
}
