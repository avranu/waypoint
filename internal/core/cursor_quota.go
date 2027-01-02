package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/quota"
)

// PoolPaceKind classifies how a finite quota pool is tracking against its
// billing or rolling period (WP-2572, WP-ADR178).
type PoolPaceKind string

const (
	PoolPaceUnknown            PoolPaceKind = "unknown"
	PoolPaceBehind             PoolPaceKind = "behind"
	PoolPaceOnPace             PoolPaceKind = "on_pace"
	PoolPaceAhead              PoolPaceKind = "ahead"
	PoolPaceEndOfPeriodSurplus PoolPaceKind = "end_of_period_surplus"
	PoolPaceExhausted          PoolPaceKind = "exhausted"
)

// PoolPaceSource identifies how a PoolPace reading was obtained.
const (
	PoolPaceSourceLiveMeter     = "live_meter"
	PoolPaceSourceTokenEstimate = "token_estimate"
)

const (
	// cursorBurstMarginPct lets legitimate bursts (e.g. a busy morning of
	// first-pass reviews) run above linear even pace before classifying the
	// pool as ahead of pace.
	cursorBurstMarginPct = 15.0
	// cursorBehindMarginPct is how far below linear pace counts as behind pace.
	cursorBehindMarginPct = 10.0
	// cursorEndOfPeriodFraction and cursorEndOfPeriodMinWindow define the final
	// surplus window of a billing period (the last 20% or 48h, whichever is
	// larger, capped at half the period).
	cursorEndOfPeriodFraction  = 0.20
	cursorEndOfPeriodMinWindow = 48 * time.Hour
	// cursorEndOfPeriodTargetPct: when projected usage at reset is below this
	// level inside the final window, report PoolPaceEndOfPeriodSurplus so
	// callers relax throttling and use ~100% before reset.
	cursorEndOfPeriodTargetPct = 95.0
	// cursorEstimateMaxPct caps un-exhausted token estimates below ExhaustedPct
	// so a plan upgrade or quieter IDE month never falsely declares the pool
	// exhausted before Cursor actually hits a usage limit.
	cursorEstimateMaxPct = 95.0

	// cursorHistoryLookback bounds how far back code_audits is scanned when
	// self-calibrating cycle capacity (~6 billing months).
	cursorHistoryLookback = 180 * 24 * time.Hour
	// cursorResetMinGap prevents an in-flight concurrent audit finishing shortly
	// after a spent error from being misread as a billing-period reset.
	cursorResetMinGap = 30 * time.Minute
	// cursorCalibrationAlpha is the EWMA weight favoring recent exhausted
	// cycles when adapting to plan or pricing changes.
	cursorCalibrationAlpha = 0.5

	// Relative token weights for standalone Cursor capacity calibration.
	// Because the same formula is used for both numerator (current cycle) and
	// denominator (historical exhausted cycles), uniform scale cancels out.
	cursorWeightInput     = 1.0
	cursorWeightOutput    = 5.0
	cursorWeightCacheRead = 0.1
)

// PoolPace is the pool-agnostic pacing verdict for a finite quota pool.
type PoolPace struct {
	Pool               string       `json:"pool"`
	Kind               PoolPaceKind `json:"kind"`
	UsedPct            float64      `json:"used_pct"`
	TargetPct          float64      `json:"target_pct"`
	ProjectedPct       float64      `json:"projected_pct"`
	PeriodStart        time.Time    `json:"period_start,omitempty"`
	PeriodEnd          time.Time    `json:"period_end,omitempty"`
	Source             string       `json:"source,omitempty"`
	Reason             string       `json:"reason,omitempty"`
	UsedTokens         float64      `json:"used_tokens,omitempty"`
	CalibratedCapacity float64      `json:"calibrated_capacity,omitempty"`
	CalibratedCycles   int          `json:"calibrated_cycles,omitempty"`
}

// CursorQuotaPaceForActor returns the caller's standalone Cursor quota pacing
// snapshot as a read-only diagnostic view.
func (s *Service) CursorQuotaPaceForActor(ctx context.Context, actor *Actor) (PoolPace, error) {
	uid, err := usageUser(actor)
	if err != nil {
		return PoolPace{}, err
	}
	return s.CursorQuotaPace(ctx, uid, s.now()), nil
}

// CursorQuotaPace evaluates how ownerID's Cursor quota pool is tracking at now.
//
// Primary path: fresh live QuotaPoolCursor readings in quota_samples evaluated
// with internal/core/quota even-pace math.
// Fallback path: self-calibrating weighted token accounting from code_audits
// learned from historical cycles where Cursor hit a usage limit.
func (s *Service) CursorQuotaPace(ctx context.Context, ownerID int64, now time.Time) PoolPace {
	return s.cursorQuotaPaceWithResetDay(ctx, ownerID, now, 0)
}

func (s *Service) cursorQuotaPaceWithResetDay(ctx context.Context, ownerID int64, now time.Time, resetDay int) PoolPace {
	if now.IsZero() {
		now = s.now()
	}
	now = now.UTC()
	if ownerID <= 0 {
		return PoolPace{
			Pool:   QuotaPoolCursor,
			Kind:   PoolPaceUnknown,
			Reason: "no owner account for Cursor quota pacing",
		}
	}

	spentUntil, spentAt, spentActive := s.auditSpent.activeEntryCLI(now, ownerID, "cursor")

	if live, ok, anchorReset := s.cursorLivePace(ctx, ownerID, now, spentActive, spentAt, spentUntil); ok {
		return live
	} else {
		return s.cursorTokenEstimatePace(ctx, ownerID, now, resetDay, anchorReset, spentActive, spentUntil)
	}
}

func (s *Service) cursorLivePace(
	ctx context.Context,
	ownerID int64,
	now time.Time,
	spentActive bool,
	spentAt, spentUntil time.Time,
) (PoolPace, bool, time.Time) {
	nowMS := now.UnixMilli()
	var anchorReset time.Time

	for _, sp := range []struct {
		span     string
		length   time.Duration
		halfLife time.Duration
	}{
		{QuotaSpanMonthly, quotaMonth, 3 * 24 * time.Hour},
		{QuotaSpanSevenDay, quotaWeek, 24 * time.Hour},
	} {
		// Load up to two windows so quota.Rate has lookback when a new window
		// has just begun.
		since := now.Add(-2 * sp.length).UnixMilli()
		lines, err := quotaLinesForPool(ctx, s.db.R, ownerID, QuotaPoolCursor, sp.span, since, math.MaxInt64)
		if err != nil {
			s.log.WarnContext(ctx, "cursor quota pace: read live samples", "owner", ownerID, "span", sp.span, "err", err)
			continue
		}
		if len(lines) == 0 {
			continue
		}
		cur := lines[len(lines)-1]
		if sp.span == QuotaSpanMonthly && cur.Reset > 0 && anchorReset.IsZero() {
			anchorReset = msTime(cur.Reset)
		}
		if cur.Reset <= nowMS {
			continue
		}
		seenAt := msTime(cur.SeenAt)
		usedPct := cur.Last().Pct
		fresh := now.Sub(seenAt) <= quota.Fresh
		// Never discard an active exhausted window on staleness alone.
		if !fresh && usedPct < quota.ExhaustedPct {
			continue
		}

		periodStart := msTime(cur.Last().From)
		periodEnd := msTime(cur.Reset)
		targetPct := cur.Even(cur.Last().From, nowMS)

		// Runtime auditSpent exhaustion takes precedence unless a newer live
		// reading already shows room (e.g. an early billing reset).
		if spentActive && !seenAt.After(spentAt) && usedPct < quota.ExhaustedPct {
			return PoolPace{
				Pool:         QuotaPoolCursor,
				Kind:         PoolPaceExhausted,
				UsedPct:      100,
				TargetPct:    round1(targetPct),
				ProjectedPct: 100,
				PeriodStart:  periodStart,
				PeriodEnd:    periodEnd,
				Source:       PoolPaceSourceLiveMeter,
				Reason:       fmt.Sprintf("Cursor pool hit usage limit (cooling down until %s)", spentUntil.UTC().Format("15:04 UTC")),
			}, true, anchorReset
		}

		first := len(lines) - 1
		for first > 0 && lines[first-1].Reset > cur.Start-sp.length.Milliseconds() {
			first--
		}
		projectedPct := projectQuotaLine(lines[first:], cur, now, sp.halfLife)
		return classifyPoolPace(QuotaPoolCursor, PoolPaceSourceLiveMeter, usedPct, targetPct, projectedPct, periodStart, periodEnd, now), true, anchorReset
	}

	// If no active reading existed in the last 2 windows, check the newest
	// historical monthly reset timestamp as a billing-day anchor for fallback.
	if anchorReset.IsZero() {
		var resetMS int64
		err := s.db.R.QueryRowContext(ctx, `SELECT resets_at FROM quota_samples WHERE user_id = ? AND pool = ? AND span = ? ORDER BY at DESC, id DESC LIMIT 1`,
			ownerID, QuotaPoolCursor, QuotaSpanMonthly).Scan(&resetMS)
		if err == nil && resetMS > 0 {
			anchorReset = msTime(resetMS)
		} else if err != nil && err != sql.ErrNoRows {
			s.log.WarnContext(ctx, "cursor quota pace: read anchor reset", "owner", ownerID, "err", err)
		}
	}

	return PoolPace{}, false, anchorReset
}

func projectQuotaLine(lines []*quota.Line, cur *quota.Line, now time.Time, halfLife time.Duration) float64 {
	used := cur.Last().Pct
	if cur.Reset <= now.UnixMilli() || used >= quota.ExhaustedPct {
		return used
	}
	rate, span := quota.Rate(lines, cur.SeenAt, halfLife)
	if rate <= 0 || span <= 0 {
		return used
	}
	remMS := float64(cur.Reset - cur.SeenAt)
	if remMS <= 0 {
		return used
	}
	return max(used, used+rate*remMS)
}

type cursorAuditEvent struct {
	id     int64
	at     time.Time
	done   bool
	spent  bool
	tokens float64
	// answered marks a Cursor CLI job that came back done (its answer read or
	// not) at at, having been taken by a runner at started: the same thing
	// that clears a usage-limit note while the server runs (settleAuditMode).
	answered bool
	started  time.Time
	// unweighted marks a done audit whose token payload gave no usable weight,
	// so its real quota use is unknown rather than zero.
	unweighted bool
}

func (s *Service) cursorTokenEstimatePace(
	ctx context.Context,
	ownerID int64,
	now time.Time,
	resetDay int,
	anchorReset time.Time,
	spentActive bool,
	spentUntil time.Time,
) PoolPace {
	sinceMS := now.Add(-cursorHistoryLookback).UnixMilli()
	nowMS := now.UnixMilli()

	events, err := s.loadCursorAuditEvents(ctx, ownerID, sinceMS, nowMS)
	if err != nil {
		s.log.WarnContext(ctx, "cursor quota pace: read audit history", "owner", ownerID, "err", err)
		if spentActive {
			return PoolPace{
				Pool:         QuotaPoolCursor,
				Kind:         PoolPaceExhausted,
				UsedPct:      100,
				ProjectedPct: 100,
				Source:       PoolPaceSourceTokenEstimate,
				Reason:       fmt.Sprintf("Cursor pool hit usage limit (cooling down until %s)", spentUntil.UTC().Format("15:04 UTC")),
			}
		}
		return PoolPace{
			Pool:   QuotaPoolCursor,
			Kind:   PoolPaceUnknown,
			Source: PoolPaceSourceTokenEstimate,
			Reason: "failed to read Cursor audit history",
		}
	}

	cal := calibrateCursorCycles(events)
	periodStart, periodEnd := resolveCursorPeriod(now, anchorReset, cal.lastObservedReset, resetDay)

	// Sum weighted Cursor tokens in the active billing period and build
	// cumulative points for rate projection.
	var usedTokens float64
	type donePoint struct {
		at  time.Time
		cum float64
	}
	var points []donePoint
	var latestPeriodSpent time.Time
	unweightedDone := 0
	for _, ev := range events {
		if ev.at.Before(periodStart) || ev.at.After(now) {
			continue
		}
		if ev.done {
			usedTokens += ev.tokens
			if ev.unweighted {
				unweightedDone++
			}
			points = append(points, donePoint{at: ev.at, cum: usedTokens})
			if cursorAnsweredAfterSpent(ev.at, latestPeriodSpent) {
				latestPeriodSpent = time.Time{}
			}
		}
		// A Cursor job a runner took after the usage-limit error and that came
		// back done shows the pool answering again, however soon after: what
		// settleAuditMode clears the live note on, read here from the attempts
		// so a restart inside the cooldown doesn't bring the exhaustion back
		// (Audit #5381.4).
		if ev.answered && !latestPeriodSpent.IsZero() && !ev.started.Before(latestPeriodSpent) {
			latestPeriodSpent = time.Time{}
		}
		if ev.spent {
			latestPeriodSpent = ev.at
		}
	}

	targetPct := linearEvenPct(periodStart, periodEnd, now)
	// clearedAt covers the time between the live clear and the attempt
	// reaching the audit's row (a transcript review can run in between).
	clearedAt := s.auditSpent.clearedAtCLI(ownerID, "cursor")
	recentDBSpent := !latestPeriodSpent.IsZero() &&
		now.Sub(latestPeriodSpent) < auditCLISpentCooldown &&
		(clearedAt.IsZero() || clearedAt.Before(latestPeriodSpent))

	if spentActive || recentDBSpent {
		reason := fmt.Sprintf("Cursor pool hit usage limit (cooling down until %s)", spentUntil.UTC().Format("15:04 UTC"))
		if !spentActive {
			reason = fmt.Sprintf("Cursor pool hit usage limit at %s", latestPeriodSpent.UTC().Format("15:04 UTC"))
		}
		return PoolPace{
			Pool:               QuotaPoolCursor,
			Kind:               PoolPaceExhausted,
			UsedPct:            100,
			TargetPct:          round1(targetPct),
			ProjectedPct:       100,
			PeriodStart:        periodStart,
			PeriodEnd:          periodEnd,
			Source:             PoolPaceSourceTokenEstimate,
			Reason:             reason,
			UsedTokens:         math.Round(usedTokens),
			CalibratedCapacity: math.Round(cal.capacity),
			CalibratedCycles:   cal.cycles,
		}
	}

	if cal.capacity <= 0 {
		return PoolPace{
			Pool:        QuotaPoolCursor,
			Kind:        PoolPaceUnknown,
			UsedPct:     0,
			TargetPct:   round1(targetPct),
			PeriodStart: periodStart,
			PeriodEnd:   periodEnd,
			Source:      PoolPaceSourceTokenEstimate,
			Reason:      "no live Cursor quota reading or observed exhaustion cycle yet",
			UsedTokens:  math.Round(usedTokens),
		}
	}

	// Never let an un-exhausted token estimate falsely declare Exhausted when
	// Cursor is still answering (e.g. after a plan upgrade or quieter IDE month).
	effectiveCap := cal.capacity
	rawUsedPct := (usedTokens / effectiveCap) * 100
	usedPct := rawUsedPct
	if usedPct > cursorEstimateMaxPct {
		usedPct = cursorEstimateMaxPct
		effectiveCap = usedTokens / (cursorEstimateMaxPct / 100)
	}

	projectedPct := usedPct
	if len(points) > 0 && periodEnd.After(now) {
		readings := make([]quota.Reading, 0, len(points))
		resetMS := periodEnd.UnixMilli()
		for _, pt := range points {
			pct := min(cursorEstimateMaxPct, (pt.cum/effectiveCap)*100)
			readings = append(readings, quota.Reading{
				At:      pt.at.UnixMilli(),
				Reset:   resetMS,
				Pct:     pct,
				Session: "cursor-est",
			})
		}
		lines := quota.LinesFrom(readings, periodEnd.Sub(periodStart))
		if len(lines) > 0 {
			rate, span := quota.Rate(lines, nowMS, 3*24*time.Hour)
			if rate > 0 && span > 0 {
				remMS := float64(periodEnd.UnixMilli() - nowMS)
				projectedPct = max(usedPct, usedPct+rate*remMS)
			}
		}
	}

	pace := classifyPoolPace(QuotaPoolCursor, PoolPaceSourceTokenEstimate, usedPct, targetPct, projectedPct, periodStart, periodEnd, now)
	pace.UsedTokens = math.Round(usedTokens)
	pace.CalibratedCapacity = math.Round(cal.capacity)
	pace.CalibratedCycles = cal.cycles

	// A completed Cursor audit with no usable token payload consumed quota we
	// cannot measure, so usedTokens is only a lower bound. If that lower bound
	// already puts the pool ahead of pace, keep PoolPaceAhead (real usage can
	// only be higher); otherwise decline to estimate so missing token counts
	// never falsely report Behind or open the EndOfPeriodSurplus window.
	if unweightedDone > 0 {
		if pace.Kind == PoolPaceAhead {
			pace.Reason = fmt.Sprintf("%s (lower bound; %d completed Cursor audit(s) missing token counts)", pace.Reason, unweightedDone)
			return pace
		}
		return PoolPace{
			Pool:        QuotaPoolCursor,
			Kind:        PoolPaceUnknown,
			UsedPct:     0,
			TargetPct:   round1(targetPct),
			PeriodStart: periodStart,
			PeriodEnd:   periodEnd,
			Source:      PoolPaceSourceTokenEstimate,
			Reason:      fmt.Sprintf("%d completed Cursor audit(s) this period have no usable token counts", unweightedDone),
			UsedTokens:  math.Round(usedTokens),
		}
	}
	return pace
}

func (s *Service) loadCursorAuditEvents(ctx context.Context, ownerID, sinceMS, nowMS int64) ([]cursorAuditEvent, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, status, model, tokens, attempts, coalesce(finished_at, created_at) AS at
		FROM code_audits
		WHERE owner_id = ?
		  AND coalesce(finished_at, created_at) >= ?
		  AND coalesce(finished_at, created_at) <= ?
		  AND (
			(status = ? AND lower(model) LIKE 'cursor/%')
			OR status = ?
			OR attempts LIKE '%"spent"%'
			OR attempts LIKE '%"cursor/%'
		  )
		ORDER BY at ASC, id ASC`,
		ownerID, sinceMS, nowMS, AuditDone, AuditLimited)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []cursorAuditEvent
	for rows.Next() {
		var auditID int64
		var status, model, tokensStr, attemptsStr string
		var atMS int64
		if err := rows.Scan(&auditID, &status, &model, &tokensStr, &attemptsStr, &atMS); err != nil {
			return nil, err
		}
		rowAt := msTime(atMS)
		if status == AuditDone && isCursorModel(model) {
			w := weightedCursorTokens(tokensStr)
			events = append(events, cursorAuditEvent{
				id:         auditID,
				at:         rowAt,
				done:       true,
				tokens:     w,
				unweighted: w <= 0,
			})
		}
		var attempts []AuditAttempt
		if attemptsStr != "" && attemptsStr != "[]" {
			_ = json.Unmarshal([]byte(attemptsStr), &attempts)
		}
		sawCursorAttempt := false
		for _, att := range attempts {
			if !isCursorModel(att.Model) {
				continue
			}
			sawCursorAttempt = true
			// The job itself came back done on the model asked for, whether
			// its answer could be read or not. One with no taken-at time
			// (rows from before it was recorded) is left to
			// cursorAnsweredAfterSpent: it may have been running already when
			// the limit hit.
			if (att.Outcome == "answered" || att.Outcome == "unreadable") && att.Ran == "" &&
				att.TakenAt > 0 && att.At >= sinceMS && att.At <= nowMS {
				events = append(events, cursorAuditEvent{id: auditID, at: msTime(att.At), answered: true, started: msTime(att.TakenAt)})
			}
			if att.Outcome == "spent" {
				spentAt := rowAt
				if att.At > 0 {
					if att.At < sinceMS || att.At > nowMS {
						// Outside the history window: not evidence for this
						// period, and must not read as a fresh reset.
						continue
					}
					spentAt = msTime(att.At)
				}
				events = append(events, cursorAuditEvent{id: auditID, at: spentAt, spent: true})
			}
		}
		// Cursor's attempts, where recorded, say whether it hit its limit: an
		// audit can end limited on another model's (WP-2839). Only a row
		// with none is taken at its model's word.
		if !sawCursorAttempt && status == AuditLimited && isCursorModel(model) {
			events = append(events, cursorAuditEvent{id: auditID, at: rowAt, spent: true})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(events, func(a, b cursorAuditEvent) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		if a.id != b.id {
			if a.id < b.id {
				return -1
			}
			return 1
		}
		if a.done && !b.done {
			return -1
		}
		if !a.done && b.done {
			return 1
		}
		return 0
	})
	return events, nil
}

// cursorAnsweredAfterSpent reports whether a Cursor audit that finished at
// doneAt shows the pool answering again after the usage-limit error at
// spentAt, when all that is known of it is when it finished. One that finishes
// within cursorResetMinGap of the error is taken to have been in flight when
// the limit hit, so it neither ends the exhaustion nor starts a new billing
// period. An attempt that records when its job was taken needs no such guess
// to end the exhaustion (cursorAuditEvent.answered).
func cursorAnsweredAfterSpent(doneAt, spentAt time.Time) bool {
	return !spentAt.IsZero() && doneAt.Sub(spentAt) >= cursorResetMinGap
}

type cursorCalibration struct {
	capacity          float64
	cycles            int
	lastObservedReset time.Time
}

// calibrateCursorCycles walks chronological Cursor done/spent events to detect
// spent -> done billing resets and learn weighted token capacity per cycle.
func calibrateCursorCycles(events []cursorAuditEvent) cursorCalibration {
	var samples []float64
	var lastReset time.Time

	var cycleStart time.Time
	var cycleTokens float64
	var cycleSpent bool
	var lastSpentAt time.Time

	flushCycle := func() {
		if cycleSpent && cycleTokens > 0 {
			samples = append(samples, cycleTokens)
		}
		cycleStart = time.Time{}
		cycleTokens = 0
		cycleSpent = false
		lastSpentAt = time.Time{}
	}

	// cursorCycleMaxSpan exceeds a 31-day calendar month so natural monthly
	// boundaries split unspent quiet cycles without clearing a 31-day cycle's
	// spent -> done reset transition.
	const cursorCycleMaxSpan = 32 * 24 * time.Hour

	for _, ev := range events {
		if ev.done && cycleSpent && cursorAnsweredAfterSpent(ev.at, lastSpentAt) {
			// Observed spent -> done transition: previous cycle ended, new
			// billing period began.
			flushCycle()
			lastReset = ev.at
		} else if !cycleStart.IsZero() && ev.at.Sub(cycleStart) >= cursorCycleMaxSpan {
			flushCycle()
		}
		if ev.done {
			if cycleStart.IsZero() {
				cycleStart = ev.at
			}
			cycleTokens += ev.tokens
		}
		if ev.spent {
			if cycleStart.IsZero() {
				cycleStart = ev.at
			}
			cycleSpent = true
			lastSpentAt = ev.at
		}
	}
	// If the final cycle already hit spent with non-zero tokens, include it as
	// an observed capacity sample as well.
	if cycleSpent && cycleTokens > 0 {
		samples = append(samples, cycleTokens)
	}

	var capEst float64
	for i, s := range samples {
		if i == 0 {
			capEst = s
		} else {
			capEst = capEst*(1-cursorCalibrationAlpha) + s*cursorCalibrationAlpha
		}
	}
	return cursorCalibration{
		capacity:          capEst,
		cycles:            len(samples),
		lastObservedReset: lastReset,
	}
}

// resolveCursorPeriod picks [periodStart, periodEnd) enclosing now from the
// best available billing-cycle anchor: historical live reset timestamp,
// auto-detected spent -> done reset, configured resetDay (1..28), or the UTC
// calendar month.
func resolveCursorPeriod(now, anchorReset, lastObservedReset time.Time, resetDay int) (time.Time, time.Time) {
	now = now.UTC()
	if !anchorReset.IsZero() {
		ps, pe := rollMonthlyWindow(anchorReset.UTC(), now)
		if !lastObservedReset.IsZero() && lastObservedReset.After(ps) && !lastObservedReset.After(now) {
			ps = lastObservedReset.UTC()
		}
		return ps, pe
	}
	if !lastObservedReset.IsZero() {
		return rollMonthlyWindow(lastObservedReset.UTC(), now)
	}
	if resetDay >= 1 && resetDay <= 28 {
		anchor := time.Date(now.Year(), now.Month(), resetDay, 0, 0, 0, 0, time.UTC)
		return rollMonthlyWindow(anchor, now)
	}
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0)
}

// rollMonthlyWindow shifts a monthly boundary anchored at anchor forward or
// backward in calendar months until start <= now < end.
func rollMonthlyWindow(anchor, now time.Time) (time.Time, time.Time) {
	anchorDay := anchor.Day()
	cur := anchor
	if cur.After(now) {
		for cur.After(now) {
			cur = subBillingMonth(cur, anchorDay)
		}
		return cur, addBillingMonth(cur, anchorDay)
	}
	next := addBillingMonth(cur, anchorDay)
	for !now.Before(next) {
		cur = next
		next = addBillingMonth(cur, anchorDay)
	}
	return cur, next
}

func addBillingMonth(t time.Time, anchorDay int) time.Time {
	t = t.UTC()
	y, m, d := t.Date()
	if anchorDay > 0 {
		d = anchorDay
	}
	m++
	if m > time.December {
		y++
		m = time.January
	}
	lastDay := time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if d > lastDay {
		d = lastDay
	}
	return time.Date(y, m, d, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

func subBillingMonth(t time.Time, anchorDay int) time.Time {
	t = t.UTC()
	y, m, d := t.Date()
	if anchorDay > 0 {
		d = anchorDay
	}
	m--
	if m < time.January {
		y--
		m = time.December
	}
	lastDay := time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if d > lastDay {
		d = lastDay
	}
	return time.Date(y, m, d, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

func linearEvenPct(start, end, now time.Time) float64 {
	if !end.After(start) {
		return 100
	}
	if !now.After(start) {
		return 0
	}
	if !now.Before(end) {
		return 100
	}
	return max(0, min(100, 100*float64(now.Sub(start))/float64(end.Sub(start))))
}

// classifyPoolPace maps a pool's current percentage, linear target, and
// end-of-period projection into a smooth PoolPace classification.
func classifyPoolPace(pool, source string, usedPct, targetPct, projectedPct float64, periodStart, periodEnd, now time.Time) PoolPace {
	p := PoolPace{
		Pool:         pool,
		UsedPct:      round1(usedPct),
		TargetPct:    round1(targetPct),
		ProjectedPct: round1(max(usedPct, projectedPct)),
		PeriodStart:  periodStart,
		PeriodEnd:    periodEnd,
		Source:       source,
	}

	if usedPct >= quota.ExhaustedPct {
		p.Kind = PoolPaceExhausted
		p.Reason = fmt.Sprintf("%.1f%% used (exhausted until %s)", usedPct, periodEnd.UTC().Format("Jan 2 15:04 UTC"))
		return p
	}

	periodLen := periodEnd.Sub(periodStart)
	remaining := periodEnd.Sub(now)
	if periodLen > 0 && remaining > 0 {
		endWindow := max(time.Duration(float64(periodLen)*cursorEndOfPeriodFraction), cursorEndOfPeriodMinWindow)
		if endWindow > periodLen/2 {
			endWindow = periodLen / 2
		}
		if remaining <= endWindow && projectedPct < cursorEndOfPeriodTargetPct {
			p.Kind = PoolPaceEndOfPeriodSurplus
			p.Reason = fmt.Sprintf("%.1f%% used with %s left, projected %.1f%% at reset (<%.0f%%): surplus window open",
				usedPct, hoursWords(remaining.Hours()), projectedPct, cursorEndOfPeriodTargetPct)
			return p
		}
	}

	burstCap := min(100.0, targetPct+cursorBurstMarginPct)
	switch {
	case usedPct > burstCap:
		p.Kind = PoolPaceAhead
		p.Reason = fmt.Sprintf("%.1f%% used vs %.1f%% even pace (+%.0f%% burst margin exceeded)", usedPct, targetPct, cursorBurstMarginPct)
	case usedPct < targetPct-cursorBehindMarginPct:
		p.Kind = PoolPaceBehind
		p.Reason = fmt.Sprintf("%.1f%% used vs %.1f%% even pace (below pace)", usedPct, targetPct)
	default:
		p.Kind = PoolPaceOnPace
		p.Reason = fmt.Sprintf("%.1f%% used vs %.1f%% even pace (within pace band)", usedPct, targetPct)
	}
	return p
}

func isCursorModel(model string) bool {
	low := strings.ToLower(strings.TrimSpace(model))
	return strings.HasPrefix(low, "cursor/")
}

func weightedCursorTokens(tokensJSON string) float64 {
	if tokensJSON == "" || tokensJSON == "{}" {
		return 0
	}
	var m map[string]float64
	if err := json.Unmarshal([]byte(tokensJSON), &m); err != nil {
		return 0
	}
	in := m["input"]
	if in == 0 {
		in = m["input_tokens"]
	}
	out := m["output"]
	if out == 0 {
		out = m["output_tokens"]
	}
	cr := m["cache_read"]
	if cr == 0 {
		cr = m["cache_read_tokens"]
	}
	if cr == 0 {
		cr = m["cache_read_input_tokens"]
	}
	w := in*cursorWeightInput + out*cursorWeightOutput + cr*cursorWeightCacheRead
	if w > 0 {
		return w
	}
	if total := m["total"]; total > 0 {
		return total
	}
	if total := m["total_tokens"]; total > 0 {
		return total
	}
	return 0
}
