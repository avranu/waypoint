package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// babysitQuotaWaitPrefix starts the wait text of a babysit resting because its
// owner's Claude quota is paused (quotaPaused) or held by the live quota guard
// (guardHoldFor). Never sent to Claude agents in prompts (WP-2396).
const babysitQuotaWaitPrefix = "resting for Claude quota: "

// claudeQuotaHold describes an active Claude quota pause or live quota guard
// hold that defers automated Claude babysitter rounds and runner jobs (WP-2460).
type claudeQuotaHold struct {
	Kind   string    // PauseGuard, PauseFiveHour, PauseWeekMax, PauseWeek
	Reason string    // human-readable explanation for operators and logs
	Until  time.Time // when the hold is expected to clear (zero if unknown)
}

// isBabysitQuotaWait reports whether wait is a Claude quota hold wait text.
func isBabysitQuotaWait(wait string) bool {
	return strings.HasPrefix(wait, babysitQuotaWaitPrefix) ||
		strings.Contains(wait, earlyRoundHeldSep+babysitQuotaWaitPrefix)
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
	msg := "Held for Claude quota: " + h.Reason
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

// babysitCLIModel splits an optional "<cli>/<model>" prefix (when <cli> is a
// registered runner CLI such as "antigravity", "opencode", "codex", "cursor",
// or "claude") from a babysit's configured model. Plain model names ("sonnet",
// "opus", "haiku") default to the "claude" CLI.
func babysitCLIModel(model string) (cli, name string) {
	if c, rest, ok := strings.Cut(model, "/"); ok && rest != "" && slices.Contains(runnerCLIs, c) {
		return c, rest
	}
	return "claude", model
}

// babysitRoundCLI returns the runner CLI that executes a babysit round.
// Currently "claude" unless b.Model explicitly names another runner CLI
// (e.g. "antigravity/gemini-4-neon"); kept centralized so rung-based CLI
// routing (such as WP-2394's Antigravity assessor) plugs into one place.
func babysitRoundCLI(b *Babysit, _ roundPlan) string {
	if b == nil {
		return "claude"
	}
	cli, _ := babysitCLIModel(b.Model)
	return cli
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
// projectID, or owner defaults when 0) should be held due to either:
//  1. an active live quota guard hold (guardHoldFor), or
//  2. an active Claude quota pause (quotaPaused), respecting quotaOffUntil.
func (s *Service) claudeQuotaHoldFor(ctx context.Context, q queryer, ownerID, projectID int64) (*claudeQuotaHold, error) {
	if ownerID == 0 {
		return nil, nil
	}
	now := s.now()
	h, err := s.guardHoldForQ(ctx, q, ownerID)
	if err != nil {
		return nil, err
	}
	if h != nil && h.Until.After(now) {
		return &claudeQuotaHold{
			Kind:   PauseGuard,
			Reason: guardPausePrefix + h.Reason,
			Until:  h.Until,
		}, nil
	}
	var off int64
	if err := q.QueryRowContext(ctx, `SELECT quota_off_until FROM autopilot_settings WHERE user_id = ? AND project_id IS NULL`, ownerID).Scan(&off); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if off > now.UnixMilli() {
		return nil, nil
	}
	_, lim, err := s.autopilotFor(ctx, q, ownerID, projectID)
	if err != nil {
		return nil, err
	}
	p, err := s.readQuotaPoolQ(ctx, q, ownerID, QuotaPoolClaude, now)
	if err != nil {
		return nil, err
	}
	m := &AutopilotMeter{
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
	why, recheck := quotaPaused(m, lim, now)
	if why == "" {
		return nil, nil
	}
	return &claudeQuotaHold{
		Kind:   pauseReason(why),
		Reason: why,
		Until:  recheck,
	}, nil
}

// babysitQuotaHold evaluates Claude quota holds for b on pr, resolving the
// project for project-scoped autopilot limits.
func (s *Service) babysitQuotaHold(ctx context.Context, b *Babysit, pr *PullRequest) (*claudeQuotaHold, error) {
	if b == nil || b.ownerID == 0 {
		return nil, nil
	}
	projectID := b.ownerProject
	if projectID == 0 && pr != nil {
		pid, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
		if err != nil {
			if readFault(err) {
				s.log.WarnContext(ctx, "read project for babysit Claude quota check", "babysit", b.ID, "repo", pr.Repo, "number", pr.Number, "err", err)
			}
		} else {
			projectID = pid
		}
	}
	return s.claudeQuotaHoldFor(ctx, s.db.R, b.ownerID, projectID)
}

// wakeQuotaHeldBabysits nudges active babysits owned by ownerID that are
// currently resting for Claude quota so they resume promptly when quota clears,
// a guard hold is lifted, or quota limits are turned off.
func (s *Service) wakeQuotaHeldBabysits(ctx context.Context, ownerID int64) {
	if ownerID == 0 {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT pr_id FROM babysits
		WHERE owner_id = ? AND ended_at IS NULL AND coalesce(job_id, 0) = 0
		  AND state = ? AND wait LIKE ?`,
		ownerID, BabysitResting, babysitQuotaWaitPrefix+"%")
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

// claudeQuotaCache memoizes claudeQuotaHoldFor by projectID for one owner
// across a single runner claim poll or jobsAhead scan so every candidate job
// in the same poll agrees without repeated DB queries.
type claudeQuotaCache struct {
	s       *Service
	q       queryer
	ownerID int64
	byProj  map[int64]*claudeQuotaHold
}

func (s *Service) newClaudeQuotaCache(q queryer, ownerID int64) *claudeQuotaCache {
	return &claudeQuotaCache{s: s, q: q, ownerID: ownerID, byProj: map[int64]*claudeQuotaHold{}}
}

func (c *claudeQuotaCache) holdFor(ctx context.Context, projectID int64) *claudeQuotaHold {
	if c == nil || c.ownerID == 0 {
		return nil
	}
	if h, ok := c.byProj[projectID]; ok {
		return h
	}
	h, err := c.s.claudeQuotaHoldFor(ctx, c.q, c.ownerID, projectID)
	if err != nil {
		if readFault(err) {
			c.s.log.WarnContext(ctx, "read Claude quota hold for runner claim", "owner", c.ownerID, "project", projectID, "err", err)
		}
		// Fail open on transient DB read error so a read fault doesn't freeze runners.
		c.byProj[projectID] = nil
		return nil
	}
	c.byProj[projectID] = h
	return h
}

func (c *claudeQuotaCache) held(ctx context.Context, kind, source, cli string, projectID int64) bool {
	if !isAutomatedClaudeJob(kind, source, cli) {
		return false
	}
	return c.holdFor(ctx, projectID) != nil
}

// jobQuotaHeldQ re-checks whether queued job id is an automated Claude job
// currently held by Claude quota inside queryer q (used inside claimRunnerJob's
// write transaction so a newly arrived quota sample or guard hold cannot race
// claimable).
func (s *Service) jobQuotaHeldQ(ctx context.Context, q queryer, cache *claudeQuotaCache, jobID int64) bool {
	var kind, source, cli string
	var projectID int64
	err := q.QueryRowContext(ctx, `SELECT kind, source, cli, coalesce(project_id, 0) FROM runner_jobs WHERE id = ? AND state = 'queued'`, jobID).
		Scan(&kind, &source, &cli, &projectID)
	if err != nil {
		return false
	}
	return cache.held(ctx, kind, source, cli, projectID)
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
	h, err := s.claudeQuotaHoldFor(ctx, s.db.R, ownerID, projectID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read Claude quota hold for queued job", "job", jobID, "owner", ownerID, "err", err)
		}
		return nil
	}
	return h
}
