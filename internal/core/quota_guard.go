package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/quota"
)

// EvQuotaGuard: a daily check found automation used quota its limits should
// have held back (WP-932). It reaches only its user.
const EvQuotaGuard = "usage.quota_guard"

const (
	quotaGuardEvery = 24 * time.Hour
	// quotaGuardLag keeps the hour before this one out: usage uploads and
	// quota readings trail.
	quotaGuardLag = time.Hour
	// quotaGuardOverMax is how many points automation may use while the
	// limits hold it back before it is a breach: the gates stop new starts,
	// so a session already running finishes its turn.
	quotaGuardOverMax = 3.0
	// quotaGuardSpendSlack is how early a use-what's-left start may be: the
	// sweep reads a quota reading a few minutes old.
	quotaGuardSpendSlack = 15 * time.Minute
	quotaGuardKeep       = 90 * 24 * time.Hour
	quotaGuardMaxDays    = 7
	quotaWeek            = quota.Week
)

// The phases of the week an hour falls in, as autopilot's gates saw it at
// the hour's start.
const (
	GuardPhaseUnder   = "under"
	GuardPhaseAhead   = "ahead"
	GuardPhaseEnd     = "end"
	GuardPhaseOver    = "over"
	GuardPhaseOff     = "off"
	GuardPhaseUnknown = "unknown"
)

var guardPhases = []string{GuardPhaseUnder, GuardPhaseAhead, GuardPhaseEnd, GuardPhaseOver, GuardPhaseOff, GuardPhaseUnknown}

// QuotaGuardCheck is one check: a window of whole hours and what the
// quota did in it.
type QuotaGuardCheck struct {
	ID   int64     `json:"id,omitempty"`
	At   time.Time `json:"at"`
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// The week at the window's end, as its last reading had it.
	ResetsAt    *time.Time `json:"resets_at,omitempty"`
	WeekPercent *float64   `json:"week_percent,omitempty"`
	WeekEven    *float64   `json:"week_even,omitempty"`
	// Resets are the allowance resets inside the window (WP-1881). A check
	// stored without them has none (null); they are read for it, and ResetNote
	// says its figures are kept as stored when the window held one.
	Resets    []QuotaGuardReset `json:"resets"`
	ResetNote string            `json:"reset_note,omitempty"`
	// Points: how far the week's readings rose in the window. Unexplained:
	// the part that fell where no usage was reported, so nobody's.
	Points      float64 `json:"points"`
	Unexplained float64 `json:"unexplained"`
	Automation  float64 `json:"automation"`
	Person      float64 `json:"person"`
	// ByPhase is automation's points by the phase of the week.
	ByPhase       map[string]float64 `json:"by_phase"`
	CostUSD       float64            `json:"cost_usd"`
	AutomationUSD float64            `json:"automation_usd"`
	Limits        QuotaGuardLimits   `json:"limits"`
	EarlySpend    []QuotaGuardStart  `json:"early_spend"`
	Sources       []QuotaGuardSource `json:"sources"`
	Hours         []QuotaGuardHour   `json:"hours"`
	// Path says which computation made the figures above: "stored" (the
	// daily check, kept when it ran) or "now" (computed for this request).
	Path string `json:"path,omitempty"`
	// Split is cost_usd by source, recomputed when read (QuotaGuardSplit).
	Split   *QuotaGuardSplit `json:"split,omitempty"`
	Breach  bool             `json:"breach"`
	Reasons []string         `json:"reasons"`
}

// QuotaGuardLimits is what the check held automation to: the loosest of
// the person's autopilot settings across the projects it is on in.
type QuotaGuardLimits struct {
	WeekAhead    float64    `json:"week_ahead"`
	WeekMax      float64    `json:"week_max"`
	WeekEndHours float64    `json:"week_end_hours"`
	SpendHours   float64    `json:"spend_hours"` // use-what's-left's window (the person's own week_end_hours)
	OverMax      float64    `json:"over_max"`
	OffFrom      *time.Time `json:"off_from,omitempty"` // when they went off, if known
	OffUntil     *time.Time `json:"off_until,omitempty"`
}

// QuotaGuardHour is one hour of the window.
type QuotaGuardHour struct {
	Hour          time.Time `json:"hour"`
	Phase         string    `json:"phase"`
	Percent       *float64  `json:"percent,omitempty"` // the week's, at the hour's start
	Even          *float64  `json:"even,omitempty"`
	Points        float64   `json:"points"`
	Automation    float64   `json:"automation"`
	CostUSD       float64   `json:"cost_usd"`
	AutomationUSD float64   `json:"automation_usd"`
	// Split is CostUSD by source, recomputed when read.
	Split []QuotaGuardPart `json:"split,omitempty"`
}

// QuotaGuardSource is a session or runner job automation spent through.
type QuotaGuardSource struct {
	Kind    string  `json:"kind"` // session or job
	ID      int64   `json:"id,omitempty"`
	Title   string  `json:"title"`
	Points  float64 `json:"points"`
	Over    float64 `json:"over"` // of them, while the limits held autopilot back
	CostUSD float64 `json:"cost_usd"`
}

// QuotaGuardStart is a use-what's-left start before its window opened.
type QuotaGuardStart struct {
	At        time.Time `json:"at"`
	Issue     string    `json:"issue,omitempty"`
	HoursLeft float64   `json:"hours_left"`
}

// QuotaGuardReport is the stored checks of a period, and a fresh one when
// asked for.
type QuotaGuardReport struct {
	Who    string             `json:"who"`
	Days   int                `json:"days"`
	Checks []*QuotaGuardCheck `json:"checks"`
	Now    *QuotaGuardCheck   `json:"now,omitempty"`
}

// QuotaGuard is the person's checks over the last days, newest first; with
// fresh, also a check of the last 24 hours, not stored.
func (s *Service) QuotaGuard(ctx context.Context, actor *Actor, q UsageQuery, fresh bool) (*QuotaGuardReport, error) {
	uids, everyone, label, err := s.usageWho(ctx, actor, q.User)
	if err != nil {
		return nil, err
	}
	if everyone {
		return nil, invalid("the quota guard checks one person's quota: name them")
	}
	if q.Days <= 0 {
		q.Days = 14
	}
	q.Days = min(q.Days, 90)
	uid := uids[0]
	rep := &QuotaGuardReport{Who: label, Days: q.Days, Checks: []*QuotaGuardCheck{}}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, report FROM quota_guard_checks WHERE user_id = ? AND to_at > ? ORDER BY to_at DESC, id DESC`,
		uid, s.nowMS()-int64(q.Days)*24*time.Hour.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		c := &QuotaGuardCheck{}
		if json.Unmarshal([]byte(raw), c) != nil {
			continue
		}
		c.ID = id
		c.Path = GuardPathStored
		rep.Checks = append(rep.Checks, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if fresh {
		to := s.now().UTC().Truncate(time.Hour).Add(-quotaGuardLag)
		if rep.Now, err = s.quotaGuardCheck(ctx, uid, to.Add(-quotaGuardEvery), to); err != nil {
			return nil, err
		}
		rep.Now.Path = GuardPathNow
	}
	allChecks := append(append([]*QuotaGuardCheck{}, rep.Checks...), rep.Now)
	var minFrom, maxTo int64
	for _, c := range allChecks {
		if c == nil {
			continue
		}
		if c.Resets == nil {
			if err := s.guardResetsOnRead(ctx, uid, c); err != nil {
				return nil, err
			}
		}
		from, to := c.From.UnixMilli(), c.To.UnixMilli()
		if minFrom == 0 || from < minFrom {
			minFrom = from
		}
		if to > maxTo {
			maxTo = to
		}
	}
	// Batch guardSpending once over [minFrom, maxTo) across all returned checks
	// instead of repeating O(days^2) runner_jobs/usage_sessions scans per check
	// (WP-2999).
	if maxTo > minFrom {
		hours, err := s.guardSpending(ctx, uid, minFrom, maxTo, 0, 0)
		if err != nil {
			return nil, err
		}
		for _, c := range allChecks {
			if c == nil {
				continue
			}
			guardSplitFromHours(c, hours)
		}
	}
	return rep, nil
}

// RunQuotaGuard checks each person whose quota was read in the last two
// days, once a day, and tells them of a breach. Called hourly.
func (s *Service) RunQuotaGuard(ctx context.Context) {
	now := s.now().UTC()
	to := now.Truncate(time.Hour).Add(-quotaGuardLag)
	toMS := to.UnixMilli()
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT user_id FROM quota_samples WHERE pool = ? AND span = 'seven_day' AND at >= ?`, QuotaPoolClaude, toMS-2*24*time.Hour.Milliseconds())
	if err != nil {
		s.log.WarnContext(ctx, "quota guard", "err", err)
		return
	}
	var uids []int64
	for rows.Next() {
		var uid int64
		if rows.Scan(&uid) == nil {
			uids = append(uids, uid)
		}
	}
	_ = rows.Close()
	for _, uid := range uids {
		if ctx.Err() != nil {
			return
		}
		var last sql.NullInt64
		if err := s.db.R.QueryRowContext(ctx, `SELECT max(to_at) FROM quota_guard_checks WHERE user_id = ?`, uid).Scan(&last); err != nil {
			s.log.WarnContext(ctx, "quota guard", "user", uid, "err", err)
			continue
		}
		from := to.Add(-quotaGuardEvery)
		if last.Valid {
			if last.Int64 > from.UnixMilli() {
				continue
			}
			from = msTime(max(last.Int64, to.Add(-quotaGuardMaxDays*24*time.Hour).UnixMilli())).UTC()
		}
		c, err := s.quotaGuardCheck(ctx, uid, from, to)
		if err != nil {
			s.log.WarnContext(ctx, "quota guard", "user", uid, "err", err)
			continue
		}
		s.log.InfoContext(ctx, "quota guard check", "user", uid, "from", c.From.UTC().Format(time.RFC3339), "to", c.To.UTC().Format(time.RFC3339),
			"cost_usd", c.CostUSD, "automation_usd", c.AutomationUSD, "points", c.Points, "automation", c.Automation, "person", c.Person, "unexplained", c.Unexplained, "breach", c.Breach)
		if err := s.storeQuotaGuard(ctx, uid, c); err != nil {
			s.log.WarnContext(ctx, "quota guard", "user", uid, "err", err)
		}
	}
	if _, err := s.db.W.ExecContext(ctx, `DELETE FROM quota_guard_checks WHERE to_at < ?`, now.Add(-quotaGuardKeep).UnixMilli()); err != nil {
		s.log.WarnContext(ctx, "best-effort write failed", "err", err)
	}
}

// storeQuotaGuard keeps the check and, on a breach, tells the person.
func (s *Service) storeQuotaGuard(ctx context.Context, uid int64, c *QuotaGuardCheck) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return s.write(ctx, nil, func(t *tx) error {
		res, err := t.ExecContext(ctx, `INSERT INTO quota_guard_checks(user_id, at, from_at, to_at, breach, report) VALUES (?,?,?,?,?,?)`,
			uid, c.At.UnixMilli(), c.From.UnixMilli(), c.To.UnixMilli(), boolInt(c.Breach), string(raw))
		if err != nil {
			return err
		}
		if c.Breach {
			id, _ := res.LastInsertId()
			t.emit(&Event{Kind: EvQuotaGuard, UserID: uid, New: quotaGuardText(c),
				Data: map[string]any{"check": id, "automation": c.Automation, "over": c.ByPhase[GuardPhaseOver], "early_spend": len(c.EarlySpend)}})
		}
		return nil
	})
}

// quotaGuardText is the notification's body: the window, then each reason.
func quotaGuardText(c *QuotaGuardCheck) string {
	return fmt.Sprintf("%s to %s: %s. See wp report usage guard.", c.From.UTC().Format("Jan 2 15:04"), c.To.UTC().Format("Jan 2 15:04 UTC"), strings.Join(c.Reasons, "; "))
}

func (s *Service) notifyQuotaGuard(ctx context.Context, e *Event) {
	s.notifyURL(ctx, e.UserID, e, NotifyQuota, "Automation used quota its limits should have saved", strings.TrimSpace(e.New), "/agents?tab=autopilot")
}

// quotaWeekLines reads the person's seven_day readings from since to before
// as weeks.
func (s *Service) quotaWeekLines(ctx context.Context, uid, since, before int64) ([]*quota.Line, error) {
	return quotaLines(ctx, s.db.R, uid, "seven_day", since, before)
}

// guardHour is an hour's spending, by who.
type guardHour struct {
	cost, auto float64
	sources    map[string]float64
	models     map[string]float64
	// machines is the cost of CLI sessions by the machine that reported
	// them ("" is a row that names none); jobs is the runner jobs' cost.
	machines map[string]float64
	jobs     float64
	// jobSessions are the sources (job:N) of runner jobs whose cost came from
	// their session's usage hours, so a baseline counts each as a session.
	jobSessions map[string]bool
	// escalatedAuto and escalatedSessions track temporary Fable escalation
	// spend (WP-2405) so daily QuotaGuardCheck counts it accurately while
	// 28-day guardBaseline excludes it from usual hour/session/model baselines.
	// Pre-reset Neon-escalated jobs (WP-2500) run on Antigravity outside the
	// Claude Code quota pool (WP-2403) and are intentionally excluded here.
	escalatedAuto     float64
	escalatedSessions map[string]float64
}

// addEscalated counts cost, already in the hour's totals, as temporary Fable
// escalation spend of the source key.
func (g *guardHour) addEscalated(key string, cost float64) {
	g.escalatedAuto += cost
	if g.escalatedSessions == nil {
		g.escalatedSessions = map[string]float64{}
	}
	g.escalatedSessions[key] += cost
}

// quotaGuardCheck judges [from, to): whole hours.
func (s *Service) quotaGuardCheck(ctx context.Context, uid int64, from, to time.Time) (*QuotaGuardCheck, error) {
	from, to = from.UTC().Truncate(time.Hour), to.UTC().Truncate(time.Hour)
	c := &QuotaGuardCheck{At: s.now().UTC(), From: from, To: to, ByPhase: map[string]float64{}, EarlySpend: []QuotaGuardStart{}, Sources: []QuotaGuardSource{}, Hours: []QuotaGuardHour{}, Reasons: []string{}}
	for _, p := range guardPhases {
		c.ByPhase[p] = 0
	}
	if !to.After(from) {
		return c, nil
	}
	lim, spendEnd, offUntil, err := s.quotaGuardLimits(ctx, uid)
	if err != nil {
		return nil, err
	}
	c.Limits = QuotaGuardLimits{WeekAhead: valueOf(lim.WeekAhead), WeekMax: valueOf(lim.WeekMax), WeekEndHours: valueOf(lim.WeekEndHours), SpendHours: spendEnd, OverMax: quotaGuardOverMax}
	off := guardOff{until: offUntil}
	if offUntil > from.UnixMilli() {
		c.Limits.OffUntil = ptrOf(msTime(offUntil).UTC())
		if err := s.db.R.QueryRowContext(ctx, `SELECT quota_off_at FROM autopilot_settings WHERE user_id = ? AND project_id IS NULL`, uid).Scan(&off.from); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if off.from > 0 {
			c.Limits.OffFrom = ptrOf(msTime(off.from).UTC())
		}
	}
	hourMS := time.Hour.Milliseconds()
	fromMS, toMS := from.UnixMilli(), to.UnixMilli()
	until := max(toMS, s.nowMS())
	weeks, err := s.quotaWeekLines(ctx, uid, fromMS-quotaWeek.Milliseconds(), until)
	if err != nil {
		return nil, err
	}
	kept := weeks[:0]
	for _, w := range weeks {
		if w.Reset > fromMS {
			kept = append(kept, w)
		}
	}
	weeks = kept
	five, err := quotaLines(ctx, s.db.R, uid, "five_hour", fromMS-quota.Fresh.Milliseconds(), toMS)
	if err != nil {
		return nil, err
	}
	first := fromMS
	for _, w := range weeks {
		first = min(first, w.Start)
	}
	first -= first % hourMS
	hours, err := s.guardSpending(ctx, uid, first, until, fromMS, toMS)
	if err != nil {
		return nil, err
	}
	n := int((toMS - fromMS) / hourMS)
	pts := make([]float64, n)
	unexp := make([]float64, n)
	for _, w := range weeks {
		for i := 1; i < len(w.Knots); i++ {
			a, b := w.Knots[i-1], w.Knots[i]
			rise := w.Rise(i)
			if rise <= 0 || b.At <= fromMS || a.At >= toMS {
				continue
			}
			total := 0.0
			for h := a.At - a.At%hourMS; h < b.At; h += hourMS {
				if g := hours[h]; g != nil {
					total += g.cost * spanOverlap(h, h+hourMS, a.At, b.At) / float64(hourMS)
				}
			}
			for h := max(fromMS, a.At-a.At%hourMS); h < min(toMS, b.At); h += hourMS {
				idx := int((h - fromMS) / hourMS)
				ov := spanOverlap(h, h+hourMS, a.At, b.At)
				if total <= 0 {
					if b.At > a.At {
						unexp[idx] += rise * ov / float64(b.At-a.At)
					}
					continue
				}
				if g := hours[h]; g != nil {
					pts[idx] += rise * g.cost * ov / float64(hourMS) / total
				}
			}
		}
	}
	srcPts := map[string]*QuotaGuardSource{}
	for i := 0; i < n; i++ {
		h := fromMS + int64(i)*hourMS
		gh := QuotaGuardHour{Hour: msTime(h).UTC(), Points: round1(pts[i] + unexp[i])}
		gh.Phase, gh.Percent, gh.Even = guardPhase(lim, off, weeks, five, h)
		var auto float64
		if g := hours[h]; g != nil {
			gh.CostUSD, gh.AutomationUSD = round2(g.cost), round2(g.auto)
			c.CostUSD += g.cost
			c.AutomationUSD += g.auto
			if g.cost > 0 {
				auto = pts[i] * g.auto / g.cost
				for key, cost := range g.sources {
					src := srcPts[key]
					if src == nil {
						kind, id := splitSourceKey(key)
						src = &QuotaGuardSource{Kind: kind, ID: id}
						srcPts[key] = src
					}
					p := pts[i] * cost / g.cost
					src.Points += p
					src.CostUSD += cost
					if gh.Phase == GuardPhaseOver {
						src.Over += p
					}
				}
			}
		}
		gh.Automation = round1(auto)
		c.Points += pts[i] + unexp[i]
		c.Unexplained += unexp[i]
		c.Automation += auto
		c.ByPhase[gh.Phase] += auto
		c.Hours = append(c.Hours, gh)
	}
	c.Person = c.Points - c.Unexplained - c.Automation
	if len(weeks) > 0 {
		w, _, ok := guardActiveLineAt(weeks, toMS)
		if !ok {
			w = weeks[len(weeks)-1]
		}
		if w.Reset > toMS-hourMS && len(w.Knots) > 1 {
			c.ResetsAt = ptrOf(msTime(w.Reset).UTC())
			c.WeekPercent = ptrOf(round1(w.At(toMS)))
			c.WeekEven = ptrOf(round1(w.Even(w.FromAt(toMS), toMS)))
		}
	}
	c.Resets = quotaResetsIn(weeks, from, to)
	if err := s.guardEarlySpend(ctx, uid, c, weeks, spendEnd); err != nil {
		return nil, err
	}
	if err := s.guardSources(ctx, c, srcPts); err != nil {
		return nil, err
	}
	c.Points, c.Unexplained, c.Automation, c.Person = round1(c.Points), round1(c.Unexplained), round1(c.Automation), round1(max(0, c.Person))
	c.CostUSD, c.AutomationUSD = round2(c.CostUSD), round2(c.AutomationUSD)
	for p, v := range c.ByPhase {
		c.ByPhase[p] = round1(v)
	}
	if over := c.ByPhase[GuardPhaseOver]; over >= quotaGuardOverMax {
		c.Breach = true
		hrs := 0
		for _, h := range c.Hours {
			if h.Phase == GuardPhaseOver && h.Automation > 0 {
				hrs++
			}
		}
		c.Reasons = append(c.Reasons, fmt.Sprintf("automation used %.1f points of the week in %s while your autopilot limits held it back (%.0f or more is a breach)",
			over, plural1(hrs, "hour"), quotaGuardOverMax))
	}
	for _, e := range c.EarlySpend {
		c.Breach = true
		what := "a use-what's-left start"
		if e.Issue != "" {
			what += " (" + e.Issue + ")"
		}
		c.Reasons = append(c.Reasons, fmt.Sprintf("%s came %.1f hours before the week's reset; they start only in its last %.0f", what, e.HoursLeft, spendEnd))
	}
	return c, nil
}

// quotaGuardLimits is the loosest of the person's autopilot limits across
// the projects it is on in (their defaults when it is on in none), the
// window use-what's-left starts in, and until when the quota limits are off.
// A limit at 0 is off, so the loosest.
func (s *Service) quotaGuardLimits(ctx context.Context, uid int64) (lim AutopilotLimits, spendEnd float64, offUntil int64, err error) {
	rows, err := s.autopilotRows(ctx, s.db.R, uid)
	if err != nil {
		return lim, 0, 0, err
	}
	base := waypointAutopilotDefaults().over(rows[0].limits)
	spendEnd = valueOf(base.WeekEndHours)
	var ahead, wmax, end, five *float64
	loosest := func(dst **float64, v float64, zeroOff bool) {
		switch {
		case *dst == nil:
			*dst = ptrOf(v)
		case zeroOff && (v == 0 || **dst == 0):
			*dst = ptrOf(0.0)
		default:
			*dst = ptrOf(max(**dst, v))
		}
	}
	for pid, r := range rows {
		if pid == 0 || !r.enabled {
			continue
		}
		l := base.over(r.limits)
		loosest(&ahead, valueOf(l.WeekAhead), true)
		loosest(&wmax, valueOf(l.WeekMax), true)
		loosest(&end, valueOf(l.WeekEndHours), false)
		loosest(&five, valueOf(l.FiveHourMax), true)
	}
	lim = base
	if ahead != nil {
		lim.WeekAhead, lim.WeekMax, lim.WeekEndHours, lim.FiveHourMax = ahead, wmax, end, five
	}
	return lim, spendEnd, rows[0].quotaOffUntil, nil
}

// guardOff is when the person had the quota limits off: [from, until), from
// 0 when it isn't known (turned off before it was recorded).
type guardOff struct{ from, until int64 }

// guardActiveLineAt selects the active quota line covering h (Start <= h < Reset)
// that has a reading taken by h, matching autopilot's multi-account selection
// (WP-2683): fresh (< quota.Fresh) or exhausted (>= quota.ExhaustedPct) readings
// beat stale non-exhausted ones, and higher utilization wins within that set so
// a second low-usage account with a later reset never hides a 100%-exhausted
// account during a Quota Guard check.
func guardActiveLineAt(lines []*quota.Line, h int64) (*quota.Line, quota.Knot, bool) {
	freshMS := quota.Fresh.Milliseconds()
	var bestLine *quota.Line
	var bestKnot quota.Knot
	bestEligible := false
	for _, x := range lines {
		if h < x.Start || h >= x.Reset {
			continue
		}
		k, ok := x.Seen(h)
		if !ok {
			continue
		}
		eligible := h-k.At < freshMS || k.Pct >= quota.ExhaustedPct
		if bestLine == nil {
			bestLine, bestKnot, bestEligible = x, k, eligible
			continue
		}
		if eligible != bestEligible {
			if eligible {
				bestLine, bestKnot, bestEligible = x, k, true
			}
			continue
		}
		if k.Pct > bestKnot.Pct ||
			(k.Pct == bestKnot.Pct && k.At > bestKnot.At) ||
			(k.Pct == bestKnot.Pct && k.At == bestKnot.At && x.Reset > bestLine.Reset) {
			bestLine, bestKnot = x, k
		}
	}
	return bestLine, bestKnot, bestLine != nil
}

// guardPhase is the phase of the week at h, as autopilot's gates read it
// then (quotaPaused): from the latest active-window readings taken by h, with
// the week's even pace evaluated at h. It returns the week's percent and even
// pace it went by.
func guardPhase(lim AutopilotLimits, off guardOff, weeks, five []*quota.Line, h int64) (string, *float64, *float64) {
	if h < off.until && h >= off.from {
		return GuardPhaseOff, nil, nil
	}
	w, k, ok := guardActiveLineAt(weeks, h)
	if !ok {
		return GuardPhaseUnknown, nil, nil
	}
	pct, even := k.Pct, w.Even(k.From, h)
	now := msTime(h)
	m := &AutopilotMeter{WeekResetsAt: ptrOf(msTime(w.Reset))}
	p, e := ptrOf(round1(pct)), ptrOf(round1(even))
	if _, fk, ok := guardActiveLineAt(five, h); ok {
		if c := weekEndRamp(valueOf(lim.FiveHourMax), m, lim, now); c > 0 && fk.Pct >= c {
			return GuardPhaseOver, p, e
		}
	}
	if c := weekCap(m, lim, now); c > 0 && pct >= c {
		return GuardPhaseOver, p, e
	}
	if ahead := valueOf(lim.WeekAhead); ahead > 0 && pct-even > ahead {
		return GuardPhaseOver, p, e
	}
	if end := valueOf(lim.WeekEndHours); end > 0 && float64(w.Reset-h) < end*float64(time.Hour.Milliseconds()) {
		return GuardPhaseEnd, p, e
	}
	if pct >= even {
		return GuardPhaseAhead, p, e
	}
	return GuardPhaseUnder, p, e
}

// spanOverlap is how many ms [a, b) and [c, d) share.
func spanOverlap(a, b, c, d int64) float64 {
	return float64(max(0, min(b, d)-max(a, c)))
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// stripModelContext removes a trailing Claude Code context suffix (e.g. "[1m]").
func stripModelContext(s string) string {
	base, _, _ := strings.Cut(strings.TrimSpace(s), "[")
	return base
}

// claudeModelMatches reports whether a usage_hours canonical Claude model id
// (e.g. "claude-opus-5-5" or "claude-opus-5-5-20260501") matches a runner job's
// configured or escalated Claude model string (a pinned id like
// "claude-opus-5-5[1m]" or a bare family alias like "opus", "opus[1m]",
// "fable", or any future bare Claude family alias).
// Pinned version ids match strictly (allowing only a dated suffix after "-"),
// so distinct versions such as claude-opus-5-5 and claude-opus-5-6 never collide.
func claudeModelMatches(usageModel, jobModel string) bool {
	jm := strings.ToLower(stripModelContext(jobModel))
	if jm == "" {
		return false
	}
	um := strings.ToLower(stripModelContext(usageModel))
	if um == "" {
		return false
	}
	if um == jm || strings.HasPrefix(um, jm+"-") {
		return true
	}
	if slices.Contains(fanoutFamilies, jm) {
		return modelFamily(um) == jm
	}
	// Match bare Claude family aliases beyond fanoutFamilies (e.g. a future
	// family configured at runtime without a code change) against concrete
	// claude-<family>-* usage rows.
	if !strings.ContainsAny(jm, "-/.:") {
		umBase := um
		if i := strings.LastIndex(umBase, "/"); i >= 0 {
			umBase = umBase[i+1:]
		}
		if umBase == "claude-"+jm || strings.HasPrefix(umBase, "claude-"+jm+"-") {
			return true
		}
	}
	return false
}

// raisedExcludedCost returns how much of the aggregated cost for a single
// (session, hour, model) bucket belongs to claim-time escalated main-driver
// jobs overlapping hour (WP-2405, WP-2723). Helper sessions are never excluded.
// Jobs match model via claudeModelMatches; when both ordinary and escalated
// main-driver jobs match the exact same (session, hour, model), ordinary
// reported spend is kept first so lagging uploads or zero-cost escalated jobs
// neither wipe ordinary spend nor leak failed escalated spend.
func raisedExcludedCost(session string, list []guardJob, hour int64, model string, cost float64) float64 {
	hourEnd := hour + time.Hour.Milliseconds()
	hasEscalated := false
	hasOrdinary := false
	escCap := 0.0
	ordCap := 0.0
	for _, j := range list {
		if slices.Contains(j.helperSessions, session) {
			continue
		}
		end := max(j.end, j.start+1)
		ov := spanOverlap(hour, hourEnd, j.start, end)
		if ov <= 0 {
			continue
		}
		mainShare := max(j.cost-j.helperCost, 0) * ov / float64(end-j.start)
		if j.escalatedModel == "" {
			if j.model == "" || claudeModelMatches(model, j.model) {
				hasOrdinary = true
				ordCap += mainShare
			}
			continue
		}
		if claudeModelMatches(model, j.escalatedModel) {
			hasEscalated = true
			escCap += mainShare
		}
	}
	if !hasEscalated {
		return 0
	}
	if !hasOrdinary {
		return cost
	}
	if ordCap > 0 {
		return cost - min(cost, ordCap)
	}
	if escCap > 0 {
		return min(cost, escCap)
	}
	return 0
}

// guardSpending is the person's usage per hour from first to before, at list
// price, and, in the window [from, to), how much of it was automation's, by
// source.
func (s *Service) guardSpending(ctx context.Context, uid, first, before, from, to int64) (map[int64]*guardHour, error) {
	book, _, err := s.loadPrices(ctx)
	if err != nil {
		return nil, err
	}
	out := map[int64]*guardHour{}
	get := func(h int64) *guardHour {
		g := out[h]
		if g == nil {
			g = &guardHour{sources: map[string]float64{}, models: map[string]float64{}, machines: map[string]float64{}}
			out[h] = g
		}
		return g
	}
	jobs, err := s.guardJobs(ctx, uid, first, before)
	if err != nil {
		return nil, err
	}
	// CLI session id -> the runner jobs that ran it, oldest first: a resumed
	// session is run by more than one job, and an audit job can own both its
	// main session and many Claude helper sessions (WP-2403).
	bySess := map[string][]guardJob{}
	for _, j := range jobs {
		for _, sess := range j.sessions {
			if sess != "" {
				bySess[sess] = append(bySess[sess], j)
			}
		}
	}
	sessKeys := make([]string, 0, len(bySess))
	for sess, list := range bySess {
		sort.SliceStable(list, func(a, b int) bool { return list[a].start < list[b].start })
		sessKeys = append(sessKeys, sess)
	}
	sort.Strings(sessKeys)
	// A job's Claude cost counts as the larger of its reported Claude cost_usd
	// (main driver + Claude helpers) and its linked sessions' priced
	// Claude hours: the hours carry what they can, and what they do not cover
	// (a model with no price, hours not uploaded yet) is added from cost_usd
	// below. sessCost is the part of each job's cost_usd the hours cover, the
	// oldest job's first, so jobs sharing a session do not each subtract (or
	// fail to subtract) the same hours. They are the session's hours anywhere,
	// not the range this call reads, so the check and the split decide it alike.
	nonClaude, err := guardNonClaudeSessionsWith(ctx, s.db.R, uid, first-7*24*time.Hour.Milliseconds())
	if err != nil {
		return nil, err
	}
	sessHoursByModel := map[string]map[string]float64{}
	for start := 0; start < len(sessKeys); start += 500 {
		chunk := sessKeys[start:min(start+500, len(sessKeys))]
		qargs := make([]any, 0, 1+len(chunk))
		qargs = append(qargs, uid)
		for _, sess := range chunk {
			qargs = append(qargs, sess)
		}
		// #nosec G202 -- only ? placeholders are joined; values are bound
		mrows, err := s.db.R.QueryContext(ctx, `SELECT machine, session, model, sum(input), sum(output), sum(cache_write_5m), sum(cache_write_1h), sum(cache_read)
			FROM usage_hours WHERE user_id = ? AND session IN (`+placeholders(len(chunk))+`) GROUP BY machine, session, model`, qargs...)
		if err != nil {
			return nil, err
		}
		for mrows.Next() {
			var machine, sess, model string
			var in, outT, cw5, cw1, cr int64
			if err := mrows.Scan(&machine, &sess, &model, &in, &outT, &cw5, &cw1, &cr); err != nil {
				_ = mrows.Close()
				return nil, err
			}
			if !isClaudeModel(model) || nonClaude[[2]string{machine, sess}] {
				continue
			}
			if p, ok := book.find(model); ok {
				if sessHoursByModel[sess] == nil {
					sessHoursByModel[sess] = map[string]float64{}
				}
				sessHoursByModel[sess][model] += p.Cost(in, outT, cw5, cw1, cr)
			}
		}
		if err := mrows.Close(); err != nil {
			return nil, err
		}
		if err := mrows.Err(); err != nil {
			return nil, err
		}
	}
	// helperCost is the part of it that helper sessions' hours cover, so what is
	// left over is told apart as the helpers' or the main driver's below.
	// Allocate session hours model-aware (ordinary matching jobs first, then
	// escalated matching jobs, then remaining unmatched/helper jobs) so the
	// uncovered j.cost fallback stays consistent with raisedExcludedCost even
	// when ordinary and escalated jobs share a session in any chronological order
	// or run distinct Claude versions (WP-2723).
	sessCost, helperCost := map[int64]float64{}, map[int64]float64{}
	mainCovered := map[int64]float64{}
	for _, sess := range sessKeys {
		byModel := sessHoursByModel[sess]
		if len(byModel) == 0 {
			continue
		}
		models := make([]string, 0, len(byModel))
		for m := range byModel {
			models = append(models, m)
		}
		sort.Strings(models)
		remByModel := make(map[string]float64, len(byModel))
		for m, c := range byModel {
			remByModel[m] = c
		}
		escCoveredModel := map[string][]guardJob{}
		// Pass 1: ordinary main-driver jobs matching each usage model.
		for _, model := range models {
			rem := remByModel[model]
			if rem <= 0 {
				continue
			}
			for _, j := range bySess[sess] {
				if slices.Contains(j.helperSessions, sess) || j.escalatedModel != "" || !claudeModelMatches(model, j.model) {
					continue
				}
				need := max(max(j.cost-j.helperCost, 0)-mainCovered[j.id], 0)
				covered := min(need, rem)
				mainCovered[j.id] += covered
				sessCost[j.id] += covered
				rem -= covered
				if rem <= 0 {
					break
				}
			}
			remByModel[model] = rem
		}
		// Pass 2: escalated main-driver jobs matching each usage model.
		for _, model := range models {
			rem := remByModel[model]
			if rem <= 0 {
				continue
			}
			for _, j := range bySess[sess] {
				if slices.Contains(j.helperSessions, sess) || j.escalatedModel == "" || !claudeModelMatches(model, j.escalatedModel) {
					continue
				}
				need := max(max(j.cost-j.helperCost, 0)-mainCovered[j.id], 0)
				covered := min(need, rem)
				if covered > 0 {
					escCoveredModel[model] = append(escCoveredModel[model], j)
				}
				mainCovered[j.id] += covered
				sessCost[j.id] += covered
				rem -= covered
				if rem <= 0 {
					break
				}
			}
			remByModel[model] = rem
		}
		// Pass 3: remaining unmatched hours (helper sessions, legacy jobs with
		// empty model, or cross-model subagents). Never credit leftover hours
		// from an escalated model to an ordinary job whose explicit model
		// didn't match it when an escalated job that covered that model shares
		// an hour bucket with the ordinary job.
		hourMS := time.Hour.Milliseconds()
		sharesHour := func(a, b guardJob) bool {
			aStart := a.start - a.start%hourMS
			aEnd := max(a.end, a.start+1)
			bStart := b.start - b.start%hourMS
			bEnd := max(b.end, b.start+1)
			return aStart < bEnd && bStart < aEnd
		}
		for _, model := range models {
			rem := remByModel[model]
			if rem <= 0 {
				continue
			}
			for _, j := range bySess[sess] {
				isHelper := slices.Contains(j.helperSessions, sess)
				if !isHelper && j.escalatedModel == "" && j.model != "" && !claudeModelMatches(model, j.model) &&
					slices.ContainsFunc(escCoveredModel[model], func(ej guardJob) bool { return sharesHour(j, ej) }) {
					continue
				}
				need := max(j.cost-sessCost[j.id], 0)
				covered := min(need, rem)
				sessCost[j.id] += covered
				if isHelper {
					helperCost[j.id] += covered
				}
				rem -= covered
				if rem <= 0 {
					break
				}
			}
		}
	}
	// jobOf is the job a session's hour is counted under: the last of its
	// jobs started by the end of that hour, else its first.
	jobOf := func(list []guardJob, hour int64) int64 {
		id := list[0].id
		for _, j := range list {
			if j.start < hour+time.Hour.Milliseconds() {
				id = j.id
			}
		}
		return id
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT hour, machine, session, model, sum(input), sum(output), sum(cache_write_5m), sum(cache_write_1h), sum(cache_read)
		FROM usage_hours WHERE user_id = ? AND hour >= ? AND hour < ? GROUP BY hour, machine, session, model`, uid, first, before)
	if err != nil {
		return nil, err
	}
	type sessKey struct{ machine, session string }
	type sessHour struct {
		hour  int64
		cost  float64
		model string
	}
	type jobModelHourKey struct {
		session string
		hour    int64
		model   string
	}
	bySession := map[sessKey][]sessHour{}
	jobModelHours := map[jobModelHourKey]float64{}
	for rows.Next() {
		var hour, in, outT, cw5, cw1, cr int64
		var machine, session, model string
		if err := rows.Scan(&hour, &machine, &session, &model, &in, &outT, &cw5, &cw1, &cr); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !isClaudeModel(model) {
			continue
		}
		p, ok := book.find(model)
		if !ok {
			continue
		}
		cost := p.Cost(in, outT, cw5, cw1, cr)
		if cost <= 0 {
			continue
		}
		// Skip sessions registered under a non-Claude CLI (e.g. Antigravity 3P
		// running Claude models draws from antigravity:3p, not Claude Code),
		// even if the session ran inside a runner worktree or appeared in a
		// non-Claude job's session_ids.
		if nonClaude[[2]string{machine, session}] {
			continue
		}
		if list, ok := bySess[session]; ok {
			id := jobOf(list, hour)
			// A runner job's session (main or Claude helper) reports its hours
			// like any other, and the job's own cost_usd is the same dollars:
			// count them once, here, as the job's, and leave the session out of
			// the CLI part and out of autoShare (the job is already automation's).
			g := get(hour)
			g.cost += cost
			g.auto += cost
			g.jobs += cost
			key := fmt.Sprintf("job:%d", id)
			g.sources[key] += cost
			if hour >= from && hour < to {
				// Aggregate by (session, hour, model) before baseline
				// escalation attribution so attribution is completely
				// independent of SQL row order and multi-machine splits.
				jobModelHours[jobModelHourKey{session: session, hour: hour, model: model}] += cost
				if g.jobSessions == nil {
					g.jobSessions = map[string]bool{}
				}
				g.jobSessions[key] = true
			}
			continue
		}
		get(hour).cost += cost
		get(hour).machines[machine] += cost
		if hour < from || hour >= to {
			continue
		}
		k := sessKey{machine, session}
		bySession[k] = append(bySession[k], sessHour{hour, cost, model})
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// Inside the window, runner-job hours also populate guardBaseline's session
	// and model baselines. Claim-time escalated Claude model rows keep their
	// dollar spend in g.auto/g.sources for daily checks, while guardBaseline
	// excludes only the escalated share from hour, session, and model baselines.
	for k, cost := range jobModelHours {
		list := bySess[k.session]
		g := get(k.hour)
		key := fmt.Sprintf("job:%d", jobOf(list, k.hour))
		if excluded := raisedExcludedCost(k.session, list, k.hour, k.model, cost); excluded > 0 {
			g.addEscalated(key, excluded)
			if rem := cost - excluded; rem > 1e-9 {
				g.models[k.model] += rem
			}
		} else {
			g.models[k.model] += cost
		}
	}
	hourMS := time.Hour.Milliseconds()
	for k, list := range bySession {
		owners, sid, err := s.sessionOwners(ctx, uid, k.machine, k.session, to)
		if err != nil {
			return nil, err
		}
		if sid == 0 {
			continue
		}
		key := fmt.Sprintf("session:%d", sid)
		for _, sh := range list {
			share := owners.autoShare(sh.hour, sh.hour+hourMS)
			if share <= 0 {
				continue
			}
			g := get(sh.hour)
			g.auto += sh.cost * share
			g.sources[key] += sh.cost * share
			g.models[sh.model] += sh.cost * share
		}
	}
	for _, j := range jobs {
		start, end := j.start, j.end
		cost := j.cost - sessCost[j.id]
		if cost <= 0 {
			continue
		}
		end = max(end, start+1)
		key := fmt.Sprintf("job:%d", j.id)
		// Of an escalated job only the main driver ran on the escalated model:
		// what the hours don't cover of its helpers' cost is usual spend.
		raised := 0.0
		if j.escalatedModel != "" {
			raised = 1 - min(cost, max(j.helperCost-helperCost[j.id], 0))/cost
		}
		for h := start - start%hourMS; h < end; h += hourMS {
			if h < first || h >= before {
				continue
			}
			part := cost * spanOverlap(h, h+hourMS, start, end) / float64(end-start)
			g := get(h)
			g.cost += part
			g.auto += part
			g.jobs += part
			g.sources[key] += part
			if raised > 0 && h >= from && h < to {
				g.addEscalated(key, part*raised)
			}
		}
	}
	return out, nil
}

// guardJob is a runner job that ran Claude (main driver and/or Claude helpers)
// for automation.
type guardJob struct {
	id, start, end int64
	cost           float64
	helperCost     float64  // the part of cost its Claude helpers reported
	sessions       []string // all Claude CLI session ids (main + helpers)
	helperSessions []string // those of sessions known to be helpers'
	model          string   // job's configured main Claude model
	escalatedModel string   // claim-time escalated Claude model: keep cost, don't pollute baseline models
}

// guardJobClaudeFields extracts the Claude-only reported cost (USD) and all
// Claude CLI session IDs, and which part of each is the Claude helpers', from
// the SQL-projected fields of a runner job (avoiding transferring/parsing large
// input prompts or result answers/findings).
// Non-Claude jobs (e.g. gateway, antigravity) only contribute their Claude
// helper costs and Claude helper session IDs, never their main driver's
// tokens.cost_usd or non-Claude session_id. A reused helper run counts too: the
// runner carries no cost over from the run it reuses (reuse() leaves cost_usd
// at 0), so its cost_usd is only the second reads this job ran on it.
func guardJobClaudeFields(cli, helpersCLI string, tokensCost float64, sessionID, sessionIDsJSON, helperSessionIDsJSON, helpersJSON string) (cost, helperCost float64, sessions, helperSessions []string) {
	helpersClaude := helpersCLI == "claude" || (helpersCLI == "" && (helpersJSON != "" || helperSessionIDsJSON != ""))
	if cli == "claude" && tokensCost > 0 {
		cost += tokensCost
	}
	if helpersClaude && helpersJSON != "" {
		var helpers []struct {
			CostUSD float64 `json:"cost_usd"`
		}
		if json.Unmarshal([]byte(helpersJSON), &helpers) == nil {
			for _, h := range helpers {
				if h.CostUSD > 0 {
					helperCost += h.CostUSD
				}
			}
		}
		cost += helperCost
	}
	mainID := strings.TrimSpace(sessionID)
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !seen[id] {
			seen[id] = true
			sessions = append(sessions, id)
		}
	}
	if cli == "claude" {
		add(mainID)
	}
	if (cli == "claude" || helpersClaude) && sessionIDsJSON != "" {
		var ids []string
		if json.Unmarshal([]byte(sessionIDsJSON), &ids) == nil {
			for _, id := range ids {
				if cli != "claude" && strings.TrimSpace(id) == mainID && mainID != "" {
					continue
				}
				add(id)
			}
		}
	}
	if helpersClaude && helperSessionIDsJSON != "" {
		var ids []string
		if json.Unmarshal([]byte(helperSessionIDsJSON), &ids) == nil {
			for _, id := range ids {
				if cli != "claude" && strings.TrimSpace(id) == mainID && mainID != "" {
					continue
				}
				add(id)
				if id = strings.TrimSpace(id); id != "" && id != mainID {
					helperSessions = append(helperSessions, id)
				}
			}
		}
	}
	return cost, helperCost, sessions, helperSessions
}

// sqlGuardFinishedRunnerJob matches the partial index predicate of
// runner_jobs_prune (0297_sqlite_contention_and_doctor_indexes.sql) so
// finished_at range predicates use the index instead of scanning runner_jobs.
const sqlGuardFinishedRunnerJob = `state NOT IN ('queued', 'running') AND finished_at IS NOT NULL`

// sqlGuardClaudeRunnerJob is the shared SQL predicate selecting runner_jobs
// rows that ran Claude as their main driver and/or via Claude helpers
// (used identically by guardJobs, RunGuardWatch, and guardSpend). json_valid
// guards every json_extract so malformed or empty result/input columns never
// abort the query.
const sqlGuardClaudeRunnerJob = `(cli = 'claude' OR (json_valid(result) AND (json_extract(result, '$.helpers') IS NOT NULL OR json_extract(result, '$.helper_session_ids') IS NOT NULL OR json_extract(result, '$.session_ids') IS NOT NULL)) OR (json_valid(input) AND json_extract(input, '$.helpers.cli') = 'claude'))`

// sqlGuardJobsQuery selects automation's finished Claude runner jobs in a time
// window. +owner_id prevents SQLite's planner (without ANALYZE) from choosing
// runner_jobs_owner(owner_id, id) over runner_jobs_prune(finished_at) on
// single-owner instances. Non-Claude escalations (e.g. Antigravity) run outside
// the Claude Code quota pool (WP-2403), so escalatedModel tracks Claude-CLI
// claim-time escalations only.
const sqlGuardJobsQuery = `SELECT id, coalesce(runner_id, 0), cli, started_at, finished_at, ` + sqlGuardJobFields + `,
	CASE WHEN cli = 'claude' AND json_valid(input) THEN coalesce(CAST(json_extract(input, '$.model') AS TEXT), '') ELSE '' END,
	CASE WHEN cli = 'claude' AND json_valid(input) AND coalesce(json_extract(input, '$.escalated_reason'), '') != '' THEN coalesce(CAST(json_extract(input, '$.model') AS TEXT), '') ELSE '' END
	FROM runner_jobs
	WHERE ` + sqlGuardFinishedRunnerJob + ` AND finished_at >= ? AND finished_at <= ?
	AND owner_id = ? AND kind IN (?,?,?) AND source != 'manual'
	AND ` + sqlGuardClaudeRunnerJob + `
	AND started_at IS NOT NULL AND started_at < ?`

// sqlGuardJobFields projects only the small JSON subfields needed by
// guardJobClaudeFields, avoiding transferring full input prompts and audit
// result answers/findings from SQLite.
const sqlGuardJobFields = `
	CASE WHEN json_valid(input) THEN coalesce(CAST(json_extract(input, '$.helpers.cli') AS TEXT), '') ELSE '' END,
	CASE WHEN json_valid(result) THEN coalesce(CAST(json_extract(result, '$.tokens.cost_usd') AS REAL), 0) ELSE 0 END,
	CASE WHEN json_valid(result) THEN coalesce(CAST(json_extract(result, '$.session_id') AS TEXT), '') ELSE '' END,
	CASE WHEN json_valid(result) THEN coalesce(CAST(json_extract(result, '$.session_ids') AS TEXT), '') ELSE '' END,
	CASE WHEN json_valid(result) THEN coalesce(CAST(json_extract(result, '$.helper_session_ids') AS TEXT), '') ELSE '' END,
	CASE WHEN json_valid(result) THEN coalesce(CAST(json_extract(result, '$.helpers') AS TEXT), '') ELSE '' END`

// jobWorktreeOf reads a cwd in a runner job's worktree: the job's id and the
// directory the worktree is in (slash-separated), from a work/job<ID>-<n>
// directory, as a runner names its jobs' checkouts in its work directory
// (<cache>/work, whatever the cache dir is). id is 0 for any other path.
// Whether the job ran there is the caller's to check: a path is only a name.
func jobWorktreeOf(cwd string) (id int64, workDir string) {
	parts := strings.Split(strings.ReplaceAll(cwd, `\`, "/"), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] != "work" || !isJobWorktreeName(parts[i+1]) {
			continue
		}
		id, _, _ := strings.Cut(strings.TrimPrefix(parts[i+1], "job"), "-")
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && n > 0 {
			return n, strings.Join(parts[:i+1], "/")
		}
	}
	return 0, ""
}

// workDirTail is dir's last two elements, such as wp/work for /var/wp/work:
// what is left of a runner's work directory when the path a CLI recorded
// went through a symlink or was resolved (/private/var for /var).
func workDirTail(dir string) string {
	dir = path.Clean(strings.ReplaceAll(dir, `\`, "/"))
	i := strings.LastIndex(dir, "/")
	if i <= 0 {
		return dir
	}
	return dir[strings.LastIndex(dir[:i], "/")+1:]
}

// inJobWorkDir reports whether dir, the directory a session's job worktree
// is in, is the work directory of the job's runner: the one it reported
// (reported, "" for a runner too old to report one), also when reached
// through a symlink or resolved, or the default cache layout,
// .../runner/work, which every runner used before it reported one. The
// caller has checked the session ran on the runner's machine, so the
// directory's last two elements decide it: ~/work/job12-3 is not a runner's.
func inJobWorkDir(dir, reported string) bool {
	tail := workDirTail(dir)
	return strings.EqualFold(tail, "runner/work") || reported != "" && tail == workDirTail(reported)
}

// guardRunner is what guardJobs knows of one of the owner's runners: the
// work directory it reported and the names a session on its machine is
// recorded under, its name (the host name unless --name gave another) and
// its host name.
type guardRunner struct {
	workDir  string
	machines []string
}

// guardRunners is uid's runners by id.
func (s *Service) guardRunners(ctx context.Context, uid int64) (map[int64]guardRunner, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, name, hostname, work_dir FROM runners WHERE owner_id = ?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]guardRunner{}
	for rows.Next() {
		var id int64
		var name, host, work string
		if err := rows.Scan(&id, &name, &host, &work); err != nil {
			return nil, err
		}
		r := guardRunner{workDir: work}
		for _, m := range []string{name, host} {
			if m != "" {
				r.machines = append(r.machines, m)
			}
		}
		out[id] = r
	}
	return out, rows.Err()
}

// guardSessionMachines is the machines uid's sessions were recorded on, by
// session id, for the sessions in sessions.
func (s *Service) guardSessionMachines(ctx context.Context, uid int64, sessions []string) (map[string][]string, error) {
	out := map[string][]string{}
	for start := 0; start < len(sessions); start += 500 {
		chunk := sessions[start:min(start+500, len(sessions))]
		qargs := make([]any, 0, 1+len(chunk))
		qargs = append(qargs, uid)
		for _, sess := range chunk {
			qargs = append(qargs, sess)
		}
		// #nosec G202 -- only ? placeholders are joined; values are bound
		rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT session, machine FROM usage_sessions
			WHERE user_id = ? AND machine != '' AND session IN (`+placeholders(len(chunk))+`)`, qargs...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var sess, machine string
			if err := rows.Scan(&sess, &machine); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[sess] = append(out[sess], machine)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// guardNonClaudeSessionsWith returns the set of (machine, cli_id) sessions
// registered under a non-Claude CLI (e.g. antigravity, codex, opencode, cursor)
// that do not draw from the Claude Code quota pool, bounded to sessions still
// open or seen at or after since.
func guardNonClaudeSessionsWith(ctx context.Context, q queryer, uid, since int64) (map[[2]string]bool, error) {
	// Split open vs recently-seen branches via UNION so SQLite uses covering
	// partial indexes agent_sessions_user_nonclaude_open and
	// agent_sessions_user_nonclaude_seen instead of scanning every historical
	// session row for uid (WP-2999).
	rows, err := q.QueryContext(ctx, `SELECT machine, cli_id FROM agent_sessions WHERE user_id = ? AND cli != '' AND cli != 'claude' AND ended_at IS NULL
		UNION
		SELECT machine, cli_id FROM agent_sessions WHERE user_id = ? AND cli != '' AND cli != 'claude' AND last_seen_at >= ?`, uid, uid, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[[2]string]bool{}
	for rows.Next() {
		var machine, cliID string
		if err := rows.Scan(&machine, &cliID); err != nil {
			return nil, err
		}
		out[[2]string{machine, cliID}] = true
	}
	return out, rows.Err()
}

// guardJobs is automation's runner jobs that used Claude (main driver or Claude
// helpers) overlapping [first, before), with all linked Claude session IDs
// (recorded on the job result or matched via legacy runner worktree cwd).
func (s *Service) guardJobs(ctx context.Context, uid, first, before int64) ([]guardJob, error) {
	// Bound finished_at to before + 24h (no runner job exceeds 24h) so SQLite
	// performs a tight range scan on runner_jobs_guard_window instead of
	// scanning all subsequent days up to now (WP-2999).
	finishedCap := before + 24*time.Hour.Milliseconds()
	rows, err := s.db.R.QueryContext(ctx, sqlGuardJobsQuery,
		first, finishedCap, uid, JobAgent, JobReview, JobAudit, before)
	if err != nil {
		return nil, err
	}
	var out []guardJob
	byID := map[int64]int{}
	runnerOf := map[int64]int64{}
	mainOf := map[int64]string{}
	for rows.Next() {
		var id, runner, start, end int64
		var cli, helpersCLI, sessionID, sessionIDsJSON, helperSessionIDsJSON, helpersJSON string
		var tokensCost float64
		var jobModel, escalatedModel string
		if err := rows.Scan(&id, &runner, &cli, &start, &end, &helpersCLI, &tokensCost, &sessionID, &sessionIDsJSON, &helperSessionIDsJSON, &helpersJSON, &jobModel, &escalatedModel); err != nil {
			_ = rows.Close()
			return nil, err
		}
		cost, helperCost, sessions, helperSessions := guardJobClaudeFields(cli, helpersCLI, tokensCost, sessionID, sessionIDsJSON, helperSessionIDsJSON, helpersJSON)
		byID[id] = len(out)
		runnerOf[id] = runner
		mainOf[id] = sessionID
		out = append(out, guardJob{id: id, start: start, end: end, cost: cost, helperCost: helperCost, sessions: sessions, helperSessions: helperSessions, model: jobModel, escalatedModel: escalatedModel})
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	// Older runners recorded no helper session ids, only the main driver's
	// session_id, so a job's helper sessions are found where they ran: in
	// that job's worktree, in the work directory of the runner that took it
	// (inJobWorkDir), on that runner's machine. A session's machine is what
	// WAYPOINT_MACHINE or the host name said where its usage was read, which
	// need not be the runner's --name, so the machines the job's own recorded
	// sessions (its main session too, whatever its CLI) were read on count as
	// the runner's too. A job<J>-<n> directory elsewhere, or on another
	// machine, is not the job's. The SQL only narrows to paths with a
	// job<...> segment.
	runners, err := s.guardRunners(ctx, uid)
	if err != nil {
		return nil, err
	}
	var recorded []string
	for _, j := range out {
		recorded = append(recorded, j.sessions...)
		if m := mainOf[j.id]; m != "" {
			recorded = append(recorded, m)
		}
	}
	slices.Sort(recorded)
	sessMachines, err := s.guardSessionMachines(ctx, uid, slices.Compact(recorded))
	if err != nil {
		return nil, err
	}
	machinesOf := func(idx int) []string {
		ms := slices.Clone(runners[runnerOf[out[idx].id]].machines)
		ms = append(ms, sessMachines[mainOf[out[idx].id]]...)
		for _, sess := range out[idx].sessions {
			ms = append(ms, sessMachines[sess]...)
		}
		return ms
	}
	// Split NULL vs bounded last_at via UNION so SQLite uses
	// usage_sessions_user_null_last and usage_sessions_last instead of
	// scanning every historical usage_sessions row for uid (WP-2999).
	sinceUsage := first - 24*time.Hour.Milliseconds()
	srows, err := s.db.R.QueryContext(ctx, `SELECT machine, session, cwd FROM usage_sessions
		WHERE user_id = ? AND last_at >= ? AND (instr(cwd, '/job') > 0 OR instr(cwd, '\job') > 0)
		UNION
		SELECT machine, session, cwd FROM usage_sessions
		WHERE user_id = ? AND last_at IS NULL AND (instr(cwd, '/job') > 0 OR instr(cwd, '\job') > 0)`,
		uid, sinceUsage, uid)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	machines := map[int][]string{}
	for srows.Next() {
		var machine, sess, cwd string
		if err := srows.Scan(&machine, &sess, &cwd); err != nil {
			return nil, err
		}
		jid, dir := jobWorktreeOf(cwd)
		idx, ok := byID[jid]
		if !ok || sess == "" || slices.Contains(out[idx].sessions, sess) {
			continue
		}
		if _, ok := machines[idx]; !ok {
			machines[idx] = machinesOf(idx)
		}
		onRunner := slices.ContainsFunc(machines[idx], func(m string) bool { return strings.EqualFold(m, machine) })
		if onRunner && inJobWorkDir(dir, runners[runnerOf[jid]].workDir) {
			out[idx].sessions = append(out[idx].sessions, sess)
			if mainOf[jid] != "" {
				out[idx].helperSessions = append(out[idx].helperSessions, sess)
			}
		}
	}
	return out, srows.Err()
}

// sessionOwner is who a session worked for from at on.
type sessionOwner struct {
	at   int64
	auto bool
}

// ownerLine is who a session worked for over time.
type ownerLine []sessionOwner

// sessionOwners is who the session worked for over time, from its prompts;
// sid is its agent_sessions id (0: Waypoint never heard of it).
func (s *Service) sessionOwners(ctx context.Context, uid int64, machine, cliID string, before int64) (ownerLine, int64, error) {
	var sid int64
	err := s.db.R.QueryRowContext(ctx, `SELECT id FROM agent_sessions WHERE user_id = ? AND machine = ? AND cli_id = ?`, uid, machine, cliID).Scan(&sid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var started int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM autopilot_steps WHERE next_session = ?`, sid).Scan(&started); err != nil {
		return nil, 0, err
	}
	line := ownerLine{{at: math.MinInt64, auto: started > 0}}
	rows, err := s.db.R.QueryContext(ctx, `SELECT detail, data, typed_kind, created_at FROM session_events WHERE session_id = ? AND kind = 'prompt' AND created_at < ? ORDER BY created_at, id`, sid, before)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var detail, data, typed string
		var at int64
		if err := rows.Scan(&detail, &data, &typed, &at); err != nil {
			return nil, 0, err
		}
		// Full prompt text when the excerpt is shorter: a wrapped wakeup's
		// header can lie past it (audit 5090.1 / 5246.1).
		text, _ := parsePromptEventData(detail, data)
		auto, ok := promptOwner(text, typed)
		if !ok || auto == line[len(line)-1].auto {
			continue
		}
		line = append(line, sessionOwner{at: at, auto: auto})
	}
	return line, sid, rows.Err()
}

// promptOwner says whether a prompt event is automation's (auto) or a
// person's; ok false when it keeps whoever came before it. Who typed it is
// what its hook recognised (typed, recogniseTyped), not how it reads.
func promptOwner(detail, typed string) (auto, ok bool) {
	switch {
	case typedAuto(typed):
		return true, true
	case typedByWaypointAlone(typed), isHarnessPrompt(pasteText(detail)):
		return false, false
	}
	return false, true
}

// autoShare is the share of [a, b) the session worked for automation.
func (l ownerLine) autoShare(a, b int64) float64 {
	if len(l) == 0 || b <= a {
		return 0
	}
	auto := 0.0
	for i, o := range l {
		end := int64(math.MaxInt64)
		if i+1 < len(l) {
			end = l[i+1].at
		}
		if o.auto {
			auto += spanOverlap(a, b, o.at, end)
		}
	}
	return auto / float64(b-a)
}

func splitSourceKey(key string) (string, int64) {
	kind, id, _ := strings.Cut(key, ":")
	var n int64
	_, _ = fmt.Sscan(id, &n)
	return kind, n
}

// guardSources names automation's ten biggest sources.
func (s *Service) guardSources(ctx context.Context, c *QuotaGuardCheck, srcs map[string]*QuotaGuardSource) error {
	list := make([]*QuotaGuardSource, 0, len(srcs))
	for _, v := range srcs {
		if v.Points >= 0.05 {
			list = append(list, v)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Points != list[j].Points {
			return list[i].Points > list[j].Points
		}
		return list[i].ID < list[j].ID
	})
	if len(list) > 10 {
		list = list[:10]
	}
	for _, v := range list {
		var err error
		switch v.Kind {
		case "session":
			var title, repo, issue string
			err = s.db.R.QueryRowContext(ctx, `SELECT x.title, x.repo, coalesce(p.key || '-' || i.number, '') FROM agent_sessions x
				LEFT JOIN issues i ON i.id = x.issue_id LEFT JOIN projects p ON p.id = i.project_id WHERE x.id = ?`, v.ID).Scan(&title, &repo, &issue)
			v.Title = strings.Join(nonEmpty(issue, title, repo), " · ")
		case "job":
			err = s.db.R.QueryRowContext(ctx, `SELECT kind || ': ' || title FROM runner_jobs WHERE id = ?`, v.ID).Scan(&v.Title)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		v.Points, v.Over, v.CostUSD = round1(v.Points), round1(v.Over), round2(v.CostUSD)
		c.Sources = append(c.Sources, *v)
	}
	return nil
}

func nonEmpty(parts ...string) []string {
	out := parts[:0]
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

// guardEarlySpend lists use-what's-left starts in the window made before
// the week's last spendEnd hours (with a little slack for the reading the
// sweep went by).
func (s *Service) guardEarlySpend(ctx context.Context, uid int64, c *QuotaGuardCheck, weeks []*quota.Line, spendEnd float64) error {
	rows, err := s.db.R.QueryContext(ctx, `SELECT st.created_at, coalesce(p.key || '-' || i.number, '') FROM autopilot_steps st
		LEFT JOIN issues i ON i.id = st.next_issue LEFT JOIN projects p ON p.id = i.project_id WHERE st.user_id = ? AND st.spend = 1 AND st.created_at >= ? AND st.created_at < ? ORDER BY st.created_at`, uid, c.From.UnixMilli(), c.To.UnixMilli())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		var key string
		if err := rows.Scan(&at, &key); err != nil {
			return err
		}
		w, _, ok := guardActiveLineAt(weeks, at)
		if !ok {
			for _, x := range weeks {
				if at >= x.Start && at < x.Reset {
					w = x
				}
			}
		}
		if w == nil {
			continue
		}
		left := time.Duration(w.Reset-at) * time.Millisecond
		if left > time.Duration(spendEnd*float64(time.Hour))+quotaGuardSpendSlack {
			c.EarlySpend = append(c.EarlySpend, QuotaGuardStart{At: msTime(at).UTC(), Issue: key, HoursLeft: round1(left.Hours())})
		}
	}
	return rows.Err()
}
