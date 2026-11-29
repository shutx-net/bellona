package planfile_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/runtime/planfile"
)

var _ agent.Runtime = (*planfile.Runtime)(nil)

// planBytes is a plan as the runtime sees it: opaque bytes. The runtime neither
// decodes nor validates them, so the tests use text that is no plan at all next
// to text that looks like one.
var planBytes = []byte(`{"schemaVersion":1,"goal":"hand-written"}`)

// plannerRequest is a Planner request with a workspace and no session.
func plannerRequest() agent.Request {
	return agent.Request{Role: domain.RolePlanner, Workspace: "/work/integration", Instructions: "plan it"}
}

func newRuntime(t *testing.T, plan []byte) *planfile.Runtime {
	t.Helper()
	rt, err := planfile.New(plan)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return rt
}

func startPlanner(t *testing.T, rt *planfile.Runtime, req agent.Request) agent.Execution {
	t.Helper()
	ex, err := rt.Start(t.Context(), req)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return ex
}

func wait(t *testing.T, ex agent.Execution) agent.Result {
	t.Helper()
	res, err := ex.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	return res
}

// recordingSink fails the test on any write: the runtime writes nothing to the
// sinks of the request.
type recordingSink struct {
	t    *testing.T
	name string
}

func (s recordingSink) Write(p []byte) (int, error) {
	s.t.Errorf("the runtime wrote %q to Request.%s", p, s.name)
	return len(p), nil
}

func TestNewRefusesAnEmptyPlan(t *testing.T) {
	for name, plan := range map[string][]byte{"nil": nil, "empty": {}, "empty with capacity": make([]byte, 0, 8)} {
		rt, err := planfile.New(plan)
		if !errors.Is(err, planfile.ErrEmptyPlan) || rt != nil {
			t.Errorf("New(%s plan) = %v, %v; want nil and ErrEmptyPlan", name, rt, err)
		}
	}
	// A plan that is not a valid plan is still served: the engine validates it.
	for _, plan := range [][]byte{[]byte("x"), []byte("not json"), {0, 1, 2}} {
		if _, err := planfile.New(plan); err != nil {
			t.Errorf("New(%q): %v, want nil", plan, err)
		}
	}
}

func TestNewKeepsACopyOfThePlan(t *testing.T) {
	given := bytes.Clone(planBytes)
	rt := newRuntime(t, given)
	given[0] = '!' // the caller reuses its slice
	got := wait(t, startPlanner(t, rt, plannerRequest()))
	if !bytes.Equal(got.Output, planBytes) {
		t.Errorf("the output is %q after the caller edited its slice, want %q", got.Output, planBytes)
	}
}

func TestEveryResultCarriesACopyOfThePlan(t *testing.T) {
	rt := newRuntime(t, planBytes)
	first := wait(t, startPlanner(t, rt, plannerRequest()))
	if !bytes.Equal(first.Output, planBytes) {
		t.Fatalf("the output is %q, want %q", first.Output, planBytes)
	}
	for i := range first.Output {
		first.Output[i] = 'X' // a caller edits what it got
	}
	second := wait(t, startPlanner(t, rt, plannerRequest()))
	if !bytes.Equal(second.Output, planBytes) {
		t.Errorf("a later result carries %q after the caller edited an earlier one, want %q", second.Output, planBytes)
	}
	if len(first.Output) > 0 && &first.Output[0] == &second.Output[0] {
		t.Error("two results share their output")
	}
}

func TestDescribe(t *testing.T) {
	rt := newRuntime(t, planBytes)
	got, err := rt.Describe(t.Context())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	// An empty HostVersion, no capability, no owned argument or variable, no
	// baseline variable, no limit on the role definition, usage per Turn.
	want := agent.Description{Name: "plan-file", UsageForm: domain.UsageFormTurn}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Describe = %+v, want %+v", got, want)
	}
	if planfile.Name != "plan-file" {
		t.Errorf("Name = %q, want plan-file", planfile.Name)
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9-]*$`).MatchString(got.Name) {
		t.Errorf("the name %q does not match the runtime-name pattern of the configuration", got.Name)
	}
	if !got.UsageForm.Valid() {
		t.Errorf("the usage form %q is not valid", got.UsageForm)
	}
	// A done context does not matter: the runtime runs nothing to learn its
	// description.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if again, err := rt.Describe(ctx); err != nil || !reflect.DeepEqual(again, want) {
		t.Errorf("Describe with a done context = %+v, %v; want %+v, nil", again, err, want)
	}
}

func TestStartServesThePlanToThePlanner(t *testing.T) {
	rt := newRuntime(t, planBytes)
	tests := []struct {
		name    string
		session domain.SessionID
	}{
		{"no session", ""},
		{"a session chosen by the engine", "session-from-the-engine"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := plannerRequest()
			req.SessionID = tt.session
			// Everything that a real host would act on is set, and the runtime acts
			// on none of it.
			req.Model, req.Effort = "some-model", "high"
			req.RoleDefinition = []byte("the definition")
			req.OutputSchema = `{"type":"object"}`
			req.Env = []string{"HOME", "PATH"}
			req.ExtraArgs = []string{"--whatever"}
			req.MayDelegate = false
			req.Limits = agent.TurnLimits{MaxAgentSteps: 5, MaxTurnCostUSD: 1}
			req.Timeouts = agent.Timeouts{Turn: time.Minute, Startup: time.Second, Grace: time.Second}
			req.Customization = domain.CustomizationIsolated
			req.Stdout = recordingSink{t, "Stdout"}
			req.Stderr = recordingSink{t, "Stderr"}

			ex := startPlanner(t, rt, req)
			// The Events channel is closed and empty before Wait.
			select {
			case ev, ok := <-ex.Events():
				if ok {
					t.Errorf("Events delivered %+v, want a closed channel", ev)
				}
			default:
				t.Error("Events is not closed")
			}
			res, err := ex.Wait()
			if err != nil {
				t.Fatalf("Wait: %v", err)
			}
			want := agent.Result{
				SessionID: tt.session,
				Outcome:   domain.OutcomeCompleted,
				Output:    bytes.Clone(planBytes),
				ExitCode:  0,
				Launch:    agent.Launch{Workspace: "/work/integration"},
			}
			if !reflect.DeepEqual(res, want) {
				t.Errorf("Wait = %+v, want %+v", res, want)
			}
			// Spelled out, because DeepEqual cannot tell nil from empty: no
			// environment, no removed tools, no cap applied, no stop, no receipt, no
			// report of refusals, models, usage or subagents.
			switch {
			case len(res.Launch.Environment) != 0, len(res.Launch.RemovedTools) != 0,
				res.Launch.StepCapApplied, res.Launch.CostCapApplied:
				t.Errorf("Launch = %+v, want only the workspace", res.Launch)
			case res.Stop != "", len(res.Stages) != 0, res.Signal != "", res.Detail != "":
				t.Errorf("a stop is reported: %+v", res)
			case res.Receipt != nil, res.PermissionDenials != nil, res.Models != nil, res.SubagentsSpawned != nil, res.PipesHeldOpen:
				t.Errorf("the host reports something that the runtime has no host for: %+v", res)
			case !res.Usage.IsZero():
				t.Errorf("usage = %+v, want none", res.Usage)
			}
		})
	}
}

func TestStartedExecutionHasNoMoreToDo(t *testing.T) {
	// The execution has ended when Start returns: a Cancel, also with a context
	// that is already done, and a context that is cancelled after Start change
	// nothing, and the result has no stop cause.
	rt := newRuntime(t, planBytes)
	ctx, cancelStart := context.WithCancel(t.Context())
	ex, err := rt.Start(ctx, plannerRequest())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	cancelStart()
	done, cancelDone := context.WithCancel(t.Context())
	cancelDone()
	for i, c := range []context.Context{t.Context(), done, t.Context()} {
		if err := ex.Cancel(c); err != nil {
			t.Errorf("Cancel #%d = %v, want nil", i+1, err)
		}
	}
	res := wait(t, ex)
	if res.Outcome != domain.OutcomeCompleted || res.Stop != "" || res.ExitCode != 0 || !bytes.Equal(res.Output, planBytes) {
		t.Errorf("Wait after Cancel = %+v, want the completed result with the plan and no stop cause", res)
	}
	// A Cancel after Wait has no effect either.
	if err := ex.Cancel(t.Context()); err != nil {
		t.Errorf("Cancel after Wait = %v, want nil", err)
	}
}

func TestWaitTwiceIsAnError(t *testing.T) {
	ex := startPlanner(t, newRuntime(t, planBytes), plannerRequest())
	first := wait(t, ex)
	if !bytes.Equal(first.Output, planBytes) {
		t.Fatalf("the first Wait returned %q", first.Output)
	}
	res, err := ex.Wait()
	if err == nil {
		t.Fatalf("the second Wait = %+v, nil; want an error", res)
	}
	if res.Output != nil || res.Outcome != "" {
		t.Errorf("the second Wait returned a result with its error: %+v", res)
	}
	if again, err := ex.Wait(); err == nil {
		t.Errorf("the third Wait = %+v, nil; want an error", again)
	}
}

func TestStartRefusesEveryRoleButThePlanner(t *testing.T) {
	rt := newRuntime(t, planBytes)
	roles := append(domain.Roles(), domain.Role(""), domain.Role("planner "), domain.Role("PLANNER"))
	for _, role := range roles {
		if role == domain.RolePlanner {
			continue
		}
		req := plannerRequest()
		req.Role = role
		ex, err := rt.Start(t.Context(), req)
		if !errors.Is(err, planfile.ErrNotPlanner) || ex != nil {
			t.Errorf("Start for the role %q = %v, %v; want nil and ErrNotPlanner", role, ex, err)
		}
	}
	// The refusals leave the runtime usable.
	if res := wait(t, startPlanner(t, rt, plannerRequest())); !bytes.Equal(res.Output, planBytes) {
		t.Errorf("the output after the refusals is %q", res.Output)
	}
}

func TestStartRefusesAContextThatIsDone(t *testing.T) {
	rt := newRuntime(t, planBytes)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	tests := []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"cancelled", canceled, context.Canceled},
		{"past its deadline", expired, context.DeadlineExceeded},
	}
	for _, tt := range tests {
		ex, err := rt.Start(tt.ctx, plannerRequest())
		if !errors.Is(err, tt.want) || ex != nil {
			t.Errorf("Start with a context that is %s = %v, %v; want nil and %v", tt.name, ex, err, tt.want)
		}
	}
	// The role is checked first, so a wrong role is reported as such whatever
	// the context.
	req := plannerRequest()
	req.Role = domain.RoleImplementer
	if _, err := rt.Start(canceled, req); !errors.Is(err, planfile.ErrNotPlanner) {
		t.Errorf("Start for the Implementer with a done context = %v, want ErrNotPlanner", err)
	}
}

func TestResumeIsUnsupported(t *testing.T) {
	rt := newRuntime(t, planBytes)
	for _, role := range domain.Roles() {
		req := plannerRequest()
		req.Role = role
		ex, err := rt.Resume(t.Context(), "session-1", req)
		if !errors.Is(err, planfile.ErrResumeUnsupported) || ex != nil {
			t.Errorf("Resume for %s = %v, %v; want nil and ErrResumeUnsupported", role, ex, err)
		}
		// The agent contract names ErrNotSupported for a runtime that cannot resume.
		if !errors.Is(err, agent.ErrNotSupported) {
			t.Errorf("Resume for %s = %v, which does not match agent.ErrNotSupported", role, err)
		}
	}
	// A runtime without the capability never resumes, and says so.
	desc, err := rt.Describe(t.Context())
	if err != nil || desc.Capabilities.Resume {
		t.Errorf("Describe = %+v, %v; the Resume capability must be absent", desc, err)
	}
}

func TestStartWritesNothingToTheSinks(t *testing.T) {
	// The sinks of the request fail the test on a write, from any goroutine and at
	// any time until the test ends.
	req := plannerRequest()
	req.Stdout = recordingSink{t, "Stdout"}
	req.Stderr = recordingSink{t, "Stderr"}
	rt := newRuntime(t, planBytes)
	ex := startPlanner(t, rt, req)
	_ = wait(t, ex)
	_ = ex.Cancel(t.Context())
	if _, err := rt.Resume(t.Context(), "s", req); err == nil {
		t.Error("Resume succeeded")
	}
	other := req
	other.Role = domain.RoleEvaluator
	if _, err := rt.Start(t.Context(), other); err == nil {
		t.Error("Start for the Evaluator succeeded")
	}
}

func TestRoleSettingsAreValidatedAgainstTheDescription(t *testing.T) {
	rt := newRuntime(t, planBytes)
	desc, err := rt.Describe(t.Context())
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	// The settings of a Planner that names the runtime, and the default.
	for _, s := range []agent.RoleSettings{
		{Runtime: planfile.Name},
		{},
		{Runtime: planfile.Name, Customization: domain.CustomizationInherit},
		{Runtime: planfile.Name, Subagents: agent.SubagentsNone, ScopeEnforcement: agent.ScopeDetect},
	} {
		if err := agent.ValidateRole(desc, domain.RolePlanner, s); err != nil {
			t.Errorf("ValidateRole(%+v) = %v, want nil", s, err)
		}
	}
	// A runtime without a capability refuses the settings that need it.
	for name, tt := range map[string]struct {
		settings agent.RoleSettings
		want     error
	}{
		"isolated customization": {agent.RoleSettings{Runtime: planfile.Name, Customization: domain.CustomizationIsolated}, agent.ErrCapabilityMissing},
		"read-only subagents":    {agent.RoleSettings{Runtime: planfile.Name, Subagents: agent.SubagentsReadOnly}, agent.ErrCapabilityMissing},
		"host scope rules":       {agent.RoleSettings{Runtime: planfile.Name, ScopeEnforcement: agent.ScopeHost}, agent.ErrCapabilityMissing},
		"another runtime":        {agent.RoleSettings{Runtime: "claude-code"}, agent.ErrRuntimeUnavailable},
	} {
		err := agent.ValidateRole(desc, domain.RolePlanner, tt.settings)
		if !errors.Is(err, agent.ErrInvalidRoleSettings) || !errors.Is(err, tt.want) {
			t.Errorf("ValidateRole for %s = %v, want ErrInvalidRoleSettings and %v", name, err, tt.want)
		}
	}
	// The runtime owns nothing, so no argument or variable is owned.
	err = agent.ValidateRole(desc, domain.RolePlanner, agent.RoleSettings{Runtime: planfile.Name, Args: []string{"--model"}, Env: []string{"HOME"}})
	if err != nil {
		t.Errorf("ValidateRole with arguments and a variable = %v, want nil (nothing is owned)", err)
	}
	// There is no limit on the role definition.
	big := make([]byte, 1<<20)
	if err := agent.ValidateRole(desc, domain.RolePlanner, agent.RoleSettings{Runtime: planfile.Name, Definition: big}); err != nil {
		t.Errorf("ValidateRole with a large definition = %v, want nil", err)
	}
}

func TestConcurrentUse(t *testing.T) {
	rt := newRuntime(t, planBytes)
	const workers = 16
	const rounds = 20
	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range rounds {
				if _, err := rt.Describe(t.Context()); err != nil {
					t.Errorf("worker %d: Describe: %v", w, err)
					return
				}
				ex, err := rt.Start(t.Context(), plannerRequest())
				if err != nil {
					t.Errorf("worker %d: Start: %v", w, err)
					return
				}
				_ = ex.Cancel(t.Context())
				res, err := ex.Wait()
				if err != nil || !bytes.Equal(res.Output, planBytes) || res.Outcome != domain.OutcomeCompleted {
					t.Errorf("worker %d: Wait = %+v, %v; want the plan", w, res, err)
					return
				}
				res.Output[0] = 'X' // each result is the caller's own
				if _, err := rt.Start(t.Context(), agent.Request{Role: domain.RoleImplementer}); !errors.Is(err, planfile.ErrNotPlanner) {
					t.Errorf("worker %d: Start for the Implementer = %v", w, err)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	if res := wait(t, startPlanner(t, rt, plannerRequest())); !bytes.Equal(res.Output, planBytes) {
		t.Errorf("the plan changed under concurrent use: %q", res.Output)
	}
}

func TestSeveralExecutionsOfOneRuntimeAreIndependent(t *testing.T) {
	rt := newRuntime(t, planBytes)
	a := startPlanner(t, rt, plannerRequest())
	req := plannerRequest()
	req.SessionID, req.Workspace = "other-session", "/work/other"
	b := startPlanner(t, rt, req)
	// Waited in the opposite order of their creation, and one is waited twice
	// without disturbing the other.
	resB := wait(t, b)
	if _, err := b.Wait(); err == nil {
		t.Error("the second Wait of b succeeded")
	}
	resA := wait(t, a)
	if resA.SessionID != "" || resA.Launch.Workspace != "/work/integration" {
		t.Errorf("a = %+v, want no session and the workspace of its own request", resA)
	}
	if resB.SessionID != "other-session" || resB.Launch.Workspace != "/work/other" {
		t.Errorf("b = %+v, want the session and the workspace of its own request", resB)
	}
}
