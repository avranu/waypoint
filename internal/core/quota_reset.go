package core

import (
	"context"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/quota"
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
