package projection

import (
	"reflect"
	"strconv"
	"testing"

	"github.com/shutx-net/bellona/internal/domain"
)

func i64(v int64) *int64     { return &v }
func f64(v float64) *float64 { return &v }

// attemptWith builds an Attempt in the given state with the given usage, in
// session (empty for none). The projection reads nothing else for the
// aggregation.
func attemptWith(n int, state domain.AttemptState, session domain.SessionID, usage domain.Usage) Attempt {
	return Attempt{ID: attemptID(n), Role: domain.RolePlanner, SessionID: session, State: state, Usage: usage}
}

// cumulative and perTurn build the usage reports of the two forms with a cost
// and tokens.
func cumulative(cost float64, input int64) domain.Usage {
	return domain.Usage{InputTokens: i64(input), OutputTokens: i64(input / 10), CostUSD: f64(cost), Form: domain.UsageFormSessionCumulative}
}

func perTurn(cost float64, input int64) domain.Usage {
	return domain.Usage{InputTokens: i64(input), OutputTokens: i64(input / 10), CostUSD: f64(cost), Form: domain.UsageFormTurn}
}

func TestUsageAggregationPerSession(t *testing.T) {
	const a, b domain.SessionID = "session-a", "session-b"
	fin, run, sched := domain.AttemptStateFinished, domain.AttemptStateRunning, domain.AttemptStateScheduled
	tests := []struct {
		name     string
		attempts []Attempt
		want     []SessionUsage
	}{
		{
			name: "a cumulative session takes the latest report, not the sum",
			attempts: []Attempt{
				attemptWith(1, fin, a, cumulative(1.0, 1000)),
				attemptWith(2, fin, a, cumulative(1.5, 1800)),
			},
			want: []SessionUsage{{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(1), attemptID(2)},
				Totals: UsageTotals{InputTokens: i64(1800), OutputTokens: i64(180), CostUSD: f64(1.5)}}},
		},
		{
			name: "a per-turn session sums its Attempts",
			attempts: []Attempt{
				attemptWith(1, fin, a, perTurn(1.0, 1000)),
				attemptWith(2, fin, a, perTurn(1.5, 1800)),
			},
			want: []SessionUsage{{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(1), attemptID(2)},
				Totals: UsageTotals{InputTokens: i64(2800), OutputTokens: i64(280), CostUSD: f64(2.5)}}},
		},
		{
			name: "a reported zero stays present, an unreported member stays absent",
			attempts: []Attempt{attemptWith(1, fin, a, domain.Usage{
				InputTokens: i64(10), CacheReadInputTokens: i64(0), Form: domain.UsageFormTurn,
			})},
			want: []SessionUsage{{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(1)},
				Totals: UsageTotals{InputTokens: i64(10), CacheReadInputTokens: i64(0)}}},
		},
		{
			name: "a cost missing in one Turn of a per-turn session makes the session cost absent",
			attempts: []Attempt{
				attemptWith(1, fin, a, perTurn(1.0, 1000)),
				attemptWith(2, fin, a, domain.Usage{InputTokens: i64(500), OutputTokens: i64(50), Form: domain.UsageFormTurn}),
			},
			want: []SessionUsage{{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(1), attemptID(2)},
				Totals: UsageTotals{InputTokens: i64(1500), OutputTokens: i64(150)}}},
		},
		{
			name: "a cumulative member that the latest report lacks is absent, whatever the earlier reports had",
			attempts: []Attempt{
				attemptWith(1, fin, a, cumulative(1.0, 1000)),
				attemptWith(2, fin, a, domain.Usage{InputTokens: i64(1800), Form: domain.UsageFormSessionCumulative}),
			},
			want: []SessionUsage{{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(1), attemptID(2)},
				Totals: UsageTotals{InputTokens: i64(1800)}}},
		},
		{
			name: "a latest Attempt without usage makes every member of a cumulative session absent",
			attempts: []Attempt{
				attemptWith(1, fin, a, cumulative(1.0, 1000)),
				attemptWith(2, domain.AttemptStateFailed, a, domain.Usage{}),
			},
			want: []SessionUsage{{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(1), attemptID(2)}}},
		},
		{
			name: "an Unknown Attempt makes the members of a per-turn session absent",
			attempts: []Attempt{
				attemptWith(1, fin, a, perTurn(1.0, 1000)),
				attemptWith(2, domain.AttemptStateUnknown, a, perTurn(9.0, 9000)), // whatever it carried, it reports nothing
			},
			want: []SessionUsage{{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(1), attemptID(2)}}},
		},
		{
			name: "an Unknown Attempt before a cumulative report does not matter",
			attempts: []Attempt{
				attemptWith(1, domain.AttemptStateUnknown, a, domain.Usage{}),
				attemptWith(2, fin, a, cumulative(1.5, 1800)),
			},
			want: []SessionUsage{{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(1), attemptID(2)},
				Totals: UsageTotals{InputTokens: i64(1800), OutputTokens: i64(180), CostUSD: f64(1.5)}}},
		},
		{
			name: "Scheduled, Running, WaitingForUser and Abandoned Attempts are ignored",
			attempts: []Attempt{
				attemptWith(1, fin, a, cumulative(1.0, 1000)),
				attemptWith(2, run, a, cumulative(7.0, 7000)),
				attemptWith(3, sched, a, domain.Usage{}),
				attemptWith(4, domain.AttemptStateWaitingForUser, a, cumulative(8.0, 8000)),
				attemptWith(5, domain.AttemptStateAbandoned, a, domain.Usage{}),
			},
			want: []SessionUsage{{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(1)},
				Totals: UsageTotals{InputTokens: i64(1000), OutputTokens: i64(100), CostUSD: f64(1.0)}}},
		},
		{
			name: "a session that has only Attempts that are not ended is not listed",
			attempts: []Attempt{
				attemptWith(1, run, a, cumulative(1.0, 1000)),
				attemptWith(2, sched, b, domain.Usage{}),
			},
			want: nil,
		},
		{
			name: "sessions are listed in the order of their first Attempt, and interleaved Attempts group",
			attempts: []Attempt{
				attemptWith(1, fin, b, perTurn(1.0, 100)),
				attemptWith(2, fin, a, cumulative(2.0, 200)),
				attemptWith(3, fin, b, perTurn(3.0, 300)),
			},
			want: []SessionUsage{
				{SessionID: b, AttemptIDs: []domain.AttemptID{attemptID(1), attemptID(3)}, Totals: UsageTotals{InputTokens: i64(400), OutputTokens: i64(40), CostUSD: f64(4.0)}},
				{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(2)}, Totals: UsageTotals{InputTokens: i64(200), OutputTokens: i64(20), CostUSD: f64(2.0)}},
			},
		},
		{
			name: "Attempts without a session ID are separate groups",
			attempts: []Attempt{
				attemptWith(1, fin, "", cumulative(1.0, 100)),
				attemptWith(2, fin, "", cumulative(2.0, 200)),
			},
			want: []SessionUsage{
				{AttemptIDs: []domain.AttemptID{attemptID(1)}, Totals: UsageTotals{InputTokens: i64(100), OutputTokens: i64(10), CostUSD: f64(1.0)}},
				{AttemptIDs: []domain.AttemptID{attemptID(2)}, Totals: UsageTotals{InputTokens: i64(200), OutputTokens: i64(20), CostUSD: f64(2.0)}},
			},
		},
		{
			name: "a session in which the latest form is turn sums, even if an earlier report was cumulative",
			attempts: []Attempt{
				attemptWith(1, fin, a, cumulative(1.0, 1000)),
				attemptWith(2, fin, a, perTurn(0.5, 500)),
			},
			want: []SessionUsage{{SessionID: a, AttemptIDs: []domain.AttemptID{attemptID(1), attemptID(2)},
				Totals: UsageTotals{InputTokens: i64(1500), OutputTokens: i64(150), CostUSD: f64(1.5)}}},
		},
		{name: "no Attempts", attempts: nil, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := State{Attempts: tt.attempts}
			got := s.SessionUsage()
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("SessionUsage() =\n%s\nwant\n%s", showSessions(got), showSessions(tt.want))
			}
		})
	}
}

func showSessions(ss []SessionUsage) string {
	out := ""
	for _, s := range ss {
		out += "  " + string(s.SessionID) + " " + showIDs(s.AttemptIDs) + " " + showTotals(s.Totals) + "\n"
	}
	return out
}

func showIDs(ids []domain.AttemptID) string {
	out := "["
	for i, id := range ids {
		if i > 0 {
			out += " "
		}
		out += string(id)
	}
	return out + "]"
}

func showTotals(u UsageTotals) string {
	f := func(p *int64) string {
		if p == nil {
			return "-"
		}
		return strconv.FormatInt(*p, 10)
	}
	cost := "-"
	if u.CostUSD != nil {
		cost = strconv.FormatFloat(*u.CostUSD, 'f', -1, 64)
	}
	return "in=" + f(u.InputTokens) + " out=" + f(u.OutputTokens) + " creation=" + f(u.CacheCreationInputTokens) +
		" read=" + f(u.CacheReadInputTokens) + " cost=" + cost
}

func TestUsageRunTotals(t *testing.T) {
	const a, b domain.SessionID = "session-a", "session-b"
	fin := domain.AttemptStateFinished
	noCost := domain.Usage{InputTokens: i64(50), OutputTokens: i64(5), Form: domain.UsageFormSessionCumulative}
	tests := []struct {
		name     string
		attempts []Attempt
		want     UsageTotals
	}{
		{
			name: "two sessions sum",
			attempts: []Attempt{
				attemptWith(1, fin, a, cumulative(1.0, 100)),
				attemptWith(2, fin, a, cumulative(1.5, 150)), // the session is 1.5, not 2.5
				attemptWith(3, fin, b, perTurn(2.0, 200)),
			},
			want: UsageTotals{InputTokens: i64(350), OutputTokens: i64(35), CostUSD: f64(3.5)},
		},
		{
			name: "one session without a cost makes the cost of the Run absent, never 0",
			attempts: []Attempt{
				attemptWith(1, fin, a, cumulative(1.0, 100)),
				attemptWith(2, fin, b, noCost),
			},
			want: UsageTotals{InputTokens: i64(150), OutputTokens: i64(15)},
		},
		{
			name: "one session with nothing reported makes every member absent",
			attempts: []Attempt{
				attemptWith(1, fin, a, cumulative(1.0, 100)),
				attemptWith(2, domain.AttemptStateUnknown, b, domain.Usage{}),
			},
			want: UsageTotals{},
		},
		{
			name: "a reported zero is summed as a zero",
			attempts: []Attempt{
				attemptWith(1, fin, a, domain.Usage{CacheReadInputTokens: i64(0), Form: domain.UsageFormTurn}),
				attemptWith(2, fin, b, domain.Usage{CacheReadInputTokens: i64(0), Form: domain.UsageFormTurn}),
			},
			want: UsageTotals{CacheReadInputTokens: i64(0)},
		},
		{
			name: "sessions that are not ended do not count",
			attempts: []Attempt{
				attemptWith(1, fin, a, cumulative(1.0, 100)),
				attemptWith(2, domain.AttemptStateRunning, b, domain.Usage{}),
			},
			want: UsageTotals{InputTokens: i64(100), OutputTokens: i64(10), CostUSD: f64(1.0)},
		},
		{name: "no session at all gives no member, not zeros", attempts: nil, want: UsageTotals{}},
		{
			name:     "only Attempts that are not ended give no member either",
			attempts: []Attempt{attemptWith(1, domain.AttemptStateRunning, a, cumulative(1.0, 100))},
			want:     UsageTotals{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := State{Attempts: tt.attempts}.RunUsage()
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("RunUsage() = %s, want %s", showTotals(got), showTotals(tt.want))
			}
		})
	}
}

// TestUsageThroughEvents aggregates the usage that completion events carried: the
// reducer stores it, and the aggregation reads it back.
func TestUsageThroughEvents(t *testing.T) {
	r := reachRun(t, domain.RunStatePlanning)
	// The three Attempts of one role share a session, one after the other (R-RUN-12).
	shared := func(p *domain.AttemptScheduled) { p.SessionID = session1 }
	first := r.scheduleWith(domain.RoleCoordinator, 0, "", shared)
	r.do(domain.AttemptStarted{AttemptID: first})
	r.do(domain.AttemptFinished{AttemptID: first, Output: ref(t, domain.AttemptOutputPath(first, 1)),
		Turn: ref(t, domain.TurnRecordPath(first, 1)), Usage: cumulative(1.0, 1000)})
	second := r.scheduleWith(domain.RoleCoordinator, 0, "", shared) // the same session: session1
	r.do(domain.AttemptStarted{AttemptID: second})
	r.do(domain.AttemptFailed{AttemptID: second, Outcome: domain.OutcomeFailed,
		Turn: ref(t, domain.TurnRecordPath(second, 1)), Usage: cumulative(1.5, 1800)})
	third := r.scheduleWith(domain.RoleCoordinator, 0, "", shared)
	r.do(domain.AttemptStarted{AttemptID: third}) // Running: ignored

	if got := attemptOf(t, r.state, first); got.Turn != ref(t, domain.TurnRecordPath(first, 1)) || got.Usage.CostUSD == nil || *got.Usage.CostUSD != 1.0 {
		t.Errorf("the first Attempt is %+v", got)
	}
	sessions := r.state.SessionUsage()
	if len(sessions) != 1 || sessions[0].SessionID != session1 || !reflect.DeepEqual(sessions[0].AttemptIDs, []domain.AttemptID{first, second}) {
		t.Fatalf("sessions: %s", showSessions(sessions))
	}
	if want := (UsageTotals{InputTokens: i64(1800), OutputTokens: i64(180), CostUSD: f64(1.5)}); !reflect.DeepEqual(sessions[0].Totals, want) {
		t.Errorf("session totals %s, want %s", showTotals(sessions[0].Totals), showTotals(want))
	}
	if got, want := r.state.RunUsage(), sessions[0].Totals; !reflect.DeepEqual(got, want) {
		t.Errorf("RunUsage() = %s, want %s", showTotals(got), showTotals(want))
	}
}
