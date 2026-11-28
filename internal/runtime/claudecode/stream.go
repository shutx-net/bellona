package claudecode

import (
	"bytes"
	"math"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"encoding/json/jsontext"
	json "encoding/json/v2"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
)

// The host's output is not a Bellona contract, so it is read leniently: unknown
// members and duplicate names are accepted, invalid UTF-8 is tolerated, and a
// member of the wrong type is treated as absent instead of failing the record.
// strictjson is for Bellona's own contracts and is never used here.
//
// The shapes below are the ones that SPEC §11.3 records for Claude Code 2.1.332.
// Where the table does not give a shape (the plugins, the tool servers and the
// sandbox state of the init record, and the rate limit event), the reader accepts
// the likely forms and ignores what it cannot read. The opt-in run of the real
// CLI confirms them (SPEC §11.3, Launch receipt and the open questions).

// lenient is the decoding option of every host record.
var lenient = json.JoinOptions(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))

// ---------------------------------------------------------------------------
// The line splitter
// ---------------------------------------------------------------------------

// lineSplitter is an io.Writer that cuts a byte stream into lines and passes
// each complete line to handle. A line longer than max bytes, without its
// newline, is discarded up to its newline and reported to discarded with its
// full length; it is never held in memory, so a host cannot make the adapter
// buffer more than max bytes. It does not use bufio.Scanner, whose line limit
// ends the scan (R-PER-08). A record that arrives in several writes and a last
// record without a newline are handled.
//
// The line that handle receives is valid only during the call.
type lineSplitter struct {
	max       int
	handle    func(line []byte)
	discarded func(size int)

	buf      []byte // the start of a line that continues in the next write
	skipping bool   // the current line is over the limit
	skipped  int    // the length of the line that is being skipped
}

// Write never fails, and it consumes all of p, so that the draining of the
// process does not stop (a sink that fails would be dropped).
func (s *lineSplitter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.partial(p)
			break
		}
		s.finish(p[:i])
		p = p[i+1:]
	}
	return n, nil
}

// partial takes bytes of a line whose newline has not arrived.
func (s *lineSplitter) partial(b []byte) {
	if s.skipping {
		s.skipped += len(b)
		return
	}
	if len(s.buf)+len(b) > s.max {
		s.skipping, s.skipped = true, len(s.buf)+len(b)
		s.buf = nil
		return
	}
	s.buf = append(s.buf, b...)
}

// finish takes the last bytes of a line, before its newline.
func (s *lineSplitter) finish(b []byte) {
	switch {
	case s.skipping:
		s.discarded(s.skipped + len(b))
		s.skipping, s.skipped = false, 0
	case len(s.buf)+len(b) > s.max:
		s.discarded(len(s.buf) + len(b))
		s.buf = nil
	case len(s.buf) == 0:
		s.handle(b)
	default:
		s.buf = append(s.buf, b...)
		s.handle(s.buf)
		s.release()
	}
}

// release empties the buffer after a line, and gives a large one back.
func (s *lineSplitter) release() {
	if cap(s.buf) > 1<<20 {
		s.buf = nil
		return
	}
	s.buf = s.buf[:0]
}

// Flush handles the last line when the stream ended without a newline. Call it
// once, after the last Write.
func (s *lineSplitter) Flush() {
	switch {
	case s.skipping:
		s.discarded(s.skipped)
		s.skipping, s.skipped = false, 0
	case len(s.buf) > 0:
		s.handle(s.buf)
		s.release()
	}
}

// ---------------------------------------------------------------------------
// Reading a record
// ---------------------------------------------------------------------------

// record is one decoded line: its members, still raw. Each member is decoded on
// its own, so that one member of the wrong type cannot hide the others.
type record map[string]jsontext.Value

// decodeRecord decodes a line that holds a JSON object. A line that is empty,
// malformed, or not an object is not a record.
func decodeRecord(line []byte) (record, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return nil, false
	}
	var r record
	if err := json.Unmarshal(line, &r, lenient); err != nil || r == nil {
		return nil, false
	}
	return r, true
}

// isNull reports whether a member is absent or JSON null.
func isNull(v jsontext.Value) bool { return len(v) == 0 || string(v) == "null" }

// str reads a text member. A member of another type is absent.
func (r record) str(name string) (string, bool) {
	v := r[name]
	if isNull(v) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(v, &s, lenient); err != nil {
		return "", false
	}
	return s, true
}

// flag reads a boolean member.
func (r record) flag(name string) (bool, bool) {
	v := r[name]
	if isNull(v) {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(v, &b, lenient); err != nil {
		return false, false
	}
	return b, true
}

// number reads a number member that is an integer, as an int64. A fraction, a
// number too large and a non-number are absent. Negative values are returned: the
// caller decides what they mean.
func (r record) number(name string) (int64, bool) { return integer(r[name]) }

func integer(v jsontext.Value) (int64, bool) {
	if isNull(v) {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(v, &n, lenient); err == nil {
		return n, true
	}
	var f float64
	if err := json.Unmarshal(v, &f, lenient); err != nil || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
		return 0, false
	}
	return int64(f), true
}

// float reads a finite number member.
func (r record) float(name string) (float64, bool) {
	v := r[name]
	if isNull(v) {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(v, &f, lenient); err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// object reads a member that is an object, as a record.
func (r record) object(name string) (record, bool) { return asRecord(r[name]) }

func asRecord(v jsontext.Value) (record, bool) {
	if isNull(v) {
		return nil, false
	}
	var o record
	if err := json.Unmarshal(v, &o, lenient); err != nil || o == nil {
		return nil, false
	}
	return o, true
}

// list reads a member that is a list, as its raw elements. A reported empty list
// is a non-nil empty slice; a member that is absent or not a list gives nil and
// false.
func (r record) list(name string) ([]jsontext.Value, bool) { return asList(r[name]) }

func asList(v jsontext.Value) ([]jsontext.Value, bool) {
	if isNull(v) {
		return nil, false
	}
	var l []jsontext.Value
	if err := json.Unmarshal(v, &l, lenient); err != nil {
		return nil, false
	}
	if l == nil {
		l = []jsontext.Value{}
	}
	return l, true
}

// ---------------------------------------------------------------------------
// Text limits
// ---------------------------------------------------------------------------

// cutText makes s valid UTF-8 and at most limit bytes, cutting at a character
// boundary. It reports whether it changed the text.
func cutText(s string, limit int) (string, bool) {
	changed := false
	if !utf8.ValidString(s) {
		s, changed = strings.ToValidUTF8(s, "�"), true
	}
	if len(s) > limit {
		i := limit
		for i > 0 && !utf8.RuneStart(s[i]) {
			i--
		}
		s, changed = s[:i], true
	}
	return s, changed
}

// token makes a short piece of host text safe to put in a Detail: at most 128
// bytes of valid UTF-8 without control characters.
func token(s string) string {
	s, _ = cutText(s, 128)
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, s)
}

// ---------------------------------------------------------------------------
// The launch receipt
// ---------------------------------------------------------------------------

// receiptOf builds the launch receipt from the system/init record: model, cwd as
// the working directory, session_id, claude_code_version as the host version,
// permissionMode, apiKeySource as the credential source (never a credential),
// tools, the plugin names as extensions, mcp_servers as tool servers, and
// sandbox_enabled. A member that the record lacks is absent; a list that it
// reports as empty is present and empty. Values over the domain limits are cut,
// invalid UTF-8 is replaced, and Truncated is set (SPEC §11).
func receiptOf(r record) domain.LaunchReceipt {
	var out domain.LaunchReceipt
	cut := false
	text := func(name string, limit int) string {
		s, ok := r.str(name)
		if !ok {
			return ""
		}
		s, changed := cutText(s, limit)
		cut = cut || changed
		return s
	}
	out.Model = text("model", domain.MaxReceiptTextBytes)
	out.WorkingDirectory = text("cwd", domain.MaxReceiptTextBytes)
	out.SessionID = text("session_id", domain.MaxReceiptTextBytes)
	out.HostVersion = text("claude_code_version", domain.MaxReceiptTextBytes)
	out.PermissionMode = text("permissionMode", domain.MaxReceiptTextBytes)
	out.CredentialSource = text("apiKeySource", domain.MaxReceiptTextBytes)

	entries := func(name, key string) []string {
		raw, ok := r.list(name)
		if !ok {
			return nil
		}
		list := []string{}
		for _, v := range raw {
			s, ok := entryName(v, key)
			if !ok {
				continue
			}
			if len(list) == domain.MaxReceiptListLen {
				cut = true
				break
			}
			s, changed := cutText(s, domain.MaxReceiptEntryBytes)
			cut = cut || changed
			list = append(list, s)
		}
		return list
	}
	out.Tools = entries("tools", "name")
	out.Extensions = entries("plugins", "name")

	if raw, ok := r.list("mcp_servers"); ok {
		servers := []domain.ToolServer{}
		for _, v := range raw {
			o, ok := asRecord(v)
			if !ok {
				continue
			}
			name, _ := o.str("name")
			if name == "" || len(servers) == domain.MaxReceiptListLen {
				cut = true // a server without a name cannot be recorded
				continue
			}
			status, _ := o.str("status")
			name, c1 := cutText(name, domain.MaxReceiptEntryBytes)
			status, c2 := cutText(status, domain.MaxReceiptEntryBytes)
			cut = cut || c1 || c2
			servers = append(servers, domain.ToolServer{Name: name, Status: status})
		}
		out.ToolServers = servers
	}
	if b, ok := r.flag("sandbox_enabled"); ok {
		out.SandboxEnabled = &b
	}
	out.Truncated = cut
	return out
}

// entryName reads a list element that is a text, or an object whose key member is
// a text.
func entryName(v jsontext.Value, key string) (string, bool) {
	if isNull(v) {
		return "", false
	}
	var s string
	if err := json.Unmarshal(v, &s, lenient); err == nil {
		return s, true
	}
	if o, ok := asRecord(v); ok {
		return o.str(key)
	}
	return "", false
}

// ---------------------------------------------------------------------------
// The result
// ---------------------------------------------------------------------------

// hostResult is what the adapter keeps of the host's result record.
type hostResult struct {
	subtype  string
	isError  bool
	terminal string
	numTurns *int
	text     string
	// hasText: the record has a text member.
	hasText   bool
	sessionID string
	// structured is the raw structured_output, nil when absent or null.
	structured []byte
	// denials is nil when the record does not report refused calls and empty when
	// it reports none.
	denials []domain.PermissionDenial
	models  []string
	usage   domain.Usage
	spawned *int
}

// Limits on what a result adds to a Turn record, which the engine validates. The
// raw log keeps whatever these cut.
const (
	maxDenials = 1024
	maxModels  = 64
)

// resultOf reads the result record (SPEC §11.3, Result). It takes the tokens
// from modelUsage and the cost from total_cost_usd, both cumulative for the
// session, and the refused calls from permission_denials, without their input
// (R-CLI-06).
func resultOf(r record) hostResult {
	var h hostResult
	h.subtype, _ = r.str("subtype")
	h.isError, _ = r.flag("is_error")
	h.terminal, _ = r.str("terminal_reason")
	if n, ok := r.number("num_turns"); ok && n >= 0 && n <= math.MaxInt32 {
		v := int(n)
		h.numTurns = &v
	}
	h.text, h.hasText = r.str("result")
	h.sessionID, _ = r.str("session_id")
	if v := r["structured_output"]; !isNull(v) {
		h.structured = bytes.Clone(v)
	}
	if list, ok := r.list("permission_denials"); ok {
		h.denials = deniedCalls(list)
	}
	if stats, ok := r.object("subagent_stats"); ok {
		if n, ok := stats.number("spawned"); ok && n >= 0 && n <= math.MaxInt32 {
			v := int(n)
			h.spawned = &v
		}
	}
	var cost *float64
	if f, ok := r.float("total_cost_usd"); ok && f >= 0 && !math.Signbit(f) {
		cost = &f
	}
	h.usage, h.models = usageOf(r["modelUsage"], cost)
	return h
}

// deniedCalls keeps the tool name and the tool use ID of each refused call. An
// entry without a tool name is dropped: a refusal needs a tool to be recorded.
func deniedCalls(list []jsontext.Value) []domain.PermissionDenial {
	out := []domain.PermissionDenial{}
	for _, v := range list {
		o, ok := asRecord(v)
		if !ok {
			continue
		}
		tool, _ := o.str("tool_name")
		if tool == "" || len(out) == maxDenials {
			continue
		}
		id, _ := o.str("tool_use_id")
		tool, _ = cutText(tool, domain.MaxReceiptEntryBytes)
		id, _ = cutText(id, domain.MaxReceiptEntryBytes)
		out = append(out, domain.PermissionDenial{Tool: tool, ToolUseID: id})
	}
	return out
}

// usageOf builds the usage of a result and the models that served it.
//
// The token members are the sums over the models of modelUsage, and a member is
// present only when every model reports it: a sum over some models would
// understate the use. A value that is negative, not an integer or missing counts
// as not reported, and a reported 0 stays present. The cost is the host's
// total_cost_usd and nothing else: the cost of a single model is not the cost of
// the session. The form is session_cumulative, because the host's figures
// accumulate across the Turns of a session (SPEC §11.3, Cost). When nothing is
// reported the result is the zero Usage, without a form (R-BUD-03).
func usageOf(modelUsage jsontext.Value, cost *float64) (domain.Usage, []string) {
	var u domain.Usage
	var models []string
	if per, ok := asRecord(modelUsage); ok && len(per) > 0 {
		names := make([]string, 0, len(per))
		entries := make([]record, 0, len(per))
		for name := range per {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			e, _ := asRecord(per[name])
			entries = append(entries, e)
		}
		u.InputTokens = summed(entries, "inputTokens")
		u.OutputTokens = summed(entries, "outputTokens")
		u.CacheCreationInputTokens = summed(entries, "cacheCreationInputTokens")
		u.CacheReadInputTokens = summed(entries, "cacheReadInputTokens")
		for _, name := range names {
			name, _ = cutText(name, 256)
			if name != "" && len(models) < maxModels {
				models = append(models, name)
			}
		}
	}
	u.CostUSD = cost
	if u.InputTokens != nil || u.OutputTokens != nil || u.CacheCreationInputTokens != nil ||
		u.CacheReadInputTokens != nil || u.CostUSD != nil {
		u.Form = domain.UsageFormSessionCumulative
	}
	return u, models
}

// summed adds a token member over the models. It returns nil unless every model
// reports a non-negative value and the sum fits.
func summed(entries []record, name string) *int64 {
	var sum int64
	for _, e := range entries {
		n, ok := e.number(name)
		if !ok || n < 0 || sum > math.MaxInt64-n {
			return nil
		}
		sum += n
	}
	return &sum
}

// outcomeEnd is what the adapter knows about the end of the process, for a Turn
// that produced no result record.
type outcomeEnd struct {
	exitCode int
	signal   string
	// discarded is the number of records that were over the limit, and limit is
	// the limit in bytes.
	discarded int
	limit     int
}

// outcomeOf maps the host's result to an execution outcome and a Detail, never
// from the exit code alone (R-RUN-03, invariant 3):
//
//   - success without an error: completed;
//   - success with is_error true: failed, with the terminal reason in the Detail,
//     which is the case of an API error that exits with code 1;
//   - error_max_turns and error_max_budget_usd: limit_reached;
//   - error_max_structured_output_retries: output_invalid;
//   - any other subtype: failed;
//   - no result record: failed, with the exit status in the Detail. When records
//     were discarded for their length, the Detail names the limit, so that the
//     failure is explicit and never silent (R-PER-08).
//
// A stop turns the outcome into interrupted; the caller does that.
func outcomeOf(h *hostResult, end outcomeEnd) (domain.ExecutionOutcome, string) {
	if h == nil {
		detail := "the host ended without a result record (" + exitText(end) + ")"
		if end.discarded > 0 {
			detail += "; " + strconv.Itoa(end.discarded) + " record(s) longer than the limit of " +
				strconv.Itoa(end.limit) + " bytes were discarded"
		}
		return domain.OutcomeFailed, detail
	}
	reason := ""
	if h.terminal != "" {
		reason = " (terminal reason " + token(h.terminal) + ")"
	}
	switch h.subtype {
	case "success":
		if !h.isError {
			return domain.OutcomeCompleted, ""
		}
		return domain.OutcomeFailed, "the host reported an error" + reason
	case "error_max_turns":
		return domain.OutcomeLimitReached, "the cap on agent steps was reached" + reason
	case "error_max_budget_usd":
		return domain.OutcomeLimitReached, "the cap on the cost of the Turn was reached" + reason
	case "error_max_structured_output_retries":
		return domain.OutcomeOutputInvalid, "the structured output stayed invalid after the host's retries" + reason
	}
	return domain.OutcomeFailed, "the host reported the result " + strconv.Quote(token(h.subtype)) + reason
}

// exitText describes how the process ended, for a Detail.
func exitText(end outcomeEnd) string {
	if end.signal != "" {
		return "killed by " + end.signal
	}
	return "exit status " + strconv.Itoa(end.exitCode)
}

// outputOf returns the output of a Turn: the raw structured output when the
// result has it, and otherwise, for a request without an output schema, the text
// of a result that is not an error (R-RUN-02). With a schema and no structured
// output it is empty. The text of an error result is a message of the host, not
// the agent's answer, so it is never the output.
func outputOf(h *hostResult, hasSchema bool) []byte {
	switch {
	case h == nil:
		return nil
	case h.structured != nil:
		return slices.Clone(h.structured)
	case hasSchema || h.isError || h.subtype != "success" || !h.hasText:
		return nil
	}
	return []byte(h.text)
}

// signalName names a signal: the common ones by name, the others as SIG and the
// number.
func signalName(s syscall.Signal) string {
	switch s {
	case syscall.SIGINT:
		return "SIGINT"
	case syscall.SIGTERM:
		return "SIGTERM"
	case syscall.SIGKILL:
		return "SIGKILL"
	case syscall.SIGHUP:
		return "SIGHUP"
	case syscall.SIGQUIT:
		return "SIGQUIT"
	case syscall.SIGPIPE:
		return "SIGPIPE"
	case syscall.SIGABRT:
		return "SIGABRT"
	}
	return "SIG" + strconv.Itoa(int(s))
}

// ---------------------------------------------------------------------------
// The events
// ---------------------------------------------------------------------------

// The Data of the events is a JSON object with these members. Every member is
// optional and absent when the host did not report it.
type (
	// launchedData is the Data of agent.EventLaunched.
	launchedData struct {
		PID int `json:"pid"`
	}
	// sessionStartedData is the Data of agent.EventSessionStarted.
	sessionStartedData struct {
		SessionID        string `json:"sessionId,omitzero"`
		Model            string `json:"model,omitzero"`
		HostVersion      string `json:"hostVersion,omitzero"`
		WorkingDirectory string `json:"workingDirectory,omitzero"`
	}
	// apiRetryData is the Data of agent.EventAPIRetry.
	apiRetryData struct {
		Attempt      *int64 `json:"attempt,omitzero"`
		MaxRetries   *int64 `json:"maxRetries,omitzero"`
		RetryDelayMS *int64 `json:"retryDelayMs,omitzero"`
		ErrorStatus  *int64 `json:"errorStatus,omitzero"`
	}
	// rateLimitData is the Data of agent.EventRateLimit.
	rateLimitData struct {
		Status   string `json:"status,omitzero"`
		ResetsAt *int64 `json:"resetsAt,omitzero"`
	}
	// toolUseData is the Data of agent.EventToolUse: the tool name only.
	toolUseData struct {
		Tool string `json:"tool"`
	}
	// resultData is the Data of agent.EventResult.
	resultData struct {
		Subtype        string `json:"subtype,omitzero"`
		IsError        bool   `json:"isError"`
		TerminalReason string `json:"terminalReason,omitzero"`
		NumTurns       *int   `json:"numTurns,omitzero"`
	}
	// stopStageData is the Data of agent.EventStopStage. It is emitted after the
	// process has ended, once for each stage of the stop.
	stopStageData struct {
		Action domain.StopAction `json:"action"`
		At     string            `json:"at"`
		Cause  domain.StopCause  `json:"cause,omitzero"`
	}
	// exitedData is the Data of agent.EventExited.
	exitedData struct {
		ExitCode int    `json:"exitCode"`
		Signal   string `json:"signal,omitzero"`
	}
	// recordDiscardedData is the Data of agent.EventRecordDiscarded.
	recordDiscardedData struct {
		Bytes int `json:"bytes"`
		Limit int `json:"limit"`
	}
	// hostRecordData is the Data of agent.EventHostRecord.
	hostRecordData struct {
		Type    string `json:"type,omitzero"`
		Subtype string `json:"subtype,omitzero"`
	}
)

// handleLine reads one line of the host's standard output and acts on its
// record. A line that is not a record is skipped.
func (e *execution) handleLine(line []byte) {
	r, ok := decodeRecord(line)
	if !ok {
		return
	}
	typ, _ := r.str("type")
	sub, _ := r.str("subtype")
	switch {
	case typ == "system" && sub == "init" && e.markStarted():
		e.onInit(r)
	case typ == "system" && sub == "api_retry":
		d := apiRetryData{}
		if n, ok := r.number("attempt"); ok {
			d.Attempt = &n
		}
		if n, ok := r.number("max_retries"); ok {
			d.MaxRetries = &n
		}
		if n, ok := r.number("retry_delay_ms"); ok {
			d.RetryDelayMS = &n
		}
		if n, ok := r.number("error_status"); ok {
			d.ErrorStatus = &n
		}
		e.emit(agent.EventAPIRetry, d)
	case typ == "rate_limit_event":
		d := rateLimitData{}
		// The shape is not in SPEC §11.3: the status and the reset time are looked
		// for in rate_limit_info, and at the top level of the record.
		info, _ := r.object("rate_limit_info")
		for _, o := range []record{info, r} {
			if s, ok := o.str("status"); ok && d.Status == "" {
				d.Status, _ = cutText(s, domain.MaxReceiptEntryBytes)
			}
			if n, ok := o.number("resetsAt"); ok && d.ResetsAt == nil {
				d.ResetsAt = &n
			}
		}
		e.emit(agent.EventRateLimit, d)
	case typ == "assistant":
		e.onAssistant(r)
	case typ == "result" && e.keepResult(r):
	default:
		e.emit(agent.EventHostRecord, hostRecordData{Type: token(typ), Subtype: token(sub)})
	}
}

// onInit takes the launch receipt from the init record, reports the start of the
// session and stops the process when the receipt contradicts a value that the
// adapter set itself (R-RUN-05, R-RUN-15). The check is the pure
// agent.CheckReceipt that the engine uses too.
func (e *execution) onInit(r record) {
	receipt := receiptOf(r)
	e.setReceipt(receipt)
	e.emit(agent.EventSessionStarted, sessionStartedData{
		SessionID:        receipt.SessionID,
		Model:            receipt.Model,
		HostVersion:      receipt.HostVersion,
		WorkingDirectory: receipt.WorkingDirectory,
	})
	if len(agent.CheckReceipt(e.launch, receipt)) > 0 {
		e.stop(domain.StopCauseReceiptMismatch)
	}
}

// onAssistant reports each tool use of an assistant record, by tool name only.
func (e *execution) onAssistant(r record) {
	msg, ok := r.object("message")
	if !ok {
		return
	}
	blocks, _ := msg.list("content")
	for _, v := range blocks {
		b, ok := asRecord(v)
		if !ok {
			continue
		}
		if t, _ := b.str("type"); t != "tool_use" {
			continue
		}
		name, _ := b.str("name")
		name, _ = cutText(name, domain.MaxReceiptEntryBytes)
		e.emit(agent.EventToolUse, toolUseData{Tool: name})
	}
}

// keepResult keeps the first result record and reports it. It returns false for
// a later one, which is then reported as a record without a kind of its own.
func (e *execution) keepResult(r record) bool {
	h := resultOf(r)
	if !e.setResult(&h) {
		return false
	}
	e.emit(agent.EventResult, resultData{
		Subtype: token(h.subtype), IsError: h.isError, TerminalReason: token(h.terminal), NumTurns: h.numTurns,
	})
	return true
}
