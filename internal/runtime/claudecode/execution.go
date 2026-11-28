package claudecode

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	json "encoding/json/v2"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
	"github.com/shutx-net/bellona/internal/runtime/process"
)

// eventBuffer is the capacity of the channel of Events. A full channel drops an
// observation instead of blocking the supervision of the process.
const eventBuffer = 256

// maxDetailBytes is the longest Detail of a Result, which the Turn record caps.
const maxDetailBytes = 4096

// execution is one running claude -p process. It implements agent.Execution.
type execution struct {
	clock     process.Clock
	proc      *process.Process // set by Start before ready is closed
	launch    agent.Launch     // read-only after Start
	hasSchema bool
	timeouts  agent.Timeouts
	maxRecord int
	splitter  *lineSplitter

	// ready is closed when Start has set proc and reported the launch. The code
	// that acts on the process waits for it.
	ready chan struct{}
	// superDone is closed when the timer goroutine has ended.
	superDone chan struct{}
	// started is set once the init record has been seen: the host has started.
	started atomic.Bool
	waited  atomic.Bool

	evMu     sync.Mutex // orders the sends on events and its closing
	events   chan agent.Event
	evClosed bool

	mu        sync.Mutex // guards the fields below
	cause     domain.StopCause
	receipt   *domain.LaunchReceipt
	result    *hostResult
	discarded int
}

var _ agent.Execution = (*execution)(nil)

// markStarted records the first init record and reports whether this is it.
func (e *execution) markStarted() bool { return e.started.CompareAndSwap(false, true) }

func (e *execution) setReceipt(r domain.LaunchReceipt) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.receipt = &r
}

// setResult keeps the first result record and reports whether h was it.
func (e *execution) setResult(h *hostResult) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.result != nil {
		return false
	}
	e.result = h
	return true
}

// onDiscard counts a record that was over the limit and reports it.
func (e *execution) onDiscard(size int) {
	e.mu.Lock()
	e.discarded++
	e.mu.Unlock()
	e.emit(agent.EventRecordDiscarded, recordDiscardedData{Bytes: size, Limit: e.maxRecord})
}

// emit reports an observation without blocking: a full channel drops it, and a
// channel that Wait has closed takes nothing. data is the JSON object of the
// event, or nil.
func (e *execution) emit(kind agent.EventKind, data any) {
	e.evMu.Lock()
	defer e.evMu.Unlock()
	if e.evClosed || len(e.events) == cap(e.events) {
		return
	}
	ev := agent.Event{Kind: kind, Time: e.clock.Now().UTC()}
	if data != nil {
		ev.Data, _ = json.Marshal(data)
	}
	select {
	case e.events <- ev:
	default:
	}
}

// closeEvents closes the channel of Events once.
func (e *execution) closeEvents() {
	e.evMu.Lock()
	defer e.evMu.Unlock()
	if !e.evClosed {
		e.evClosed = true
		close(e.events)
	}
}

// stop records the cause of the stop, unless an earlier cause was recorded, and
// starts the staged stop. It does not block, and it may be called from any
// goroutine at any time: the first cause wins, and a stop after the process has
// ended does nothing. Whether the cause stands is decided by Wait, from the
// signals that were really sent.
func (e *execution) stop(cause domain.StopCause) {
	e.mu.Lock()
	if e.cause == "" {
		e.cause = cause
	}
	e.mu.Unlock()
	e.proc.Stop()
}

// ended reports whether the leader has already terminated.
func (e *execution) ended() bool {
	select {
	case <-e.proc.Exited():
		return true
	default:
		return false
	}
}

// supervise waits for the timers and for the context of Start, and starts the
// staged stop when one of them is first. It ends when the process has ended, or
// when it has started the stop: the first cause wins, so there is nothing more
// to watch. A timer that fires after the process ended is ignored (the tie
// rule). Nil channels never fire.
func (e *execution) supervise(ctx context.Context, turn, startup <-chan time.Time) {
	defer close(e.superDone)
	exited := e.proc.Exited()
	for {
		select {
		case <-exited:
			return
		case <-turn:
			if !e.ended() {
				e.stop(domain.StopCauseTurnTimeout)
			}
			return
		case <-startup:
			if e.ended() {
				return
			}
			if e.started.Load() {
				// The host has started: silence from here on is the model at work,
				// and only the Turn timeout bounds it (T-15).
				startup = nil
				continue
			}
			e.stop(domain.StopCauseStartupTimeout)
			return
		case <-ctx.Done():
			if !e.ended() {
				e.stop(domain.StopCauseCancelled)
			}
			return
		}
	}
}

// Events returns the channel of observations. It is closed before Wait returns.
func (e *execution) Events() <-chan agent.Event { return e.events }

// Cancel starts the staged stop, with the cause cancelled unless another cause
// came first, and returns when the process has been reaped or ctx is done. The
// stop begins before Cancel looks at ctx, so a caller that must not wait passes
// a context that is done, and the stop goes on after Cancel has returned.
func (e *execution) Cancel(ctx context.Context) error {
	e.stop(domain.StopCauseCancelled)
	select {
	case <-e.proc.Done():
		return nil
	default:
	}
	select {
	case <-e.proc.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Wait blocks until the process has been reaped and its output has been read, or
// given up on, assembles the Result, reports the last events and closes the
// channel of Events. A second call is an error.
func (e *execution) Wait() (agent.Result, error) {
	if !e.waited.CompareAndSwap(false, true) {
		return agent.Result{}, errors.New("claudecode: Wait was called more than once")
	}
	exit := e.proc.Wait()
	<-e.superDone
	// The process is gone and the draining has ended, so nothing writes to the
	// splitter any more.
	e.splitter.Flush()

	e.mu.Lock()
	cause, receipt, result, discarded := e.cause, e.receipt, e.result, e.discarded
	e.mu.Unlock()

	stages, stopped := stagesOf(exit.Stages)
	if !stopped {
		// No signal of a stop was sent before the process ended: it ended on its
		// own, and a cause that was recorded in that race does not stand.
		cause = ""
	}
	signal := ""
	if exit.Signal != 0 {
		signal = signalName(exit.Signal)
	}

	res := agent.Result{
		ExitCode:      exit.Code,
		Signal:        signal,
		Stop:          cause,
		Stages:        stages,
		Launch:        cloneLaunch(e.launch),
		PipesHeldOpen: exit.PipesHeldOpen,
		Output:        outputOf(result, e.hasSchema),
	}
	if receipt != nil {
		r := receipt.Clone()
		res.Receipt = &r
	}
	if result != nil {
		res.PermissionDenials = slices.Clone(result.denials)
		res.Models = slices.Clone(result.models)
		res.Usage = result.usage.Clone()
		if result.spawned != nil {
			n := *result.spawned
			res.SubagentsSpawned = &n
		}
	}
	res.SessionID = e.sessionOf(result, receipt)
	res.Outcome, res.Detail = outcomeOf(result, outcomeEnd{
		exitCode: exit.Code, signal: signal, discarded: discarded, limit: e.maxRecord,
	})
	if cause != "" {
		// A stopped Turn is interrupted whatever the host reported meanwhile: its
		// output is kept for inspection and never accepted (R-PROC-05).
		res.Outcome, res.Detail = domain.OutcomeInterrupted, e.stopDetail(cause, receipt)
	}
	res.Detail, _ = cutText(res.Detail, maxDetailBytes)

	for _, st := range stages {
		e.emit(agent.EventStopStage, stopStageData{
			Action: st.Action, At: st.At.Format(time.RFC3339Nano), Cause: cause,
		})
	}
	e.emit(agent.EventExited, exitedData{ExitCode: exit.Code, Signal: signal})
	e.closeEvents()
	return res, nil
}

// sessionOf returns the session of the Turn: the one in the result, else the one
// in the receipt, else the one that Bellona set. A value that is not a valid
// session ID is passed over, because the engine records the ID in events.
func (e *execution) sessionOf(result *hostResult, receipt *domain.LaunchReceipt) domain.SessionID {
	var candidates []string
	if result != nil {
		candidates = append(candidates, result.sessionID)
	}
	if receipt != nil {
		candidates = append(candidates, receipt.SessionID)
	}
	candidates = append(candidates, string(e.launch.SessionID))
	for _, c := range candidates {
		if id := domain.SessionID(c); c != "" && id.Validate() == nil {
			return id
		}
	}
	return e.launch.SessionID
}

// stopDetail explains a stop in host-neutral words.
func (e *execution) stopDetail(cause domain.StopCause, receipt *domain.LaunchReceipt) string {
	switch cause {
	case domain.StopCauseTurnTimeout:
		return "the Turn timeout of " + e.timeouts.Turn.String() + " expired"
	case domain.StopCauseStartupTimeout:
		return "the host gave no initial response within the startup timeout of " + e.timeouts.Startup.String()
	case domain.StopCauseReceiptMismatch:
		var fields []string
		if receipt != nil {
			for _, m := range agent.CheckReceipt(e.launch, *receipt) {
				if !slices.Contains(fields, string(m.Field)) {
					fields = append(fields, string(m.Field))
				}
			}
		}
		return "the launch receipt contradicts what the adapter set: " + strings.Join(fields, ", ")
	}
	return "the execution was cancelled"
}

// stagesOf maps the signals that the supervisor sent to the stages of a Result,
// in UTC, and reports whether any of them belongs to a stop: the cleanup of what
// remained of the process group after the leader ended is not one.
func stagesOf(stages []process.Stage) (out []domain.StopStage, stopped bool) {
	for _, s := range stages {
		out = append(out, domain.StopStage{Action: domain.StopAction(s.Action), At: s.At.UTC()})
		if s.Action != process.ActionCleanup {
			stopped = true
		}
	}
	return out, stopped
}

// cloneLaunch copies the slices of a Launch.
func cloneLaunch(l agent.Launch) agent.Launch {
	l.Environment = slices.Clone(l.Environment)
	l.RemovedTools = slices.Clone(l.RemovedTools)
	return l
}
