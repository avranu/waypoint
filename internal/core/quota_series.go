package core

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"

	"git.jmann.me/claude/waypoint/internal/core/quota"
)

// Quota pool identifiers stored in quota_samples.pool (WP-2241, WP-2572).
const (
	QuotaPoolClaude            = "claude"
	QuotaPoolAntigravityGemini = "antigravity:gemini"
	QuotaPoolAntigravity3P     = "antigravity:3p"
	QuotaPoolCursor            = "cursor"

	// Quota window span identifiers stored in quota_samples.span.
	QuotaSpanFiveHour = "five_hour"
	QuotaSpanSevenDay = "seven_day"
	QuotaSpanMonthly  = "monthly"

	// quotaMonth is the nominal length of a monthly/billing-period quota window.
	quotaMonth = 30 * 24 * time.Hour
)

// quotaPoolMeta describes the known quota pools in display order.
var quotaPoolOrder = []struct {
	pool, label string
}{
	{QuotaPoolClaude, "Claude Code"},
	{QuotaPoolAntigravityGemini, "Antigravity · Gemini"},
	{QuotaPoolAntigravity3P, "Antigravity · Claude & GPT"},
	{QuotaPoolCursor, "Cursor · Auto / Grok"},
}

// normalizeQuotaPool canonicalizes a quota pool name (empty defaults to
// QuotaPoolClaude). Invalid characters are stripped; unknown empty results
// fall back to QuotaPoolClaude.
func normalizeQuotaPool(pool string) string {
	p := strings.ToLower(strings.TrimSpace(pool))
	if p == "" {
		return QuotaPoolClaude
	}
	var b strings.Builder
	for _, r := range p {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == ':' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if unicode.IsSpace(r) {
			continue
		}
	}
	out := clip(b.String(), 40)
	if out == "" {
		return QuotaPoolClaude
	}
	return out
}

// knownQuotaPool says whether pool is one of the pools quota is kept for; a
// reporter can't make up others, each of which every meter read would query.
func knownQuotaPool(pool string) bool {
	for _, m := range quotaPoolOrder {
		if m.pool == pool {
			return true
		}
	}
	return false
}

// quotaPoolLabel returns a human-readable label for a quota pool.
func quotaPoolLabel(pool string) string {
	p := normalizeQuotaPool(pool)
	for _, m := range quotaPoolOrder {
		if m.pool == p {
			return m.label
		}
	}
	return p
}

// quotaLinesByAccount reads the person's readings of a pool and span taken in
// [since, before) and builds independent quota.Line series per OAuth account
// when multiple named accounts report to the same pool (WP-2683). When at most
// one named account is present, legacy un-keyed (account == "") readings and
// keyed readings merge seamlessly into one series.
func quotaLinesByAccount(ctx context.Context, q queryer, uid int64, pool, span string, since, before int64) (map[string][]*quota.Line, int64, error) {
	pool = normalizeQuotaPool(pool)
	rows, err := q.QueryContext(ctx, `SELECT at, percent, resets_at, session, account FROM quota_samples WHERE user_id = ? AND pool = ? AND span = ? AND at >= ? AND at < ? ORDER BY at, id`,
		uid, pool, span, since, before)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	type keyedReading struct {
		r       quota.Reading
		account string
	}
	var all []keyedReading
	named := map[string]bool{}
	var maxAt int64
	for rows.Next() {
		var kr keyedReading
		if err := rows.Scan(&kr.r.At, &kr.r.Pct, &kr.r.Reset, &kr.r.Session, &kr.account); err != nil {
			return nil, 0, err
		}
		if kr.r.At > maxAt {
			maxAt = kr.r.At
		}
		if kr.account != "" {
			named[kr.account] = true
		}
		all = append(all, kr)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(all) == 0 {
		return nil, 0, nil
	}
	length := quotaLength(span)
	if len(named) == 0 {
		rs := make([]quota.Reading, len(all))
		for i, kr := range all {
			rs[i] = kr.r
		}
		lines := quota.LinesFrom(rs, length)
		if len(lines) == 0 {
			return nil, maxAt, nil
		}
		return map[string][]*quota.Line{"": lines}, maxAt, nil
	}

	// At least one named account: keep distinct accounts (and any unkeyed
	// readings whose reset does not match a named account) separate so a second
	// account with a later resets_at never drops or shadows an active account.
	acctResets := make(map[string][]int64, len(named))
	for _, kr := range all {
		if kr.account != "" {
			acctResets[kr.account] = append(acctResets[kr.account], kr.r.Reset)
		}
	}
	hour := time.Hour.Milliseconds()
	grouped := make(map[string][]quota.Reading, len(named)+1)
	for _, kr := range all {
		acct := kr.account
		if acct == "" {
			// Match a legacy un-keyed sample to a named account when its window
			// reset matches uniquely (within 1h), so rolling upgrades merge cleanly.
			var match string
			matches := 0
			for name, resets := range acctResets {
				for _, r := range resets {
					if kr.r.Reset >= r-hour && kr.r.Reset <= r+hour {
						match = name
						matches++
						break
					}
				}
			}
			if matches == 1 {
				acct = match
			}
		}
		grouped[acct] = append(grouped[acct], kr.r)
	}
	out := make(map[string][]*quota.Line, len(grouped))
	for acct, rs := range grouped {
		if lines := quota.LinesFrom(rs, length); len(lines) > 0 {
			out[acct] = lines
		}
	}
	return out, maxAt, nil
}

// pickAccountCurrentLine selects one account's current window from its lines
// (ordered by Reset ascending). Active windows (Reset > nowMS) take precedence
// over ended windows; within the preferred set, the most recently observed
// window (largest SeenAt, tie-break largest Reset) wins so a fresher earlier-
// resetting window is never shadowed by a stale later-resetting one.
func pickAccountCurrentLine(lines []*quota.Line, nowMS int64) (int, *quota.Line) {
	if len(lines) == 0 {
		return -1, nil
	}
	bestIdx := -1
	bestActive := false
	for i, l := range lines {
		active := l.Reset > nowMS
		if bestIdx == -1 {
			bestIdx, bestActive = i, active
			continue
		}
		if active != bestActive {
			if active {
				bestIdx, bestActive = i, true
			}
			continue
		}
		best := lines[bestIdx]
		if l.SeenAt > best.SeenAt || (l.SeenAt == best.SeenAt && l.Reset > best.Reset) {
			bestIdx = i
		}
	}
	return bestIdx, lines[bestIdx]
}

// selectCurrentQuotaLine chooses the active line across all accounts in a pool.
// Active windows beat ended ones; among active windows, fresh (< quota.Fresh)
// or already-exhausted (>= quota.ExhaustedPct, since an active window cannot
// un-exhaust before reset) windows beat stale non-exhausted ones; within that
// set, higher utilization wins (tie-break latest SeenAt, latest Reset, account
// name) so a second low-usage account with a later resets_at never shadows a
// 100%-exhausted active account (WP-2683).
func selectCurrentQuotaLine(byAcct map[string][]*quota.Line, nowMS int64) (string, *quota.Line) {
	type cand struct {
		acct     string
		line     *quota.Line
		active   bool
		eligible bool
	}
	var cands []cand
	hasActive := false
	hasEligible := false
	freshMS := quota.Fresh.Milliseconds()
	for acct, lines := range byAcct {
		_, l := pickAccountCurrentLine(lines, nowMS)
		if l == nil {
			continue
		}
		active := l.Reset > nowMS
		eligible := active && (nowMS-l.SeenAt < freshMS || l.Last().Pct >= quota.ExhaustedPct)
		if active {
			hasActive = true
		}
		if eligible {
			hasEligible = true
		}
		cands = append(cands, cand{acct: acct, line: l, active: active, eligible: eligible})
	}
	if len(cands) == 0 {
		return "", nil
	}
	best := cand{}
	hasBest := false
	for _, c := range cands {
		if hasActive && !c.active {
			continue
		}
		if hasEligible && !c.eligible {
			continue
		}
		if !hasBest {
			best, hasBest = c, true
			continue
		}
		if hasActive {
			cp, bp := c.line.Last().Pct, best.line.Last().Pct
			if cp > bp ||
				(cp == bp && c.line.SeenAt > best.line.SeenAt) ||
				(cp == bp && c.line.SeenAt == best.line.SeenAt && c.line.Reset > best.line.Reset) ||
				(cp == bp && c.line.SeenAt == best.line.SeenAt && c.line.Reset == best.line.Reset && c.acct < best.acct) {
				best = c
			}
		} else {
			if c.line.SeenAt > best.line.SeenAt ||
				(c.line.SeenAt == best.line.SeenAt && c.line.Reset > best.line.Reset) ||
				(c.line.SeenAt == best.line.SeenAt && c.line.Reset == best.line.Reset && c.acct < best.acct) {
				best = c
			}
		}
	}
	return best.acct, best.line
}

// quotaLinesForAccount reads one OAuth account's lines of a pool and span in
// [since, before). Used by checkQuotaJump so a rise on one account is measured
// strictly against that account's own series. When an unkeyed (account == "")
// reading was folded into a named account by matching resetsAt, falls back to
// the bucket containing resetsAt (within 1h).
func quotaLinesForAccount(ctx context.Context, q queryer, uid int64, pool, account, span string, resetsAt, since, before int64) ([]*quota.Line, error) {
	byAcct, _, err := quotaLinesByAccount(ctx, q, uid, pool, span, since, before)
	if err != nil || len(byAcct) == 0 {
		return nil, err
	}
	if account != "" {
		if lines, ok := byAcct[account]; ok {
			return lines, nil
		}
	} else {
		// Check for a uniquely reset-matching named account BEFORE byAcct[""]:
		// quotaLinesByAccount folds matching unkeyed readings into that named
		// account even when byAcct[""] still exists from unmatched prior-week
		// or other-account unkeyed rows.
		if resetsAt > 0 {
			hour := time.Hour.Milliseconds()
			var matched []*quota.Line
			matches := 0
			for acct, lines := range byAcct {
				if acct == "" {
					continue
				}
				for _, l := range lines {
					if l.Reset >= resetsAt-hour && l.Reset <= resetsAt+hour {
						matched = lines
						matches++
						break
					}
				}
			}
			if matches == 1 {
				return matched, nil
			}
		}
		if lines, ok := byAcct[""]; ok {
			return lines, nil
		}
	}
	if len(byAcct) == 1 {
		for _, lines := range byAcct {
			return lines, nil
		}
	}
	return nil, nil
}

// quotaLinesForPool reads the person's readings of a pool and span taken in
// [since, before). When multiple OAuth accounts report to the same pool, each
// account's line series is built independently and returned in ascending Reset
// order so historical callers (such as Quota Guard) see every account's rises.
func quotaLinesForPool(ctx context.Context, q queryer, uid int64, pool, span string, since, before int64) ([]*quota.Line, error) {
	byAcct, _, err := quotaLinesByAccount(ctx, q, uid, pool, span, since, before)
	if err != nil || len(byAcct) == 0 {
		return nil, err
	}
	if len(byAcct) == 1 {
		for _, lines := range byAcct {
			return lines, nil
		}
	}
	var all []*quota.Line
	for _, lines := range byAcct {
		all = append(all, lines...)
	}
	slices.SortFunc(all, func(a, b *quota.Line) int {
		if a.Reset != b.Reset {
			if a.Reset < b.Reset {
				return -1
			}
			return 1
		}
		if a.SeenAt < b.SeenAt {
			return -1
		}
		if a.SeenAt > b.SeenAt {
			return 1
		}
		return 0
	})
	return all, nil
}

// quotaLines reads the person's Claude Code readings of a span taken in [since, before).
// Quota Guard, babysit limits, and fanout call this directly, staying isolated to Claude.
func quotaLines(ctx context.Context, q queryer, uid int64, span string, since, before int64) ([]*quota.Line, error) {
	return quotaLinesForPool(ctx, q, uid, QuotaPoolClaude, span, since, before)
}

func quotaLength(span string) time.Duration {
	for _, sp := range quotaSpans {
		if sp.span == span {
			return sp.length
		}
	}
	return quotaWeek
}

// currentQuotaForPool is the person's latest window of a pool and span as of
// now (nil: no reading in a window's length), whether or not it has ended.
func (s *Service) currentQuotaForPool(ctx context.Context, uid int64, pool, span string, now time.Time) (*quota.Line, error) {
	return currentQuotaForPoolQ(ctx, s.db.R, uid, pool, span, now)
}

func currentQuotaForPoolQ(ctx context.Context, q queryer, uid int64, pool, span string, now time.Time) (*quota.Line, error) {
	byAcct, _, err := quotaLinesByAccount(ctx, q, uid, pool, span, now.Add(-quotaLength(span)).UnixMilli(), math.MaxInt64)
	if err != nil || len(byAcct) == 0 {
		return nil, err
	}
	_, line := selectCurrentQuotaLine(byAcct, now.UnixMilli())
	return line, nil
}

// currentQuota is the person's latest Claude Code window of a span as of now.
func (s *Service) currentQuota(ctx context.Context, uid int64, span string, now time.Time) (*quota.Line, error) {
	return s.currentQuotaForPool(ctx, uid, QuotaPoolClaude, span, now)
}

// quotaPoolsForUser lists the distinct quota pools that have samples for uid
// in the database, ordered with known pools first.
func (s *Service) quotaPoolsForUser(ctx context.Context, uid int64) ([]string, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT pool FROM quota_samples WHERE user_id = ?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var extra []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		p = normalizeQuotaPool(p)
		if seen[p] {
			continue
		}
		seen[p] = true
		known := false
		for _, m := range quotaPoolOrder {
			if m.pool == p {
				known = true
				break
			}
		}
		if !known {
			extra = append(extra, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(extra)
	out := make([]string, 0, len(seen))
	for _, m := range quotaPoolOrder {
		if seen[m.pool] {
			out = append(out, m.pool)
		}
	}
	return append(out, extra...), nil
}
