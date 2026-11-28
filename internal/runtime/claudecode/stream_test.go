package claudecode

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/shutx-net/bellona/internal/agent"
	"github.com/shutx-net/bellona/internal/domain"
)

// rec decodes a line that a test wrote by hand, and fails when it is not a
// record.
func rec(t *testing.T, line string) record {
	t.Helper()
	r, ok := decodeRecord([]byte(line))
	if !ok {
		t.Fatalf("not a record: %s", line)
	}
	return r
}

func ptr[T any](v T) *T { return &v }

// ---------------------------------------------------------------------------
// The line splitter
// ---------------------------------------------------------------------------

// collector records what a splitter reports.
type collector struct {
	lines     []string
	discarded []int
}

func newSplitter(max int) (*lineSplitter, *collector) {
	c := &collector{}
	return &lineSplitter{
		max:       max,
		handle:    func(line []byte) { c.lines = append(c.lines, string(line)) },
		discarded: func(n int) { c.discarded = append(c.discarded, n) },
	}, c
}

func TestSplitterAssemblesARecordThatArrivesInThreeWrites(t *testing.T) {
	s, c := newSplitter(1024)
	for _, part := range []string{`{"type":"sys`, `tem","subtype"`, ":\"init\"}\n"} {
		if n, err := s.Write([]byte(part)); n != len(part) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if want := []string{`{"type":"system","subtype":"init"}`}; !slices.Equal(c.lines, want) {
		t.Errorf("lines = %q, want %q", c.lines, want)
	}
}

func TestSplitterHandlesSeveralRecordsInOneWriteAndAFinalRecordWithoutANewline(t *testing.T) {
	s, c := newSplitter(1024)
	s.Write([]byte("one\ntwo\nthr")) //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
	s.Write([]byte("ee\nfour"))      //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
	if want := []string{"one", "two", "three"}; !slices.Equal(c.lines, want) {
		t.Fatalf("before the flush: lines = %q, want %q", c.lines, want)
	}
	s.Flush()
	if want := []string{"one", "two", "three", "four"}; !slices.Equal(c.lines, want) {
		t.Errorf("after the flush: lines = %q, want %q", c.lines, want)
	}
	s.Flush() // nothing is left, and a second flush does nothing
	if len(c.lines) != 4 {
		t.Errorf("a second Flush handled another line: %q", c.lines)
	}
}

func TestSplitterDiscardsAnOversizedRecordAndStillParsesTheNextOne(t *testing.T) {
	const max = 64
	s, c := newSplitter(max)
	big := strings.Repeat("x", 3*max+5)
	// The oversized record arrives in pieces, one of them ending exactly where the
	// next write starts the following record.
	s.Write([]byte("before\n" + big[:10]))   //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
	s.Write([]byte(big[10:100]))             //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
	s.Write([]byte(big[100:] + "\nafter\n")) //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
	if want := []string{"before", "after"}; !slices.Equal(c.lines, want) {
		t.Errorf("lines = %q, want %q", c.lines, want)
	}
	if want := []int{len(big)}; !slices.Equal(c.discarded, want) {
		t.Errorf("discarded = %v, want the full length %v", c.discarded, want)
	}
}

func TestSplitterLimitIsExactAndCountsTheRecordWithoutItsNewline(t *testing.T) {
	const max = 32
	for _, c := range []struct {
		name     string
		size     int
		discards bool
	}{{"one byte below", max - 1, false}, {"exactly the limit", max, false}, {"one byte above", max + 1, true}} {
		for _, split := range []bool{false, true} {
			s, got := newSplitter(max)
			line := strings.Repeat("y", c.size) + "\n"
			if split {
				s.Write([]byte(line[:c.size/2])) //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
				s.Write([]byte(line[c.size/2:])) //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
			} else {
				s.Write([]byte(line)) //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
			}
			if gotDiscards := len(got.discarded) > 0; gotDiscards != c.discards {
				t.Errorf("%s (split=%v): discarded %v, want a discard: %v", c.name, split, got.discarded, c.discards)
			}
			if c.discards && !slices.Equal(got.discarded, []int{c.size}) {
				t.Errorf("%s (split=%v): discarded %v, want [%d]", c.name, split, got.discarded, c.size)
			}
			if !c.discards && !slices.Equal(got.lines, []string{line[:c.size]}) {
				t.Errorf("%s (split=%v): lines %q", c.name, split, got.lines)
			}
		}
	}
}

func TestSplitterReportsAnOversizedLastRecordWithoutANewlineAtTheFlush(t *testing.T) {
	s, c := newSplitter(8)
	s.Write([]byte("0123456789")) //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
	s.Write([]byte("abcdef"))     //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
	if len(c.discarded) != 0 {
		t.Fatalf("reported before the record ended: %v", c.discarded)
	}
	s.Flush()
	if !slices.Equal(c.discarded, []int{16}) || len(c.lines) != 0 {
		t.Errorf("discarded %v, lines %q; want [16] and no line", c.discarded, c.lines)
	}
}

func TestSplitterNeverHoldsMoreThanTheLimitOfAnOversizedRecord(t *testing.T) {
	const max = 1 << 10
	s, _ := newSplitter(max)
	chunk := bytes.Repeat([]byte("z"), 1<<12)
	for range 64 {
		s.Write(chunk) //nolint:errcheck // the splitter's Write never fails (see lineSplitter.Write)
		if cap(s.buf) > 2*max+len(chunk) {
			t.Fatalf("the buffer grew to %d bytes for a record over the limit of %d", cap(s.buf), max)
		}
	}
	if s.buf != nil {
		t.Errorf("an oversized record is still buffered: %d bytes", len(s.buf))
	}
}

func TestSplitterWriteAlwaysConsumesEverything(t *testing.T) {
	s, _ := newSplitter(4)
	for _, p := range []string{"", "ab", "abcdefgh\n", "\n\n", "x"} {
		if n, err := s.Write([]byte(p)); n != len(p) || err != nil {
			t.Errorf("Write(%q) = %d, %v", p, n, err)
		}
	}
}

func TestDecodeRecordSkipsLinesThatAreNotRecords(t *testing.T) {
	for _, line := range []string{
		"", "   ", "not json", `{"type":`, `["an","array"]`, `"a string"`, "42", "null", `{"a":1}}`, "stub stderr noise 1 xxxx",
	} {
		if r, ok := decodeRecord([]byte(line)); ok {
			t.Errorf("decodeRecord(%q) = %v, want a skipped line", line, r)
		}
	}
	// Unknown members and duplicate names are accepted, and the last one counts.
	r, ok := decodeRecord([]byte(`{"type":"result","type":"other","extra":{"deep":[1,2]},"subtype":"success"}`))
	if !ok {
		t.Fatal("a record with duplicate names was refused")
	}
	if typ, _ := r.str("type"); typ != "other" {
		t.Errorf("type = %q, want the last of the duplicates", typ)
	}
	if sub, _ := r.str("subtype"); sub != "success" {
		t.Errorf("subtype = %q", sub)
	}
}

func TestOneMemberOfTheWrongTypeDoesNotHideTheOthers(t *testing.T) {
	h := resultOf(rec(t, `{"type":"result","subtype":"success","is_error":"yes","num_turns":"two","terminal_reason":7,`+
		`"result":"fine","permission_denials":"none","modelUsage":[1],"total_cost_usd":"free","subagent_stats":3}`))
	if h.subtype != "success" || h.isError || h.terminal != "" || h.numTurns != nil || h.text != "fine" {
		t.Errorf("result = %+v", h)
	}
	if h.denials != nil || h.models != nil || !h.usage.IsZero() || h.spawned != nil {
		t.Errorf("members of the wrong type were not treated as absent: %+v", h)
	}
}

// ---------------------------------------------------------------------------
// The launch receipt
// ---------------------------------------------------------------------------

func TestReceiptIsTakenFromTheInitRecord(t *testing.T) {
	r := rec(t, `{"type":"system","subtype":"init","cwd":"/work/tree","session_id":"sid-1","tools":["Read","Bash"],`+
		`"mcp_servers":[{"name":"files","status":"connected"},{"name":"bare"}],"model":"claude-x","permissionMode":"default",`+
		`"apiKeySource":"none","claude_code_version":"2.1.332","plugins":[{"name":"p1","path":"/x"},"p2",{"path":"/nameless"}],`+
		`"sandbox_enabled":false}`)
	got := receiptOf(r)
	want := domain.LaunchReceipt{
		Model: "claude-x", WorkingDirectory: "/work/tree", SessionID: "sid-1", HostVersion: "2.1.332",
		PermissionMode: "default", CredentialSource: "none",
		Tools:          []string{"Read", "Bash"},
		Extensions:     []string{"p1", "p2"},
		ToolServers:    []domain.ToolServer{{Name: "files", Status: "connected"}, {Name: "bare"}},
		SandboxEnabled: ptr(false),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("receipt =\n%+v\nwant\n%+v", got, want)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("the receipt does not validate: %v", err)
	}
}

func TestReceiptDistinguishesAnEmptyListFromAMissingOne(t *testing.T) {
	got := receiptOf(rec(t, `{"type":"system","subtype":"init","tools":[],"mcp_servers":[]}`))
	if got.Tools == nil || len(got.Tools) != 0 || got.ToolServers == nil || len(got.ToolServers) != 0 {
		t.Errorf("reported empty lists must stay present and empty: %+v", got)
	}
	if got.Extensions != nil || got.SandboxEnabled != nil || got.Model != "" {
		t.Errorf("members that were not reported must be absent: %+v", got)
	}
	none := receiptOf(rec(t, `{"type":"system","subtype":"init"}`))
	if !none.IsZero() {
		t.Errorf("an init record without members gives a receipt that is not zero: %+v", none)
	}
}

func TestReceiptIsCutToTheDomainLimitsAndSaysSo(t *testing.T) {
	long := strings.Repeat("é", domain.MaxReceiptTextBytes) // 2 bytes each, cut at a character boundary
	tools := make([]string, domain.MaxReceiptListLen+5)
	for i := range tools {
		tools[i] = fmt.Sprintf("%q", fmt.Sprintf("tool-%d", i))
	}
	line := fmt.Sprintf(`{"type":"system","subtype":"init","cwd":%q,"tools":[%s,%q],"model":"ok"}`,
		long, strings.Join(tools, ","), strings.Repeat("t", domain.MaxReceiptEntryBytes+10))
	got := receiptOf(rec(t, line))
	if !got.Truncated {
		t.Error("Truncated is not set")
	}
	if len(got.WorkingDirectory) > domain.MaxReceiptTextBytes || !utf8.ValidString(got.WorkingDirectory) {
		t.Errorf("working directory: %d bytes, valid %v", len(got.WorkingDirectory), utf8.ValidString(got.WorkingDirectory))
	}
	if len(got.Tools) != domain.MaxReceiptListLen {
		t.Errorf("%d tools, want the cap of %d", len(got.Tools), domain.MaxReceiptListLen)
	}
	if got.Model != "ok" {
		t.Errorf("an uncut value changed: %q", got.Model)
	}
	if err := got.Validate(); err != nil {
		t.Errorf("a cut receipt must validate: %v", err)
	}
	if untouched := receiptOf(rec(t, `{"type":"system","subtype":"init","cwd":"/a"}`)); untouched.Truncated {
		t.Error("Truncated is set although nothing was cut")
	}
}

func TestReceiptReplacesInvalidUTF8(t *testing.T) {
	r := rec(t, "{\"type\":\"system\",\"subtype\":\"init\",\"cwd\":\"/w\xffd\",\"tools\":[\"a\xfe\"]}")
	got := receiptOf(r)
	if !utf8.ValidString(got.WorkingDirectory) || !strings.Contains(got.WorkingDirectory, "�") {
		t.Errorf("working directory = %q", got.WorkingDirectory)
	}
	// The decoder has already replaced the invalid bytes, so nothing was cut.
	if err := got.Validate(); err != nil {
		t.Errorf("does not validate: %v", err)
	}
	if s, changed := cutText("a\xffb", 10); s != "a\uFFFDb" || !changed {
		t.Errorf("cutText of invalid UTF-8 = %q, %v", s, changed)
	}
}

func TestCutTextCutsAtACharacterBoundary(t *testing.T) {
	for _, c := range []struct {
		in    string
		limit int
		want  string
		cut   bool
	}{
		{"abc", 3, "abc", false},
		{"abcd", 3, "abc", true},
		{"aéb", 2, "a", true}, // é is 2 bytes: a cut in the middle goes back
		{"aéb", 3, "aé", true},
		{"日本語", 4, "日", true},
		{"", 0, "", false},
	} {
		got, cut := cutText(c.in, c.limit)
		if got != c.want || cut != c.cut {
			t.Errorf("cutText(%q, %d) = %q, %v; want %q, %v", c.in, c.limit, got, cut, c.want, c.cut)
		}
	}
}

func TestTokenIsShortAndPrintable(t *testing.T) {
	if got := token("a\nb\x00c\x7fd"); got != "a?b?c?d" {
		t.Errorf("token = %q", got)
	}
	if got := token(strings.Repeat("é", 200)); len(got) > 128 || !utf8.ValidString(got) {
		t.Errorf("token has %d bytes", len(got))
	}
}

// ---------------------------------------------------------------------------
// The outcome
// ---------------------------------------------------------------------------

func TestOutcomeFollowsTheResultRecordAndNeverTheExitCodeAlone(t *testing.T) {
	cases := []struct {
		name   string
		line   string
		want   domain.ExecutionOutcome
		detail string // a word the Detail must hold; empty means the Detail must be empty
		exit   int
	}{
		{"success", `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed"}`, domain.OutcomeCompleted, "", 0},
		{"success but the exit code is 1", `{"type":"result","subtype":"success","is_error":false}`, domain.OutcomeCompleted, "", 1},
		{"success with an error", `{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error"}`, domain.OutcomeFailed, "api_error", 1},
		{"success with an error and exit code 0", `{"type":"result","subtype":"success","is_error":true,"terminal_reason":"api_error"}`, domain.OutcomeFailed, "api_error", 0},
		{"max turns", `{"type":"result","subtype":"error_max_turns","is_error":true,"terminal_reason":"max_turns"}`, domain.OutcomeLimitReached, "max_turns", 1},
		{"max budget", `{"type":"result","subtype":"error_max_budget_usd","is_error":true,"terminal_reason":"budget_exhausted"}`, domain.OutcomeLimitReached, "budget_exhausted", 1},
		{"structured output retries", `{"type":"result","subtype":"error_max_structured_output_retries","is_error":true}`, domain.OutcomeOutputInvalid, "structured output", 1},
		{"during execution", `{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"aborted_tools"}`, domain.OutcomeFailed, "error_during_execution", 0},
		{"another subtype", `{"type":"result","subtype":"something_new","is_error":false}`, domain.OutcomeFailed, "something_new", 0},
		{"no subtype", `{"type":"result"}`, domain.OutcomeFailed, "result", 0},
		{"is_error absent counts as false", `{"type":"result","subtype":"success"}`, domain.OutcomeCompleted, "", 0},
	}
	for _, c := range cases {
		h := resultOf(rec(t, c.line))
		got, detail := outcomeOf(&h, outcomeEnd{exitCode: c.exit})
		if got != c.want {
			t.Errorf("%s: outcome %s, want %s", c.name, got, c.want)
		}
		if (c.detail == "") != (detail == "") || !strings.Contains(detail, c.detail) {
			t.Errorf("%s: detail %q, want it to hold %q", c.name, detail, c.detail)
		}
	}
}

func TestNoResultRecordIsFailedWithTheExitStatusInTheDetail(t *testing.T) {
	got, detail := outcomeOf(nil, outcomeEnd{exitCode: 0})
	if got != domain.OutcomeFailed || !strings.Contains(detail, "without a result record") || !strings.Contains(detail, "exit status 0") {
		t.Errorf("outcome %s, detail %q", got, detail)
	}
	_, detail = outcomeOf(nil, outcomeEnd{exitCode: -1, signal: "SIGKILL"})
	if !strings.Contains(detail, "killed by SIGKILL") {
		t.Errorf("detail %q", detail)
	}
	_, detail = outcomeOf(nil, outcomeEnd{exitCode: 0, discarded: 2, limit: 65536})
	if !strings.Contains(detail, "65536") || !strings.Contains(detail, "2 record") {
		t.Errorf("the detail must name the limit and the count: %q", detail)
	}
}

func TestOutputIsTheStructuredOutputElseTheResultText(t *testing.T) {
	structured := resultOf(rec(t, `{"type":"result","subtype":"success","result":"text","structured_output":{"a":[1,2]}}`))
	textOnly := resultOf(rec(t, `{"type":"result","subtype":"success","result":"the answer"}`))
	noText := resultOf(rec(t, `{"type":"result","subtype":"success"}`))
	errText := resultOf(rec(t, `{"type":"result","subtype":"success","is_error":true,"result":"API Error: boom"}`))
	nullOutput := resultOf(rec(t, `{"type":"result","subtype":"success","result":"t","structured_output":null}`))

	for _, c := range []struct {
		name   string
		h      *hostResult
		schema bool
		want   string
	}{
		{"structured output wins", &structured, true, `{"a":[1,2]}`},
		{"structured output without a schema", &structured, false, `{"a":[1,2]}`},
		{"text without a schema", &textOnly, false, "the answer"},
		{"a schema and no structured output", &textOnly, true, ""},
		{"no text", &noText, false, ""},
		{"the text of an error is not the agent's answer", &errText, false, ""},
		{"a null structured output is absent", &nullOutput, true, ""},
		{"no result", nil, false, ""},
	} {
		if got := outputOf(c.h, c.schema); string(got) != c.want || (c.want == "") != (len(got) == 0) {
			t.Errorf("%s: output %q, want %q", c.name, got, c.want)
		}
	}
	got := outputOf(&structured, true)
	got[0] = 'X'
	if outputOf(&structured, true)[0] == 'X' {
		t.Error("outputOf returned the adapter's own buffer")
	}
}

// ---------------------------------------------------------------------------
// Usage, models and refused calls
// ---------------------------------------------------------------------------

func TestUsageIsSummedOverTheModelsAndKeepsAReportedZero(t *testing.T) {
	h := resultOf(rec(t, `{"type":"result","subtype":"success","total_cost_usd":0.0123,"modelUsage":{`+
		`"model-b":{"inputTokens":1000,"outputTokens":200,"cacheReadInputTokens":0,"cacheCreationInputTokens":5300,"costUSD":0.01},`+
		`"model-a":{"inputTokens":200,"outputTokens":100,"cacheReadInputTokens":0,"cacheCreationInputTokens":0,"costUSD":0.0023}}}`))
	u := h.usage
	if u.InputTokens == nil || *u.InputTokens != 1200 || u.OutputTokens == nil || *u.OutputTokens != 300 {
		t.Errorf("tokens: %+v", u)
	}
	if u.CacheReadInputTokens == nil || *u.CacheReadInputTokens != 0 {
		t.Errorf("a reported zero must stay present: %+v", u.CacheReadInputTokens)
	}
	if u.CacheCreationInputTokens == nil || *u.CacheCreationInputTokens != 5300 {
		t.Errorf("cache creation: %+v", u.CacheCreationInputTokens)
	}
	if u.CostUSD == nil || *u.CostUSD != 0.0123 {
		t.Errorf("cost = %v, want the total of the session, not a model's", u.CostUSD)
	}
	if u.Form != domain.UsageFormSessionCumulative {
		t.Errorf("form = %q", u.Form)
	}
	if err := u.Validate(); err != nil {
		t.Errorf("does not validate: %v", err)
	}
	if want := []string{"model-a", "model-b"}; !slices.Equal(h.models, want) {
		t.Errorf("models = %q, want them sorted: %q", h.models, want)
	}
}

func TestUsageThatIsNotReportedIsAbsentAndNeverZero(t *testing.T) {
	for _, line := range []string{
		`{"type":"result","subtype":"success"}`,
		`{"type":"result","subtype":"success","modelUsage":{}}`,
		`{"type":"result","subtype":"success","modelUsage":null,"total_cost_usd":null}`,
		`{"type":"result","subtype":"success","usage":{"input_tokens":5,"output_tokens":6}}`,
	} {
		h := resultOf(rec(t, line))
		if !h.usage.IsZero() || h.models != nil {
			t.Errorf("%s\nusage %+v, models %q; want nothing reported", line, h.usage, h.models)
		}
	}
}

func TestPartialUsageHasOnlyWhatTheHostReported(t *testing.T) {
	// The model's own cost is not the cost of the session, so without
	// total_cost_usd the cost is absent.
	h := resultOf(rec(t, `{"type":"result","subtype":"success","modelUsage":{"m":{"inputTokens":1200,"outputTokens":300,"costUSD":0.5}}}`))
	u := h.usage
	if u.InputTokens == nil || u.OutputTokens == nil {
		t.Fatalf("usage: %+v", u)
	}
	if u.CacheReadInputTokens != nil || u.CacheCreationInputTokens != nil || u.CostUSD != nil {
		t.Errorf("unreported members are present: %+v", u)
	}
	if u.Form != domain.UsageFormSessionCumulative || u.Validate() != nil {
		t.Errorf("form %q, validate %v", u.Form, u.Validate())
	}
}

func TestATokenMemberNeedsEveryModelToReportIt(t *testing.T) {
	h := resultOf(rec(t, `{"type":"result","subtype":"success","modelUsage":{`+
		`"a":{"inputTokens":10,"outputTokens":1},"b":{"inputTokens":20}}}`))
	if h.usage.InputTokens == nil || *h.usage.InputTokens != 30 {
		t.Errorf("input tokens: %v", h.usage.InputTokens)
	}
	if h.usage.OutputTokens != nil {
		t.Errorf("output tokens are reported by one model only, so the sum would understate them: %d", *h.usage.OutputTokens)
	}
}

func TestNegativeAndNonIntegerUsageCountsAsNotReported(t *testing.T) {
	h := resultOf(rec(t, `{"type":"result","subtype":"success","total_cost_usd":-0.5,"modelUsage":{"m":{`+
		`"inputTokens":-1,"outputTokens":300,"cacheReadInputTokens":1.5,"cacheCreationInputTokens":"many"}}}`))
	u := h.usage
	if u.InputTokens != nil || u.CacheReadInputTokens != nil || u.CacheCreationInputTokens != nil || u.CostUSD != nil {
		t.Errorf("usage = %+v, want only the output tokens", u)
	}
	if u.OutputTokens == nil || *u.OutputTokens != 300 {
		t.Errorf("output tokens: %v", u.OutputTokens)
	}
	if err := u.Validate(); err != nil {
		t.Errorf("does not validate: %v", err)
	}
	// A negative zero is negative for the domain, so it is dropped as well.
	h = resultOf(rec(t, `{"type":"result","subtype":"success","total_cost_usd":-0.0}`))
	if !h.usage.IsZero() {
		t.Errorf("a cost of -0 was kept: %+v", h.usage)
	}
	// A reported cost of 0 stays.
	h = resultOf(rec(t, `{"type":"result","subtype":"success","total_cost_usd":0}`))
	if h.usage.CostUSD == nil || *h.usage.CostUSD != 0 || h.usage.Form == "" || h.usage.Validate() != nil {
		t.Errorf("a reported cost of 0 must stay present: %+v", h.usage)
	}
}

func TestCostAloneIsUsageToo(t *testing.T) {
	h := resultOf(rec(t, `{"type":"result","subtype":"success","total_cost_usd":1.25}`))
	if h.usage.CostUSD == nil || *h.usage.CostUSD != 1.25 || h.usage.InputTokens != nil || h.usage.Validate() != nil {
		t.Errorf("usage = %+v", h.usage)
	}
}

func TestDeniedCallsAreNilEmptyOrListedWithoutTheirInput(t *testing.T) {
	absent := resultOf(rec(t, `{"type":"result","subtype":"success"}`))
	if absent.denials != nil {
		t.Errorf("not reported must be nil: %#v", absent.denials)
	}
	none := resultOf(rec(t, `{"type":"result","subtype":"success","permission_denials":[]}`))
	if none.denials == nil || len(none.denials) != 0 {
		t.Errorf("reported none must be empty and not nil: %#v", none.denials)
	}
	listed := resultOf(rec(t, `{"type":"result","subtype":"success","permission_denials":[`+
		`{"tool_name":"Bash","tool_use_id":"toolu_1","tool_input":{"command":"cat /etc/shadow"}},`+
		`{"tool_name":"Edit","tool_input":{"file_path":"/x","new_string":"SECRET"}},`+
		`{"tool_use_id":"toolu_3"},"junk"]}`))
	want := []domain.PermissionDenial{{Tool: "Bash", ToolUseID: "toolu_1"}, {Tool: "Edit"}}
	if !slices.Equal(listed.denials, want) {
		t.Errorf("denials = %+v, want %+v", listed.denials, want)
	}
	for _, d := range listed.denials {
		if err := d.Validate(); err != nil {
			t.Errorf("%+v does not validate: %v", d, err)
		}
		if strings.Contains(fmt.Sprint(d), "shadow") || strings.Contains(fmt.Sprint(d), "SECRET") {
			t.Errorf("the tool input was kept: %+v", d)
		}
	}
}

func TestSubagentsSpawnedComesFromTheSubagentStats(t *testing.T) {
	for _, c := range []struct {
		line string
		want *int
	}{
		{`{"type":"result","subtype":"success"}`, nil},
		{`{"type":"result","subtype":"success","subagent_stats":{"spawned":3}}`, ptr(3)},
		{`{"type":"result","subtype":"success","subagent_stats":{"spawned":0}}`, ptr(0)},
		{`{"type":"result","subtype":"success","subagent_stats":{"spawned":-1}}`, nil},
		{`{"type":"result","subtype":"success","subagent_stats":{}}`, nil},
	} {
		got := resultOf(rec(t, c.line)).spawned
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: spawned = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestSignalNames(t *testing.T) {
	for _, c := range []struct {
		sig  syscall.Signal
		want string
	}{
		{syscall.SIGINT, "SIGINT"}, {syscall.SIGTERM, "SIGTERM"}, {syscall.SIGKILL, "SIGKILL"},
		{syscall.SIGHUP, "SIGHUP"}, {syscall.SIGQUIT, "SIGQUIT"}, {syscall.SIGPIPE, "SIGPIPE"},
		{syscall.SIGABRT, "SIGABRT"}, {syscall.SIGUSR1, "SIG10"}, {syscall.Signal(34), "SIG34"},
	} {
		if got := signalName(c.sig); got != c.want {
			t.Errorf("signalName(%d) = %q, want %q", int(c.sig), got, c.want)
		}
	}
}

func TestTheSessionOfATurnIsTheFirstValidOneOfTheResultTheReceiptAndTheRequest(t *testing.T) {
	const (
		fromResult  = "11111111-1111-4111-8111-111111111111"
		fromReceipt = "22222222-2222-4222-8222-222222222222"
		fromRequest = "33333333-3333-4333-8333-333333333333"
	)
	e := &execution{launch: agent.Launch{SessionID: fromRequest}}
	result := func(id string) *hostResult { return &hostResult{sessionID: id} }
	receipt := func(id string) *domain.LaunchReceipt { return &domain.LaunchReceipt{SessionID: id} }
	for _, c := range []struct {
		name    string
		result  *hostResult
		receipt *domain.LaunchReceipt
		want    domain.SessionID
	}{
		{"all three", result(fromResult), receipt(fromReceipt), fromResult},
		{"no result", nil, receipt(fromReceipt), fromReceipt},
		{"no receipt", result(fromResult), nil, fromResult},
		{"neither", nil, nil, fromRequest},
		{"an invalid ID in the result", result("not a session id"), receipt(fromReceipt), fromReceipt},
		{"an invalid ID in both", result("a b"), receipt("c d"), fromRequest},
		{"an empty ID in the result", result(""), receipt(fromReceipt), fromReceipt},
	} {
		if got := e.sessionOf(c.result, c.receipt); got != c.want {
			t.Errorf("%s: session = %q, want %q", c.name, got, c.want)
		}
	}
	// A host that chooses its own ID and a request that sets none.
	if got := (&execution{}).sessionOf(result("not valid"), nil); got != "" {
		t.Errorf("session = %q, want none", got)
	}
}
