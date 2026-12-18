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

// quotaLinesForPool reads the person's readings of a pool and span taken in [since, before).
func quotaLinesForPool(ctx context.Context, q queryer, uid int64, pool, span string, since, before int64) ([]*quota.Line, error) {
	pool = normalizeQuotaPool(pool)
	rows, err := q.QueryContext(ctx, `SELECT at, percent, resets_at, session FROM quota_samples WHERE user_id = ? AND pool = ? AND span = ? AND at >= ? AND at < ? ORDER BY at, id`,
		uid, pool, span, since, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var readings []quota.Reading
	for rows.Next() {
		var r quota.Reading
		if err := rows.Scan(&r.At, &r.Pct, &r.Reset, &r.Session); err != nil {
			return nil, err
		}
		readings = append(readings, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return quota.LinesFrom(readings, quotaLength(span)), nil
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
	lines, err := quotaLinesForPool(ctx, q, uid, pool, span, now.Add(-quotaLength(span)).UnixMilli(), math.MaxInt64)
	if err != nil || len(lines) == 0 {
		return nil, err
	}
	return lines[len(lines)-1], nil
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
