package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var claudeQuotaHoldActionsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "waypoint_claude_quota_hold_actions_total",
	Help: "Claude quota hold enforcement actions by action and hold kind.",
}, []string{"action", "kind"})

// babysitQuotaWaitPrefix starts the wait text of a babysit resting because its
// owner's Claude quota is paused (quotaPaused) or held by the live quota guard
// (guardHoldFor). Never sent to Claude agents in prompts (WP-2396).
const babysitQuotaWaitPrefix = "resting for Claude quota: "

// jobQuotaWaitPrefix starts the waiting explanation of a queued automated
// Claude runner job held by Claude quota.
const jobQuotaWaitPrefix = "Held for Claude quota: "

// claudeQuotaHold describes an active Claude quota pause or live quota guard
// hold that defers automated Claude babysitter rounds and runner jobs (WP-2460).
type claudeQuotaHold struct {
	Kind          string    // PauseGuard, PauseFiveHour, PauseWeekMax, PauseWeek
	Reason        string    // human-readable explanation for operators and logs
	Until         time.Time // when the hold is expected to clear (zero if unknown)
	InFlight      bool      // true when held only by in-flight claim-time reservation
	InFlightCount int       // number of in-flight/unmeasured jobs reserving headroom
}

// isBabysitQuotaWait reports whether wait is a Claude quota hold wait text.
func isBabysitQuotaWait(wait string) bool {
	return strings.HasPrefix(wait, babysitQuotaWaitPrefix) ||
		strings.Contains(wait, earlyRoundHeldSep+babysitQuotaWaitPrefix)
}

// isAnyQuotaWait reports whether wait indicates any provider quota/usage-limit
// hold (Claude, Antigravity/Gemini, OpenCode, or queued Claude runner hold).
// Canonical case-insensitive classifier shared by merge-line yield, overlap
// parent health checks, and periodic-review incident diagnostics (WP-2585,
// WP-2589, 7262.14).
func isAnyQuotaWait(wait string) bool {
	if wait == "" {
		return false
	}
	if isBabysitQuotaWait(wait) {
		return true
	}
	lower := strings.ToLower(wait)
	return strings.Contains(lower, "held for claude quota") ||
		strings.Contains(lower, "usage limit") ||
		strings.Contains(lower, "quota is") ||
		strings.Contains(lower, "quotas are")
}

// babysitQuotaWaitText formats a human-readable wait message for a babysit
// deferred by a Claude quota hold.
func babysitQuotaWaitText(h *claudeQuotaHold, now time.Time) string {
	if h == nil {
		return ""
	}
	msg := babysitQuotaWaitPrefix + h.Reason
	if !h.Until.IsZero() {
		msg += "; next check at " + formatClearAt(now, h.Until)
	}
	return msg
}

// jobQuotaWaitText formats the waiting explanation for a queued automated
// Claude runner job held by Claude quota.
func jobQuotaWaitText(h *claudeQuotaHold, now time.Time) string {
	if h == nil {
		return ""
	}
	msg := jobQuotaWaitPrefix + h.Reason
	if !h.Until.IsZero() {
		msg += "; next check at " + formatClearAt(now, h.Until)
	}
	return msg + "."
}

// roundQuotaWait formats the wait text for a babysit whose already-queued
// Claude runner job is currently held by Claude quota (empty if not held).
func (s *Service) roundQuotaWait(ctx context.Context, round int, j *RunnerJobInfo) string {
	h := s.jobQuotaHold(ctx, j.ID, j.OwnerID, j.Kind, j.Source, j.needs.cli)
	if h == nil {
		return ""
	}
	msg := fmt.Sprintf("round %d: held for Claude quota (%s", round, h.Reason)
	if !h.Until.IsZero() {
		msg += "; next check at " + formatClearAt(s.now(), h.Until)
	}
	return fmt.Sprintf("%s; job #%d)", msg, j.ID)
}

// isAutomatedClaudeJob reports whether a runner job is an automated Claude job
// subject to Claude quota pause and live quota guard holds (WP-2460).
// Explicit manual/person-triggered jobs (source == "manual") and non-Claude
// CLIs (antigravity, opencode, codex, cursor, gateway, or held patch jobs with
// empty cli) are never held.
func isAutomatedClaudeJob(kind, source, cli string) bool {
	if !strings.EqualFold(cli, "claude") {
		return false
	}
	if source == "manual" {
		return false
	}
	switch kind {
	case JobAgent, JobReview, JobAudit:
		return true
	}
	return false
}

// guardHoldForQ is guardHoldFor over queryer q so claim transactions and
// read-only callers share the exact same live quota guard check.
func (s *Service) guardHoldForQ(ctx context.Context, q queryer, uid int64) (*GuardHold, error) {
	set, err := s.guardSettings(ctx, q, uid)
	if err != nil {
		return nil, err
	}
	if set.Off {
		return nil, nil
	}
	w, err := s.loadGuardWatch(ctx, q, uid)
	if err != nil {
		return nil, err
	}
	return w.activeHold(s.now()), nil
}

// claudeQuotaHoldFor checks whether automated Claude work for ownerID (in
// projectID, or owner saved defaults when 0) should be held due to either:
//  1. an active live quota guard hold (guardHoldFor), or
//  2. an active Claude quota pause (quotaPaused), respecting quotaOffUntil.
//
// Hourly spend caps (MaxHourlyUSD) are intentionally not checked here: burst
// spend holds arrive via guardHoldForQ above, while quotaPaused enforces
// five-hour and weekly quota-pool pacing.
func (s *Service) claudeQuotaHoldFor(ctx context.Context, q queryer, ownerID, projectID int64) (*claudeQuotaHold, error) {
	return s.poolQuotaHoldFor(ctx, q, ownerID, projectID, QuotaPoolClaude)
}

// poolQuotaHoldFor checks whether automated work on quota pool (e.g.
// QuotaPoolClaude, QuotaPoolAntigravityGemini, QuotaPoolAntigravity3P) for
// ownerID (in projectID, or owner saved defaults when 0) should be held due to
// an active live quota guard hold or a quotaPaused pace/ceiling hold (WP-2617).
// This predicate evaluates recorded quota readings only; transient claim-time
// in-flight job serialization lives separately in claudeClaimQuotaHoldFor so
// non-claim callers (audit chain routing, helper omission, bot attempts,
// babysitter fallbacks, warm-session resume) never react permanently to a
// momentary in-flight wait.
func (s *Service) poolQuotaHoldFor(ctx context.Context, q queryer, ownerID, projectID int64, pool string) (*claudeQuotaHold, error) {
	hold, _, _, err := s.poolQuotaHoldWithMeterQ(ctx, q, ownerID, projectID, pool)
	return hold, err
}

func (s *Service) poolQuotaHoldWithMeterQ(ctx context.Context, q queryer, ownerID, projectID int64, pool string) (*claudeQuotaHold, *AutopilotMeter, AutopilotLimits, error) {
	var zeroLim AutopilotLimits
	if ownerID == 0 || pool == "" {
		return nil, nil, zeroLim, nil
	}
	now := s.now()
	// The live quota guard tracks Claude Code spend/burst only (WP-2403), so
	// a Claude burst hold must not disable independent Antigravity fallback pools.
	if pool == QuotaPoolClaude {
		h, err := s.guardHoldForQ(ctx, q, ownerID)
		if err != nil {
			return nil, nil, zeroLim, err
		}
		if h != nil && h.Until.After(now) {
			return &claudeQuotaHold{
				Kind:   PauseGuard,
				Reason: guardPausePrefix + h.Reason,
				Until:  h.Until,
			}, nil, zeroLim, nil
		}
	}
	rows, err := s.autopilotRows(ctx, q, ownerID)
	if err != nil {
		return nil, nil, zeroLim, err
	}
	if rows[0].quotaOffUntil > now.UnixMilli() {
		return nil, nil, zeroLim, nil
	}
	lim := waypointAutopilotDefaults().over(rows[0].limits)
	if projectID != 0 {
		if p, ok := rows[projectID]; ok {
			lim = lim.over(p.limits)
		}
	}
	p, err := s.readQuotaPoolQ(ctx, q, ownerID, pool, now)
	if err != nil {
		return nil, nil, zeroLim, err
	}
	m := &AutopilotMeter{
		MeasuredAt:   now,
		ActivePool:   pool,
		WeekPercent:  p.WeekPercent,
		WeekEven:     p.WeekEven,
		WeekResetsAt: p.WeekResetsAt,
		WeekReset:    p.WeekReset,
		WeekResetWas: p.WeekResetWas,
		FiveHour:     p.FiveHour,
		FiveResetsAt: p.FiveResetsAt,
		QuotaSampled: p.QuotaSampled,
		FiveSampled:  p.FiveSampled,
		QuotaUnknown: p.QuotaUnknown,
	}
	why, recheck := quotaPaused(m, lim, now)
	if why != "" {
		return &claudeQuotaHold{
			Kind:   pauseReason(why),
			Reason: why,
			Until:  recheck,
		}, m, lim, nil
	}
	return nil, m, lim, nil
}

// claudeClaimQuotaHoldFor evaluates both recorded Claude quota holds and the
// claim-time in-flight reservation (excluding excludeJobID when checking a
// job's own claim) so queued automated Claude jobs and Claude-helper audits do
// not stampede past the pace/ceiling boundary before fresh quota readings land.
func (s *Service) claudeClaimQuotaHoldFor(ctx context.Context, q queryer, ownerID, projectID, excludeJobID int64) (*claudeQuotaHold, error) {
	hold, m, lim, err := s.poolQuotaHoldWithMeterQ(ctx, q, ownerID, projectID, QuotaPoolClaude)
	if err != nil || hold != nil || m == nil {
		return hold, err
	}
	return s.claudeInFlightPaceHoldQ(ctx, q, ownerID, m, lim, s.now(), excludeJobID)
}

// claudeInFlightReserve is the quota percentage reserved per in-flight (or
// recently finished, unmeasured) automated Claude runner job when evaluating
// remaining pace/ceiling headroom. Claude reports weekly utilization in
// integer 1% steps with upload lag after a job finishes; reserving 1 point per
// in-flight job prevents a queued backlog from stampeding simultaneously the
// moment even pace catches up to week - week_ahead (0% remaining headroom),
// while leaving full concurrency untouched whenever ample headroom exists.
const (
	claudeInFlightReserve = 1.0
	claudeInFlightLag     = 3 * time.Minute

	// sqlClaudeInFlightRunning uses runner_jobs_queue(owner_id, state, id) and
	// counts both cli='claude' jobs and non-Claude audit jobs running Claude
	// Haiku helpers (persisted in input.helpers.cli).
	sqlClaudeInFlightRunning = `SELECT count(*) FROM runner_jobs
		WHERE owner_id = ? AND state = 'running' AND id != ?
		  AND source != 'manual' AND kind IN (?,?,?)
		  AND (cli = 'claude' OR (kind = 'audit' AND json_valid(input) AND json_extract(input, '$.helpers.cli') = 'claude'))`

	// sqlClaudeInFlightFinished uses partial index runner_jobs_prune(finished_at)
	// WHERE state NOT IN ('queued', 'running') AND finished_at IS NOT NULL
	// (0297_sqlite_contention_and_doctor_indexes.sql); +owner_id keeps SQLite on
	// that index. Includes mid-run cancelled/expired jobs (started_at IS NOT NULL)
	// and non-Claude audits whose persisted input ran Claude helpers.
	sqlClaudeInFlightFinished = `SELECT finished_at FROM runner_jobs
		WHERE state NOT IN ('queued', 'running') AND finished_at IS NOT NULL AND finished_at > ?
		  AND +owner_id = ? AND id != ? AND started_at IS NOT NULL
		  AND source != 'manual' AND kind IN (?,?,?)
		  AND (cli = 'claude' OR (kind = 'audit' AND json_valid(input) AND json_extract(input, '$.helpers.cli') = 'claude'))`
)

// claudeInFlightPaceHoldQ reports whether starting another automated Claude
// runner job right now would push the owner's Claude quota past an active
// pace/ceiling limit once currently running (and recently finished, not yet
// sampled) automated Claude runner jobs and Claude-helper audits are accounted
// for. excludeJobID omits a job from counting itself when inspecting helpers
// after marking it running.
func (s *Service) claudeInFlightPaceHoldQ(ctx context.Context, q queryer, ownerID int64, m *AutopilotMeter, lim AutopilotLimits, now time.Time, excludeJobID int64) (*claudeQuotaHold, error) {
	if m == nil || (m.WeekPercent == nil && m.FiveHour == nil) {
		return nil, nil
	}
	if valueOf(lim.WeekAhead) <= 0 && valueOf(lim.WeekMax) <= 0 && valueOf(lim.FiveHourMax) <= 0 {
		return nil, nil
	}
	var running int
	if err := q.QueryRowContext(ctx, sqlClaudeInFlightRunning,
		ownerID, excludeJobID, JobAgent, JobReview, JobAudit).Scan(&running); err != nil {
		return nil, err
	}
	lagFloor := now.Add(-claudeInFlightLag).UnixMilli()
	weekCutoff := lagFloor
	if m.QuotaSampled != nil && m.QuotaSampled.UnixMilli() > weekCutoff {
		weekCutoff = m.QuotaSampled.UnixMilli()
	}
	if m.WeekReset != nil && m.WeekReset.UnixMilli() > weekCutoff {
		weekCutoff = m.WeekReset.UnixMilli()
	}
	fiveCutoff := lagFloor
	if m.FiveSampled != nil && m.FiveSampled.UnixMilli() > fiveCutoff {
		fiveCutoff = m.FiveSampled.UnixMilli()
	}
	var minCutoff int64
	switch {
	case m.WeekPercent != nil && m.FiveHour != nil:
		minCutoff = min(weekCutoff, fiveCutoff)
	case m.WeekPercent != nil:
		minCutoff = weekCutoff
	default:
		minCutoff = fiveCutoff
	}
	rows, err := q.QueryContext(ctx, sqlClaudeInFlightFinished,
		minCutoff, ownerID, excludeJobID, JobAgent, JobReview, JobAudit)
	if err != nil {
		return nil, err
	}
	var weekUnmeasured, fiveUnmeasured int
	for rows.Next() {
		var fin int64
		if err := rows.Scan(&fin); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if m.WeekPercent != nil && fin > weekCutoff {
			weekUnmeasured++
		}
		if m.FiveHour != nil && fin > fiveCutoff {
			fiveUnmeasured++
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var weekInFlight, fiveInFlight int
	if m.WeekPercent != nil {
		weekInFlight = running + weekUnmeasured
	}
	if m.FiveHour != nil {
		fiveInFlight = running + fiveUnmeasured
	}
	if weekInFlight == 0 && fiveInFlight == 0 {
		return nil, nil
	}
	adj := *m
	if adj.WeekPercent != nil && weekInFlight > 0 {
		v := *adj.WeekPercent + float64(weekInFlight)*claudeInFlightReserve
		adj.WeekPercent = &v
	}
	if adj.FiveHour != nil && fiveInFlight > 0 {
		v := *adj.FiveHour + float64(fiveInFlight)*claudeInFlightReserve
		adj.FiveHour = &v
	}
	why, _ := quotaPaused(&adj, lim, now)
	if why == "" {
		return nil, nil
	}
	kind := pauseReason(why)
	var count int
	switch kind {
	case PauseFiveHour:
		count = fiveInFlight
	case PauseWeek, PauseWeekMax:
		count = weekInFlight
	default:
		count = max(weekInFlight, fiveInFlight)
	}
	return &claudeQuotaHold{
		Kind:          kind,
		Reason:        fmt.Sprintf("waiting for %s to report quota near the Claude limit", plural1(count, "in-flight Claude job")),
		InFlight:      true,
		InFlightCount: count,
	}, nil
}

// babysitQuotaHold evaluates Claude quota holds for b on pr, resolving the
// repo's attached project first (matching dispatchRound and EnqueueRunnerJob)
// and falling back to b.ownerProject for project-scoped autopilot limits.
func (s *Service) babysitQuotaHold(ctx context.Context, b *Babysit, pr *PullRequest) (*claudeQuotaHold, error) {
	if b == nil || b.ownerID == 0 {
		return nil, nil
	}
	var projectID int64
	if pr != nil {
		pid, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read project for babysit Claude quota check", "babysit", b.ID, "repo", pr.Repo, "number", pr.Number, "err", err)
			}
		} else {
			projectID = pid
		}
	}
	if projectID == 0 {
		projectID = b.ownerProject
	}
	return s.claudeQuotaHoldFor(ctx, s.db.R, b.ownerID, projectID)
}

// babysitHeld is babysitQuotaHold for a round about to go, failing open: a
// fault reading quota is logged and the round goes ahead, as a lasting one
// mustn't freeze the babysits.
func (s *Service) babysitHeld(ctx context.Context, b *Babysit, pr *PullRequest) *claudeQuotaHold {
	hold, err := s.babysitQuotaHold(ctx, b, pr)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read Claude quota for a babysit round", "repo", pr.Repo, "number", pr.Number, "owner", b.ownerID, "err", err)
		}
		return nil
	}
	return hold
}

// restsOnQuota: b already rests for Claude quota on pr's head.
func restsOnQuota(b *Babysit, pr *PullRequest) bool {
	return b.State == BabysitResting && isBabysitQuotaWait(b.Wait) && sameSHA(b.HeadSHA, pr.HeadSHA)
}

// wakeQuotaHeldBabysits nudges active babysits owned by ownerID that are
// currently held for Claude quota (either resting or holding an early round
// while checks run) so they resume promptly when quota clears, a guard hold
// is lifted, or quota limits are turned off.
func (s *Service) wakeQuotaHeldBabysits(ctx context.Context, ownerID int64) {
	if ownerID == 0 {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT pr_id FROM babysits
		WHERE owner_id = ? AND ended_at IS NULL AND coalesce(job_id, 0) = 0
		  AND state IN (?, ?) AND (wait LIKE ? OR wait LIKE ?)`,
		ownerID, BabysitResting, BabysitWatching,
		babysitQuotaWaitPrefix+"%", "%"+earlyRoundHeldSep+babysitQuotaWaitPrefix+"%")
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read quota-held babysits to wake", "owner", ownerID, "err", err)
		}
		return
	}
	var prs []int64
	for rows.Next() {
		var prID int64
		if rows.Scan(&prID) == nil {
			prs = append(prs, prID)
		}
	}
	_ = rows.Close()
	for _, prID := range prs {
		s.nudgeBabysit(prID, false)
	}
}

// wakeLimitWaitingBabysits nudges active babysits owned by ownerID that hold
// a CLI usage-limit backoff in cli_limits (any provider pool), so an unexpected
// mid-period quota reset resumes them immediately (WP-2998).
func (s *Service) wakeLimitWaitingBabysits(ctx context.Context, ownerID int64) {
	if ownerID == 0 {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT pr_id FROM babysits
		WHERE owner_id = ? AND ended_at IS NULL AND coalesce(job_id, 0) = 0
		  AND cli_limits != '' AND cli_limits != '{}'`, ownerID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read limit-waiting babysits to wake", "owner", ownerID, "err", err)
		}
		return
	}
	var prs []int64
	for rows.Next() {
		var prID int64
		if rows.Scan(&prID) == nil {
			prs = append(prs, prID)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil && readFault(err) {
		s.log.WarnContext(ctx, "read limit-waiting babysits to wake", "owner", ownerID, "err", err)
	}
	for _, prID := range prs {
		s.nudgeBabysit(prID, false)
	}
}

// claudeQuotaCache memoizes Claude quota state for one owner across a single
// runner claim poll, jobsAhead scan or CheckRunners sweep. It loads the owner's
// live guard hold, autopilot settings rows, and Claude quota meter ONCE, then
// evaluates per-project limits purely in memory—avoiding O(num_projects)
// quota_samples range scans inside claimRunnerJob's SQLite write transaction.
// Recorded quota holds (byProj) stay separate from claim-time in-flight
// reservations (claimByProj). A failed read is kept as one: what "unknown"
// means is the caller's to decide.
type claudeQuotaCache struct {
	s           *Service
	q           queryer
	ownerID     int64
	snapLoaded  bool
	snapErr     error
	snapNow     time.Time
	snapGuard   *GuardHold
	snapRows    map[int64]autopilotRow
	snapOff     bool
	snapMeter   *AutopilotMeter
	exhaustSet  bool
	exhausted   bool
	byProj      map[int64]claudeQuotaRead
	claimByProj map[int64]claudeQuotaRead
}

type claudeQuotaRead struct {
	hold *claudeQuotaHold
	err  error
}

func (s *Service) newClaudeQuotaCache(q queryer, ownerID int64) *claudeQuotaCache {
	return &claudeQuotaCache{
		s:           s,
		q:           q,
		ownerID:     ownerID,
		byProj:      map[int64]claudeQuotaRead{},
		claimByProj: map[int64]claudeQuotaRead{},
	}
}

func (c *claudeQuotaCache) loadSnap(ctx context.Context) error {
	if c.snapLoaded || c.ownerID == 0 {
		return c.snapErr
	}
	c.snapLoaded = true
	now := c.s.now()
	c.snapNow = now
	h, err := c.s.guardHoldForQ(ctx, c.q, c.ownerID)
	if err != nil {
		c.snapErr = err
		return err
	}
	if h != nil && h.Until.After(now) {
		c.snapGuard = h
		return nil
	}
	rows, err := c.s.autopilotRows(ctx, c.q, c.ownerID)
	if err != nil {
		c.snapErr = err
		return err
	}
	c.snapRows = rows
	if rows[0].quotaOffUntil > now.UnixMilli() {
		c.snapOff = true
		return nil
	}
	p, err := c.s.readQuotaPoolQ(ctx, c.q, c.ownerID, QuotaPoolClaude, now)
	if err != nil {
		c.snapErr = err
		return err
	}
	c.snapMeter = &AutopilotMeter{
		MeasuredAt:   now,
		ActivePool:   QuotaPoolClaude,
		WeekPercent:  p.WeekPercent,
		WeekEven:     p.WeekEven,
		WeekResetsAt: p.WeekResetsAt,
		WeekReset:    p.WeekReset,
		WeekResetWas: p.WeekResetWas,
		FiveHour:     p.FiveHour,
		FiveResetsAt: p.FiveResetsAt,
		QuotaSampled: p.QuotaSampled,
		FiveSampled:  p.FiveSampled,
		QuotaUnknown: p.QuotaUnknown,
	}
	return nil
}

func (c *claudeQuotaCache) evalProject(ctx context.Context, projectID int64) (*claudeQuotaHold, *AutopilotMeter, AutopilotLimits, error) {
	var zeroLim AutopilotLimits
	if c.ownerID == 0 {
		return nil, nil, zeroLim, nil
	}
	if err := c.loadSnap(ctx); err != nil {
		return nil, nil, zeroLim, err
	}
	if c.snapGuard != nil {
		return &claudeQuotaHold{
			Kind:   PauseGuard,
			Reason: guardPausePrefix + c.snapGuard.Reason,
			Until:  c.snapGuard.Until,
		}, nil, zeroLim, nil
	}
	if c.snapOff || c.snapMeter == nil {
		return nil, nil, zeroLim, nil
	}
	lim := waypointAutopilotDefaults().over(c.snapRows[0].limits)
	if projectID != 0 {
		if p, ok := c.snapRows[projectID]; ok {
			lim = lim.over(p.limits)
		}
	}
	why, recheck := quotaPaused(c.snapMeter, lim, c.snapNow)
	if why != "" {
		return &claudeQuotaHold{
			Kind:   pauseReason(why),
			Reason: why,
			Until:  recheck,
		}, c.snapMeter, lim, nil
	}
	return nil, c.snapMeter, lim, nil
}

func (c *claudeQuotaCache) autopilotProjectRows(ctx context.Context) (map[int64]autopilotRow, error) {
	if c.ownerID == 0 {
		return nil, nil
	}
	if err := c.loadSnap(ctx); err != nil {
		return nil, err
	}
	return c.snapRows, nil
}

// quotaExhausted reports whether Claude Code quota is physically exhausted
// (>=99% full, unless limits are off) or hit a runtime plan-limit 429
// (auditSpent), distinct from a live quota guard hold (PauseGuard).
func (c *claudeQuotaCache) quotaExhausted(ctx context.Context) bool {
	if c.ownerID == 0 {
		return false
	}
	if !c.exhaustSet {
		now := c.s.now()
		c.exhausted = c.s.claudeQuotaExhaustedQ(ctx, c.q, c.ownerID, now)
		c.exhaustSet = true
	}
	return c.exhausted
}

func (s *Service) claudeQuotaExhaustedQ(ctx context.Context, q queryer, ownerID int64, now time.Time) bool {
	if ownerID == 0 {
		return false
	}
	if s.auditSpentClaudeActive(ctx, ownerID, now) {
		return true
	}
	if s.claudeQuotaLimitsOffQ(ctx, q, ownerID, now) {
		return false
	}
	return s.quotaFullUntilPoolQ(ctx, q, ownerID, QuotaPoolClaude, now).After(now)
}

// projectHold returns the recorded Claude quota hold for projectID (0 for owner
// defaults), excluding transient in-flight reservations.
func (c *claudeQuotaCache) projectHold(ctx context.Context, projectID int64) (*claudeQuotaHold, error) {
	if c.ownerID == 0 {
		return nil, nil
	}
	r, ok := c.byProj[projectID]
	if !ok {
		r.hold, _, _, r.err = c.evalProject(ctx, projectID)
		if readFault(r.err) {
			c.s.log.WarnContext(ctx, "read Claude quota hold for runner jobs", "owner", c.ownerID, "project", projectID, "err", r.err)
		}
		c.byProj[projectID] = r
	}
	return r.hold, r.err
}

// projectHeld reports whether recorded Claude quota holds automated jobs for
// projectID (0 for owner defaults), caching the lookup for the life of the cache.
func (c *claudeQuotaCache) projectHeld(ctx context.Context, projectID int64) (bool, error) {
	h, err := c.projectHold(ctx, projectID)
	return h != nil, err
}

// claimHoldExcluding returns the claim-time Claude quota hold for projectID
// (including in-flight job serialization excluding excludeJobID), reusing the
// cache's single owner quota snapshot without re-scanning quota_samples.
func (c *claudeQuotaCache) claimHoldExcluding(ctx context.Context, projectID, excludeJobID int64) (*claudeQuotaHold, error) {
	if c.ownerID == 0 {
		return nil, nil
	}
	if excludeJobID == 0 {
		if r, ok := c.claimByProj[projectID]; ok {
			return r.hold, r.err
		}
	}
	hold, m, lim, err := c.evalProject(ctx, projectID)
	if err == nil && hold == nil && m != nil {
		hold, err = c.s.claudeInFlightPaceHoldQ(ctx, c.q, c.ownerID, m, lim, c.snapNow, excludeJobID)
	}
	if readFault(err) {
		c.s.log.WarnContext(ctx, "read claim-time Claude quota hold for runner jobs", "owner", c.ownerID, "project", projectID, "err", err)
	}
	if excludeJobID == 0 {
		c.claimByProj[projectID] = claudeQuotaRead{hold: hold, err: err}
	}
	return hold, err
}

// claimHold returns the claim-time Claude quota hold for projectID, including
// in-flight job serialization near the pace/ceiling limit.
func (c *claudeQuotaCache) claimHold(ctx context.Context, projectID int64) (*claudeQuotaHold, error) {
	return c.claimHoldExcluding(ctx, projectID, 0)
}

// held is whether Claude quota (including in-flight claim serialization) holds
// such a job now. An error (logged here) means it can't be told. Claiming then
// fails open: a fault that lasts mustn't freeze the runners, and one that
// doesn't is read again at the next poll. Expiry, which can't be undone, waits
// (sweepQueued).
func (c *claudeQuotaCache) held(ctx context.Context, kind, source, cli string, projectID int64) (bool, error) {
	if c.ownerID == 0 || !isAutomatedClaudeJob(kind, source, cli) {
		return false, nil
	}
	h, err := c.claimHold(ctx, projectID)
	return h != nil, err
}

// The errors of a queued job that expired while Claude quota held it, or when
// Waypoint couldn't read whether it did (expiredInHold). None blames a runner.
const (
	jobHeldUnwantedError = "Claude quota held this job back for a day, and nothing waits for it any more."
	jobHeldTooLongError  = "Claude quota held this job back for 8 days."
	jobHoldUnreadError   = "This job waited 8 days, and Waypoint can't read whether Claude quota holds it back."
)

// expiredInHold: a job that ended in state with error msg expired because of
// a Claude quota hold, or one that couldn't be ruled out, and not for want of
// a runner.
func expiredInHold(state, msg string) bool {
	return state == "expired" && (msg == jobHeldUnwantedError || msg == jobHeldTooLongError || msg == jobHoldUnreadError)
}

// quotaHeldNoteEvery is how stale runner_jobs.quota_held_at may get while a
// hold lasts, so the 30-second sweep doesn't write every held job each time.
const quotaHeldNoteEvery = 10 * time.Minute

// sweptJob is a runner job CheckRunners looks at.
type sweptJob struct {
	id, ownerID, sourceID, projectID int64
	state, kind, source, cli         string
	createdAt, quotaHeldAt           int64
}

// sweepQueued is CheckRunners' part for a queued job: it notes in
// quota_held_at that Claude quota holds the job now, and returns why the job
// expires, "" when it stays queued. Expiry can't be undone, so it goes by the
// noted hold alone (queuedExpiry), and waits for a sweep that can read quota
// when this one can't, up to runnerHeldFor: no hold lasts longer. Past that the
// job expires, but no runner is blamed for what may have been a hold.
func (t *tx) sweepQueued(ctx context.Context, c *claudeQuotaCache, o sweptJob, now int64) (string, error) {
	noted := o.quotaHeldAt
	held, err := c.held(ctx, o.kind, o.source, o.cli, o.projectID)
	if err != nil {
		if now-o.createdAt > runnerHeldFor.Milliseconds() {
			return jobHoldUnreadError, nil
		}
		return "", nil
	}
	if held {
		o.quotaHeldAt = now
	}
	why, err := t.queuedExpiry(ctx, o, now)
	if err != nil || why != "" || !held || now-noted < quotaHeldNoteEvery.Milliseconds() {
		return why, err
	}
	_, err = t.ExecContext(ctx, `UPDATE runner_jobs SET quota_held_at = ? WHERE id = ? AND state = 'queued'`, now, o.id)
	return "", err
}

// queuedExpiry is why a queued job expires at now, "" when it doesn't. A job
// has runnerQueuedFor to be taken, counted from when Claude quota last held it.
// One that outlasts its first day that way stays only while something waits
// for its result and never past runnerHeldFor: a long hold otherwise piles up
// jobs that run stale once it clears.
func (t *tx) queuedExpiry(ctx context.Context, o sweptJob, now int64) (string, error) {
	day, age := runnerQueuedFor.Milliseconds(), now-o.createdAt
	switch {
	case age <= day:
		return "", nil
	case now-o.quotaHeldAt > day:
		return jobUntakenError, nil
	case age > runnerHeldFor.Milliseconds():
		return jobHeldTooLongError, nil
	}
	wanted, err := t.heldJobWanted(ctx, o)
	if err != nil || wanted {
		return "", err
	}
	return jobHeldUnwantedError, nil
}

// heldJobWanted: what queued the job still waits for it. A bot's run
// (bot_run) cancels its job when it stops waiting, hours before a day is up,
// so one older than that was left by a restart; a source not listed has
// nothing to ask.
func (t *tx) heldJobWanted(ctx context.Context, o sweptJob) (bool, error) {
	var q string
	switch o.source {
	case babysitSource:
		q = `SELECT EXISTS (SELECT 1 FROM babysits WHERE id = ? AND job_id = ? AND ended_at IS NULL)`
	case auditSource:
		q = `SELECT EXISTS (SELECT 1 FROM code_audits a LEFT JOIN pull_requests p ON p.id = a.pr_id
			WHERE a.id = ? AND a.job_id = ? AND a.status IN ('queued', 'running') AND (p.id IS NULL OR p.state IN ('open', 'draft')))`
	case "automation_step":
		q = `SELECT EXISTS (SELECT 1 FROM automation_runs r JOIN runner_jobs j ON j.source_id = r.id
			WHERE r.id = ? AND j.id = ? AND r.status IN ('queued', 'running', 'waiting'))`
	case prReconcileSource:
		q = `SELECT EXISTS (SELECT 1 FROM pr_overlaps WHERE id = ? AND runner_job_id = ? AND status IN ('queued', 'running', 'applying'))`
	default:
		return false, nil
	}
	var ok bool
	err := t.QueryRowContext(ctx, q, o.sourceID, o.id).Scan(&ok)
	return ok, err
}

// jobQuotaHoldInfoQ re-checks whether queued job id is an automated Claude job
// currently held by Claude quota (including in-flight serialization) inside
// queryer q, returning the hold details for logging and telemetry.
func (s *Service) jobQuotaHoldInfoQ(ctx context.Context, q queryer, cache *claudeQuotaCache, jobID int64) (*claudeQuotaHold, error) {
	var kind, source, cli string
	var projectID int64
	err := q.QueryRowContext(ctx, `SELECT kind, source, cli, coalesce(project_id, 0) FROM runner_jobs WHERE id = ? AND state = 'queued'`, jobID).
		Scan(&kind, &source, &cli, &projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !isAutomatedClaudeJob(kind, source, cli) {
		return nil, nil
	}
	return cache.claimHold(ctx, projectID)
}

// jobQuotaHold returns the active Claude quota hold for a queued runner job
// (nil if the job is not an automated Claude job or no hold is active).
func (s *Service) jobQuotaHold(ctx context.Context, jobID, ownerID int64, kind, source, cli string) *claudeQuotaHold {
	if !isAutomatedClaudeJob(kind, source, cli) {
		return nil
	}
	var projectID int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(project_id, 0) FROM runner_jobs WHERE id = ?`, jobID).Scan(&projectID); err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read project for queued job quota hold", "job", jobID, "err", err)
		}
		return nil
	}
	h, err := s.claudeClaimQuotaHoldFor(ctx, s.db.R, ownerID, projectID, 0)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read Claude quota hold for queued job", "job", jobID, "owner", ownerID, "err", err)
		}
		return nil
	}
	return h
}
