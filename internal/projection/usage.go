package projection

import "github.com/shutx-net/bellona/internal/domain"

// UsageTotals is the usage of a session or of a Run, aggregated from the usage
// that the hosts reported (SPEC §14.2, R-BUD-03). It is a query result and is not
// persisted, so it has no form. A member is a pointer: it is present only when
// every Attempt that contributes to it reported it, and an unknown value is never
// reported as 0.
type UsageTotals struct {
	InputTokens              *int64   `json:"inputTokens,omitzero"`
	OutputTokens             *int64   `json:"outputTokens,omitzero"`
	CacheCreationInputTokens *int64   `json:"cacheCreationInputTokens,omitzero"`
	CacheReadInputTokens     *int64   `json:"cacheReadInputTokens,omitzero"`
	CostUSD                  *float64 `json:"costUsd,omitzero"`
}

// SessionUsage is the usage of one session: the Attempts that contribute to it
// and their aggregate.
type SessionUsage struct {
	// SessionID is the session. It is empty for an Attempt that has none, which
	// is a session of its own.
	SessionID domain.SessionID
	// AttemptIDs lists the contributing Attempts in commit order: only those
	// that ended.
	AttemptIDs []domain.AttemptID
	Totals     UsageTotals
}

// contributes reports whether an Attempt in the state has ended, so that its
// usage, or the lack of it, counts. Scheduled and Running Attempts have not
// reported yet. A WaitingForUser Attempt has not ended and an Abandoned one never
// ran.
func contributes(state domain.AttemptState) bool {
	switch state {
	case domain.AttemptStateFinished, domain.AttemptStateFailed, domain.AttemptStateTimedOut,
		domain.AttemptStateCancelled, domain.AttemptStateUnknown:
		return true
	}
	return false
}

// reported returns the usage that an Attempt contributes: what its completion
// event carried. An Attempt in Unknown reports nothing, whatever it may have
// carried before.
func (a Attempt) reported() domain.Usage {
	if a.State == domain.AttemptStateUnknown {
		return domain.Usage{}
	}
	return a.Usage
}

// SessionUsage aggregates the usage of the ended Attempts by session, in the
// order in which each session first appears. A session is listed only when it has
// at least one ended Attempt: Scheduled, Running, WaitingForUser and Abandoned
// Attempts are ignored, and so are the sessions that only they belong to. An
// Attempt without a session ID is a session of its own.
//
// How a session aggregates depends on the form of the usage that its latest ended
// Attempt reported. Attempts never run at the same time in one session (invariant
// 14), so commit order is completion order.
//
//   - session_cumulative: the host reports a running total for the session, so
//     the session takes each member of its latest Attempt, never the sum of the
//     Attempts. A member is present only if that Attempt reported it.
//   - turn: each report covers one Turn, so the session takes the sum over its
//     ended Attempts. A member is present only if every one of them reported it.
//   - nothing reported, or the Attempt is in Unknown: every member is absent.
//
// An Attempt in Unknown counts as one that reported nothing, and a member that
// nobody reported is absent, never 0.
func (s State) SessionUsage() []SessionUsage {
	var out []SessionUsage
	bySession := make(map[domain.SessionID]int)
	var attempts [][]Attempt // the contributing Attempts of each group
	for _, a := range s.Attempts {
		if !contributes(a.State) {
			continue
		}
		at := -1
		if a.SessionID != "" {
			if i, ok := bySession[a.SessionID]; ok {
				at = i
			}
		}
		if at < 0 {
			at = len(out)
			if a.SessionID != "" {
				bySession[a.SessionID] = at
			}
			out = append(out, SessionUsage{SessionID: a.SessionID})
			attempts = append(attempts, nil)
		}
		out[at].AttemptIDs = append(out[at].AttemptIDs, a.ID)
		attempts[at] = append(attempts[at], a)
	}
	for i := range out {
		out[i].Totals = aggregateSession(attempts[i])
	}
	return out
}

// aggregateSession aggregates the ended Attempts of one session, which are in
// commit order and are not empty.
func aggregateSession(attempts []Attempt) UsageTotals {
	latest := attempts[len(attempts)-1].reported()
	switch latest.Form {
	case domain.UsageFormSessionCumulative:
		return totalsOf(latest)
	case domain.UsageFormTurn:
		reports := make([]domain.Usage, len(attempts))
		for i, a := range attempts {
			reports[i] = a.reported()
		}
		return sumUsage(reports)
	}
	return UsageTotals{}
}

// totalsOf copies the members of one report.
func totalsOf(u domain.Usage) UsageTotals {
	return UsageTotals{
		InputTokens:              copyPointer(u.InputTokens),
		OutputTokens:             copyPointer(u.OutputTokens),
		CacheCreationInputTokens: copyPointer(u.CacheCreationInputTokens),
		CacheReadInputTokens:     copyPointer(u.CacheReadInputTokens),
		CostUSD:                  copyPointer(u.CostUSD),
	}
}

// sumUsage adds the reports member by member. A member is present only if every
// report has it, and no member is present when there are no reports: a sum over
// nothing is not a measured 0.
func sumUsage(reports []domain.Usage) UsageTotals {
	if len(reports) == 0 {
		return UsageTotals{}
	}
	tokens := func(get func(domain.Usage) *int64) *int64 {
		var sum int64
		for _, r := range reports {
			v := get(r)
			if v == nil {
				return nil
			}
			sum += *v
		}
		return &sum
	}
	cost := new(float64)
	for _, r := range reports {
		if r.CostUSD == nil {
			cost = nil
			break
		}
		*cost += *r.CostUSD
	}
	return UsageTotals{
		InputTokens:              tokens(func(u domain.Usage) *int64 { return u.InputTokens }),
		OutputTokens:             tokens(func(u domain.Usage) *int64 { return u.OutputTokens }),
		CacheCreationInputTokens: tokens(func(u domain.Usage) *int64 { return u.CacheCreationInputTokens }),
		CacheReadInputTokens:     tokens(func(u domain.Usage) *int64 { return u.CacheReadInputTokens }),
		CostUSD:                  cost,
	}
}

// RunUsage adds up the usage of the sessions of the Run: each member is the sum
// of that member over the sessions that have an ended Attempt, and it is present
// only if every one of those sessions has it. A Run without such a session has no
// member at all, and a session without a cost makes the cost of the Run absent,
// never 0.
func (s State) RunUsage() UsageTotals {
	sessions := s.SessionUsage()
	reports := make([]domain.Usage, len(sessions))
	for i, session := range sessions {
		t := session.Totals
		reports[i] = domain.Usage{
			InputTokens: t.InputTokens, OutputTokens: t.OutputTokens,
			CacheCreationInputTokens: t.CacheCreationInputTokens, CacheReadInputTokens: t.CacheReadInputTokens,
			CostUSD: t.CostUSD,
		}
	}
	return sumUsage(reports)
}

// copyPointer returns a pointer to a copy of what p points to, or nil.
func copyPointer[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
