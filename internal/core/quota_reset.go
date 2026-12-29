package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/quota"
)

// NotifyQuotaReset is the notification kind for an unexpected mid-period quota
// reset (when a weekly or monthly quota drops while its resets_at stays the
// same; WP-2998).
const NotifyQuotaReset = "quota_reset"

const (
	// quotaResetAlertDrop matches quota.resetDrop: a sample cannot confirm a
	// mid-window reset unless it is at least this many points below the
	// window's prior peak.
	quotaResetAlertDrop = 10.0
	// quotaResetCooldown suppresses duplicate notifications if a stale
	// pre-reset reading briefly wobbles the reset timestamp right after a reset.
	quotaResetCooldown = time.Hour
)

// QuotaGuardReset is the allowance restarting mid-week: the percent it stood
// at, and when the first reading after it came.
type QuotaGuardReset struct {
	At         time.Time `json:"at"`
	WasPercent float64   `json:"was_percent"`
}

// quotaResetsOf are the resets inside a window's line, oldest first. What
// counts as one is the quota package's (WP-ADR160).
func quotaResetsOf(l *quota.Line) []QuotaGuardReset {
	var out []QuotaGuardReset
	for i := 1; i < len(l.Knots); i++ {
		if k := l.Knots[i]; k.Zeroed {
			out = append(out, QuotaGuardReset{At: msTime(k.From).UTC(), WasPercent: round1(l.Knots[i-1].Pct)})
		}
	}
	return out
}

// quotaResetsIn are the weeks' resets in [from, to), empty rather than nil: a
// stored check's null says its resets were never listed.
func quotaResetsIn(weeks []*quota.Line, from, to time.Time) []QuotaGuardReset {
	out := []QuotaGuardReset{}
	for _, w := range weeks {
		for _, r := range quotaResetsOf(w) {
			if !r.At.Before(from) && r.At.Before(to) {
				out = append(out, r)
			}
		}
	}
	return out
}

// guardResetsOnRead fills Resets of a check stored without them: the resets
// in its window, read as a check made now would, and a note that its figures
// are kept as stored.
func (s *Service) guardResetsOnRead(ctx context.Context, uid int64, c *QuotaGuardCheck) error {
	weeks, err := s.quotaWeekLines(ctx, uid, c.From.UnixMilli()-quotaWeek.Milliseconds(), max(c.To.UnixMilli(), s.nowMS()))
	if err != nil {
		return err
	}
	c.Resets = quotaResetsIn(weeks, c.From, c.To)
	if len(c.Resets) > 0 {
		c.ResetNote = "stored without its allowance resets: its points and phases are kept as stored, and may over-count the week if it was made before resets were handled; a new check handles them"
	}
	return nil
}

// quotaWindowMightReset reports whether a new sample at (at, pct) for (uid,
// pool, span, resetsAt) could possibly confirm a mid-window reset: either
// there is already a sample in the same window at least quotaResetAlertDrop
// points higher, or the sample arrives out of order (predating a stored sample
// in the same window whose chronological evaluation it can alter).
func quotaWindowMightReset(ctx context.Context, q queryer, uid int64, pool, span string, resetsAt, at int64, pct float64) (bool, error) {
	hourMS := time.Hour.Milliseconds()
	since := min(at, resetsAt) - quotaLength(span).Milliseconds() - hourMS
	var peak sql.NullFloat64
	var maxAt sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT max(percent), max(at) FROM quota_samples
		WHERE user_id = ? AND pool = ? AND span = ? AND resets_at >= ? AND resets_at <= ? AND at >= ?`,
		uid, pool, span, resetsAt-hourMS, resetsAt+hourMS, since).Scan(&peak, &maxAt)
	if err != nil {
		return false, err
	}
	if maxAt.Valid && maxAt.Int64 > at {
		return true, nil
	}
	return peak.Valid && peak.Float64-pct >= quotaResetAlertDrop, nil
}

// windowResetsForAccount returns the confirmed mid-window resets and current
// percent on the window matching resetsAt (within 1h) for (uid, pool, account, span).
func windowResetsForAccount(ctx context.Context, q queryer, uid int64, pool, account, span string, resetsAt, at int64) ([]QuotaGuardReset, float64, error) {
	hourMS := time.Hour.Milliseconds()
	since := min(at, resetsAt) - quotaLength(span).Milliseconds() - hourMS
	lines, err := quotaLinesForAccount(ctx, q, uid, pool, account, span, resetsAt, since, math.MaxInt64)
	if err != nil || len(lines) == 0 {
		return nil, 0, err
	}
	var best *quota.Line
	for _, l := range lines {
		if max(l.Reset-resetsAt, resetsAt-l.Reset) <= hourMS {
			if best == nil || l.SeenAt > best.SeenAt {
				best = l
			}
		}
	}
	if best == nil {
		return nil, 0, nil
	}
	return quotaResetsOf(best), best.Last().Pct, nil
}

// newQuotaResetSince returns the newly confirmed reset in after that was not
// already present in before, or (zero, false) if none was newly confirmed.
func newQuotaResetSince(before, after []QuotaGuardReset) (QuotaGuardReset, bool) {
	if len(after) <= len(before) {
		return QuotaGuardReset{}, false
	}
	seen := make(map[int64]bool, len(before))
	for _, r := range before {
		seen[r.At.UnixMilli()] = true
	}
	for i := len(after) - 1; i >= 0; i-- {
		if !seen[after[i].At.UnixMilli()] {
			return after[i], true
		}
	}
	return after[len(after)-1], true
}

// notifyUnexpectedQuotaReset deduplicates and stores an unexpected mid-period
// quota reset notification (delivered to Waypoint Inbox, Web Push, and Gotify
// once the transaction commits; WP-2998).
func (s *Service) notifyUnexpectedQuotaReset(ctx context.Context, t *tx, uid int64, pool, account, span string, resetsAt int64, reset QuotaGuardReset, nowPct float64, nowMS int64) error {
	if span != QuotaSpanSevenDay && span != QuotaSpanMonthly {
		return nil
	}
	resetAtMS := reset.At.UnixMilli()
	hourMS := time.Hour.Milliseconds()
	var existing int
	err := t.QueryRowContext(ctx, `SELECT 1 FROM quota_reset_alerts
		WHERE user_id = ? AND pool = ? AND account = ? AND span = ?
		  AND (reset_at = ? OR (abs(resets_at - ?) <= ? AND notified_at > ?))
		LIMIT 1`,
		uid, pool, account, span, resetAtMS, resetsAt, hourMS, nowMS-quotaResetCooldown.Milliseconds()).Scan(&existing)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO quota_reset_alerts(user_id, pool, account, span, resets_at, reset_at, was_pct, now_pct, notified_at)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		uid, pool, account, span, resetsAt, resetAtMS, reset.WasPercent, round1(nowPct), nowMS); err != nil {
		return err
	}
	title, body := formatQuotaResetNotice(pool, span, reset.WasPercent, nowPct, msTime(resetsAt), msTime(nowMS))
	_, err = t.storeNotice(ctx, uid, NotifyQuotaReset, title, body, "/agents?tab=autopilot")
	return err
}

func formatQuotaResetNotice(pool, span string, wasPct, nowPct float64, resetsAt, now time.Time) (title, body string) {
	label := quotaPoolLabel(pool)
	period := "weekly"
	if span == QuotaSpanMonthly {
		period = "monthly"
	}
	title = fmt.Sprintf("%s %s quota reset early", label, period)
	rem := formatQuotaRemaining(resetsAt.Sub(now))
	body = fmt.Sprintf("Dropped from %.0f%% to %.0f%% while the %s window still ends %s (%s left). Pacing and routing now measure from this reset.",
		wasPct, nowPct, period, resetsAt.UTC().Format("Jan 2 15:04 UTC"), rem)
	return title, body
}

// clearPoolSpentOnReset re-evaluates any active auditSpent cooldown for
// (uid, pool) against committed quota history, atomically clearing it only
// when the detected reset postdates the cooldown and no active window remains
// exhausted.
func (s *Service) clearPoolSpentOnReset(ctx context.Context, uid int64, pool string) {
	s.auditSpentPoolUntil(ctx, uid, pool, s.now())
}

func formatQuotaRemaining(d time.Duration) string {
	if d <= 0 {
		return "0 min"
	}
	if d >= 24*time.Hour {
		days := int(d / (24 * time.Hour))
		hours := int((d % (24 * time.Hour)) / time.Hour)
		if hours == 0 {
			if days == 1 {
				return "1 day"
			}
			return fmt.Sprintf("%d days", days)
		}
		return fmt.Sprintf("%dd %dh", days, hours)
	}
	return hoursWords(d.Hours())
}
