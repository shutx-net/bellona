package engine

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/runtime/claudecode"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/testutil/gitrepo"
)

// TestRealClaudeCode launches the real Claude Code CLI once, through the adapter
// and the engine, in a temporary Git repository: the opt-in check of SPEC §11.3
// against the real host (T-11). It is skipped unless BELLONA_REAL_CLAUDE is 1,
// and the default go test run never executes it.
//
// Only the maintainer runs it, once, with explicit consent. It spends
// subscription quota (a cost cap of 0.5 USD and a step cap of 8 bound one Turn),
// and the CLI writes session data under ~/.claude/projects, which Bellona never
// deletes. No other test runs the real CLI; they use internal/testutil/claudestub.
//
//	nix develop --command env BELLONA_REAL_CLAUDE=1 go test -run TestRealClaudeCode -v ./internal/engine/
//
// The test keeps the real HOME, so that the CLI finds the login, and uses
// t.TempDir() for the state root and for the workspace. The CLI is
// BELLONA_REAL_CLAUDE_PATH, or else claude on PATH, resolved to an absolute path
// because the adapter accepts no other. The model is BELLONA_REAL_CLAUDE_MODEL,
// haiku by default. The test logs what the host reported (the launch receipt, the
// usage, and the init and rate-limit records as the host wrote them), which is
// what SPEC §11.3 and the shapes that the stub assumes are corrected from.
func TestRealClaudeCode(t *testing.T) {
	if os.Getenv("BELLONA_REAL_CLAUDE") != "1" {
		t.Skip("skipped: set BELLONA_REAL_CLAUDE=1 to run the real Claude Code CLI, which spends subscription quota; see the doc comment")
	}
	exe := os.Getenv("BELLONA_REAL_CLAUDE_PATH")
	if exe == "" {
		found, err := exec.LookPath("claude")
		if err != nil {
			t.Fatalf("claude is not on PATH and BELLONA_REAL_CLAUDE_PATH is not set: %v", err)
		}
		exe = found
	}
	exe, err := filepath.Abs(exe)
	if err != nil {
		t.Fatal(err)
	}
	model := os.Getenv("BELLONA_REAL_CLAUDE_MODEL")
	if model == "" {
		model = "haiku"
	}
	t.Logf("running %s with the model %s", exe, model)

	// The engine runs on the real clock and the real HOME; only the state root and
	// the workspace are temporary.
	adapter, err := claudecode.New(claudecode.Options{Executable: exe})
	if err != nil {
		t.Fatal(err)
	}
	logs := new(syncBuffer)
	eng, err := New(Options{
		StateRoot: filepath.Join(t.TempDir(), "state"),
		Runtime:   adapter,
		Logger:    slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := configWith(t, `"execution": {"maxAgentSteps": 8, "maxTurnCostUsd": 0.5, "turnTimeout": "5m", "startupTimeout": "2m"}, `+
		agentsJSON(map[domain.Role]string{
			domain.RoleImplementer: fmt.Sprintf(`"model": %q, "args": ["--permission-mode", "acceptEdits"]`, model),
		}))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	run, err := eng.Create(ctx, CreateParams{Request: testRequest, Config: cfg})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	closeAtEnd(t, run)
	driveToExecuting(t, run, phase1)
	readyPhase(t, run, phase1)
	runDir := storage.RunDir(eng.stateRoot, run.ID())

	// A run of the real CLI is paid for once, so a failure must leave enough to
	// diagnose it: the engine's log and the end of the Attempt's three logs.
	var id domain.AttemptID
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		t.Logf("the engine's log:\n%s", logs.String())
		if id == "" {
			return
		}
		for _, l := range []struct {
			name domain.LogName
			size int
		}{{domain.LogStderr, 3000}, {domain.LogStdout, 6000}, {domain.LogEvents, 3000}} {
			t.Logf("the end of %s of %s:\n%s", l.name, id, tailOf(logText(runDir, id, l.name), l.size))
		}
	})

	workspace := gitrepo.New(t)
	resolved, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		t.Fatal(err)
	}
	id, err = run.StartAttempt(ctx, AttemptSpec{
		Role: domain.RoleImplementer, PhaseID: phase1, Workspace: workspace,
		BaseCommit: domain.CommitID(strings.TrimSpace(gitrepo.Git(t, workspace, "rev-parse", "HEAD"))),
		Instructions: "Create a file named hello.txt in the current directory that contains the word hello. " +
			"Then report the status implemented, a one-sentence summary, and hello.txt in reportedChangedFiles.",
	})
	if err != nil {
		t.Fatalf("StartAttempt: %v", err)
	}
	a, err := run.AwaitAttempt(ctx, id)
	if err != nil {
		t.Fatalf("AwaitAttempt: %v", err)
	}
	if a.State != domain.AttemptStateFinished {
		t.Errorf("the Attempt is %s (outcome %q, error class %q): %s", a.State, a.Outcome, a.ErrorClass, a.Detail)
	}

	rec := readTurnRecord(t, runDir, id)
	r := rec.Receipt
	t.Logf("the turn record is %s", filepath.Join(runDir, filepath.FromSlash(domain.TurnRecordPath(id, 1))))
	sandbox := "not reported"
	if r.SandboxEnabled != nil {
		sandbox = strconv.FormatBool(*r.SandboxEnabled)
	}
	t.Logf("receipt: model %q, host version %q, %d tools, extensions %q, %d tool servers, permission mode %q, credential source %q, sandbox %s",
		r.Model, r.HostVersion, len(r.Tools), r.Extensions, len(r.ToolServers), r.PermissionMode, r.CredentialSource, sandbox)
	t.Logf("usage: %s", usageText(rec.Usage))
	exit := "none (a signal ended the process)"
	if rec.ExitCode != nil {
		exit = strconv.Itoa(*rec.ExitCode)
	}
	t.Logf("models %v, stop %q, exit code %s, refused calls %d", rec.Models, rec.Stop, exit, len(rec.PermissionDenials))
	for _, line := range strings.Split(string(readTurnLog(t, runDir, id, domain.LogStdout)), "\n") {
		if strings.Contains(line, `"subtype":"init"`) || strings.Contains(line, "rate_limit_event") {
			t.Logf("host record: %.4000s", line)
		}
	}

	if r.WorkingDirectory != resolved {
		t.Errorf("the receipt's working directory is %q, want the workspace %q", r.WorkingDirectory, resolved)
	}
	if r.SessionID != string(a.SessionID) || a.SessionID == "" {
		t.Errorf("the receipt's session is %q, want the requested one %q", r.SessionID, a.SessionID)
	}
	for _, tool := range delegationTools {
		if slices.Contains(r.Tools, tool) {
			t.Errorf("the receipt lists the delegation tool %s", tool)
		}
	}
	if rec.Usage.IsZero() {
		t.Error("the host reported no usage")
	}
	if data, err := os.ReadFile(filepath.Join(workspace, "hello.txt")); err != nil {
		t.Errorf("hello.txt was not created: %v", err)
	} else {
		t.Logf("hello.txt holds %q", data)
	}
}

// tailOf returns the last n bytes of s, and says so when it cut something.
func tailOf(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return fmt.Sprintf("[%d bytes before this were left out]\n%s", len(s)-n, s[len(s)-n:])
}

// usageText writes the members of a usage that were reported.
func usageText(u domain.Usage) string {
	var parts []string
	add := func(name string, v *int64) {
		if v != nil {
			parts = append(parts, fmt.Sprintf("%s %d", name, *v))
		}
	}
	add("input", u.InputTokens)
	add("output", u.OutputTokens)
	add("cache creation", u.CacheCreationInputTokens)
	add("cache read", u.CacheReadInputTokens)
	if u.CostUSD != nil {
		parts = append(parts, fmt.Sprintf("cost %v USD", *u.CostUSD))
	}
	if u.Form != "" {
		parts = append(parts, "form "+string(u.Form))
	}
	if len(parts) == 0 {
		return "none reported"
	}
	return strings.Join(parts, ", ")
}
