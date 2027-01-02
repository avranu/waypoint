package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core/quota"
	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// Waypoint's defaults (WP-ADR9 has the numbers behind them).
const (
	// DefaultAutopilotHourlyUSD: person-wide Claude Code spend in the last hour,
	// at list price. Normal active hours: p50 $11, p99 $127 with X6, $75 only 6 of 219.
	DefaultAutopilotHourlyUSD = 75.0
	// DefaultAutopilotWeekAhead: points of the week's quota its use may run
	// ahead of an even pace (elapsed share of the week × 100).
	DefaultAutopilotWeekAhead = 15.0
	// DefaultAutopilotWeekMax: the week's use at which it always pauses,
	// leaving the rest for the person's own sessions.
	DefaultAutopilotWeekMax = 90.0
	// DefaultAutopilotWeekEnd: the week's last hours, before it resets, in
	// which the week and five-hour ceilings ramp linearly from their caps up
	// to 100% and the spend-left planner may use remaining quota: outside this
	// window the caps hold strictly.
	DefaultAutopilotWeekEnd = 12.0
	// DefaultAutopilotFiveHourMax: the five-hour window's use at which it
	// pauses until the window resets.
	DefaultAutopilotFiveHourMax = 90.0
	// DefaultAutopilotGrace: seconds between a finished Stop and the clear,
	// for a person who is there to keep the session.
	DefaultAutopilotGrace = 60
	// DefaultAutopilotMerge: wait for an unmerged pull request only when the
	// next task builds on it.
	DefaultAutopilotMerge = MergeWaitAuto
	// DefaultAutopilotDeferred: wp ship from an Opus or Fable session first
	// offers the tasks it filed meanwhile (WP-1858).
	DefaultAutopilotDeferred = true
	// DefaultAutopilotReview: no adversarial review round before moving a
	// session on, unless the person turns it on (WP-285).
	DefaultAutopilotReview = false
	// DefaultReviewPrompt is the review round's prompt when the person set
	// none: short, so the round costs the review and not a briefing. The
	// round runs before the task's pull request opens, so it ends with wp
	// ship (WP-688, WP-689, WP-1370: --pr is the same as plain wp ship).
	DefaultReviewPrompt = "Run an adversarial review. Assess and fix any legitimate issues it finds that are consistent with our codebase and goals. " +
		"If there are any findings, comments, data, or unrelated issues found, file them in waypoint so they aren't lost when the session is over. " +
		"When you're done, run `wp ship`."
	// wp688ReviewPrompt was the default from WP-688 to WP-1370, which asked
	// for --pr; saved with it gets the default too.
	wp688ReviewPrompt = "Run an adversarial review. Assess and fix any legitimate issues it finds that are consistent with our codebase and goals. " +
		"If there are any findings, comments, data, or unrelated issues found, file them in waypoint so they aren't lost when the session is over. " +
		"When you're done, run `wp ship --pr`."
	// legacyReviewPrompt was the default before WP-689: a person's settings
	// saved with it get the default as it is now.
	legacyReviewPrompt = "Run an adversarial review on this change, and correct any issues that are discovered."
	// wp689ReviewPrompt was WP-689's default, from before wp ship said what
	// it wants (--pr); saved with it gets the default too.
	wp689ReviewPrompt = "Run an adversarial review. Assess and fix any legitimate issues it finds that are consistent with our codebase and goals. " +
		"If there are any findings, comments, data, or unrelated issues found, file them in waypoint so they aren't lost when the session is over. " +
		"When you're done, run `wp ship`."
	// maxReviewPrompt: the longest review prompt a person can set.
	maxReviewPrompt = 2000
	// maxReviewJobPrompt: the longest prompt a review job types, room for an
	// audit's every finding at the most it stores of each (WP-769).
	maxReviewJobPrompt = 512 << 10
	// DefaultAutopilotPerHour: tasks it starts in one project in an hour;
	// more wait for the hour to roll on (the loop guard of WP-ADR12).
	DefaultAutopilotPerHour = 8
	// DefaultAutopilotMergeWaitHours: the longest a task waits for a merge
	// the merge policy holds it for.
	DefaultAutopilotMergeWaitHours = 3
	// DefaultAutopilotAtOnce: autopilot sessions running in one project at a
	// time (WP-ADR72), a person's own sessions at a task counted with them
	// (WP-1079). 0: no limit on moving a finished session on, and the sweep
	// starts none of its own.
	DefaultAutopilotAtOnce = 1
)

// Merge policies: when the next task waits for the last one's pull request.
const (
	MergeWaitAuto   = "auto"
	MergeWaitAlways = "always"
	MergeWaitNever  = "never"
)

// AutopilotLimits are the settings a person can set, for all their projects
// or one. A nil field inherits: a project's from the person's defaults,
// those from Waypoint's. 0 turns a limit off.
type AutopilotLimits struct {
	MaxHourlyUSD *float64 `json:"max_hourly_usd,omitempty"`
	WeekAhead    *float64 `json:"week_ahead,omitempty"`
	WeekMax      *float64 `json:"week_max,omitempty"`
	WeekEndHours *float64 `json:"week_end_hours,omitempty"`
	FiveHourMax  *float64 `json:"five_hour_max,omitempty"`
	Merge        *string  `json:"merge,omitempty"`
	GraceSeconds *int     `json:"grace_seconds,omitempty"`
	// Deferred: a ship by an Opus or Fable session stops once to list the
	// tasks it filed meanwhile that are ready, for it to do with the change
	// (WP-1858, deferred.go).
	Deferred *bool `json:"deferred,omitempty"`
	// Review: before moving a session on, compact it and ask it for an
	// adversarial review of its finished task (WP-285); ReviewPrompt is
	// what it is asked ("" or unset: DefaultReviewPrompt).
	Review       *bool   `json:"review,omitempty"`
	ReviewPrompt *string `json:"review_prompt,omitempty"`
	// ReviewSkip: whether review triage may skip the review of low-risk
	// changes (WP-692): on, shadow (record only) or off.
	ReviewSkip *string `json:"review_skip,omitempty"`
	// ReviewText is the reviewer's brief for review rounds ("" or unset:
	// DefaultReviewText) and ReviewModel who reviews: auto, session, or a
	// model as cli/model (WP-1320, review_profile.go).
	ReviewText  *string `json:"review_text,omitempty"`
	ReviewModel *string `json:"review_model,omitempty"`

	// Which tasks it takes (WP-284, WP-ADR49): every criterion set must
	// hold. "" or 0 or false leaves a criterion off.
	MinPriority   *string `json:"min_priority,omitempty"`    // low, medium, high or urgent
	DueWithinDays *int    `json:"due_within_days,omitempty"` // due within so many days (or overdue)
	Approved      *bool   `json:"approved,omitempty"`        // a person wrote or approved the task (is:approved)
	Planned       *bool   `json:"planned,omitempty"`         // a plan or a ready prep exists (is:planned)
	Query         *string `json:"query,omitempty"`           // a WQL query the tasks must also match

	// Pace (WP-284): how often it starts tasks in a project.
	PerHour        *int    `json:"per_hour,omitempty"`         // starts in an hour: the loop guard, never off
	PerDay         *int    `json:"per_day,omitempty"`          // starts in the person's calendar day
	SpacingMinutes *int    `json:"spacing_minutes,omitempty"`  // least time between two starts
	AtOnce         *int    `json:"at_once,omitempty"`          // sessions under way at a time: autopilot's, and a person's own at a task
	MergeWaitHours *int    `json:"merge_wait_hours,omitempty"` // the longest the merge policy holds a task
	Hours          *string `json:"hours,omitempty"`            // "09:00-17:00": when it may start tasks ("" any time)
	Days           *string `json:"days,omitempty"`             // "mon-fri": on which days ("" every day)

	// Use what's left at the week's end (WP-262), for all the person's
	// projects at once: over the week's last week_end_hours, start sessions
	// past at_once, up to SpendAtOnce across projects, paced to use the
	// week's quota up by its reset (autopilot_spend.go).
	SpendLeft   *bool `json:"spend_left,omitempty"`
	SpendAtOnce *int  `json:"spend_at_once,omitempty"`

	// Model chooses which harness/model picks up autopilot's own tasks (WP-2241):
	// e.g. "t3/antigravity/gemini-4-neon" (default), "claude", "claude/sonnet".
	Model *string `json:"model,omitempty"`
}

// over lays o's set fields over l.
func (l AutopilotLimits) over(o AutopilotLimits) AutopilotLimits {
	lay(&l.MaxHourlyUSD, o.MaxHourlyUSD)
	lay(&l.WeekAhead, o.WeekAhead)
	lay(&l.WeekMax, o.WeekMax)
	lay(&l.WeekEndHours, o.WeekEndHours)
	lay(&l.FiveHourMax, o.FiveHourMax)
	lay(&l.Merge, o.Merge)
	lay(&l.GraceSeconds, o.GraceSeconds)
	lay(&l.Deferred, o.Deferred)
	lay(&l.Review, o.Review)
	lay(&l.ReviewPrompt, o.ReviewPrompt)
	lay(&l.ReviewSkip, o.ReviewSkip)
	lay(&l.ReviewText, o.ReviewText)
	lay(&l.ReviewModel, o.ReviewModel)
	lay(&l.MinPriority, o.MinPriority)
	lay(&l.DueWithinDays, o.DueWithinDays)
	lay(&l.Approved, o.Approved)
	lay(&l.Planned, o.Planned)
	lay(&l.Query, o.Query)
	lay(&l.PerHour, o.PerHour)
	lay(&l.PerDay, o.PerDay)
	lay(&l.SpacingMinutes, o.SpacingMinutes)
	lay(&l.AtOnce, o.AtOnce)
	lay(&l.MergeWaitHours, o.MergeWaitHours)
	lay(&l.Hours, o.Hours)
	lay(&l.Days, o.Days)
	lay(&l.SpendLeft, o.SpendLeft)
	lay(&l.SpendAtOnce, o.SpendAtOnce)
	lay(&l.Model, o.Model)
	return l
}

func lay[T any](dst **T, v *T) {
	if v != nil {
		*dst = v
	}
}

func ptrOf[T any](v T) *T { return &v }

// waypointAutopilotDefaults has every field set.
func waypointAutopilotDefaults() AutopilotLimits {
	return AutopilotLimits{MaxHourlyUSD: ptrOf(DefaultAutopilotHourlyUSD), WeekAhead: ptrOf(DefaultAutopilotWeekAhead), WeekMax: ptrOf(DefaultAutopilotWeekMax),
		WeekEndHours: ptrOf(DefaultAutopilotWeekEnd), FiveHourMax: ptrOf(DefaultAutopilotFiveHourMax), Merge: ptrOf(DefaultAutopilotMerge), GraceSeconds: ptrOf(DefaultAutopilotGrace),
		Deferred: ptrOf(DefaultAutopilotDeferred), Review: ptrOf(DefaultAutopilotReview), ReviewPrompt: ptrOf(DefaultReviewPrompt), ReviewSkip: ptrOf(DefaultReviewSkip),
		ReviewText: ptrOf(""), ReviewModel: ptrOf(ReviewModelAuto),
		MinPriority: ptrOf(""), DueWithinDays: ptrOf(0), Approved: ptrOf(false), Planned: ptrOf(false), Query: ptrOf(""),
		PerHour: ptrOf(DefaultAutopilotPerHour), PerDay: ptrOf(0), SpacingMinutes: ptrOf(0), AtOnce: ptrOf(DefaultAutopilotAtOnce), MergeWaitHours: ptrOf(DefaultAutopilotMergeWaitHours),
		Hours: ptrOf(""), Days: ptrOf(""), SpendLeft: ptrOf(false), SpendAtOnce: ptrOf(DefaultSpendAtOnce), Model: ptrOf(DefaultAutopilotModel)}
}

// reviewPrompt is the review round's prompt under these limits.
func (l AutopilotLimits) reviewPrompt() string {
	return ownReviewPrompt(valueOf(l.ReviewPrompt))
}

func (l AutopilotLimits) validate() error {
	pct := func(name string, v *float64) error {
		if v != nil && (math.IsNaN(*v) || *v < 0 || *v > 100) {
			return invalid("%s must be 0-100 (0 turns it off)", name)
		}
		return nil
	}
	if l.MaxHourlyUSD != nil && (math.IsNaN(*l.MaxHourlyUSD) || *l.MaxHourlyUSD < 0 || *l.MaxHourlyUSD > 100000) {
		return invalid("the hourly limit must be 0-100000 dollars (0 turns it off)")
	}
	if err := pct("week_ahead", l.WeekAhead); err != nil {
		return err
	}
	if err := pct("week_max", l.WeekMax); err != nil {
		return err
	}
	if err := pct("five_hour_max", l.FiveHourMax); err != nil {
		return err
	}
	if l.WeekEndHours != nil && (math.IsNaN(*l.WeekEndHours) || *l.WeekEndHours < 0 || *l.WeekEndHours > 168) {
		return invalid("week_end_hours must be 0-168 (0: the week ceiling holds to the end)")
	}
	if l.Merge != nil {
		switch *l.Merge {
		case MergeWaitAuto, MergeWaitAlways, MergeWaitNever:
		default:
			return invalid("merge must be auto, always or never")
		}
	}
	if l.ReviewSkip != nil {
		switch *l.ReviewSkip {
		case ReviewSkipOn, ReviewSkipShadow, ReviewSkipOff:
		default:
			return invalid("review_skip must be on, shadow or off")
		}
	}
	if err := l.validateReviewProfile(); err != nil {
		return err
	}
	if l.Model != nil && strings.TrimSpace(*l.Model) != "" {
		if _, err := ParseAutopilotModel(*l.Model); err != nil {
			return err
		}
	}
	if l.SpendAtOnce != nil && (*l.SpendAtOnce < 1 || *l.SpendAtOnce > 20) {
		return invalid("spend_at_once must be 1-20")
	}
	if l.GraceSeconds != nil && (*l.GraceSeconds < 0 || *l.GraceSeconds > 3600) {
		return invalid("the grace period must be 0-3600 seconds")
	}
	if l.ReviewPrompt != nil {
		p := strings.TrimSpace(*l.ReviewPrompt)
		if utf8.RuneCountInString(p) > maxReviewPrompt {
			return invalid("the review prompt must be at most %d characters", maxReviewPrompt)
		}
		if strings.ContainsFunc(p, func(r rune) bool { return r != '\n' && unicode.IsControl(r) }) {
			return invalid("the review prompt can't hold tabs or other control characters")
		}
	}
	return l.validatePace()
}

// AutopilotProject is one project's autopilot as its person sees it.
type AutopilotProject struct {
	ProjectID   int64  `json:"project_id"`
	ProjectKey  string `json:"project_key"`
	ProjectName string `json:"project_name"`
	Enabled     bool   `json:"enabled"`
	// Limits: what this project sets itself; Effective: what applies.
	Limits    AutopilotLimits `json:"limits"`
	Effective AutopilotLimits `json:"effective"`
	// Criteria and Pace are the effective criteria and pace in words
	// (Criteria "": any ready task; WP-284).
	Criteria string `json:"criteria"`
	Pace     string `json:"pace"`
	// Steps: what autopilot is doing about this project's sessions now.
	Steps []*AutopilotStep `json:"steps"`
	// Sessions: the person's other open sessions in it, busy or idle
	// (WP-307), for the page to show what they do and start one.
	Sessions []*AutopilotOpenSession `json:"sessions"`
}

// AutopilotOverview is the Autopilot tab: the person's defaults, each
// project they can work in, the readings the limits look at, and how many
// summaries wait to be read.
type AutopilotOverview struct {
	Defaults       AutopilotLimits     `json:"defaults"`  // what the person set
	Effective      AutopilotLimits     `json:"effective"` // with Waypoint's defaults filled in
	Waypoint       AutopilotLimits     `json:"waypoint"`  // Waypoint's own
	Criteria       string              `json:"criteria"`  // the effective defaults' criteria in words
	Pace           string              `json:"pace"`      // and their pace
	Projects       []*AutopilotProject `json:"projects"`
	StepsTruncated bool                `json:"steps_truncated,omitempty"`
	Meter          *AutopilotMeter     `json:"meter"`
	Unreviewed     int                 `json:"unreviewed"`
	// Spend: the week's-end plan (WP-262).
	Spend *SpendPlan `json:"spend"`
}

// AutopilotQuotaPool is one provider quota pool's readings (Claude Code,
// Antigravity Gemini, Antigravity Claude & GPT, WP-2241).
type AutopilotQuotaPool struct {
	Pool          string     `json:"pool"`
	Label         string     `json:"label"`
	Active        bool       `json:"active,omitempty"`
	WeekPercent   *float64   `json:"week_percent,omitempty"`
	WeekEven      *float64   `json:"week_even,omitempty"`
	WeekResetsAt  *time.Time `json:"week_resets_at,omitempty"`
	WeekReset     *time.Time `json:"week_reset_at,omitempty"`
	WeekResetWas  *float64   `json:"week_reset_was,omitempty"`
	WeekCap       *float64   `json:"week_cap,omitempty"`
	FiveCap       *float64   `json:"five_cap,omitempty"`
	FiveHour      *float64   `json:"five_hour_percent,omitempty"`
	FiveResetsAt  *time.Time `json:"five_hour_resets_at,omitempty"`
	QuotaSampled  *time.Time `json:"quota_sampled_at,omitempty"`
	FiveSampled   *time.Time `json:"five_hour_sampled_at,omitempty"`
	QuotaStale    bool       `json:"quota_stale,omitempty"`
	QuotaUnknown  bool       `json:"quota_unknown,omitempty"`
	PausedBecause string     `json:"paused_because,omitempty"`
	PausedReason  string     `json:"paused_reason,omitempty"`
	QuotaHeld     string     `json:"quota_held,omitempty"`
}

// AutopilotMeter is what the limits read now.
type AutopilotMeter struct {
	HourlyUSD    float64    `json:"hourly_usd"`
	ActivePool   string     `json:"active_pool,omitempty"`
	WeekPercent  *float64   `json:"week_percent,omitempty"`
	WeekEven     *float64   `json:"week_even,omitempty"`
	WeekResetsAt *time.Time `json:"week_resets_at,omitempty"`
	// WeekReset: the allowance was reset part-way through the week, at this
	// time, from WeekResetWas percent; WeekEven runs from then.
	WeekReset     *time.Time `json:"week_reset_at,omitempty"`
	WeekResetWas  *float64   `json:"week_reset_was,omitempty"`
	WeekCap       *float64   `json:"week_cap,omitempty"` // the week ceiling now, by the default limits
	FiveCap       *float64   `json:"five_cap,omitempty"` // the five-hour ceiling now, likewise
	FiveHour      *float64   `json:"five_hour_percent,omitempty"`
	FiveResetsAt  *time.Time `json:"five_hour_resets_at,omitempty"`
	QuotaSampled  *time.Time `json:"quota_sampled_at,omitempty"`     // the week's reading
	FiveSampled   *time.Time `json:"five_hour_sampled_at,omitempty"` // the five-hour window's, recorded on its own
	QuotaStale    bool       `json:"quota_stale,omitempty"`
	QuotaUnknown  bool       `json:"quota_unknown,omitempty"`
	MeasuredAt    time.Time  `json:"measured_at"`
	PausedBecause string     `json:"paused_because,omitempty"` // the default limits' verdict now
	PausedReason  string     `json:"paused_reason,omitempty"`  // canonical pause category (hourly, quota_guard, five_hour, week, week_max, limit)
	// QuotaOffUntil: the person turned the quota limits off until then;
	// QuotaHeld is what they would pause for now if they were on.
	QuotaOffUntil *time.Time `json:"quota_off_until,omitempty"`
	QuotaHeld     string     `json:"quota_held,omitempty"`
	// GuardHold: the live quota guard holds automation back (WP-932); it
	// holds while the quota limits are off too, and lifts by wp report usage guard
	// lift or turning the guard off.
	GuardHold *GuardHold `json:"guard_hold,omitempty"`
	// Multi-pool quota readings and combined pacing across pools with fresh readings (WP-2241).
	Pools               []*AutopilotQuotaPool `json:"pools,omitempty"`
	CombinedWeekPercent *float64              `json:"combined_week_percent,omitempty"`
	CombinedWeekEven    *float64              `json:"combined_week_even,omitempty"`
	CombinedPoolCount   int                   `json:"combined_pool_count,omitempty"`
}

// autopilotQuotaOffMax is how long the quota limits can be turned off for
// at once: a week, so the next one has them again.
const autopilotQuotaOffMax = 7 * 24 * time.Hour

// autopilotRow is one stored settings row.
type autopilotRow struct {
	enabled       bool
	limits        AutopilotLimits
	quotaOffUntil int64
}

// autopilotRows reads a person's settings: the defaults row (project 0) and
// each project's.
func (s *Service) autopilotRows(ctx context.Context, q queryer, userID int64) (map[int64]autopilotRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT coalesce(project_id, 0), enabled, limits, quota_off_until FROM autopilot_settings WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]autopilotRow{}
	for rows.Next() {
		var pid int64
		var en int
		var raw string
		r := autopilotRow{}
		if err := rows.Scan(&pid, &en, &raw, &r.quotaOffUntil); err != nil {
			return nil, err
		}
		r.enabled = en != 0
		_ = json.Unmarshal([]byte(raw), &r.limits)
		out[pid] = r
	}
	return out, rows.Err()
}

// autopilotFor says whether autopilot is on for the person in the project,
// and the limits that apply there.
func (s *Service) autopilotFor(ctx context.Context, q queryer, userID, projectID int64) (bool, AutopilotLimits, error) {
	eff := waypointAutopilotDefaults()
	if userID == 0 || projectID == 0 {
		return false, eff, nil
	}
	rows, err := s.autopilotRows(ctx, q, userID)
	if err != nil {
		return false, eff, err
	}
	eff = eff.over(rows[0].limits)
	p, ok := rows[projectID]
	if !ok {
		return false, eff, nil
	}
	return p.enabled, eff.over(p.limits), nil
}

// AutopilotOverview is the person's autopilot: settings, projects, readings.
func (s *Service) AutopilotOverview(ctx context.Context, a *Actor) (*AutopilotOverview, error) {
	if err := a.Need(PermAgentsRead); err != nil {
		return nil, err
	}
	uid := a.ID()
	rows, err := s.autopilotRows(ctx, s.db.R, uid)
	if err != nil {
		return nil, err
	}
	o := &AutopilotOverview{Defaults: rows[0].limits, Waypoint: waypointAutopilotDefaults(), Projects: []*AutopilotProject{}}
	o.Effective = o.Waypoint.over(o.Defaults)
	o.Criteria, o.Pace = o.Effective.criteriaText(), o.Effective.paceText()
	projects, err := s.ListProjects(ctx, a, false)
	if err != nil {
		return nil, err
	}
	steps, stepsTruncated, err := s.autopilotSteps(ctx, uid, 0)
	if err != nil {
		return nil, err
	}
	o.StepsTruncated = stepsTruncated
	open, err := s.autopilotOpenSessions(ctx, uid)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		if p.Archived || (p.Role != "owner" && p.Role != "editor") {
			continue
		}
		r := rows[p.ID]
		ap := &AutopilotProject{ProjectID: p.ID, ProjectKey: p.Key, ProjectName: p.Name, Enabled: r.enabled, Limits: r.limits,
			Effective: o.Effective.over(r.limits), Steps: []*AutopilotStep{}, Sessions: open[p.ID]}
		ap.Criteria, ap.Pace = ap.Effective.criteriaText(), ap.Effective.paceText()
		if ap.Sessions == nil {
			ap.Sessions = []*AutopilotOpenSession{}
		}
		for _, st := range steps {
			if st.projectID == p.ID {
				ap.Steps = append(ap.Steps, st)
			}
		}
		o.Projects = append(o.Projects, ap)
	}
	activePool := o.Effective.autopilotModelSpec().QuotaPool
	m, err := s.autopilotMeterForPool(ctx, uid, activePool)
	if err != nil {
		return nil, err
	}
	now := s.now()
	for _, p := range m.Pools {
		pm := &AutopilotMeter{
			WeekPercent:   p.WeekPercent,
			WeekEven:      p.WeekEven,
			WeekResetsAt:  p.WeekResetsAt,
			WeekReset:     p.WeekReset,
			WeekResetWas:  p.WeekResetWas,
			FiveHour:      p.FiveHour,
			FiveResetsAt:  p.FiveResetsAt,
			QuotaOffUntil: m.QuotaOffUntil,
		}
		if c := weekCap(pm, o.Effective, now); c > 0 {
			p.WeekCap = ptrOf(math.Round(c*10) / 10)
		}
		if c := weekEndRamp(valueOf(o.Effective.FiveHourMax), pm, o.Effective, now); c > 0 {
			p.FiveCap = ptrOf(math.Round(c*10) / 10)
		}
		if p.Pool != activePool {
			continue
		}
		if m.QuotaOffUntil != nil {
			p.QuotaHeld, _ = quotaPaused(pm, o.Effective, now)
		} else {
			p.PausedBecause, _ = quotaPaused(pm, o.Effective, now)
			if p.PausedBecause != "" {
				p.PausedReason = pauseReason(p.PausedBecause)
			}
		}
	}
	if why, _ := autopilotPaused(m, o.Effective, now); why != "" {
		m.PausedBecause = why
		m.PausedReason = pauseReason(why)
	}
	if m.QuotaOffUntil != nil {
		m.QuotaHeld, _ = quotaPaused(m, o.Effective, now)
	}
	if c := weekCap(m, o.Effective, now); c > 0 {
		m.WeekCap = ptrOf(math.Round(c*10) / 10)
	}
	if c := weekEndRamp(valueOf(o.Effective.FiveHourMax), m, o.Effective, now); c > 0 {
		m.FiveCap = ptrOf(math.Round(c*10) / 10)
	}
	o.Meter = m
	if o.Spend, err = s.spendPlan(ctx, uid, o.Effective, m, now); err != nil {
		return nil, err
	}
	limit, limitArgs := taskSummariesFor(a)
	// #nosec G202 -- limit is built from constant clauses; values are bound
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM task_summaries ts WHERE ts.user_id = ? AND ts.reviewed_at IS NULL`+limit, append([]any{uid}, limitArgs...)...).Scan(&o.Unreviewed); err != nil {
		return nil, err
	}
	return o, nil
}

// AutopilotSettingInput changes the person's defaults (no project) or one
// project's settings. Enabled nil leaves it; Limits replaces what the row
// sets, and Reset clears it so everything inherits.
type AutopilotSettingInput struct {
	Enabled *bool           `json:"enabled,omitempty"`
	Limits  AutopilotLimits `json:"limits"`
	Merge   bool            `json:"merge,omitempty"` // only set the given limits, keep the others
	Reset   bool            `json:"reset,omitempty"`
	// QuotaOffUntil turns the quota limits off until then (defaults only); a
	// time not in the future turns them back on. Nil leaves it.
	QuotaOffUntil *time.Time `json:"quota_off_until,omitempty"`
}

// SetAutopilot saves the person's defaults (project "") or a project's.
func (s *Service) SetAutopilot(ctx context.Context, a *Actor, project string, in AutopilotSettingInput) (*AutopilotOverview, error) {
	if err := a.Need(PermSessionsStart); err != nil {
		return nil, err
	}
	if offOnly := in.Enabled != nil && !*in.Enabled && in.Merge && !in.Reset && in.Limits == (AutopilotLimits{}) && in.QuotaOffUntil == nil; offOnly {
		if err := a.RequireHuman("changing autopilot"); err != nil {
			return nil, err
		}
	} else if err := a.RequirePersonDirect("changing autopilot, which starts work on your machines,"); err != nil {
		return nil, err
	}
	if err := a.CanWrite(); err != nil {
		return nil, err
	}
	in.Limits = in.Limits.normalized()
	if err := in.Limits.validate(); err != nil {
		return nil, err
	}
	if err := s.checkCriteriaQuery(ctx, a, in.Limits); err != nil {
		return nil, err
	}
	var pid int64
	var p *Project
	if project != "" {
		var err error
		if p, err = s.GetProject(ctx, a, project); err != nil {
			return nil, err
		}
		if p.Role != "owner" && p.Role != "editor" {
			return nil, forbidden("you can only view %s", p.Key)
		}
		pid = p.ID
	} else if in.Enabled != nil {
		return nil, invalid("turn autopilot on per project: give one")
	}
	if project != "" && (in.Limits.SpendLeft != nil || in.Limits.SpendAtOnce != nil) {
		return nil, invalid("using what's left at the week's end is set for all your projects at once: give no project")
	}
	var quotaOff int64 = -1
	if in.QuotaOffUntil != nil {
		if project != "" {
			return nil, invalid("the quota limits are turned off for all your projects at once: give no project")
		}
		quotaOff = 0
		if in.QuotaOffUntil.After(s.now()) {
			if in.QuotaOffUntil.Sub(s.now()) > autopilotQuotaOffMax {
				return nil, invalid("the quota limits can be off for a week at most")
			}
			quotaOff = in.QuotaOffUntil.UnixMilli()
		}
	}
	uid := a.ID()
	turnedOff := false
	var heldKeys []string
	var heldSteps []int64
	var heldBefore []bool
	err := s.write(ctx, a, func(t *tx) error {
		rows, err := s.autopilotRows(ctx, t, uid)
		if err != nil {
			return err
		}
		r, existed := rows[pid]
		before := r.limits
		switch {
		case in.Reset:
			r.limits = AutopilotLimits{}
		case in.Merge:
			r.limits = r.limits.over(in.Limits)
		default:
			keep := r.limits
			r.limits = in.Limits
			if pid == 0 && r.limits.SpendLeft == nil {
				r.limits.SpendLeft = keep.SpendLeft
			}
			if pid == 0 && r.limits.SpendAtOnce == nil {
				r.limits.SpendAtOnce = keep.SpendAtOnce
			}
		}
		if in.Enabled != nil {
			turnedOff = r.enabled && !*in.Enabled
			r.enabled = *in.Enabled
		}
		wasOff := r.quotaOffUntil > s.nowMS()
		if quotaOff >= 0 {
			r.quotaOffUntil = quotaOff
		}
		raw, _ := json.Marshal(r.limits)
		var proj any
		if pid != 0 {
			proj = pid
		}
		now := s.nowMS()
		if existed {
			if _, err := t.ExecContext(ctx, `UPDATE autopilot_settings SET enabled = ?, limits = ?, quota_off_until = ?, updated_at = ? WHERE user_id = ? AND coalesce(project_id, 0) = ?`,
				boolInt(r.enabled), string(raw), r.quotaOffUntil, now, uid, pid); err != nil {
				return err
			}
		} else if _, err := t.ExecContext(ctx, `INSERT INTO autopilot_settings(user_id, project_id, enabled, limits, quota_off_until, updated_at) VALUES (?,?,?,?,?,?)`,
			uid, proj, boolInt(r.enabled), string(raw), r.quotaOffUntil, now); err != nil {
			return err
		}
		if quotaOff > 0 && !wasOff {
			if _, err := t.ExecContext(ctx, `UPDATE autopilot_settings SET quota_off_at = ? WHERE user_id = ? AND coalesce(project_id, 0) = ?`, now, uid, pid); err != nil {
				return err
			}
		}
		action, what := "autopilot.defaults", "autopilot defaults"
		if p != nil {
			action, what = "autopilot.settings", "autopilot in "+p.Key
			if in.Enabled != nil {
				what += map[bool]string{true: " (on)", false: " (off)"}[*in.Enabled]
			}
		}
		if quotaOff > 0 {
			what += ", quota limits off until " + msTime(quotaOff).UTC().Format("Jan 2 15:04 UTC")
		} else if quotaOff == 0 {
			what += ", quota limits on"
		}
		what += reviewProfileChange(before, r.limits)
		t.audit(AuditEntry{Action: action, Category: AuditControl, ProjectID: pid, TargetType: "project", TargetID: pid, Target: what})
		if quotaOff > 0 {
			if _, err := t.ExecContext(ctx, `UPDATE autopilot_steps SET due_at = ?, updated_at = ? WHERE user_id = ? AND state = ? AND reason IN (?, ?, ?)`,
				now, now, uid, StepWaiting, PauseWeek, PauseWeekMax, PauseFiveHour); err != nil {
				return err
			}
		}
		if !turnedOff {
			scope, args := "project_id = ?", []any{pid}
			if pid == 0 {
				scope, args = "1", nil
			}
			if _, err := t.ExecContext(ctx, `UPDATE autopilot_steps SET due_at = ?, updated_at = ? WHERE user_id = ? AND state = ? AND reason IN (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) AND `+scope,
				append([]any{now, now, uid, StepWaiting, WaitRate, WaitSchedule, WaitPace, WaitAtOnce, WaitNothing, WaitMerge, PauseWeek, PauseWeekMax, PauseFiveHour, PauseHourly}, args...)...); err != nil {
				return err
			}
		}
		if turnedOff {
			if err := s.stopOwnStarts(ctx, t, uid, pid, "off", "autopilot was turned off"); err != nil {
				return err
			}
			type live struct{ step, session, round int64 }
			var steps []live
			rows, err := t.QueryContext(ctx, `SELECT id, session_id, coalesce(review_id, 0) FROM autopilot_steps WHERE user_id = ? AND project_id = ? AND session_id IS NOT NULL AND state IN (?, ?, ?)`,
				uid, pid, StepDue, StepWaiting, StepStarting)
			if err != nil {
				return err
			}
			for rows.Next() {
				var l live
				if err := rows.Scan(&l.step, &l.session, &l.round); err != nil {
					_ = rows.Close()
					return err
				}
				steps = append(steps, l)
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			for _, l := range steps {
				key, err := roundOwed(ctx, t, l.round)
				if err != nil {
					return err
				}
				if key != "" {
					before, err := heldOwed(ctx, t, l.round)
					if err != nil {
						return err
					}
					heldKeys, heldSteps, heldBefore = append(heldKeys, key), append(heldSteps, l.step), append(heldBefore, before != "")
					if _, err := t.ExecContext(ctx, `UPDATE autopilot_steps SET due_at = ?, updated_at = ? WHERE id = ? AND state = ? AND due_at > ?`,
						now, now, l.step, StepWaiting, now); err != nil {
						return err
					}
					continue
				}
				if err := s.stopStep(ctx, t, l.session, "off", "autopilot was turned off"); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !turnedOff {
		s.wakeQuotaHeldBabysits(ctx, uid)
		s.kickRunners()
	}
	if len(heldKeys) > 0 {
		title := "Autopilot off: " + heldKeys[0] + "'s review still runs"
		if len(heldKeys) > 1 {
			title = fmt.Sprintf("Autopilot off: %d reviews still run", len(heldKeys))
		}
		s.notifyURL(ctx, uid, nil, NotifyAutopilot, title, heldGoesOnNotice(p.Key, heldKeys, heldSteps, heldBefore), "/agents?tab=autopilot")
	}
	return s.AutopilotOverview(ctx, a)
}

// TurnOffAutopilot turns autopilot off in every project it is on for, as
// the person would one at a time, and answers the overview.
func (s *Service) TurnOffAutopilot(ctx context.Context, a *Actor) (*AutopilotOverview, error) {
	o, err := s.AutopilotOverview(ctx, a)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, p := range o.Projects {
		if !p.Enabled {
			continue
		}
		if _, err := s.SetAutopilot(ctx, a, p.ProjectKey, AutopilotSettingInput{Enabled: ptrOf(false), Merge: true}); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.ProjectKey, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return s.AutopilotOverview(ctx, a)
}

// autopilotMeter reads what the limits look at for the person (Claude Code pool).
func (s *Service) autopilotMeter(ctx context.Context, uid int64) (*AutopilotMeter, error) {
	return s.autopilotMeterForPool(ctx, uid, QuotaPoolClaude)
}

// autopilotMeterForPool reads all available quota pools for the person and
// populates the top-level fields from activePool (empty means no quota pool
// applies to the selected model, e.g. an external provider without pool limits).
func (s *Service) autopilotMeterForPool(ctx context.Context, uid int64, activePool string) (*AutopilotMeter, error) {
	now := s.now()
	m := &AutopilotMeter{MeasuredAt: now, ActivePool: activePool}
	usd, err := s.lastHourSpend(ctx, uid, now)
	if err != nil {
		return nil, err
	}
	m.HourlyUSD = math.Round(usd*100) / 100
	var off int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT quota_off_until FROM autopilot_settings WHERE user_id = ? AND project_id IS NULL`, uid).Scan(&off); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if off > now.UnixMilli() {
		m.QuotaOffUntil = ptrOf(msTime(off))
	}
	if activePool == QuotaPoolClaude {
		m.GuardHold = s.guardHoldFor(ctx, uid)
	}
	seenPools, err := s.quotaPoolsForUser(ctx, uid)
	if err != nil {
		return nil, err
	}
	poolNames := []string{QuotaPoolClaude, QuotaPoolAntigravityGemini}
	addPool := func(name string) {
		if name == "" {
			return
		}
		for _, existing := range poolNames {
			if existing == name {
				return
			}
		}
		poolNames = append(poolNames, name)
	}
	addPool(activePool)
	for _, p := range seenPools {
		addPool(p)
	}
	var sumWeek, sumEven float64
	combinedCount := 0
	var active *AutopilotQuotaPool
	for _, name := range poolNames {
		p, err := s.readQuotaPool(ctx, uid, name, now)
		if err != nil {
			return nil, err
		}
		if name == activePool {
			p.Active = true
			active = p
		}
		// Keep primary pools (Claude Code, Antigravity Gemini), the active pool,
		// and any extra pool that currently has a fresh reading.
		if name == QuotaPoolClaude || name == QuotaPoolAntigravityGemini || p.Active || !p.QuotaUnknown || p.FiveHour != nil {
			m.Pools = append(m.Pools, p)
		}
		// Include only pools with a fresh reading (or already exhausted, since
		// an active window cannot un-exhaust before reset) in combined pacing,
		// so a multi-day-old non-exhausted reading does not skew combined pace
		// (WP-2683).
		if p.WeekPercent != nil && p.WeekEven != nil && (!p.QuotaStale || *p.WeekPercent >= quota.ExhaustedPct) {
			sumWeek += *p.WeekPercent
			sumEven += *p.WeekEven
			combinedCount++
		}
	}
	if combinedCount > 0 {
		m.CombinedPoolCount = combinedCount
		m.CombinedWeekPercent = ptrOf(math.Round((sumWeek/float64(combinedCount))*10) / 10)
		m.CombinedWeekEven = ptrOf(math.Round((sumEven/float64(combinedCount))*10) / 10)
	}
	if active != nil {
		m.WeekPercent = active.WeekPercent
		m.WeekEven = active.WeekEven
		m.WeekResetsAt = active.WeekResetsAt
		m.WeekReset = active.WeekReset
		m.WeekResetWas = active.WeekResetWas
		m.FiveHour = active.FiveHour
		m.FiveResetsAt = active.FiveResetsAt
		m.QuotaSampled = active.QuotaSampled
		m.FiveSampled = active.FiveSampled
		m.QuotaStale = active.QuotaStale
		m.QuotaUnknown = active.QuotaUnknown
	} else {
		m.QuotaUnknown = true
	}
	return m, nil
}

// autopilotPausedInTx re-checks quota and runaway limits inside an open write
// transaction (e.g. claimOwnStart) so a newly arrived quota sample cannot race
// an autopilot start.
func (s *Service) autopilotPausedInTx(ctx context.Context, t *tx, uid int64, activePool string, lim AutopilotLimits, now time.Time) (string, error) {
	m := &AutopilotMeter{MeasuredAt: now, ActivePool: activePool}
	usd, err := s.lastHourSpendQ(ctx, t, uid, now)
	if err != nil {
		return "", err
	}
	m.HourlyUSD = math.Round(usd*100) / 100
	var off int64
	if err := t.QueryRowContext(ctx, `SELECT quota_off_until FROM autopilot_settings WHERE user_id = ? AND project_id IS NULL`, uid).Scan(&off); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if off > now.UnixMilli() {
		m.QuotaOffUntil = ptrOf(msTime(off))
	}
	if activePool == QuotaPoolClaude {
		m.GuardHold = s.guardHoldFor(ctx, uid)
	}
	if activePool != "" {
		p, err := s.readQuotaPoolQ(ctx, t, uid, activePool, now)
		if err != nil {
			return "", err
		}
		m.WeekPercent = p.WeekPercent
		m.WeekEven = p.WeekEven
		m.WeekResetsAt = p.WeekResetsAt
		m.WeekReset = p.WeekReset
		m.WeekResetWas = p.WeekResetWas
		m.FiveHour = p.FiveHour
		m.FiveResetsAt = p.FiveResetsAt
		m.QuotaSampled = p.QuotaSampled
		m.FiveSampled = p.FiveSampled
		m.QuotaStale = p.QuotaStale
		m.QuotaUnknown = p.QuotaUnknown
	} else {
		m.QuotaUnknown = true
	}
	why, _ := autopilotPaused(m, lim, now)
	return why, nil
}

func (s *Service) readQuotaPool(ctx context.Context, uid int64, pool string, now time.Time) (*AutopilotQuotaPool, error) {
	return s.readQuotaPoolQ(ctx, s.db.R, uid, pool, now)
}

func (s *Service) readQuotaPoolQ(ctx context.Context, q queryer, uid int64, pool string, now time.Time) (*AutopilotQuotaPool, error) {
	p := &AutopilotQuotaPool{Pool: pool, Label: quotaPoolLabel(pool)}
	week, err := currentQuotaForPoolQ(ctx, q, uid, pool, "seven_day", now)
	if err != nil {
		return nil, err
	}
	// Quota within an active window (week.Reset > now) is monotonically
	// non-decreasing until reset: never discard a known reading after quota.Fresh
	// and fail open into allowing dispatches while the window is still active.
	// Evaluate even pace at now so week_ahead naturally catches up over time
	// without deadlocking when no interactive session posts while paused.
	// (By contrast, autopilot_spend requires a fresh < quota.Fresh reading to
	// launch extra spend-left sessions past at_once.)
	if week != nil && week.Reset > now.UnixMilli() {
		k := week.Last()
		even := week.Even(k.From, now.UnixMilli())
		sampled := msTime(week.SeenAt)
		p.WeekPercent, p.WeekEven, p.WeekResetsAt, p.QuotaSampled = ptrOf(k.Pct), ptrOf(math.Round(even*10)/10), ptrOf(msTime(week.Reset)), ptrOf(sampled)
		p.QuotaStale = now.Sub(sampled) >= quota.Fresh
		// The even pace runs from the week's last allowance reset when there
		// was one; say when, and from what level (WP-1881).
		if rs := quotaResetsOf(week); len(rs) > 0 {
			last := rs[len(rs)-1]
			p.WeekReset, p.WeekResetWas = &last.At, &last.WasPercent
		}
	} else {
		p.QuotaUnknown = true
	}
	five, err := currentQuotaForPoolQ(ctx, q, uid, pool, "five_hour", now)
	if err != nil {
		return nil, err
	}
	if five != nil && five.Reset > now.UnixMilli() {
		p.FiveHour, p.FiveResetsAt, p.FiveSampled = ptrOf(five.Last().Pct), ptrOf(msTime(five.Reset)), ptrOf(msTime(five.SeenAt))
	}
	return p, nil
}

// flatRateHarnessNames are non-Claude flat-rate/subscription harnesses whose
// synthetic list-price tokens must not count toward Claude's hourly USD breaker.
var flatRateHarnessNames = []string{"antigravity", "opencode", "opencode-go", "openllms", "cursor", "codex", "gemini-cli"}

// flatRateSessionPrefix reports whether session carries an explicit non-Claude
// harness ID prefix (e.g. T3/harness-generated "antigravity-thr_...").
func flatRateSessionPrefix(session string) bool {
	low := strings.ToLower(strings.TrimSpace(session))
	for _, pfx := range []string{"antigravity-", "agy-", "opencode-", "codex-", "cursor-", "gemini-cli-"} {
		if strings.HasPrefix(low, pfx) {
			return true
		}
	}
	return false
}

// countInHourlySpend reports whether a usage_hours row counts toward
// autopilot's hourly USD runaway limit (MaxHourlyUSD). Flat-rate non-Claude
// harnesses (Antigravity, OpenCode, Codex, Cursor, Gemini CLI) are governed
// by their own quota pools or flat-rate plans and must not trip the
// Claude-calibrated hourly dollar breaker with synthetic API list prices
// (WP-2850).
func countInHourlySpend(machine, session, model, harness string, nonClaude map[[2]string]bool, nonClaudeIDs map[string]bool) bool {
	if h := strings.ToLower(strings.TrimSpace(harness)); h != "" && h != "claude" {
		return false
	}
	if nonClaude[[2]string{machine, session}] || nonClaudeIDs[session] || flatRateSessionPrefix(session) {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(model))
	if low == "" || strength.IsFreeModel(low) {
		return false
	}
	parts := strings.Split(low, "/")
	for _, seg := range parts[:len(parts)-1] {
		for _, harness := range flatRateHarnessNames {
			if seg == harness {
				return false
			}
		}
	}
	return isClaudeModel(low)
}

// nonClaudeHourlySessions returns both exact (machine, cli_id) pairs and
// session/thread IDs for non-Claude sessions seen since the cutoff across
// agent_sessions and usage_sessions so machine name drift (e.g. OTLP host
// fallback), T3 thread IDs, or transcript-level harness provenance (WP-2850,
// audit #6565.1) still exclude flat-rate sessions from lastHourSpendQ.
func nonClaudeHourlySessions(ctx context.Context, q queryer, uid, since int64) (map[[2]string]bool, map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT machine, cli_id, t3_thread_id FROM agent_sessions WHERE user_id = ? AND cli != '' AND cli != 'claude' AND (ended_at IS NULL OR last_seen_at >= ?)`, uid, since)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	byPair := map[[2]string]bool{}
	byID := map[string]bool{}
	for rows.Next() {
		var machine, cliID, t3Thread string
		if err := rows.Scan(&machine, &cliID, &t3Thread); err != nil {
			return nil, nil, err
		}
		if cliID != "" {
			byPair[[2]string{machine, cliID}] = true
			byID[cliID] = true
		}
		if t3Thread != "" {
			byID[t3Thread] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	urows, err := q.QueryContext(ctx, `SELECT machine, session FROM usage_sessions WHERE user_id = ? AND harness != '' AND harness != 'claude' AND (last_at IS NULL OR last_at >= ?)`, uid, since)
	if err != nil {
		return nil, nil, err
	}
	defer urows.Close()
	for urows.Next() {
		var machine, session string
		if err := urows.Scan(&machine, &session); err != nil {
			return nil, nil, err
		}
		if session != "" {
			byPair[[2]string{machine, session}] = true
			byID[session] = true
		}
	}
	return byPair, byID, urows.Err()
}

// lastHourSpend is the person's Claude Code spend over the last 60 minutes at
// list price, every machine and Claude session (excluding flat-rate non-Claude
// harnesses governed by their own quota pools, WP-2850). usage_hours has
// hourly rows, so the hour before this one counts for the part of it inside
// the window.
func (s *Service) lastHourSpend(ctx context.Context, uid int64, now time.Time) (float64, error) {
	return s.lastHourSpendQ(ctx, s.db.R, uid, now)
}

func (s *Service) lastHourSpendQ(ctx context.Context, q queryer, uid int64, now time.Time) (float64, error) {
	book, _, err := s.loadPrices(ctx)
	if err != nil {
		return 0, err
	}
	nowMS := now.UnixMilli()
	cur := nowMS - nowMS%3_600_000
	prevShare := 1 - float64(nowMS-cur)/3_600_000
	nonClaude, nonClaudeIDs, err := nonClaudeHourlySessions(ctx, q, uid, cur-7*24*time.Hour.Milliseconds())
	if err != nil {
		return 0, err
	}
	rows, err := q.QueryContext(ctx, `SELECT hour, machine, session, model, harness, sum(input), sum(output), sum(cache_write_5m), sum(cache_write_1h), sum(cache_read)
		FROM usage_hours WHERE user_id = ? AND hour >= ? AND hour <= ? GROUP BY hour, machine, session, model, harness`, uid, cur-3_600_000, cur)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	total := 0.0
	for rows.Next() {
		var hour, in, out, cw5, cw1, cr int64
		var machine, session, model, harness string
		if err := rows.Scan(&hour, &machine, &session, &model, &harness, &in, &out, &cw5, &cw1, &cr); err != nil {
			return 0, err
		}
		if !countInHourlySpend(machine, session, model, harness, nonClaude, nonClaudeIDs) {
			continue
		}
		p, ok := book.find(model)
		if !ok {
			continue
		}
		c := p.Cost(in, out, cw5, cw1, cr)
		if hour < cur {
			c *= prevShare
		}
		total += c
	}
	return total, rows.Err()
}

// Pause reasons.
const (
	PauseHourly   = "hourly"
	PauseWeek     = "week"
	PauseWeekMax  = "week_max"
	PauseFiveHour = "five_hour"
	PauseGuard    = "quota_guard"
)

// guardPausePrefix starts autopilotPaused's words for a quota guard hold.
const guardPausePrefix = "the quota guard holds automation back: "

// autopilotPaused says which limit holds autopilot back now, in words and
// as a reason, and when to look again; "" when none does. An unknown quota
// (no fresh reading) holds nothing back: the hourly limit still applies.
// While the person has the quota limits off, only the hourly one holds:
// it is the guard against a runaway, not a share of the quota.
func autopilotPaused(m *AutopilotMeter, l AutopilotLimits, now time.Time) (why string, recheck time.Time) {
	if max := valueOf(l.MaxHourlyUSD); max > 0 && m.HourlyUSD >= max {
		return fmt.Sprintf("the last hour cost $%.0f, over the $%.0f limit", m.HourlyUSD, max), now.Add(5 * time.Minute)
	}
	if h := m.GuardHold; h != nil && h.Until.After(now) {
		return guardPausePrefix + h.Reason, minTime(h.Until, now.Add(5*time.Minute))
	}
	if m.QuotaOffUntil != nil && m.QuotaOffUntil.After(now) {
		return "", time.Time{}
	}
	return quotaPaused(m, l, now)
}

// quotaPaused is autopilotPaused's quota limits: the five-hour and week
// ceilings (100% included), then the week's pace. When both windows hold,
// the one that clears later is the reason, whichever is at 100%: work waits
// for both, so a limit about to lift never hides one that lasts longer.
// Whether a window is exhausted is read from the meter (quotaExhausted), not
// from which reason is given. recheck is the time that limit is known to
// clear (reset or ramp/even-pace crossing), rather than polling every 15m;
// RecordQuota also wakes paused steps when a fresh reading arrives (WP-1380).
func quotaPaused(m *AutopilotMeter, l AutopilotLimits, now time.Time) (why string, recheck time.Time) {
	hold := func(reason string, clear time.Time) {
		if why == "" || clear.After(recheck) {
			why, recheck = reason, clear
		}
	}
	if m.FiveHour != nil && m.FiveResetsAt != nil {
		if max := weekEndRamp(valueOf(l.FiveHourMax), m, l, now); max > 0 && *m.FiveHour >= max {
			hold(fmt.Sprintf("the five-hour window is at %.0f%% (the limit is %.0f%% now) until it resets at %s", *m.FiveHour, max, m.FiveResetsAt.UTC().Format("15:04 UTC")),
				fiveHourClearAt(m, l, now))
		}
	}
	if m.WeekPercent != nil && m.WeekEven != nil {
		if max := weekCap(m, l, now); max > 0 && *m.WeekPercent >= max {
			hold(fmt.Sprintf("the week's quota is at %.0f%% (the limit is %.0f%% now)", *m.WeekPercent, max),
				weekCapClearAt(m, l, now))
		}
	}
	if why != "" {
		return why, recheck
	}
	if m.WeekPercent != nil && m.WeekEven != nil {
		if ahead := valueOf(l.WeekAhead); ahead > 0 && *m.WeekPercent-*m.WeekEven > ahead {
			since := ""
			if m.WeekReset != nil {
				since = " since the allowance reset at " + m.WeekReset.UTC().Format("Jan 2 15:04 UTC")
			}
			return fmt.Sprintf("the week's quota is at %.0f%%, %.0f points ahead of an even pace (%.0f%%%s; the limit is %.0f ahead)",
					*m.WeekPercent, *m.WeekPercent-*m.WeekEven, *m.WeekEven, since, ahead),
				weekAheadClearAt(m, l, now)
		}
	}
	return "", time.Time{}
}

// fiveHourClearAt is when a five-hour ceiling pause is known to lift: either
// the five-hour reset or the week-end ramp rising past the reading, whichever
// comes first.
func fiveHourClearAt(m *AutopilotMeter, l AutopilotLimits, now time.Time) time.Time {
	clear := m.FiveResetsAt.Add(time.Minute)
	if *m.FiveHour < 100 {
		if cross := rampCrossAt(valueOf(l.FiveHourMax), *m.FiveHour, m, l); !cross.IsZero() && cross.Before(clear) {
			clear = cross
		}
	}
	return maxTime(clear, now.Add(time.Minute))
}

// weekCapClearAt is when a week_max pause is known to lift: the week-end ramp
// rising past the reading (when below 100%), else the weekly reset.
func weekCapClearAt(m *AutopilotMeter, l AutopilotLimits, now time.Time) time.Time {
	if m.WeekResetsAt == nil || !m.WeekResetsAt.After(now) {
		return now.Add(15 * time.Minute)
	}
	clear := m.WeekResetsAt.Add(time.Minute)
	if *m.WeekPercent < 100 {
		if cross := rampCrossAt(valueOf(l.WeekMax), *m.WeekPercent, m, l); !cross.IsZero() && cross.Before(clear) {
			clear = cross
		}
	}
	return maxTime(clear, now.Add(time.Minute))
}

// weekAheadClearAt is when linear even pace catches up to WeekPercent - WeekAhead,
// capped at the weekly reset.
func weekAheadClearAt(m *AutopilotMeter, l AutopilotLimits, now time.Time) time.Time {
	if m.WeekResetsAt == nil || !m.WeekResetsAt.After(now) {
		return now.Add(15 * time.Minute)
	}
	resetAt := m.WeekResetsAt.Add(time.Minute)
	target := *m.WeekPercent - valueOf(l.WeekAhead)
	if target >= 100 || m.WeekEven == nil {
		return resetAt
	}
	even := *m.WeekEven
	if even >= 100 || target <= even {
		return now.Add(time.Minute)
	}
	rem := m.WeekResetsAt.Sub(now)
	wait := time.Duration(float64(rem) * ((target - even) / (100 - even)))
	return minTime(maxTime(now.Add(wait).Add(time.Minute), now.Add(time.Minute)), resetAt)
}

// rampCrossAt is the time weekEndRamp(base, ...) rises past pct (+1m margin),
// or zero if the ramp cannot clear pct (pct >= 100, base >= 100, no reset, or
// week_end_hours is off).
func rampCrossAt(base, pct float64, m *AutopilotMeter, l AutopilotLimits) time.Time {
	if base <= 0 || base >= 100 || pct >= 100 || m.WeekResetsAt == nil {
		return time.Time{}
	}
	end := valueOf(l.WeekEndHours)
	if end <= 0 {
		return time.Time{}
	}
	endDur := time.Duration(end * float64(time.Hour))
	rampStart := m.WeekResetsAt.Add(-endDur)
	if pct <= base {
		return rampStart.Add(time.Minute)
	}
	frac := (pct - base) / (100 - base)
	return rampStart.Add(time.Duration(frac * float64(endDur))).Add(time.Minute)
}

// quotaExhausted reports whether either quota window is at or above 100%
// (truly out of quota, not merely past an autopilot reserve cap).
func quotaExhausted(m *AutopilotMeter, why string) bool {
	if m == nil || why == "" {
		return false
	}
	if m.WeekPercent != nil && *m.WeekPercent >= 100 {
		return true
	}
	if m.FiveHour != nil && *m.FiveHour >= 100 {
		return true
	}
	return false
}

// formatClearAt formats a quota clear time, including the date when it falls
// on a different UTC day than now.
func formatClearAt(now, at time.Time) string {
	u := at.UTC()
	nu := now.UTC()
	if u.Year() == nu.Year() && u.YearDay() == nu.YearDay() {
		return u.Format("15:04 UTC")
	}
	return u.Format("Jan 2 15:04 UTC")
}

// isQuotaPauseReason reports whether reason is one of autopilotPaused's
// usage/quota pause reasons.
func isQuotaPauseReason(reason string) bool {
	switch reason {
	case PauseHourly, PauseGuard, PauseFiveHour, PauseWeekMax, PauseWeek:
		return true
	}
	return false
}

// weekCap is the week ceiling at now: the week max, rising in a straight
// line to 100% by week_end_hours before the reset (0: no ceiling).
func weekCap(m *AutopilotMeter, l AutopilotLimits, now time.Time) float64 {
	return weekEndRamp(valueOf(l.WeekMax), m, l, now)
}

// weekEndRamp raises ceiling c in a straight line over the week's last
// week_end_hours before the reset, from c at left=week_end_hours to 100% at
// reset. Outside that window (left >= week_end_hours), c holds strictly so
// ceilings are never dismantled before the window to use remaining quota opens.
func weekEndRamp(c float64, m *AutopilotMeter, l AutopilotLimits, now time.Time) float64 {
	if c <= 0 || c >= 100 || m.WeekResetsAt == nil {
		return c
	}
	if end := valueOf(l.WeekEndHours); end > 0 {
		if left := m.WeekResetsAt.Sub(now).Hours(); left < end {
			c += (100 - c) * min(1, (end-max(left, 0))/end)
		}
	}
	return c
}

// pauseReason names the limit in why, for telling the person once per reason.
func pauseReason(why string) string {
	switch {
	case strings.HasPrefix(why, "the last hour"):
		return PauseHourly
	case strings.HasPrefix(why, guardPausePrefix):
		return PauseGuard
	case strings.HasPrefix(why, "the five-hour"):
		return PauseFiveHour
	case strings.Contains(why, "points ahead"):
		return PauseWeek
	case strings.HasPrefix(why, "the week"):
		return PauseWeekMax
	}
	return "limit"
}

func valueOf[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
