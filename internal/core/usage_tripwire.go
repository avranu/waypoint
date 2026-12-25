package core

import (
	"context"
	"fmt"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// EvQuotaJump: the week's quota rose fast (WP-146). It reaches only its user.
const EvQuotaJump = "usage.quota_jump"

// NotifyQuota is the notification kind of a quota jump.
const NotifyQuota = "quota"

const (
	// DefaultQuotaJump is the rise, in points of the week, that trips the alert.
	DefaultQuotaJump = kernel.DefaultQuotaJump
	quotaJumpWindow  = time.Hour
	quotaJumpEvery   = time.Hour
)

// checkQuotaJump runs after a seven_day reading was stored. It adds up what
// the week rose over the last hour and, when that reaches the person's
// threshold and none was reported in the last hour, emits EvQuotaJump. A
// reset gives nothing back and a reading from before one is no rise.
func (s *Service) checkQuotaJump(ctx context.Context, t *tx, uid int64, account string, at int64, resetsAt int64) error {
	u, err := s.userByID(ctx, s.db.R, uid)
	if err != nil {
		return nil
	}
	thr := u.Prefs.QuotaJumpThreshold()
	if thr <= 0 {
		return nil
	}
	// A day back finds a rise cheaply, inside the writer; the whole window
	// then says whether it is one, or a reading from before an older reset.
	rise, lowAt := 0.0, at
	for _, back := range []time.Duration{24 * time.Hour, quotaWeek} {
		lines, err := quotaLinesForAccount(ctx, t, uid, QuotaPoolClaude, account, "seven_day", resetsAt, at-back.Milliseconds(), at+1)
		// The alert is best effort: a failed read skips it rather than
		// failing the reading being stored.
		if err != nil || len(lines) == 0 {
			return nil
		}
		_, l := pickAccountCurrentLine(lines, at)
		if l == nil || max(l.Reset-resetsAt, resetsAt-l.Reset) > time.Hour.Milliseconds() {
			return nil
		}
		rise, lowAt = 0.0, at
		// Knot 0 is the window's start, not a reading to rise from.
		for i := len(l.Knots) - 1; i > 1 && l.Knots[i-1].At >= at-quotaJumpWindow.Milliseconds(); i-- {
			if r := l.Rise(i); r > 0 {
				rise, lowAt = rise+r, l.Knots[i-1].At
			}
		}
		if rise <= 0 || rise < float64(thr) {
			return nil
		}
	}
	var last int64
	_ = t.QueryRowContext(ctx, `SELECT at FROM quota_alerts WHERE user_id = ?`, uid).Scan(&last)
	if last != 0 && at-last < quotaJumpEvery.Milliseconds() {
		return nil
	}
	if _, err := t.ExecContext(ctx, `INSERT INTO quota_alerts(user_id, at) VALUES (?,?)
		ON CONFLICT(user_id) DO UPDATE SET at = excluded.at`, uid, at); err != nil {
		return err
	}
	mins := int((at - lowAt + 30_000) / 60_000)
	if mins < 1 {
		mins = 1
	}
	text := fmt.Sprintf("+%.0f%% of your week in %d min", rise, mins)
	machine, repo, err := quotaJumpBusiest(ctx, t, uid, lowAt-lowAt%3_600_000)
	if err != nil {
		s.log.WarnContext(ctx, "quota jump: busiest machine", "user", uid, "err", err)
	}
	if machine != "" {
		busy := machine
		if repo != "" {
			busy += ", " + repo + " session"
		}
		text += ". Busiest: " + busy
	}
	text += "."
	t.emit(&Event{Kind: EvQuotaJump, UserID: uid, New: text, Data: map[string]any{"rise": rise, "minutes": mins}})
	return nil
}

// quotaJumpBusiest is the machine and repo that spent the most Claude Code
// tokens since hour, for the quota-jump alert to name: sessions an
// Antigravity (or other non-Claude) CLI ran draw on another pool even when
// their model is Claude, and a known non-Claude family never counts; an
// unlabelled model counts only when no Claude row does. Equal totals pick
// the smallest machine, then repo. Every read it needs must succeed: a read
// that failed or was cut short could name a machine that is not the
// busiest, so it returns the error and no machine.
func quotaJumpBusiest(ctx context.Context, q queryer, uid, hour int64) (machine, repo string, err error) {
	nonClaude, err := guardNonClaudeSessionsWith(ctx, q, uid, hour-7*24*time.Hour.Milliseconds())
	if err != nil {
		return "", "", err
	}
	rows, err := q.QueryContext(ctx, `SELECT machine, session, repo, model, SUM(input + output + cache_write_5m + cache_write_1h) FROM usage_hours WHERE user_id = ? AND hour >= ?
		GROUP BY machine, session, repo, model`, uid, hour)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	type mrKey struct{ machine, repo string }
	claudeToks := map[mrKey]int64{}
	otherToks := map[mrKey]int64{}
	for rows.Next() {
		var m, sess, r, model string
		var toks int64
		if err := rows.Scan(&m, &sess, &r, &model, &toks); err != nil {
			return "", "", err
		}
		if m == "" || nonClaude[[2]string{m, sess}] {
			continue
		}
		if isClaudeModel(model) {
			claudeToks[mrKey{m, r}] += toks
		} else if modelFamilyOf(model) == "" {
			otherToks[mrKey{m, r}] += toks
		}
	}
	if err := rows.Err(); err != nil {
		return "", "", err
	}
	pick := claudeToks
	if len(pick) == 0 {
		pick = otherToks
	}
	var best int64 = -1
	for k, v := range pick {
		if v > best || (v == best && (k.machine < machine || (k.machine == machine && k.repo < repo))) {
			best, machine, repo = v, k.machine, k.repo
		}
	}
	return machine, repo, nil
}

func (s *Service) notifyQuotaJump(ctx context.Context, e *Event) {
	s.notifyURL(ctx, e.UserID, e, NotifyQuota, "Weekly quota is climbing", strings.TrimSpace(e.New), "/agents?tab=sessions")
}
