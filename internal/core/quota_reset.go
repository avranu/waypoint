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
	// quotaResetCooldown suppresses duplicate notifications if a stale
	// pre-reset reading briefly wobbles the reset timestamp right after a reset.
	quotaResetCooldown = time.Hour
)

// insertedQuotaSpan identifies an active quota window written by RecordQuota
// that should be reconciled for mid-period resets after commit.
type insertedQuotaSpan struct {
	span     string
	resetsAt int64
}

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

// quotaResetAlertExists reports whether a notification marker already exists
// for this reset timestamp or within quotaResetCooldown on the same window.
func quotaResetAlertExists(ctx context.Context, q queryer, uid int64, pool, account, span string, resetsAt, resetAtMS, nowMS int64) (bool, error) {
	hourMS := time.Hour.Milliseconds()
	var existing int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM quota_reset_alerts
		WHERE user_id = ? AND pool = ? AND account = ? AND span = ?
		  AND (reset_at = ? OR (abs(resets_at - ?) <= ? AND notified_at > ?))
		LIMIT 1`,
		uid, pool, account, span, resetAtMS, resetsAt, hourMS, nowMS-quotaResetCooldown.Milliseconds()).Scan(&existing)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, err
}

// recordQuotaResetAlert atomically stores the Waypoint notification (dispatched
// to Inbox, Web Push, and Gotify on commit) together with its quota_reset_alerts
// deduplication marker in a dedicated write transaction. Any storeNotice or
// insert failure rolls back the whole transaction so no marker is left behind
// without a notification, and subsequent quota readings retry automatically
// (WP-2998).
func (s *Service) recordQuotaResetAlert(ctx context.Context, uid int64, pool, account, span string, resetsAt int64, reset QuotaGuardReset, nowPct float64, nowMS int64) (bool, error) {
	if span != QuotaSpanSevenDay && span != QuotaSpanMonthly {
		return false, nil
	}
	resetAtMS := reset.At.UnixMilli()
	var alerted bool
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		alerted = false
		exists, err := quotaResetAlertExists(ctx, t, uid, pool, account, span, resetsAt, resetAtMS, nowMS)
		if err != nil || exists {
			return err
		}
		title, body := formatQuotaResetNotice(pool, span, reset.WasPercent, nowPct, msTime(resetsAt), msTime(nowMS))
		stored, err := t.storeNotice(ctx, uid, NotifyQuotaReset, title, body, "/agents?tab=autopilot")
		if err != nil || !stored {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO quota_reset_alerts(user_id, pool, account, span, resets_at, reset_at, was_pct, now_pct, notified_at)
			VALUES (?,?,?,?,?,?,?,?,?)`,
			uid, pool, account, span, resetsAt, resetAtMS, reset.WasPercent, round1(nowPct), nowMS); err != nil {
			return err
		}
		alerted = true
		return nil
	})
	return alerted, err
}

// reconcileQuotaResets runs after RecordQuota commits its samples, checking
// each newly written active window from the committed quota series (WP-ADR160)
// on the reader pool. Because detection compares committed window resets
// against durable quota_reset_alerts rather than an in-transaction before/after
// diff, transient read or notification errors never permanently drop an alert
// and later samples in the same window retry automatically. It reports whether
// a fresh reset was observed and limit-waiting babysits should be nudged.
func (s *Service) reconcileQuotaResets(ctx context.Context, uid int64, pool, account string, spans []insertedQuotaSpan, at, nowMS int64) bool {
	wake := false
	freshMS := quota.Fresh.Milliseconds()
	for _, sp := range spans {
		resets, curPct, err := windowResetsForAccount(ctx, s.db.R, uid, pool, account, sp.span, sp.resetsAt, at)
		if err != nil {
			s.log.WarnContext(ctx, "quota reset check", "user", uid, "pool", pool, "span", sp.span, "err", err)
			continue
		}
		if len(resets) == 0 {
			continue
		}
		latest := resets[len(resets)-1]
		resetAtMS := latest.At.UnixMilli()
		if nowMS-resetAtMS > freshMS {
			continue
		}
		if sp.span != QuotaSpanSevenDay && sp.span != QuotaSpanMonthly {
			if curPct < 99 {
				wake = true
			}
			continue
		}
		exists, err := quotaResetAlertExists(ctx, s.db.R, uid, pool, account, sp.span, sp.resetsAt, resetAtMS, nowMS)
		if err != nil {
			s.log.WarnContext(ctx, "quota reset dedup check", "user", uid, "pool", pool, "span", sp.span, "err", err)
			continue
		}
		if exists {
			continue
		}
		// Unalerted recent reset: wake limit-waiting babysits even if storing
		// the notification fails transiently (a later reading retries the alert).
		wake = true
		if _, err := s.recordQuotaResetAlert(ctx, uid, pool, account, sp.span, sp.resetsAt, latest, curPct, nowMS); err != nil {
			s.log.WarnContext(ctx, "quota reset alert", "user", uid, "pool", pool, "span", sp.span, "err", err)
		}
	}
	return wake
}

// reconcileAuditSpentPool re-evaluates any active auditSpent cooldown for
// (uid, pool) against committed quota history, atomically clearing it only
// when a confirmed mid-window reset postdates the cooldown and no active
// window in pool remains exhausted. It is a cheap no-op when no cooldown is
// active and reports whether an active cooldown was cleared.
func (s *Service) reconcileAuditSpentPool(ctx context.Context, uid int64, pool string, now time.Time) bool {
	if _, _, ok := s.auditSpent.activeEntryPool(now, uid, pool); !ok {
		return false
	}
	return s.auditSpentPoolUntil(ctx, uid, pool, now).IsZero()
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
