package core

import (
	"context"
	"time"
)

// localPoolFiveHourTightPct marks a local metered pool's 5-hour window as tight
// once it comes within cursorBehindMarginPct (10 pts, cursor_quota.go) of
// DefaultAutopilotFiveHourMax (90%, autopilot.go), so routing avoids steering
// additional cold audits into a pool about to hit its 5-hour pause.
const localPoolFiveHourTightPct = DefaultAutopilotFiveHourMax - cursorBehindMarginPct

// localPoolPace summarizes a non-Cursor metered CLI pool's current pace
// relative to its rolling even-pace line (headroom = WeekEven - WeekPercent).
// The ±cursorBehindMarginPct (10 pts, defined in cursor_quota.go) soft band
// sits inside DefaultAutopilotWeekAhead (15 pts, autopilot.go) so routing
// treats a pool approaching its weekly ahead-of-pace pause as tight before it
// hits a hard hold.
type localPoolPace struct {
	known    bool
	ahead    bool
	behind   bool
	headroom float64
}

func (s *Service) localPoolPaceFor(ctx context.Context, ownerID int64, m AgentModel, now time.Time) localPoolPace {
	if ownerID == 0 || m.CLI == GatewayCLI {
		return localPoolPace{}
	}
	pool := auditQuotaPool(m)
	if pool == "" {
		return localPoolPace{}
	}
	p, err := s.readQuotaPoolQ(ctx, s.db.R, ownerID, pool, now)
	if err != nil || p == nil {
		return localPoolPace{}
	}
	fiveTight := p.FiveHour != nil && *p.FiveHour >= localPoolFiveHourTightPct
	if p.QuotaUnknown || p.WeekPercent == nil || p.WeekEven == nil {
		if fiveTight {
			return localPoolPace{known: true, ahead: true}
		}
		return localPoolPace{}
	}
	headroom := *p.WeekEven - *p.WeekPercent
	return localPoolPace{
		known:    true,
		ahead:    headroom < -cursorBehindMarginPct || fiveTight,
		behind:   headroom > cursorBehindMarginPct && !fiveTight,
		headroom: headroom,
	}
}
