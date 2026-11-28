package engine

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/artifact"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/storage"
)

// resultKind says what a workerResult reports.
type resultKind int

const (
	// resultStartFailed: Runtime.Start returned an error. It is the only
	// result of the worker.
	resultStartFailed resultKind = iota + 1
	// resultLaunched: the execution exists. The worker sends it first and
	// resultDone after it.
	resultLaunched
	// resultDone: Execution.Wait returned. It is the last result of the
	// worker.
	resultDone
)

// logStats is what the three Turn logs of an Attempt hold when the worker has
// closed them.
type logStats struct {
	stdout, stderr, events storage.LogStats
}

// workerResult is what a worker sends to the control loop. A worker reports
// facts; the loop decides which events they become.
type workerResult struct {
	id     domain.AttemptID
	kind   resultKind
	result agent.Result // resultDone
	err    error        // resultStartFailed, and resultDone when Wait failed
	// cancelCause is why the worker asked the execution to cancel, the first
	// cause when it had more than one; it is empty when it did not (resultDone).
	// It says only who asked: whether the stop happened is what Result.Stop tells.
	cancelCause artifact.CancelCause
	// logs is set by the final result (resultStartFailed and resultDone), after
	// the worker has closed the logs.
	logs logStats
}

// final reports whether the result is the last one of its worker.
func (r workerResult) final() bool { return r.kind != resultLaunched }

// workerParams is what the control loop hands to the worker of one Attempt.
type workerParams struct {
	runID     domain.RunID
	attemptID domain.AttemptID
	// sessionID is the session assigned before the launch; it is empty when the
	// host chooses the session.
	sessionID domain.SessionID
	turn      int
	request   agent.Request
	// stdout and stderr are the writers behind request.Stdout and
	// request.Stderr; events receives one JSON line per agent event. The worker
	// owns the three until it has closed them.
	stdout, stderr, events *storage.LogFile
	// cancel is closed by the control loop to ask for the cancellation of the
	// execution.
	cancel <-chan struct{}
	// deadline receives when the Phase or Run time limit cuts the Attempt, and
	// deadlineCause says which limit it is. A nil channel means that no limit
	// cuts the Attempt.
	deadline      <-chan time.Time
	deadlineCause artifact.CancelCause
}

// runAttempt is the body of a worker goroutine. It starts the execution,
// reports the launch, writes the agent events to the events log, waits for the
// end, closes the three Turn logs and reports the result. It never touches the
// store or the state of the Run: everything it knows goes to the control loop
// through out. Every send also selects on loopDone, so a worker never blocks
// after the loop has stopped. The logs are closed, and their statistics taken,
// before the final result is sent, so that a caller who learns of the result
// finds the files final.
//
// The worker asks for a cancellation in two cases: when p.cancel is closed
// (cause requested) and when p.deadline fires (the cause of p.deadlineCause). It
// calls Execution.Cancel with a context that is already done: the staged stop
// starts and the worker goes on waiting for the execution to end, which is the
// runtime's to bound. The first cause is kept and Cancel is called once, so a
// later request does not change the cause of a stop that is already running. A
// deadline that fires after Wait has returned, or that races with its return,
// changes nothing: the worker prefers the end of the execution.
//
// ctx must live as long as the execution: the runtime stops the execution
// when it is cancelled. The loop cancels it when the Run handle stops.
func runAttempt(ctx context.Context, rt agent.Runtime, p workerParams, out chan<- workerResult, loopDone <-chan struct{}) {
	send := func(r workerResult) {
		r.id = p.attemptID
		select {
		case out <- r:
		case <-loopDone:
		}
	}
	closeLogs := func() logStats {
		_ = p.stdout.Close()
		_ = p.stderr.Close()
		_ = p.events.Close()
		return logStats{stdout: p.stdout.Stats(), stderr: p.stderr.Stats(), events: p.events.Stats()}
	}

	exec, err := rt.Start(ctx, p.request)
	if err == nil && exec == nil {
		err = errors.New("the runtime returned no execution and no error")
	}
	if err != nil {
		send(workerResult{kind: resultStartFailed, err: err, logs: closeLogs()})
		return
	}

	// The agent events become the lines of the events log. The runtime closes the
	// channel before Wait returns, which ends the goroutine.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		writeAgentEvents(p, exec.Events(), p.events)
	}()
	send(workerResult{kind: resultLaunched})

	type waited struct {
		res agent.Result
		err error
	}
	done := make(chan waited, 1)
	go func() {
		// Wait is called even when the loop is gone, to reap the execution.
		res, err := exec.Wait()
		done <- waited{res, err}
	}()
	var cause artifact.CancelCause
	cancel, deadline := p.cancel, p.deadline
	finish := func(w waited) {
		<-drained
		send(workerResult{kind: resultDone, result: w.res, err: w.err, cancelCause: cause, logs: closeLogs()})
	}
	stop := func(why artifact.CancelCause) {
		if cause != "" {
			return // a stop is already under way for the first cause
		}
		cause = why
		gone, cancelCtx := context.WithCancel(context.Background())
		cancelCtx()
		_ = exec.Cancel(gone) // starts the stop and does not wait for it
	}
	for {
		select {
		case w := <-done:
			finish(w)
			return
		case <-cancel:
			cancel = nil // a nil channel is never ready: ask once
			stop(artifact.CancelCauseRequested)
		case <-deadline:
			deadline = nil
			select {
			case w := <-done: // Wait returned first: the deadline came too late
				finish(w)
				return
			default:
			}
			stop(p.deadlineCause)
		}
	}
}

// eventLine is one line of events.jsonl, the log of the agent events of a Turn
// (SPEC §15.1). Agent events, domain events and process logs are separate
// records that are correlated by the Run, Attempt and session IDs. The log is
// for people and diagnosis: nothing reads it back.
type eventLine struct {
	// Time is when the runtime observed the event; it is absent when the runtime
	// gave no time.
	Time      time.Time        `json:"time,omitzero"`
	RunID     domain.RunID     `json:"runId"`
	AttemptID domain.AttemptID `json:"attemptId"`
	// SessionID is the session of the Turn, once it is known: assigned before the
	// launch, or reported by the host in its session_started event.
	SessionID domain.SessionID `json:"sessionId,omitzero"`
	Turn      int              `json:"turn"`
	Kind      agent.EventKind  `json:"kind"`
	// Data is the JSON object of the event; it is absent when the event has none
	// or when what the runtime gave is not a valid JSON object.
	Data jsontext.Value `json:"data,omitzero"`
}

// writeAgentEvents writes one line to log for each event of events until the
// channel is closed. A nil channel has nothing to write.
func writeAgentEvents(p workerParams, events <-chan agent.Event, log io.Writer) {
	if events == nil {
		return
	}
	session := p.sessionID
	for ev := range events {
		if ev.Kind == agent.EventSessionStarted {
			if id := reportedSession(ev.Data); id != "" {
				session = id
			}
		}
		line, err := encodeEventLine(eventLine{
			Time:      ev.Time.UTC(),
			RunID:     p.runID,
			AttemptID: p.attemptID,
			SessionID: session,
			Turn:      p.turn,
			Kind:      agent.EventKind(strings.ToValidUTF8(string(ev.Kind), "�")),
			Data:      eventData(ev.Data),
		})
		if err != nil {
			continue // an observation that cannot be encoded is dropped
		}
		_, _ = log.Write(line)
	}
}

// encodeEventLine encodes the line with its terminating newline. When the line
// does not encode with its data, it is encoded without.
func encodeEventLine(l eventLine) ([]byte, error) {
	b, err := json.Marshal(l)
	if err != nil && l.Data != nil {
		l.Data = nil
		b, err = json.Marshal(l)
	}
	if err != nil {
		return nil, err
	}
	if bytes.ContainsAny(b, "\r\n") {
		return nil, errors.New("the encoded line has a line break")
	}
	return append(b, '\n'), nil
}

// eventData returns data when it is a valid JSON object, and nil otherwise.
func eventData(data []byte) jsontext.Value {
	v := jsontext.Value(bytes.TrimSpace(data))
	if len(v) == 0 || v[0] != '{' || !v.IsValid() {
		return nil
	}
	return bytes.Clone(v)
}

// reportedSession returns the session ID that a session_started event reports,
// or "" when it reports none or an invalid one.
func reportedSession(data []byte) domain.SessionID {
	var d struct {
		SessionID string `json:"sessionId"`
	}
	if len(data) == 0 || json.Unmarshal(data, &d) != nil {
		return ""
	}
	id := domain.SessionID(d.SessionID)
	if id.Validate() != nil {
		return ""
	}
	return id
}
