package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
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
	"github.com/shutx-net/bellona/internal/manifest"
	"github.com/shutx-net/bellona/internal/projection"
	"github.com/shutx-net/bellona/internal/runtime/fake"
	"github.com/shutx-net/bellona/internal/storage"
	"github.com/shutx-net/bellona/internal/strictjson"
	"github.com/shutx-net/bellona/roles"
)

// TestLifecycleCompletes drives a Run through the engine to Completed with the
// fake runtime (M0 acceptance, SPEC §18: reconstruct the same state from the
// events). The live state, the replay of events.jsonl, the decoded state.json
// and the state after reopening the Run must all be equal.
func TestLifecycleCompletes(t *testing.T) {
	const scriptedStdout, scriptedStderr = "the scripted standard output\n", "the scripted standard error\n"
	eventTime := time.Date(2026, 11, 28, 9, 30, 0, 500, time.UTC)
	output := validOutput(t)
	rt := fakeRuntime(func(fake.Call) fake.Behavior {
		return fake.Behavior{
			Output: output, Stdout: []byte(scriptedStdout), Stderr: []byte(scriptedStderr),
			Events: []agent.Event{
				{Kind: agent.EventLaunched, Time: eventTime, Data: []byte(`{"pid":4242}`)},
				{Kind: agent.EventToolUse, Time: eventTime.Add(time.Second), Data: []byte(`{"tool":"Bash"}`)},
				{Kind: agent.EventExited, Time: eventTime.Add(2 * time.Second), Data: []byte(`{"exitCode":0}`)},
			},
		}
	})
	v := newEnv(t, rt)
	ctx := testCtx(t)
	run := v.create()
	runDir := v.runDir(run.ID())

	check := func(what string) {
		t.Helper()
		equalStates(t, what+": state.json against State", stateOf(t, run), snapshotOf(t, runDir))
	}
	check("after Create")
	if s := stateOf(t, run); s.Run.State != domain.RunStateCreated || s.LastSeq != 2 {
		t.Fatalf("after Create the Run is %s at event %d", s.Run.State, s.LastSeq)
	}

	driveToExecuting(t, run, phase1)
	check("after the plan was accepted")
	readyPhase(t, run, phase1)
	check("after PhaseReady")

	spec := implementerSpec(t, phase1)
	spec.Instructions, spec.Model, spec.Effort = "do it", "m-1", "high"
	id, err := run.StartAttempt(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := run.AwaitAttempt(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.State != domain.AttemptStateFinished {
		t.Fatalf("the Attempt is %s", attempt.State)
	}
	check("after the Attempt finished")
	if ph, ok := stateOf(t, run).Phase(1, phase1); !ok || ph.State != domain.PhaseStateRunning {
		t.Fatalf("the Phase is %v, want Running", ph.State)
	}

	// The output is stored at its path in canonical form and referenced.
	outputPath := domain.AttemptOutputPath(id, 1)
	stored, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(outputPath)))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := artifact.DecodeImplementationResult(validOutput(t))
	if err != nil {
		t.Fatal(err)
	}
	want, err := strictjson.EncodeIndent(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, want) {
		t.Errorf("output.json is not the canonical encoding:\n%s\nwant\n%s", stored, want)
	}
	if ref := refOf(t, newFile{Path: outputPath, Data: stored}); attempt.Output != ref {
		t.Errorf("AttemptFinished refers to %+v, the file is %+v", attempt.Output, ref)
	}

	// The Attempt binding was written with the launch intent (R-PER-09): attempt.json
	// is the canonical encoding of the binding, names the Attempt, the role, the
	// revision, the Phase, the session and what was requested, and AttemptScheduled
	// and the projected Attempt refer to exactly that file.
	bindingData, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.AttemptBindingPath(id))))
	if err != nil {
		t.Fatal(err)
	}
	binding, err := artifact.DecodeAttemptBinding(bindingData)
	if err != nil {
		t.Fatalf("attempt.json does not decode: %v\n%s", err, bindingData)
	}
	wantBinding := artifact.AttemptBinding{
		SchemaVersion: artifact.AttemptBindingSchemaVersion, AttemptID: id, Role: domain.RoleImplementer,
		PlanRevision: 1, PhaseID: phase1, SessionID: attempt.SessionID, Runtime: "fake", Model: "m-1", Effort: "high",
		Workspace: spec.Workspace, BaseCommit: testBase,
	}
	if binding != wantBinding || attempt.SessionID == "" {
		t.Errorf("the binding is %+v, want %+v", binding, wantBinding)
	}
	if canonical, err := strictjson.EncodeIndent(binding); err != nil || !bytes.Equal(canonical, bindingData) {
		t.Errorf("attempt.json is not the canonical encoding: %s %v", bindingData, err)
	}
	bindingRef := refOf(t, newFile{Path: domain.AttemptBindingPath(id), Data: bindingData})
	if attempt.Binding != bindingRef {
		t.Errorf("the projected Attempt refers to %+v, the file is %+v", attempt.Binding, bindingRef)
	}
	for _, e := range readEvents(t, runDir) {
		if p, ok := e.Payload.(domain.AttemptScheduled); ok && p.AttemptID == id && p.Binding != bindingRef {
			t.Errorf("AttemptScheduled refers to %+v, the file is %+v", p.Binding, bindingRef)
		}
	}

	// The Turn record is referenced by AttemptFinished and the projected Attempt,
	// and holds what the engine requested and what the runtime reported.
	recordData, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.TurnRecordPath(id, 1))))
	if err != nil {
		t.Fatal(err)
	}
	recordRef := refOf(t, newFile{Path: domain.TurnRecordPath(id, 1), Data: recordData})
	if attempt.Turn != recordRef {
		t.Errorf("the projected Attempt refers to the Turn record %+v, the file is %+v", attempt.Turn, recordRef)
	}
	for _, e := range readEvents(t, runDir) {
		if p, ok := e.Payload.(domain.AttemptFinished); ok && p.AttemptID == id {
			if p.Turn != recordRef || p.Output != attempt.Output || !p.Usage.IsZero() {
				t.Errorf("AttemptFinished carries the Turn record %+v, the output %+v and the usage %+v", p.Turn, p.Output, p.Usage)
			}
		}
	}
	exitCode := 0
	wantRecord := artifact.TurnRecord{
		SchemaVersion: artifact.TurnRecordSchemaVersion, AttemptID: id, Turn: 1, Runtime: "fake", SessionID: attempt.SessionID,
		Request: artifact.TurnRequest{
			Model: "m-1", Effort: "high", Workspace: spec.Workspace, Customization: domain.CustomizationInherit,
			Environment: []string{}, DelegationToolsRemoved: []string{"fake-delegate"},
			TurnTimeout: "1h0m0s", StartupTimeout: "2m0s", GracePeriod: "10s",
		},
		Outcome:  domain.OutcomeCompleted,
		ExitCode: &exitCode,
		Logs: artifact.TurnLogs{
			Stdout: artifact.LogRecord{Path: domain.TurnLogPath(id, 1, domain.LogStdout), Bytes: int64(len(scriptedStdout))},
			Stderr: artifact.LogRecord{Path: domain.TurnLogPath(id, 1, domain.LogStderr), Bytes: int64(len(scriptedStderr))},
			Events: artifact.LogRecord{
				Path: domain.TurnLogPath(id, 1, domain.LogEvents), Bytes: int64(len(readTurnLog(t, runDir, id, domain.LogEvents))),
			},
		},
	}
	if got := readTurnRecord(t, runDir, id); !reflect.DeepEqual(got, wantRecord) {
		t.Errorf("the Turn record is\n%+v\nwant\n%+v", got, wantRecord)
	}
	if canonical, err := strictjson.EncodeIndent(wantRecord); err != nil || !bytes.Equal(canonical, recordData) {
		t.Errorf("turn.json is not the canonical encoding: %s %v", recordData, err)
	}

	// The runtime wrote the raw output of the process to the logs through the
	// writers of the request, and the worker wrote one line for each agent event.
	if got := readTurnLog(t, runDir, id, domain.LogStdout); string(got) != scriptedStdout {
		t.Errorf("stdout.log holds %q, want %q", got, scriptedStdout)
	}
	if got := readTurnLog(t, runDir, id, domain.LogStderr); string(got) != scriptedStderr {
		t.Errorf("stderr.log holds %q, want %q", got, scriptedStderr)
	}
	lines := eventLines(t, runDir, id)
	wantKinds := []string{"launched", "tool_use", "exited"}
	wantData := []string{`{"pid":4242}`, `{"tool":"Bash"}`, `{"exitCode":0}`}
	if len(lines) != len(wantKinds) {
		t.Fatalf("events.jsonl has %d lines, want %d", len(lines), len(wantKinds))
	}
	for i, line := range lines {
		if line["runId"] != string(run.ID()) || line["attemptId"] != string(id) || line["sessionId"] != string(attempt.SessionID) ||
			line["turn"] != float64(1) || line["kind"] != wantKinds[i] {
			t.Errorf("events.jsonl line %d is %v", i+1, line)
		}
		if at, err := time.Parse(time.RFC3339Nano, fmt.Sprint(line["time"])); err != nil || !at.Equal(eventTime.Add(time.Duration(i)*time.Second)) {
			t.Errorf("events.jsonl line %d has the time %v (%v)", i+1, line["time"], err)
		}
		if data, err := strictjson.Encode(line["data"]); err != nil || string(data) != wantData[i] {
			t.Errorf("events.jsonl line %d has the data %v", i+1, line["data"])
		}
	}

	// The runtime saw what StartAttempt was given and the session ID that the
	// engine assigned before launch.
	calls := rt.Calls()
	if len(calls) != 1 || calls[0].Resume {
		t.Fatalf("calls: %+v", calls)
	}
	if got := calls[0].Request; got.Role != domain.RoleImplementer || got.Instructions != "do it" ||
		got.Model != "m-1" || got.Effort != "high" || got.SessionID == "" || got.SessionID != attempt.SessionID {
		t.Errorf("request %+v for the Attempt %+v", got, attempt)
	}

	// The tail of the lifecycle goes through the same commit path.
	steps := integrationSteps(t, phase1, id, testBase)
	steps = append(steps,
		struct {
			payload domain.Payload
			files   []newFile
		}{domain.FinalVerificationStarted{Commit: targetOf(id)}, nil},
		struct {
			payload domain.Payload
			files   []newFile
		}{completedAt(targetOf(id)), nil},
	)
	for _, step := range steps {
		mustPropose(t, run, step.payload, step.files...)
		check("after " + string(step.payload.EventType()))
	}
	live := stateOf(t, run)
	if live.Run.State != domain.RunStateCompleted {
		t.Fatalf("the Run is %s, want Completed", live.Run.State)
	}
	if ph, _ := live.Phase(1, phase1); ph.State != domain.PhaseStateAccepted {
		t.Errorf("the Phase is %s, want Accepted", ph.State)
	}

	// Nothing more is accepted once the Run is Completed.
	before := fileSet(t, runDir)
	if _, err := run.propose(ctx, domain.PhaseReady{Revision: 1, PhaseID: phase1}); !errors.Is(err, projection.ErrInvalidEvent) {
		t.Errorf("a proposal after Completed: %v", err)
	}
	if _, err := run.StartAttempt(ctx, implementerSpec(t, phase1)); !errors.Is(err, projection.ErrInvalidEvent) {
		t.Errorf("StartAttempt after Completed: %v", err)
	}
	sameFiles(t, "rejected proposals after Completed", before, fileSet(t, runDir))

	// The journal has the Attempt's events in a row: scheduled before the
	// launch, then started, then finished.
	events := readEvents(t, runDir)
	at := slices.IndexFunc(events, func(e domain.Event) bool {
		p, ok := e.Payload.(domain.AttemptScheduled)
		return ok && p.AttemptID == id
	})
	if at < 0 || at+2 >= len(events) || events[at+1].Type != domain.EventAttemptStarted || events[at+2].Type != domain.EventAttemptFinished {
		t.Errorf("the Attempt %s is not scheduled, started and finished in a row: %v", id, eventTypes(t, runDir))
	}

	if err := run.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := run.Close(ctx); err != nil {
		t.Errorf("a second Close: %v", err)
	}
	if _, err := run.State(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("State after Close: %v", err)
	}
	if _, err := run.StartAttempt(ctx, implementerSpec(t, phase1)); !errors.Is(err, ErrClosed) {
		t.Errorf("StartAttempt after Close: %v", err)
	}
	if _, err := run.propose(ctx, domain.PhaseReady{Revision: 1, PhaseID: phase1}); !errors.Is(err, ErrClosed) {
		t.Errorf("propose after Close: %v", err)
	}

	// Three ways to the same state: the live one, the replay of the journal,
	// and the snapshot.
	equalStates(t, "Replay(events.jsonl) against the live state", live, replayed(t, runDir))
	equalStates(t, "state.json against the live state", live, snapshotOf(t, runDir))

	// And the state after reopening the Run.
	before = fileSet(t, runDir)
	reopened, rep := v.open(v.eng, run.ID(), OpenParams{})
	if rep.RecoveredTail != nil || rep.SnapshotRebuilt || rep.SnapshotIssue != "" || len(rep.UncertainAttempts) != 0 ||
		rep.ConfigChanged || len(rep.ChangedRoles) != 0 {
		t.Errorf("Open of a Completed Run reports %+v", rep)
	}
	equalStates(t, "the reopened state against the live state", live, stateOf(t, reopened))
	if err := reopened.Close(ctx); err != nil {
		t.Fatal(err)
	}
	sameFiles(t, "Open and Close of a Completed Run", before, fileSet(t, runDir))
	if rt.Starts() != 1 || rt.Resumes() != 0 {
		t.Errorf("the runtime was started %d times and resumed %d times, want 1 and 0", rt.Starts(), rt.Resumes())
	}
}

// TestAttemptOutcomes covers the failure share of T-05 and the precedence of the
// result classification (R-RUN-02, R-RUN-05, R-RUN-06, R-PROC-05): every way in
// which an execution can end gives the event and the fields that the control
// loop specifies, stores no output for anything but valid output of a Turn that
// was not stopped, writes a Turn record for every Result, never retries, and
// leaves the Phase Running (the engine decides nothing about the Phase in M1a).
func TestAttemptOutcomes(t *testing.T) {
	notJSON := []byte("this is not JSON")
	unknownStatus := []byte(`{"schemaVersion":1,"status":"done","summary":"s","reportedChangedFiles":[],"issues":[]}`)
	missingMember := []byte(`{"schemaVersion":1,"status":"implemented","summary":"s","issues":[]}`)
	oversized := bytes.Repeat([]byte(" "), maxOutputBytes+1)
	valid := validOutput(t)
	denial := []domain.PermissionDenial{{Tool: "Bash", ToolUseID: "toolu_1"}}
	stages := []domain.StopStage{
		{Action: domain.StopActionInterrupt, At: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)},
		{Action: domain.StopActionTerminate, At: time.Date(2026, 11, 28, 9, 0, 10, 0, time.UTC)},
		{Action: domain.StopActionKill, At: time.Date(2026, 11, 28, 9, 0, 20, 0, time.UTC)},
	}

	type want struct {
		state      domain.AttemptState
		events     []domain.EventType // after AttemptScheduled
		outcome    domain.ExecutionOutcome
		errorClass domain.ErrorClass
		detail     bool
		noRecord   bool // the Attempt has no Turn record (no Result)
		finished   bool // the Attempt has an output file
		record     func(t *testing.T, r artifact.TurnRecord)
	}
	invalidOutput := want{
		state:      domain.AttemptStateFailed,
		events:     []domain.EventType{domain.EventAttemptStarted, domain.EventAttemptFailed},
		outcome:    domain.OutcomeOutputInvalid,
		errorClass: domain.ErrorClassInvalidAgentOutput,
		detail:     true,
	}
	unknown := func(noRecord bool, events ...domain.EventType) want {
		return want{state: domain.AttemptStateUnknown, events: append(events, domain.EventAttemptOutcomeUnknown), noRecord: noRecord}
	}
	failed := func(outcome domain.ExecutionOutcome, class domain.ErrorClass, detail bool, check func(*testing.T, artifact.TurnRecord)) want {
		return want{
			state:      domain.AttemptStateFailed,
			events:     []domain.EventType{domain.EventAttemptStarted, domain.EventAttemptFailed},
			outcome:    outcome,
			errorClass: class,
			detail:     detail,
			record:     check,
		}
	}
	cases := []struct {
		name     string
		behavior fake.Behavior
		want     want
	}{
		{"invalid JSON", fake.Behavior{Output: notJSON}, func() want {
			w := invalidOutput
			// The record keeps what the host reported, the event what the engine decided.
			w.record = func(t *testing.T, r artifact.TurnRecord) {
				if r.Outcome != domain.OutcomeCompleted || !r.OutputDiscarded || r.Detail == "" {
					t.Errorf("record %+v", r)
				}
			}
			return w
		}()},
		{"unknown status", fake.Behavior{Output: unknownStatus}, invalidOutput},
		{"missing member", fake.Behavior{Output: missingMember}, invalidOutput},
		{"no output", fake.Behavior{}, invalidOutput},
		{"oversized output", fake.Behavior{Output: oversized}, invalidOutput},
		{"host reports output_invalid", fake.Behavior{Outcome: domain.OutcomeOutputInvalid, Output: notJSON}, failed(
			domain.OutcomeOutputInvalid, domain.ErrorClassInvalidAgentOutput, false, func(t *testing.T, r artifact.TurnRecord) {
				if !r.OutputDiscarded {
					t.Error("output that the host called invalid is not marked as discarded")
				}
			})},
		{"host reports failed", fake.Behavior{Outcome: domain.OutcomeFailed, ExitCode: 1}, failed(
			domain.OutcomeFailed, "", false, func(t *testing.T, r artifact.TurnRecord) {
				if r.ExitCode == nil || *r.ExitCode != 1 || r.OutputDiscarded || r.PermissionDenials != nil {
					t.Errorf("record %+v", r)
				}
			})},
		{"host reports limit_reached", fake.Behavior{Outcome: domain.OutcomeLimitReached}, failed(
			domain.OutcomeLimitReached, domain.ErrorClassTurnLimitReached, false, nil)},
		{"host reports interrupted", fake.Behavior{Outcome: domain.OutcomeInterrupted, ExitCode: 130}, failed(
			domain.OutcomeInterrupted, "", false, nil)},
		{"host reports an unknown outcome", fake.Behavior{Outcome: "mystery"}, unknown(true, domain.EventAttemptStarted)},
		{"host reports an unknown stop cause", fake.Behavior{Stop: "mystery", Outcome: domain.OutcomeInterrupted}, unknown(true, domain.EventAttemptStarted)},
		{"Start fails", fake.Behavior{StartErr: errors.New("the host cannot be launched")}, unknown(true)},
		{"Wait fails", fake.Behavior{WaitErr: errors.New("the host vanished")}, unknown(true, domain.EventAttemptStarted)},

		// The stop causes outrank the outcome that the host reported, and the output
		// of a stopped Turn is never accepted, even when it is valid (R-PROC-05).
		{"Turn timeout", fake.Behavior{
			Stop: domain.StopCauseTurnTimeout, Outcome: domain.OutcomeInterrupted, Output: valid, Signal: "SIGKILL", Stages: stages, ExitCode: -1,
		}, want{
			state:  domain.AttemptStateTimedOut,
			events: []domain.EventType{domain.EventAttemptStarted, domain.EventAttemptTimedOut},
			record: func(t *testing.T, r artifact.TurnRecord) {
				if r.Stop != domain.StopCauseTurnTimeout || r.Outcome != domain.OutcomeInterrupted || !r.OutputDiscarded ||
					r.Signal != "SIGKILL" || r.ExitCode != nil || len(r.Stages) != 3 || r.CancelCause != "" {
					t.Errorf("record %+v", r)
				}
			}}},
		{"Turn timeout with no output", fake.Behavior{Stop: domain.StopCauseTurnTimeout, Outcome: domain.OutcomeInterrupted}, want{
			state:  domain.AttemptStateTimedOut,
			events: []domain.EventType{domain.EventAttemptStarted, domain.EventAttemptTimedOut},
			record: func(t *testing.T, r artifact.TurnRecord) {
				if r.OutputDiscarded {
					t.Error("a Turn without output has discarded output")
				}
			}}},
		{"cancelled", fake.Behavior{Stop: domain.StopCauseCancelled, Outcome: domain.OutcomeInterrupted, Output: valid, ExitCode: 130}, want{
			state:  domain.AttemptStateCancelled,
			events: []domain.EventType{domain.EventAttemptStarted, domain.EventAttemptCancelled},
			record: func(t *testing.T, r artifact.TurnRecord) {
				// Nobody asked the worker to cancel, so the record names no cause.
				if r.Stop != domain.StopCauseCancelled || !r.OutputDiscarded || r.CancelCause != "" || r.ExitCode == nil || *r.ExitCode != 130 {
					t.Errorf("record %+v", r)
				}
			}}},
		{"startup timeout", fake.Behavior{Stop: domain.StopCauseStartupTimeout, Outcome: domain.OutcomeInterrupted, Stages: stages[:1]},
			failed(domain.OutcomeInterrupted, "", true, func(t *testing.T, r artifact.TurnRecord) {
				if r.Stop != domain.StopCauseStartupTimeout || !strings.Contains(r.Detail, "startup timeout of 2m0s") || !r.Receipt.IsZero() {
					t.Errorf("record %+v", r)
				}
			})},
		{"startup timeout reported as completed", fake.Behavior{Stop: domain.StopCauseStartupTimeout}, failed(domain.OutcomeFailed, "", true, nil)},

		// A receipt that contradicts the launch fails the Attempt, with whatever the
		// host reported for the outcome and whatever the stop was (R-RUN-05).
		{"receipt contradicts the working directory, with valid output", fake.Behavior{
			Output: valid, Receipt: &domain.LaunchReceipt{WorkingDirectory: "/somewhere/else"},
		}, failed(domain.OutcomeFailed, domain.ErrorClassMissingEnvironment, true, func(t *testing.T, r artifact.TurnRecord) {
			if len(r.ReceiptMismatches) != 1 || r.ReceiptMismatches[0].Field != domain.ReceiptFieldWorkingDirectory ||
				r.ReceiptMismatches[0].Expected != r.Request.Workspace || r.ReceiptMismatches[0].Reported != "/somewhere/else" ||
				!r.OutputDiscarded || r.Receipt.WorkingDirectory != "/somewhere/else" || r.Outcome != domain.OutcomeCompleted {
				t.Errorf("record %+v", r)
			}
		})},
		{"receipt lists a removed tool, with a stop", fake.Behavior{
			Stop: domain.StopCauseTurnTimeout, Outcome: domain.OutcomeInterrupted, Output: valid,
			Receipt: &domain.LaunchReceipt{Tools: []string{"Read", "fake-delegate"}},
		}, failed(domain.OutcomeInterrupted, domain.ErrorClassMissingEnvironment, true, func(t *testing.T, r artifact.TurnRecord) {
			if len(r.ReceiptMismatches) != 1 || r.ReceiptMismatches[0].Field != domain.ReceiptFieldTools ||
				r.ReceiptMismatches[0].Reported != "fake-delegate" || r.Stop != domain.StopCauseTurnTimeout {
				t.Errorf("record %+v", r)
			}
		})},
		{"the runtime stopped for a receipt and sent none", fake.Behavior{
			Stop: domain.StopCauseReceiptMismatch, Outcome: domain.OutcomeInterrupted, Output: valid,
		}, failed(domain.OutcomeInterrupted, domain.ErrorClassMissingEnvironment, true, func(t *testing.T, r artifact.TurnRecord) {
			if r.Stop != domain.StopCauseReceiptMismatch || len(r.ReceiptMismatches) != 0 || !r.OutputDiscarded {
				t.Errorf("record %+v", r)
			}
		})},
		{"receipt that agrees with the launch", fake.Behavior{
			Output: valid, Receipt: &domain.LaunchReceipt{Tools: []string{"Read"}, PermissionMode: "default"},
		}, want{
			state:    domain.AttemptStateFinished,
			events:   []domain.EventType{domain.EventAttemptStarted, domain.EventAttemptFinished},
			finished: true,
			record: func(t *testing.T, r artifact.TurnRecord) {
				if r.Receipt.PermissionMode != "default" || len(r.ReceiptMismatches) != 0 || r.OutputDiscarded {
					t.Errorf("record %+v", r)
				}
			}}},

		// Refused calls are evidence. They classify a failure only when nothing
		// acceptable came out, and they never fail an Attempt with valid output
		// (R-RUN-06, T-08).
		{"refused calls and a failed outcome", fake.Behavior{Outcome: domain.OutcomeFailed, ExitCode: 1, PermissionDenials: denial},
			failed(domain.OutcomeFailed, domain.ErrorClassMissingEnvironment, false, func(t *testing.T, r artifact.TurnRecord) {
				if !reflect.DeepEqual(r.PermissionDenials, denial) {
					t.Errorf("denials %+v", r.PermissionDenials)
				}
			})},
		{"refused calls and an interrupted outcome", fake.Behavior{Outcome: domain.OutcomeInterrupted, PermissionDenials: denial},
			failed(domain.OutcomeInterrupted, domain.ErrorClassMissingEnvironment, false, nil)},
		{"no refused calls reported and a failed outcome", fake.Behavior{Outcome: domain.OutcomeFailed, PermissionDenials: []domain.PermissionDenial{}},
			failed(domain.OutcomeFailed, "", false, func(t *testing.T, r artifact.TurnRecord) {
				if r.PermissionDenials == nil || len(r.PermissionDenials) != 0 {
					t.Errorf("a host that reported no refusals has the denials %#v", r.PermissionDenials)
				}
			})},
		{"refused calls and the step cap", fake.Behavior{Outcome: domain.OutcomeLimitReached, PermissionDenials: denial},
			failed(domain.OutcomeLimitReached, domain.ErrorClassTurnLimitReached, false, nil)},
		{"refused calls and invalid output", fake.Behavior{Output: notJSON, PermissionDenials: denial}, invalidOutput},
		{"refused calls and valid output", fake.Behavior{Output: valid, PermissionDenials: denial}, want{
			state:    domain.AttemptStateFinished,
			events:   []domain.EventType{domain.EventAttemptStarted, domain.EventAttemptFinished},
			finished: true,
			record: func(t *testing.T, r artifact.TurnRecord) {
				if !reflect.DeepEqual(r.PermissionDenials, denial) || r.OutputDiscarded {
					t.Errorf("record %+v", r)
				}
			}}},
		{"refused calls and a stop", fake.Behavior{Stop: domain.StopCauseTurnTimeout, Outcome: domain.OutcomeInterrupted, PermissionDenials: denial}, want{
			state:  domain.AttemptStateTimedOut,
			events: []domain.EventType{domain.EventAttemptStarted, domain.EventAttemptTimedOut},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := fakeRuntime(func(fake.Call) fake.Behavior { return tc.behavior })
			v := newEnv(t, rt)
			ctx := testCtx(t)
			run := v.create()
			runDir := v.runDir(run.ID())
			driveToExecuting(t, run, phase1)
			readyPhase(t, run, phase1)
			scheduledAt := len(readEvents(t, runDir))

			id, err := run.StartAttempt(ctx, implementerSpec(t, phase1))
			if err != nil {
				t.Fatal(err)
			}
			a, err := run.AwaitAttempt(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if a.State != tc.want.state || a.Outcome != tc.want.outcome || a.ErrorClass != tc.want.errorClass {
				t.Errorf("the Attempt is %s with outcome %q and class %q, want %s, %q, %q",
					a.State, a.Outcome, a.ErrorClass, tc.want.state, tc.want.outcome, tc.want.errorClass)
			}
			if tc.want.detail != (a.Detail != "") {
				t.Errorf("detail %q", a.Detail)
			}
			if tc.want.finished != !a.Output.IsZero() {
				t.Errorf("the Attempt has the output %+v, want one: %v", a.Output, tc.want.finished)
			}
			if tc.want.noRecord != a.Turn.IsZero() {
				t.Errorf("the Attempt has the Turn record %+v, want one: %v", a.Turn, !tc.want.noRecord)
			}

			// The journal: AttemptScheduled first, then exactly the expected events.
			types := eventTypes(t, runDir)[scheduledAt:]
			wantTypes := append([]domain.EventType{domain.EventAttemptScheduled}, tc.want.events...)
			if !slices.Equal(types, wantTypes) {
				t.Errorf("events %v, want %v", types, wantTypes)
			}

			// The Attempt directory holds the binding, the three logs, the Turn record
			// when there was a Result, and the output only when it was accepted. The
			// raw output stays in the logs whatever happened to the Attempt.
			wantFiles := []string{"attempt.json", "turns/", "turns/0001/", "turns/0001/events.jsonl", "turns/0001/stderr.log", "turns/0001/stdout.log"}
			if !tc.want.noRecord {
				wantFiles = append(wantFiles, "turns/0001/turn.json")
			}
			if tc.want.finished {
				wantFiles = append(wantFiles, "turns/0001/output.json")
			}
			slices.Sort(wantFiles)
			files := fileSet(t, filepath.Join(runDir, "attempts", string(id)))
			if got := slices.Sorted(maps.Keys(files)); !slices.Equal(got, wantFiles) {
				t.Errorf("the attempt directory holds %v, want %v", got, wantFiles)
			}
			if _, err := artifact.DecodeAttemptBinding(files["attempt.json"]); err != nil {
				t.Errorf("attempt.json of the Attempt: %v", err)
			}
			if !tc.want.finished {
				if _, err := os.Stat(filepath.Join(runDir, filepath.FromSlash(domain.AttemptOutputPath(id, 1)))); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("an Attempt without accepted output has an output file: %v", err)
				}
			}
			if !tc.want.noRecord {
				rec := readTurnRecord(t, runDir, id)
				if rec.AttemptID != id || rec.Turn != 1 || rec.Runtime != "fake" {
					t.Errorf("record %+v", rec)
				}
				if tc.want.record != nil {
					tc.want.record(t, rec)
				}
			}
			if ph, _ := stateOf(t, run).Phase(1, phase1); ph.State != domain.PhaseStateRunning {
				t.Errorf("the Phase is %s, want Running", ph.State)
			}

			// No retry, also after the Run is closed and opened again.
			if err := run.Close(ctx); err != nil {
				t.Fatal(err)
			}
			_, rep := v.open(v.eng, run.ID(), OpenParams{})
			if rt.Starts() != 1 || rt.Resumes() != 0 {
				t.Errorf("the runtime was started %d times and resumed %d times, want 1 and 0", rt.Starts(), rt.Resumes())
			}
			wantUncertain := tc.want.state == domain.AttemptStateUnknown
			if got := slices.Contains(rep.UncertainAttempts, id); got != wantUncertain {
				t.Errorf("the Attempt is reported as uncertain: %v, want %v", got, wantUncertain)
			}
		})
	}
}

// TestStartAttemptGuards covers the refusals of StartAttempt. None of them
// calls the runtime.
func TestStartAttemptGuards(t *testing.T) {
	t.Run("a role without an output contract", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := v.create()
		driveToExecuting(t, run, phase1)
		before := fileSet(t, v.runDir(run.ID()))
		for _, role := range []domain.Role{domain.RolePlanner, domain.RoleEvaluator, domain.RoleCoordinator, "reviewer"} {
			spec := implementerSpec(t, phase1)
			spec.Role = role
			_, err := run.StartAttempt(testCtx(t), spec)
			requireIs(t, err, ErrNoOutputContract)
		}
		sameFiles(t, "refused StartAttempt", before, fileSet(t, v.runDir(run.ID())))
		if rt.Starts() != 0 {
			t.Errorf("the runtime was started %d times", rt.Starts())
		}
	})

	t.Run("a Phase that is not Ready", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := v.create()
		driveToExecuting(t, run, phase1)
		before := fileSet(t, v.runDir(run.ID()))
		_, err := run.StartAttempt(testCtx(t), implementerSpec(t, phase1))
		requireIs(t, err, fsm.ErrIllegalTransition)
		sameFiles(t, "StartAttempt for a Pending Phase", before, fileSet(t, v.runDir(run.ID())))
		if rt.Starts() != 0 {
			t.Errorf("the runtime was started %d times", rt.Starts())
		}
	})

	t.Run("an unknown Phase and a missing Phase", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := v.create()
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		for _, phase := range []domain.PhaseID{"phase-99", ""} {
			_, err := run.StartAttempt(testCtx(t), implementerSpec(t, phase))
			requireIs(t, err, projection.ErrInvalidEvent)
		}
		if rt.Starts() != 0 {
			t.Errorf("the runtime was started %d times", rt.Starts())
		}
	})

	t.Run("a missing or invalid base commit", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := v.create()
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		before := fileSet(t, v.runDir(run.ID()))
		events := len(readEvents(t, v.runDir(run.ID())))
		for name, base := range map[string]domain.CommitID{
			"missing":         "",
			"a branch name":   "main",
			"abbreviated":     testBase[:12],
			"upper case":      domain.CommitID(strings.ToUpper(string(testBase))),
			"one digit more":  testBase + "0",
			"one digit fewer": testBase[:39],
			"not hex":         domain.CommitID(strings.Repeat("g", 40)),
			"with a newline":  testBase + "\n",
		} {
			spec := implementerSpec(t, phase1)
			spec.BaseCommit = base
			_, err := run.StartAttempt(testCtx(t), spec)
			if !errors.Is(err, ErrInvalidAttemptSpec) || !errors.Is(err, domain.ErrInvalidID) {
				t.Errorf("%s: StartAttempt = %v, want ErrInvalidAttemptSpec and ErrInvalidID", name, err)
			}
			if errors.Is(err, projection.ErrInvalidEvent) {
				t.Errorf("%s: the refusal matches ErrInvalidEvent, which says that an event was proposed: %v", name, err)
			}
		}
		// Nothing was drawn, committed or written, and nothing was launched.
		sameFiles(t, "a refused StartAttempt", before, fileSet(t, v.runDir(run.ID())))
		if got := len(readEvents(t, v.runDir(run.ID()))); got != events {
			t.Errorf("the journal has %d events, was %d", got, events)
		}
		if rt.Starts() != 0 {
			t.Errorf("the runtime was started %d times", rt.Starts())
		}
		if ph, _ := stateOf(t, run).Phase(1, phase1); ph.State != domain.PhaseStateReady {
			t.Errorf("the Phase is %s, want Ready", ph.State)
		}
		// A commit of 64 digits (a SHA-256 repository) is valid.
		long := implementerSpec(t, phase1)
		long.BaseCommit = domain.CommitID(strings.Repeat("ab", 32))
		id, err := run.StartAttempt(testCtx(t), long)
		if err != nil {
			t.Fatalf("a base commit of 64 digits: %v", err)
		}
		if a, err := run.AwaitAttempt(testCtx(t), id); err != nil || a.BaseCommit != long.BaseCommit {
			t.Errorf("the Attempt is %+v (%v)", a, err)
		}
	})

	t.Run("a request that the Attempt binding cannot hold", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := v.create()
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		before := fileSet(t, v.runDir(run.ID()))
		events := len(readEvents(t, v.runDir(run.ID())))
		workspace := t.TempDir()
		for _, spec := range []AttemptSpec{
			{Role: domain.RoleImplementer, PhaseID: phase1, Workspace: workspace, BaseCommit: testBase, Model: strings.Repeat("m", 257)},
			{Role: domain.RoleImplementer, PhaseID: phase1, Workspace: workspace, BaseCommit: testBase, Effort: strings.Repeat("e", 257)},
			{Role: domain.RoleImplementer, PhaseID: phase1, Workspace: workspace, BaseCommit: testBase, Model: "bad\xffmodel"},
		} {
			_, err := run.StartAttempt(testCtx(t), spec)
			requireIs(t, err, projection.ErrInvalidEvent)
			requireIs(t, err, strictjson.ErrInvalidValue)
		}
		// Nothing was committed or written, and nothing was launched.
		sameFiles(t, "a refused StartAttempt", before, fileSet(t, v.runDir(run.ID())))
		if got := len(readEvents(t, v.runDir(run.ID()))); got != events {
			t.Errorf("the journal has %d events, was %d", got, events)
		}
		if rt.Starts() != 0 {
			t.Errorf("the runtime was started %d times", rt.Starts())
		}
		// The longest model name that the binding holds is accepted.
		longest := implementerSpec(t, phase1)
		longest.Model = strings.Repeat("m", 256)
		id, err := run.StartAttempt(testCtx(t), longest)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := run.AwaitAttempt(testCtx(t), id); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("before a plan is accepted", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := v.create()
		_, err := run.StartAttempt(testCtx(t), implementerSpec(t, phase1))
		requireIs(t, err, projection.ErrInvalidEvent)
		if rt.Starts() != 0 {
			t.Errorf("the runtime was started %d times", rt.Starts())
		}
	})

	t.Run("no runtime", func(t *testing.T) {
		v := newEnv(t, nil)
		run := v.create()
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		before := fileSet(t, v.runDir(run.ID()))
		_, err := run.StartAttempt(testCtx(t), implementerSpec(t, phase1))
		requireIs(t, err, ErrNoRuntime)
		sameFiles(t, "StartAttempt without a runtime", before, fileSet(t, v.runDir(run.ID())))
	})

	t.Run("a context that is done", func(t *testing.T) {
		rt := completing(t)
		v := newEnv(t, rt)
		run := v.create()
		driveToExecuting(t, run, phase1)
		readyPhase(t, run, phase1)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := run.StartAttempt(ctx, implementerSpec(t, phase1)); !errors.Is(err, context.Canceled) {
			t.Fatalf("StartAttempt with a cancelled context: %v", err)
		}
		if s := stateOf(t, run); len(attemptsOfRole(s, domain.RoleImplementer)) != 0 || rt.Starts() != 0 {
			t.Error("an Attempt was scheduled for a caller that had gone")
		}
	})
}

// TestAwaitAttemptGuards covers AwaitAttempt for an Attempt that does not exist.
func TestAwaitAttemptGuards(t *testing.T) {
	v := newEnv(t, completing(t))
	run := v.create()
	_, err := run.AwaitAttempt(testCtx(t), "attempt-0000000000000000")
	requireIs(t, err, ErrUnknownAttempt)
}

// TestCreateManifestFreezesSuppliedDefinitionsAndPolicy is the engine-level
// share of R-MAN-01 and invariant 12: Create freezes the role definitions that
// it is given, byte for byte, and the effective configuration that Resolve
// produced, not the embedded definitions or the defaults.
func TestCreateManifestFreezesSuppliedDefinitionsAndPolicy(t *testing.T) {
	v := newEnv(t, nil)
	layer, err := config.Decode(fmt.Appendf(nil, `{
  "schemaVersion": %d,
  "agents": {"planner": {"model": "planner-model", "effort": {"mode": "fixed", "value": "high"}}},
  "execution": {"strategy": "strict", "maxPhaseRetries": 5, "timeout": "45m", "turnTimeout": "20m", "phaseTimeout": "50m"},
  "commands": {"build": {"argv": ["go", "build", "./..."]}},
  "verification": {"independentReview": "none", "requiredChecks": ["build"], "protectedPaths": ["Makefile"]}
}`, config.SchemaVersion))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Resolve(config.Inputs{User: &layer})
	if err != nil {
		t.Fatal(err)
	}
	encode := func(c config.Config) []byte {
		t.Helper()
		b, err := strictjson.EncodeIndent(c)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if bytes.Equal(encode(cfg), encode(v.cfg)) {
		t.Fatal("the test configuration equals the defaults")
	}

	// Definitions that differ from the embedded ones in every role: CRLF, text
	// outside ASCII and no trailing newline, all of which must survive.
	embedded := roles.Definitions()
	defs := make([]domain.RoleDefinition, len(embedded))
	for i, r := range domain.Roles() {
		defs[i] = domain.RoleDefinition{Role: r, Content: fmt.Appendf(nil, "# custom %s\r\n\u5f79\u5272 %d\nno trailing newline", r, i)}
		if bytes.Equal(defs[i].Content, embedded[i].Content) {
			t.Fatalf("the custom definition of %s equals the embedded one", r)
		}
	}

	run, err := v.eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: cfg, Roles: defs})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, run)
	runDir := v.runDir(run.ID())

	// definitions/roles/<role>.md holds the supplied bytes for all four roles.
	for _, d := range defs {
		got, err := os.ReadFile(filepath.Join(runDir, filepath.FromSlash(domain.RoleDefinitionPath(d.Role))))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, d.Content) {
			t.Errorf("the frozen definition of %s is %q, want the supplied %q", d.Role, got, d.Content)
		}
	}

	// policy.json decodes to the effective configuration that Resolve produced.
	policyData, err := os.ReadFile(filepath.Join(runDir, domain.PolicyPath))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := config.Decode(policyData)
	if err != nil {
		t.Fatalf("policy.json does not decode: %v", err)
	}
	if !bytes.Equal(encode(policy), encode(cfg)) || !bytes.Equal(policyData, encode(cfg)) {
		t.Errorf("policy.json differs from the effective configuration:\n%s\nwant\n%s", policyData, encode(cfg))
	}
	// A few settings, so that the comparison cannot pass for the defaults.
	if policy.Execution.Strategy != "strict" || *policy.Execution.MaxPhaseRetries != 5 || policy.Execution.Timeout != "45m" ||
		policy.Agents.Planner == nil || policy.Agents.Planner.Model != "planner-model" ||
		!slices.Equal(policy.Verification.ProtectedPaths, []string{"Makefile"}) {
		t.Errorf("policy.json lost a setting: %s", policyData)
	}
	if policy.Verification.IndependentReview != "phase" { // Strict raised the review that the layer set to none
		t.Errorf("independentReview is %q, want phase", policy.Verification.IndependentReview)
	}
	// The time limits are frozen with the policy: the layer's, then the defaults.
	if got, err := policy.TimeLimits(); err != nil ||
		got != (config.TimeLimits{Run: 45 * time.Minute, Phase: 50 * time.Minute, Turn: 20 * time.Minute, Startup: 2 * time.Minute, Grace: 10 * time.Second}) {
		t.Errorf("the frozen time limits are %+v (%v)", got, err)
	}

	// manifest.json refers to exactly these files.
	manifestData, err := os.ReadFile(filepath.Join(runDir, domain.ManifestPath))
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Decode(manifestData)
	if err != nil {
		t.Fatal(err)
	}
	if m.Policy != refOf(t, newFile{Path: domain.PolicyPath, Data: policyData}) {
		t.Errorf("the manifest refers to the policy as %+v", m.Policy)
	}
	// It records the contract versions of this engine. An engine without a
	// runtime has nothing to record about runtimes and agents: both lists are
	// empty, and present as empty lists in the file.
	if m.SchemaVersion != manifest.SchemaVersion || m.ConfigSchemaVersion != config.SchemaVersion || m.EventSchemaVersion != domain.EventSchemaVersion {
		t.Errorf("the manifest records schema versions %d, %d and %d", m.SchemaVersion, m.ConfigSchemaVersion, m.EventSchemaVersion)
	}
	if m.Runtimes == nil || len(m.Runtimes) != 0 || m.Agents == nil || len(m.Agents) != 0 {
		t.Errorf("the manifest records runtimes %#v and agents %#v, want empty lists", m.Runtimes, m.Agents)
	}
	for _, member := range []string{`"runtimes": []`, `"agents": []`} {
		if !strings.Contains(string(manifestData), member) {
			t.Errorf("manifest.json does not contain %s:\n%s", member, manifestData)
		}
	}
	if len(m.RoleDefinitions) != len(defs) {
		t.Fatalf("the manifest lists %d role definitions", len(m.RoleDefinitions))
	}
	for i, rd := range m.RoleDefinitions {
		path := domain.RoleDefinitionPath(defs[i].Role)
		if rd.Role != defs[i].Role || rd.Definition != refOf(t, newFile{Path: path, Data: defs[i].Content}) {
			t.Errorf("the manifest refers to the definition of %s as %+v", defs[i].Role, rd)
		}
	}

	// Open compares the frozen copies with what the caller has now: the
	// supplied inputs are the frozen ones, the embedded ones and the defaults
	// are not.
	if err := run.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	reopened, rep := v.open(v.eng, run.ID(), OpenParams{CurrentConfig: &cfg, CurrentRoles: defs})
	if rep.ConfigChanged || len(rep.ChangedRoles) != 0 {
		t.Errorf("Open reports changes for the inputs that were frozen: %+v", rep)
	}
	if err := reopened.Close(testCtx(t)); err != nil {
		t.Fatal(err)
	}
	_, rep = v.open(v.eng, run.ID(), OpenParams{CurrentConfig: &v.cfg, CurrentRoles: embedded})
	if !rep.ConfigChanged || !slices.Equal(rep.ChangedRoles, domain.Roles()) {
		t.Errorf("Open does not report the defaults and the embedded definitions as changed: %+v", rep)
	}
}

// TestCreateIgnoresALateCancel: once Create has written anything, a
// cancellation of its context cannot make it fail for a Run whose RunCreated
// and ManifestFrozen events were both committed. The hook cancels the context
// from inside the control loop, at a crash point, so the order is fixed
// without sleeping; before the fix Create returned the context's error for a
// Run that was committed in full.
func TestCreateIgnoresALateCancel(t *testing.T) {
	cases := []struct {
		name  string
		point storage.CrashPoint
		nth   int32 // cancel at the nth time that the point is reached
	}{
		{"RunCreated is synced", storage.CrashEventSynced, 1},
		{"RunCreated is committed in full", storage.CrashSnapshotRenamed, 1},
		{"ManifestFrozen is synced", storage.CrashEventSynced, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(testCtx(t))
			defer cancel()
			var reached atomic.Int32
			v := newEnv(t, nil, func(o *Options) {
				o.Faults = func(p storage.CrashPoint) bool {
					if p == tc.point && reached.Add(1) == tc.nth {
						cancel()
					}
					return false // no crash: the hook only cancels
				}
			})
			run, err := v.eng.Create(ctx, CreateParams{Request: testRequest, Config: v.cfg})
			if err != nil {
				t.Fatalf("Create after a cancellation that came after its first write: %v", err)
			}
			closeAtEnd(t, run)
			if ctx.Err() == nil {
				t.Fatal("the hook never cancelled the context, so the test checked nothing")
			}

			// The Run is complete and usable.
			runDir := v.runDir(run.ID())
			if got := eventTypes(t, runDir); !slices.Equal(got, []domain.EventType{domain.EventRunCreated, domain.EventManifestFrozen}) {
				t.Fatalf("the journal holds %v", got)
			}
			if s := stateOf(t, run); s.Run.State != domain.RunStateCreated || s.LastSeq != 2 {
				t.Fatalf("the Run is %s at event %d", s.Run.State, s.LastSeq)
			}
			mustPropose(t, run, preparedPayload())

			// And it opens again.
			if err := run.Close(testCtx(t)); err != nil {
				t.Fatal(err)
			}
			reopened, rep := v.open(v.eng, run.ID(), OpenParams{})
			if rep.RecoveredTail != nil || rep.SnapshotRebuilt {
				t.Errorf("Open reports %+v", rep)
			}
			equalStates(t, "the reopened Run", replayed(t, runDir), stateOf(t, reopened))
		})
	}

	t.Run("a context that is done before Create writes nothing", func(t *testing.T) {
		v := newEnv(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		run, err := v.eng.Create(ctx, CreateParams{Request: testRequest, Config: v.cfg})
		if !errors.Is(err, context.Canceled) {
			if err == nil {
				_ = run.Close(testCtx(t))
			}
			t.Fatalf("Create with a cancelled context: %v, want context.Canceled", err)
		}
		// Not even the state root was created.
		if _, err := os.Lstat(v.root); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("Create with a cancelled context left %s behind: %v", v.root, err)
		}
	})
}

// TestXDGStateRoot is R-PER-01: the Run lives in plain files under
// $XDG_STATE_HOME/bellona/runs/<run-id>.
func TestXDGStateRoot(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("HOME", t.TempDir())
	root, err := storage.StateRoot(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "bellona"); root != want {
		t.Fatalf("StateRoot is %s, want %s", root, want)
	}
	eng, err := New(Options{StateRoot: root, Rand: detRand(7), Clock: newTestClock().Now})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Resolve(config.Inputs{})
	if err != nil {
		t.Fatal(err)
	}
	run, err := eng.Create(testCtx(t), CreateParams{Request: testRequest, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	closeAtEnd(t, run)
	runDir := filepath.Join(dir, "bellona", "runs", string(run.ID()))
	for _, name := range []string{"run.lock", "events.jsonl", "state.json", "task.json", "policy.json", "manifest.json",
		filepath.Join("definitions", "roles", "planner.md")} {
		if fi, err := os.Stat(filepath.Join(runDir, name)); err != nil || !fi.Mode().IsRegular() {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := New(Options{StateRoot: "relative/state"}); err == nil {
		t.Error("New accepted a relative state root")
	}
}

// TestLifecycleCloseWaitsForRunningAttempts: Close stops accepting work,
// keeps committing the result of a running Attempt, and returns only when
// no Attempt is running.
func TestLifecycleCloseWaitsForRunningAttempts(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan fake.Call, 1)
	out := validOutput(t)
	rt := fakeRuntime(func(fake.Call) fake.Behavior { return fake.Behavior{Gate: gate, Started: started, Output: out} })
	v := newEnv(t, rt)
	ctx := testCtx(t)
	run := v.create()
	runDir := v.runDir(run.ID())
	driveToExecuting(t, run, phase1)
	readyPhase(t, run, phase1)
	id, err := run.StartAttempt(ctx, implementerSpec(t, phase1))
	if err != nil {
		t.Fatal(err)
	}
	<-started
	waitForAttempt(t, run, id, domain.AttemptStateRunning)

	closed := make(chan error, 1)
	go func() { closed <- run.Close(ctx) }()

	// Once Close is under way, new work is refused. An illegal proposal tells
	// when: before that the reducer rejects it, afterwards ErrClosed does.
	waitFor(t, "Close to be accepted", func() bool {
		_, err := run.propose(ctx, completedAt(testBase))
		return errors.Is(err, ErrClosed)
	})
	if _, err := run.StartAttempt(ctx, implementerSpec(t, phase1)); !errors.Is(err, ErrClosed) {
		t.Errorf("StartAttempt while closing: %v", err)
	}
	select {
	case err := <-closed:
		t.Fatalf("Close returned (%v) while an Attempt was running", err)
	default:
	}
	// The lock is still held.
	if _, _, err := v.eng.Open(ctx, run.ID(), OpenParams{}); !errors.Is(err, storage.ErrLocked) {
		t.Errorf("Open while Close waits: %v", err)
	}

	close(gate)
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	// The result was committed before the lock was released.
	types := eventTypes(t, runDir)
	if got := types[len(types)-1]; got != domain.EventAttemptFinished {
		t.Errorf("the last event is %s, want AttemptFinished", got)
	}
	equalStates(t, "the snapshot after Close", replayed(t, runDir), snapshotOf(t, runDir))
	if rt.Active() != 0 {
		t.Errorf("%d executions are still active", rt.Active())
	}
}

// TestLifecycleCloseGivesUp: when the context of Close ends before the running
// Attempts do, Close stops at once, returns the context error, and the Attempt
// stays Running in the journal. The next Open reports it as uncertain and
// starts nothing.
func TestLifecycleCloseGivesUp(t *testing.T) {
	gate := make(chan struct{}) // never opened
	started := make(chan fake.Call, 1)
	rt := fakeRuntime(func(fake.Call) fake.Behavior { return fake.Behavior{Gate: gate, Started: started} })
	v := newEnv(t, rt)
	ctx := testCtx(t)
	run := v.create()
	runDir := v.runDir(run.ID())
	driveToExecuting(t, run, phase1)
	readyPhase(t, run, phase1)
	id, err := run.StartAttempt(ctx, implementerSpec(t, phase1))
	if err != nil {
		t.Fatal(err)
	}
	<-started
	waitForAttempt(t, run, id, domain.AttemptStateRunning)
	live := stateOf(t, run)

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if err := run.Close(gone); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close with a context that is done: %v", err)
	}
	if _, err := run.State(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("State after Close: %v", err)
	}
	if err := run.Close(ctx); err != nil {
		t.Errorf("a second Close: %v", err)
	}
	// The dropped result of the interrupted execution was not committed.
	types := eventTypes(t, runDir)
	if got := types[len(types)-1]; got != domain.EventAttemptStarted {
		t.Errorf("the last event is %s, want AttemptStarted", got)
	}

	before := fileSet(t, runDir)
	reopened, rep := v.open(v.eng, run.ID(), OpenParams{})
	if !slices.Equal(rep.UncertainAttempts, []domain.AttemptID{id}) {
		t.Errorf("uncertain Attempts: %v, want [%s]", rep.UncertainAttempts, id)
	}
	if rep.SnapshotRebuilt || rep.RecoveredTail != nil {
		t.Errorf("Open repaired %+v", rep)
	}
	equalStates(t, "the reopened state", live, stateOf(t, reopened))
	sameFiles(t, "Open after Close gave up", before, fileSet(t, runDir))
	if rt.Starts() != 1 || rt.Resumes() != 0 {
		t.Errorf("the runtime was started %d times and resumed %d times", rt.Starts(), rt.Resumes())
	}
}

// The base commit that StartAttempt is given reaches the launch intent, the
// projected Attempt and the Attempt binding, which all name the same commit.
func TestStartAttemptRecordsTheBaseCommit(t *testing.T) {
	v := newEnv(t, completing(t))
	ctx := testCtx(t)
	run := v.create()
	driveToExecuting(t, run, phase1, phase2)
	readyPhase(t, run, phase1)
	readyPhase(t, run, phase2)
	base := commitFrom("the commit that this worktree starts from")
	spec := implementerSpec(t, phase1)
	spec.BaseCommit = base
	id, err := run.StartAttempt(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	// Another Attempt starts from another commit.
	other := implementerSpec(t, phase2)
	other.BaseCommit = commitFrom("another commit")
	second, err := run.StartAttempt(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []domain.AttemptID{id, second} {
		if _, err := run.AwaitAttempt(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	runDir := v.runDir(run.ID())
	for _, c := range []struct {
		id   domain.AttemptID
		want domain.CommitID
	}{{id, base}, {second, other.BaseCommit}} {
		a, ok := stateOf(t, run).Attempt(c.id)
		if !ok || a.BaseCommit != c.want {
			t.Errorf("the projected Attempt %s has the base commit %q, want %q", c.id, a.BaseCommit, c.want)
		}
		if b := readBinding(t, runDir, c.id); b.BaseCommit != c.want || b.SchemaVersion != 2 {
			t.Errorf("the binding of %s is %+v, want the base commit %q under schema version 2", c.id, b, c.want)
		}
		found := false
		for _, e := range readEvents(t, runDir) {
			if p, ok := e.Payload.(domain.AttemptScheduled); ok && p.AttemptID == c.id {
				found = true
				if p.BaseCommit != c.want {
					t.Errorf("AttemptScheduled of %s names the base commit %q, want %q", c.id, p.BaseCommit, c.want)
				}
			}
		}
		if !found {
			t.Errorf("no AttemptScheduled event of %s", c.id)
		}
	}
	// What is in the journal replays to the live state.
	equalStates(t, "Replay against the live state", replayed(t, runDir), stateOf(t, run))
}

// createWithPlan makes a Run whose manifest records the hand-written plan and
// freezes it as definitions/plan.json, as the workflow driver will, and returns
// its ID with the Run closed. Create has no parameter for the plan yet, so the
// test builds the manifest itself and commits the two first events through the
// control loop of the engine, like Create does.
func createWithPlan(t *testing.T, v *env, plan []byte) domain.RunID {
	t.Helper()
	ctx := testCtx(t)
	taskData, err := strictjson.EncodeIndent(artifact.Task{SchemaVersion: artifact.TaskSchemaVersion, Request: testRequest})
	if err != nil {
		t.Fatal(err)
	}
	id, err := domain.NewRunID(detRand(7))
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := manifest.Build(manifest.BuildInput{RunID: id, Effective: v.cfg, Roles: roles.Definitions(), Plan: plan})
	if err != nil {
		t.Fatal(err)
	}
	limits, err := v.cfg.Limits()
	if err != nil {
		t.Fatal(err)
	}
	store, err := storage.CreateRun(storage.RunDir(v.root, id), storage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	run := v.eng.startRun(id, store, projection.State{}, frozen.Manifest, v.cfg.Clone(), nil)
	closeAtEnd(t, run)
	mustPropose(t, run, domain.RunCreated{Task: refOf(t, newFile{Path: domain.TaskPath, Data: taskData})}, newFile{Path: domain.TaskPath, Data: taskData})
	files := make([]newFile, len(frozen.Files))
	for i, f := range frozen.Files {
		files[i] = newFile{Path: f.Path, Data: f.Data}
	}
	manifestFile := files[len(files)-1] // manifest.json comes last
	mustPropose(t, run, domain.ManifestFrozen{Manifest: refOf(t, manifestFile), Policy: frozen.Manifest.Policy, Limits: limits}, files...)
	if err := run.Close(ctx); err != nil {
		t.Fatal(err)
	}
	return id
}

// The Run records the hand-written plan that it froze as definitions/plan.json,
// and Open verifies it with the role definitions (R-PER-07, invariant 12).
func TestOpenVerifiesTheFrozenPlan(t *testing.T) {
	plan := []byte("{\n  \"schemaVersion\": 1\n}\n")
	build := func(t *testing.T) (*env, domain.RunID) {
		t.Helper()
		v := newEnv(t, completing(t))
		return v, createWithPlan(t, v, plan)
	}

	t.Run("the plan is frozen with the manifest and verified at Open", func(t *testing.T) {
		v, id := build(t)
		data, err := os.ReadFile(filepath.Join(v.runDir(id), filepath.FromSlash(domain.PlanInputPath)))
		if err != nil || !bytes.Equal(data, plan) {
			t.Fatalf("definitions/plan.json holds %q (%v), want the plan", data, err)
		}
		manifestData, err := os.ReadFile(filepath.Join(v.runDir(id), domain.ManifestPath))
		if err != nil {
			t.Fatal(err)
		}
		m, err := manifest.Decode(manifestData)
		if err != nil {
			t.Fatal(err)
		}
		if want := refOf(t, newFile{Path: domain.PlanInputPath, Data: plan}); m.Plan != want {
			t.Errorf("the manifest refers to the plan as %+v, want %+v", m.Plan, want)
		}
		if m.SchemaVersion != manifest.SchemaVersion || m.EventSchemaVersion != domain.EventSchemaVersion {
			t.Errorf("the manifest has the schema versions %d and %d", m.SchemaVersion, m.EventSchemaVersion)
		}
		before := fileSet(t, v.runDir(id))
		run, rep := v.open(v.eng, id, OpenParams{})
		if rep.SnapshotRebuilt || rep.RecoveredTail != nil {
			t.Errorf("Open reports %+v", rep)
		}
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		sameFiles(t, "Open of a Run with a frozen plan", before, fileSet(t, v.runDir(id)))
	})

	cases := []struct {
		name   string
		mutate func(t *testing.T, path string)
		want   error
	}{
		{"modified by one byte", func(t *testing.T, path string) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			data[0] ^= 0x01 // the same size, other content
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}, storage.ErrArtifactMismatch},
		{"extended", func(t *testing.T, path string) {
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString("\n"); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}, storage.ErrArtifactMismatch},
		{"removed", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}, storage.ErrArtifactMissing},
		{"replaced by a link to an identical file", func(t *testing.T, path string) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			copyPath := filepath.Join(filepath.Dir(path), "copy.json")
			if err := os.WriteFile(copyPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("copy.json", path); err != nil {
				t.Fatal(err)
			}
		}, storage.ErrSymlink},
		{"replaced by a directory", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}, storage.ErrNotRegular},
	}
	for _, tc := range cases {
		t.Run("a plan "+tc.name+" refuses the Run", func(t *testing.T) {
			v, id := build(t)
			tc.mutate(t, filepath.Join(v.runDir(id), filepath.FromSlash(domain.PlanInputPath)))
			requireRefusal(t, v, id, OpenParams{}, tc.want)
		})
	}

	t.Run("a Run without a plan has no plan file to verify", func(t *testing.T) {
		v := newEnv(t, completing(t))
		run := v.create()
		id := run.ID()
		if err := run.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(v.runDir(id), filepath.FromSlash(domain.PlanInputPath))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a Run without a plan has definitions/plan.json: %v", err)
		}
		reopened, _ := v.open(v.eng, id, OpenParams{})
		if err := reopened.Close(testCtx(t)); err != nil {
			t.Fatal(err)
		}
	})
}
