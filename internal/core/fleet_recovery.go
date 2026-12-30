package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/fleetrecovery"
)

const fleetRecoveryEvery = 2 * time.Minute

var errAuditJobAlreadyClaimed = errors.New("audit runner job is no longer queued")

// FleetRecoveryReport summarizes one tick of Layer 2's independent fleet stall
// detector and bounded self-recovery loop (WP-2999).
type FleetRecoveryReport struct {
	Planned   int
	Executed  int
	Escalated int
	Actions   []fleetrecovery.PlanAction
}

// runFleetRecovery runs Layer 2's strictly independent stall detector in its
// own goroutine beside watchJobHealth and runHealthWatchdog so a stalled main
// scheduler loop or broken Layer 1 routing cannot starve recovery (WP-2999).
func (s *Service) runFleetRecovery(ctx context.Context) {
	every := s.fleetRecoveryTick
	if every <= 0 {
		every = fleetRecoveryEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.DisableFleetRecovery {
				continue
			}
			rep := s.RunFleetRecoveryOnce(ctx)
			if rep.Planned > 0 || rep.Executed > 0 || rep.Escalated > 0 {
				s.log.InfoContext(ctx, "fleet recovery tick completed", "planned", rep.Planned, "executed", rep.Executed, "escalated", rep.Escalated)
			}
		}
	}
}

// RunFleetRecoveryOnce executes one synchronous tick of Layer 2's outcome-based
// fleet stall detector and bounded self-recovery loop. It operates strictly on
// ground-truth SQLite state + runner/quota tables without depending on Layer 1
// routing/fallback logic, and is safe to invoke directly from tests (WP-2999).
func (s *Service) RunFleetRecoveryOnce(ctx context.Context) FleetRecoveryReport {
	return s.RunFleetRecoveryWithConfig(ctx, fleetrecovery.DefaultConfig())
}

// RunFleetRecoveryWithConfig runs one Layer 2 tick with explicit thresholds.
func (s *Service) RunFleetRecoveryWithConfig(ctx context.Context, cfg fleetrecovery.Config) FleetRecoveryReport {
	now := s.now()
	// Sweep expired in-memory pool overrides on every tick (including disabled
	// or transient-error ticks) so stale PR entries never linger (Audit 7296.2, 7301.7).
	s.sweepExpiredFleetRecoveryOverrides(now)
	if s.DisableFleetRecovery {
		return FleetRecoveryReport{}
	}
	snap, err := s.collectFleetRecoverySnapshot(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "fleet recovery: collect snapshot", "err", err)
		}
		return FleetRecoveryReport{}
	}
	ledger, err := s.loadFleetRecoveryLedger(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "fleet recovery: load ledger", "err", err)
		}
		return FleetRecoveryReport{}
	}
	// Prune stale resolved ledger rows ONLY after verifying ground-truth
	// resolution (never while a continuation/recovery job is still in flight)
	// so future separate stall episodes recover cleanly without resetting the
	// bounded retry cap mid-flight (Audit 7213.10, 7301.1).
	s.pruneResolvedFleetRecoveryLedger(ctx, snap, ledger, now)
	actions := fleetrecovery.Plan(now, cfg, snap, ledger)
	rep := FleetRecoveryReport{Planned: len(actions), Actions: actions}
	for _, act := range actions {
		if ctx.Err() != nil {
			break
		}
		if act.Escalate {
			if s.escalateFleetRecoveryAction(ctx, act, now) {
				rep.Escalated++
			}
			continue
		}
		outcome, detail := s.executeFleetRecoveryAction(ctx, act, cfg, now)
		if outcome != "" {
			rep.Executed++
		}
		s.recordFleetRecoveryAttempt(ctx, act, cfg, now, outcome, detail)
	}
	return rep
}

// collectFleetRecoverySnapshot gathers ground-truth stall signals directly from
// SQLite without calling Layer 1 dispatch/routing/LLM functions (WP-2999).
func (s *Service) collectFleetRecoverySnapshot(ctx context.Context, now time.Time) (fleetrecovery.Snapshot, error) {
	snap := fleetrecovery.Snapshot{
		Pools:        map[int64][]fleetrecovery.PoolHealth{},
		ProjectPools: map[fleetrecovery.PoolScope][]fleetrecovery.PoolHealth{},
	}
	owners := map[int64]bool{}
	scopes := map[fleetrecovery.PoolScope]bool{}
	addScope := func(ownerID, projectID int64) {
		if ownerID > 0 {
			owners[ownerID] = true
			if projectID > 0 {
				scopes[fleetrecovery.PoolScope{OwnerID: ownerID, ProjectID: projectID}] = true
			}
		}
	}

	// 1. Stuck queued audits (Detector A).
	arows, err := s.db.R.QueryContext(ctx, `SELECT a.id, coalesce(a.job_id, 0), coalesce(a.owner_id, 0), coalesce(a.project_id, 0),
			a.repo, a.models, a.slot, a.author_model, coalesce(a.target_family, ''), coalesce(a.explicit_models, 0), coalesce(a.request_key, ''),
			coalesce(a.ref, ''), coalesce(j.cli, ''), coalesce(j.input, ''), coalesce(j.created_at, a.created_at),
			coalesce(a.pr_id, 0), coalesce(a.fix_issue_id, 0)
		FROM code_audits a
		JOIN runner_jobs j ON j.id = a.job_id
		WHERE a.status IN ('queued', 'running') AND j.state = 'queued' AND a.owner_id > 0
		ORDER BY j.created_at ASC LIMIT 50`)
	if err != nil {
		return snap, err
	}
	type rawAudit struct {
		item       fleetrecovery.AuditItem
		prID       int64
		fixIssueID int64
		requestKey string
		ref        string
	}
	var rawAudits []rawAudit
	for arows.Next() {
		var ra rawAudit
		var modelsRaw, authorModel, jobCLI, jobInput string
		var slot int
		var queuedMS int64
		if serr := arows.Scan(&ra.item.AuditID, &ra.item.JobID, &ra.item.OwnerID, &ra.item.ProjectID, &ra.item.Repo, &modelsRaw, &slot, &authorModel, &ra.item.TargetFamily, &ra.item.ExplicitModels, &ra.requestKey, &ra.ref, &jobCLI, &jobInput, &queuedMS, &ra.prID, &ra.fixIssueID); serr != nil {
			s.log.WarnContext(ctx, "fleet recovery: scan stuck audit row", "err", serr)
			continue
		}
		if ra.item.ExplicitModels {
			continue
		}
		ra.item.QueuedSince = msTime(queuedMS)
		ra.item.AuthorFamily = modelFamilyOf(authorModel)
		var parsedModels []AgentModel
		if json.Unmarshal([]byte(modelsRaw), &parsedModels) == nil {
			for _, m := range parsedModels {
				ra.item.ChainModels = append(ra.item.ChainModels, auditModelName(m))
			}
		}
		jobModel := ""
		if slot >= 0 && slot < len(parsedModels) {
			jobModel = parsedModels[slot].Model
		}
		if jobModel == "" && jobInput != "" {
			var parsedIn struct {
				Model string `json:"model"`
			}
			if json.Unmarshal([]byte(jobInput), &parsedIn) == nil {
				jobModel = parsedIn.Model
			}
		}
		// Only track quota-pool-managed CLIs (Claude & Antigravity). Non-quota
		// CLIs like gateway/opencode/codex/cursor have their own queue lanes and
		// must never be misclassified as stuck quota pools (Audit 7213.1).
		if jobCLI != "" {
			pool := quotaPoolForCLI(strings.ToLower(jobCLI), jobModel)
			if pool == QuotaPoolClaude || pool == QuotaPoolAntigravityGemini || pool == QuotaPoolAntigravity3P {
				ra.item.BlockedPool = pool
			}
		}
		if ra.item.BlockedPool != "" {
			rawAudits = append(rawAudits, ra)
		}
	}
	_ = arows.Close()
	for _, ra := range rawAudits {
		ra.item.HumanBlocked = s.hasOpenHumanRequest(ctx, ra.fixIssueID, ra.prID)
		ra.item.SiblingFamilies = s.siblingAuditFamilies(ctx, ra.item.AuditID, ra.prID, ra.ref, ra.requestKey)
		addScope(ra.item.OwnerID, ra.item.ProjectID)
		snap.StuckAudits = append(snap.StuckAudits, ra.item)
	}

	// 2. Stranded post-reset deferred "Resume review and ship:" tasks (Detector B).
	// Strictly excludes WP-1081 "Retrospective adversarial review:" tasks,
	// reads ONLY the latest review_quota_events row per retro_issue_id (never
	// stale columns under GROUP BY), respects extended issue hold_until (max
	// of reset_at and hold_until), and also recovers In Progress tasks whose
	// prior automated continuation job failed, cancelled, expired, or finished
	// 'done' without shipping a PR (Audit 7213.7, 7213.8, 7269.1, 7269.3).
	// Recovery grace windows (Audit 7287.7):
	// - 2m after a headless JobAgent finishes 'done' without shipping (allows PR webhook/sync to settle)
	// - 10m after a detached JobSession finishes 'done' (allows interactive CLI to register spawned_by_job)
	// - 20m session heartbeat staleness cutoff (matches Detector C dead-session threshold)
	doneGraceMS := now.Add(-2 * time.Minute).UnixMilli()
	sessionStartGraceMS := now.Add(-10 * time.Minute).UnixMilli()
	staleSessCutoff := now.Add(-20 * time.Minute).UnixMilli()
	drows, err := s.db.R.QueryContext(ctx, `SELECT e.retro_issue_id, i.project_id, coalesce(e.user_id, 0), coalesce(e.pr_id, 0),
			p.key || '-' || i.number, coalesce(op.key || '-' || oi.number, ''), e.repo, e.branch, e.head_sha,
			max(coalesce(e.reset_at, 0), coalesce(i.hold_until, 0)), coalesce(e.created_at, 0),
			(coalesce(i.hold_person, 0) != 0 OR EXISTS(SELECT 1 FROM requests rq WHERE rq.issue_id = i.id AND rq.state = 'open'))
		FROM review_quota_events e
		JOIN issues i ON i.id = e.retro_issue_id
		JOIN projects p ON p.id = i.project_id
		JOIN statuses st ON st.id = i.status_id
		LEFT JOIN issues oi ON oi.id = e.issue_id
		LEFT JOIN projects op ON op.id = oi.project_id
		WHERE e.retro_issue_id IS NOT NULL
			AND e.id = (SELECT MAX(e2.id) FROM review_quota_events e2 WHERE e2.retro_issue_id = e.retro_issue_id)
			AND e.strategy = ?
			AND i.title LIKE ?
			AND (
				st.category = ?
				OR (
					st.category = ?
					AND EXISTS (
						SELECT 1 FROM runner_jobs prev
						WHERE prev.source IN ('quota_followup_resume', 'fleet_recovery')
							AND prev.source_id = i.id
							AND (
								prev.state IN ('failed', 'cancelled', 'expired')
								OR (prev.state = 'done' AND prev.kind != ? AND coalesce(prev.finished_at, 0) <= ?)
								OR (prev.state = 'done' AND prev.kind = ? AND coalesce(prev.finished_at, 0) <= ?)
							)
					)
				)
			)
			AND coalesce(i.claimed_by, '') = ''
			AND NOT EXISTS (SELECT 1 FROM agent_runs ar WHERE (ar.issue_id = i.id OR (e.issue_id IS NOT NULL AND ar.issue_id = e.issue_id)) AND ar.ended_at IS NULL)
			AND NOT EXISTS (
				SELECT 1 FROM runner_jobs prev
				JOIN agent_sessions s ON s.spawned_by_job = prev.id
				WHERE prev.source IN ('quota_followup_resume', 'fleet_recovery')
					AND prev.source_id = i.id
					AND s.ended_at IS NULL AND s.last_seen_at >= ?
			)
			AND NOT EXISTS (
				SELECT 1 FROM runner_jobs hc
				WHERE hc.id = (SELECT MAX(id) FROM runner_jobs WHERE source IN ('quota_followup_resume', 'fleet_recovery') AND source_id = i.id)
					AND hc.state = 'cancelled' AND hc.error LIKE 'Cancelled by %'
			)
			AND NOT EXISTS (SELECT 1 FROM runner_jobs rj WHERE rj.source IN ('quota_followup_resume', 'fleet_recovery') AND rj.source_id = i.id AND rj.state IN ('queued', 'running'))
		ORDER BY max(coalesce(e.reset_at, 0), coalesce(i.hold_until, 0), coalesce(e.created_at, 0)) ASC LIMIT 30`,
		QuotaStrategySkipped, quotaFollowupTitlePrefix+"%", CatTodo, CatInProgress, JobSession, doneGraceMS, JobSession, sessionStartGraceMS, staleSessCutoff)
	if err != nil {
		return snap, err
	}
	for drows.Next() {
		var item fleetrecovery.DeferredItem
		var eventPRID, resetMS, eventCreatedMS int64
		if serr := drows.Scan(&item.IssueID, &item.ProjectID, &item.OwnerID, &eventPRID, &item.IssueKey, &item.OriginalIssueKey, &item.Repo, &item.Branch, &item.HeadSHA, &resetMS, &eventCreatedMS, &item.HumanBlocked); serr != nil {
			s.log.WarnContext(ctx, "fleet recovery: scan deferred follow-up row", "err", serr)
			continue
		}
		if resetMS > 0 {
			item.ResetAt = msTime(resetMS)
		}
		if item.Repo != "" && item.Branch != "" {
			var prID, prUpdatedMS int64
			var prState, prHeadSHA string
			if perr := s.db.R.QueryRowContext(ctx, `SELECT id, state, head_sha, coalesce(merged_at, updated_at) FROM pull_requests
				WHERE repo = ? COLLATE NOCASE AND head_ref = ? AND state IN ('open', 'draft', 'merged') AND outside = 0
				ORDER BY id DESC LIMIT 1`, item.Repo, item.Branch).Scan(&prID, &prState, &prHeadSHA, &prUpdatedMS); perr == nil && prID != 0 {
				if prMatchesDeferredFollowup(prID, prState, prHeadSHA, prUpdatedMS, eventPRID, item.HeadSHA, eventCreatedMS) {
					item.HasOpenPR = true
					item.OpenPRID = prID
					item.OpenPRState = prState
				}
			}
		}
		addScope(item.OwnerID, item.ProjectID)
		snap.StrandedDeferred = append(snap.StrandedDeferred, item)
	}
	_ = drows.Close()

	// 3. Unarmed WipAuto drafts with dead owning sessions (Detector C).
	// Filter actionable candidates in SQL (dead session + either unbabysat
	// work or clean reviewed arm-eligible draft) so 50 stale babysat/live
	// drafts never starve newer stalled drafts (Audit 7213.3, 7213.21).
	urows, err := s.db.R.QueryContext(ctx, `SELECT p.id, p.forge_id, coalesce(p.session_id, 0), coalesce(pr_proj.project_id, 0),
			p.repo, p.head_ref, p.number, p.head_sha, p.wip_auto, coalesce(p.arm_declined, 0), p.ci_state, p.updated_at,
			EXISTS(SELECT 1 FROM babysits b WHERE b.pr_id = p.id AND b.ended_at IS NULL),
			EXISTS(SELECT 1 FROM code_audits ca JOIN code_audit_findings f ON f.audit_id = ca.id WHERE ca.pr_id = p.id AND ca.status = 'done' AND f.state = 'open' AND f.severity IN ('critical', 'high', 'medium')),
			EXISTS(SELECT 1 FROM code_audits ca WHERE ca.pr_id = p.id AND ca.status IN ('queued', 'running', 'failed')),
			EXISTS(SELECT 1 FROM code_audits ca WHERE ca.pr_id = p.id AND (lower(ca.ref) = lower(p.head_sha) OR (ca.to_sha != '' AND lower(ca.to_sha) = lower(p.head_sha))) AND ca.status = 'done' AND coalesce(ca.commit_count, -1) != 0 AND coalesce(ca.attempts, '') NOT LIKE '%"outcome":"nothing"%'),
			EXISTS(SELECT 1 FROM review_comments rc WHERE rc.pr_id = p.id AND rc.resolved = 0 AND rc.outdated = 0 AND rc.verdict IN ('new', 'seen', 'accepted', 'partial', 'needs_person', 'fixing'))
		FROM pull_requests p
		LEFT JOIN project_repos pr_proj ON pr_proj.forge_id = p.forge_id AND lower(pr_proj.repo) = lower(p.repo)
		LEFT JOIN agent_sessions sess ON sess.id = p.session_id
		WHERE p.state = 'draft' AND p.armed_at IS NULL AND p.outside = 0 AND p.superseded_at IS NULL AND p.wip_auto = 1
			AND (p.session_id IS NULL OR p.session_id = 0 OR sess.id IS NULL OR sess.ended_at IS NOT NULL OR sess.last_seen_at < ?)
			AND NOT EXISTS(SELECT 1 FROM babysits bs WHERE bs.id = (SELECT MAX(id) FROM babysits WHERE pr_id = p.id) AND bs.state = ?)
			AND (
				(NOT EXISTS(SELECT 1 FROM babysits b WHERE b.pr_id = p.id AND b.ended_at IS NULL)
					AND (p.ci_state = ? OR EXISTS(SELECT 1 FROM code_audits ca JOIN code_audit_findings f ON f.audit_id = ca.id WHERE ca.pr_id = p.id AND ca.status = 'done' AND f.state = 'open' AND f.severity IN ('critical', 'high', 'medium'))))
				OR (coalesce(p.arm_declined, 0) = 0 AND p.ci_state = ?
					AND EXISTS(SELECT 1 FROM code_audits ca WHERE ca.pr_id = p.id AND (lower(ca.ref) = lower(p.head_sha) OR (ca.to_sha != '' AND lower(ca.to_sha) = lower(p.head_sha))) AND ca.status = 'done' AND coalesce(ca.commit_count, -1) != 0 AND coalesce(ca.attempts, '') NOT LIKE '%"outcome":"nothing"%'))
			)
		ORDER BY p.updated_at ASC LIMIT 50`, staleSessCutoff, BabysitStopped, CIFailed, CIPassed)
	if err != nil {
		return snap, err
	}
	type rawUnarmedDraft struct {
		item              fleetrecovery.UnarmedDraftItem
		forgeID           int64
		headRef           string
		sessID            int64
		hasPendingAudits  bool
		hasCompletedAudit bool
		hasNewComments    bool
	}
	var rawDrafts []rawUnarmedDraft
	for urows.Next() {
		var rd rawUnarmedDraft
		var updatedMS int64
		var ciState string
		if serr := urows.Scan(&rd.item.PRID, &rd.forgeID, &rd.sessID, &rd.item.ProjectID, &rd.item.Repo, &rd.headRef, &rd.item.Number, &rd.item.HeadSHA, &rd.item.WipAuto, &rd.item.ArmDeclined, &ciState, &updatedMS, &rd.item.HasBabysit, &rd.item.HasFindings, &rd.hasPendingAudits, &rd.hasCompletedAudit, &rd.hasNewComments); serr != nil {
			s.log.WarnContext(ctx, "fleet recovery: scan unarmed draft row", "err", serr)
			continue
		}
		rd.item.HasFailedCI = ciState == CIFailed
		// Never auto-arm an unreviewed draft: require CI passed, a completed
		// clean audit on head_sha, no pending/failed audits, no open findings,
		// and no unresolved review comments (Audit 7213.3).
		rd.item.GreenClean = ciState == CIPassed && rd.hasCompletedAudit && !rd.item.HasFindings && !rd.hasPendingAudits && !rd.hasNewComments
		rd.item.StalledSince = msTime(updatedMS)
		rawDrafts = append(rawDrafts, rd)
	}
	_ = urows.Close()
	for _, rd := range rawDrafts {
		item := rd.item
		item.HumanBlocked = s.hasOpenHumanRequest(ctx, 0, item.PRID)
		if item.GreenClean {
			// Respect manual-merge repo policies and branch-level human review holds:
			// a PR legitimately gated on a person is not stalled.
			if pol, ok, perr := s.repoMergePolicy(ctx, rd.forgeID, item.Repo); perr != nil || (ok && !pol.AutoMerge) {
				item.GreenClean = false
			} else if _, _, why, berr := s.branchUnarmedBlock(ctx, item.Repo, rd.headRef, item.PRID); berr != nil || why != "" {
				item.GreenClean = false
			}
		}
		if rd.sessID == 0 {
			item.SessionEnded = true
		} else {
			var endedAt *int64
			var lastSeen int64
			var uid int64
			if serr := s.db.R.QueryRowContext(ctx, `SELECT user_id, ended_at, last_seen_at FROM agent_sessions WHERE id = ?`, rd.sessID).Scan(&uid, &endedAt, &lastSeen); serr == nil {
				item.OwnerID = uid
				item.SessionEnded = endedAt != nil || now.Sub(msTime(lastSeen)) > 20*time.Minute
			} else {
				item.SessionEnded = true
			}
		}
		addScope(item.OwnerID, item.ProjectID)
		snap.UnarmedDrafts = append(snap.UnarmedDrafts, item)
	}

	// 4. Resting babysitters parked on quota/opencode (Detector D).
	brows, err := s.db.R.QueryContext(ctx, `SELECT b.id, b.pr_id, b.owner_id, coalesce(b.owner_project_id, 0),
			p.repo, p.number, p.head_sha, b.wait, coalesce(b.cli_limits, ''), b.updated_at
		FROM babysits b
		JOIN pull_requests p ON p.id = b.pr_id
		WHERE b.ended_at IS NULL AND b.state = ? AND coalesce(b.job_id, 0) = 0
			AND p.state IN ('open', 'draft') AND p.outside = 0 AND p.superseded_at IS NULL
			AND (b.wait LIKE ? OR b.wait LIKE ? OR b.wait LIKE '%OpenLLMs%')
			AND b.wait NOT LIKE '%quota guard%'
		ORDER BY b.updated_at ASC LIMIT 50`,
		BabysitResting, babysitQuotaWaitPrefix+"%", "%"+earlyRoundHeldSep+babysitQuotaWaitPrefix+"%")
	if err != nil {
		return snap, err
	}
	nowMS := now.UnixMilli()
	for brows.Next() {
		var item fleetrecovery.RestingBabysitItem
		var updatedMS int64
		var cliLimitsRaw string
		if serr := brows.Scan(&item.BabysitID, &item.PRID, &item.OwnerID, &item.ProjectID, &item.Repo, &item.Number, &item.HeadSHA, &item.Wait, &cliLimitsRaw, &updatedMS); serr != nil {
			s.log.WarnContext(ctx, "fleet recovery: scan resting babysit row", "err", serr)
			continue
		}
		item.HumanBlocked = s.hasOpenHumanRequest(ctx, 0, item.PRID)
		item.RestingSince = msTime(updatedMS)
		item.BlockedPool = QuotaPoolClaude
		if strings.Contains(item.Wait, "OpenLLMs") {
			item.BlockedPool = "opencode"
		}
		if cliLimitsRaw != "" {
			var lims map[string]cliLimit
			if json.Unmarshal([]byte(cliLimitsRaw), &lims) == nil {
				for k, l := range lims {
					if l.Until <= nowMS {
						continue
					}
					switch strings.ToLower(strings.TrimSpace(k)) {
					case QuotaPoolClaude:
						item.BackedOffPools = append(item.BackedOffPools, QuotaPoolClaude)
					case QuotaPoolAntigravityGemini, assessorCLI:
						item.BackedOffPools = append(item.BackedOffPools, QuotaPoolAntigravityGemini)
					case QuotaPoolAntigravity3P:
						item.BackedOffPools = append(item.BackedOffPools, QuotaPoolAntigravity3P)
					default:
						item.BackedOffPools = append(item.BackedOffPools, k)
					}
				}
			}
		}
		addScope(item.OwnerID, item.ProjectID)
		snap.RestingBabysits = append(snap.RestingBabysits, item)
	}
	_ = brows.Close()

	// 5. Armed PRs blocked solely by obsolete merge-queue candidate push failures (Detector E).
	crows, err := s.db.R.QueryContext(ctx, `SELECT p.id, p.forge_id, coalesce(pr_proj.project_id, 0),
			p.repo, p.number, p.head_sha, p.base_ref, p.updated_at,
			(SELECT count(*) FROM pull_requests d WHERE d.forge_id = p.forge_id AND lower(d.repo) = lower(p.repo) AND d.base_ref = p.head_ref AND d.state IN ('open', 'draft'))
		FROM pull_requests p
		LEFT JOIN project_repos pr_proj ON pr_proj.forge_id = p.forge_id AND lower(pr_proj.repo) = lower(p.repo)
		WHERE p.armed_at IS NOT NULL AND p.state IN ('open', 'draft') AND p.outside = 0 AND p.superseded_at IS NULL
			AND p.ci_state = ?
		ORDER BY p.updated_at ASC LIMIT 30`, CIFailed)
	if err != nil {
		return snap, err
	}
	type candPR struct {
		pr                 PullRequest
		projectID          int64
		updatedMS          int64
		humanBlocked       bool
		blockingDownstream int
	}
	var candPRs []candPR
	for crows.Next() {
		var c candPR
		if serr := crows.Scan(&c.pr.ID, &c.pr.ForgeID, &c.projectID, &c.pr.Repo, &c.pr.Number, &c.pr.HeadSHA, &c.pr.BaseRef, &c.updatedMS, &c.blockingDownstream); serr != nil {
			s.log.WarnContext(ctx, "fleet recovery: scan obsolete candidate row", "err", serr)
			continue
		}
		c.humanBlocked = s.hasOpenHumanRequest(ctx, 0, c.pr.ID)
		candPRs = append(candPRs, c)
	}
	_ = crows.Close()
	for _, c := range candPRs {
		failedChecks, ferr := s.prFailedPRChecks(ctx, &c.pr)
		if ferr != nil || !allFailedMergeQueueCandidatePush(failedChecks) {
			continue
		}
		tip := s.baseTipForPR(ctx, &c.pr)
		if tip == "" {
			continue
		}
		oldBase, obs, oerr := s.obsoleteCandidateBaseSHA(ctx, &c.pr, tip)
		if oerr != nil || !obs {
			continue
		}
		snap.ObsoleteCandidates = append(snap.ObsoleteCandidates, fleetrecovery.ObsoleteCandidateItem{
			PRID:               c.pr.ID,
			ProjectID:          c.projectID,
			Repo:               c.pr.Repo,
			Number:             c.pr.Number,
			HeadSHA:            c.pr.HeadSHA,
			BaseRef:            c.pr.BaseRef,
			CandidateBaseSHA:   oldBase,
			CurrentBaseTip:     tip,
			BlockingDownstream: c.blockingDownstream,
			StalledSince:       msTime(c.updatedMS),
			HumanBlocked:       c.humanBlocked,
		})
	}

	// Build ground-truth per-owner and per-(owner, project) pool health strictly
	// from runner heartbeats and quota_samples / poolQuotaHoldFor (never Layer 1
	// routing), respecting stricter project-level quota limits (Audit 7213.9).
	for ownerID := range owners {
		snap.Pools[ownerID] = s.groundTruthOwnerPools(ctx, ownerID, 0, now)
	}
	for sc := range scopes {
		snap.ProjectPools[sc] = s.groundTruthOwnerPools(ctx, sc.OwnerID, sc.ProjectID, now)
	}
	return snap, nil
}

func (s *Service) groundTruthOwnerPools(ctx context.Context, ownerID, projectID int64, now time.Time) []fleetrecovery.PoolHealth {
	runners, err := s.ownerRunners(ctx, ownerID)
	if err != nil {
		return nil
	}
	agSonnet := s.antigravitySonnetAuditModelFor(ctx, ownerID).Model
	defs := []struct {
		pool   string
		cli    string
		model  string
		family string
	}{
		{pool: QuotaPoolAntigravityGemini, cli: assessorCLI, model: assessorModel, family: "gemini"},
		{pool: QuotaPoolAntigravity3P, cli: assessorCLI, model: agSonnet, family: "claude"},
		{pool: QuotaPoolClaude, cli: claudeCLI, model: "sonnet", family: "claude"},
	}
	var out []fleetrecovery.PoolHealth
	for _, d := range defs {
		var auditReady, agentReady bool
		for _, r := range runners {
			if !r.Online || s.runnerDraining(r) {
				continue
			}
			if runnerCanTake(r, jobNeeds{kind: JobAudit, cli: d.cli}) {
				auditReady = true
			}
			if runnerCanTake(r, jobNeeds{kind: JobAgent, cli: d.cli}) {
				agentReady = true
			}
		}
		healthy := auditReady || agentReady
		pauseGuarded := false
		if s.auditModelSpent(ctx, ownerID, AgentModel{CLI: d.cli, Model: d.model}, now) {
			healthy = false
		}
		if hold, herr := s.poolQuotaHoldFor(ctx, s.db.R, ownerID, projectID, d.pool); herr == nil && hold != nil {
			healthy = false
			if hold.Kind == PauseGuard {
				pauseGuarded = true
			}
		}
		if !auditReady && !agentReady && !pauseGuarded {
			continue
		}
		out = append(out, fleetrecovery.PoolHealth{
			Pool:         d.pool,
			CLI:          d.cli,
			Model:        d.model,
			Family:       d.family,
			Healthy:      healthy,
			PauseGuarded: pauseGuarded,
			RunnerOnline: auditReady || agentReady,
			SupportsJob:  map[string]bool{"audit": auditReady, "agent": agentReady},
		})
	}
	return out
}

// siblingAuditFamilies returns model families already covered by sibling audits
// on the same review round or pull request head so Layer 2 reroutes never
// collapse cross-family review diversity (Audit 7269.2).
func (s *Service) siblingAuditFamilies(ctx context.Context, auditID, prID int64, ref, requestKey string) []string {
	var fams []string
	addFam := func(f string) {
		f = strings.ToLower(strings.TrimSpace(f))
		if f == "" {
			return
		}
		for _, cur := range fams {
			if cur == f {
				return
			}
		}
		fams = append(fams, f)
	}
	if rest, ok := strings.CutPrefix(requestKey, "review-round:"); ok {
		roundPart, _, _ := strings.Cut(rest, ":")
		if roundPart != "" {
			prefix := "review-round:" + roundPart
			rows, err := s.db.R.QueryContext(ctx, `SELECT coalesce(model, ''), coalesce(target_family, ''), coalesce(models, '')
				FROM code_audits
				WHERE id != ? AND status IN ('queued', 'running', 'done')
					AND (request_key = ? OR request_key LIKE ?)
					AND request_key NOT LIKE '%:check%'`, auditID, prefix, prefix+":%")
			if err == nil {
				for rows.Next() {
					var model, tf, modelsRaw string
					if serr := rows.Scan(&model, &tf, &modelsRaw); serr != nil {
						s.log.WarnContext(ctx, "fleet recovery: scan review-round sibling audit row", "audit", auditID, "err", serr)
						continue
					}
					if tf != "" {
						addFam(tf)
					}
					if f := modelFamilyOf(model); f != "" {
						addFam(f)
					}
					var ms []AgentModel
					if json.Unmarshal([]byte(modelsRaw), &ms) == nil && len(ms) > 0 {
						if f := modelFamilyOf(ms[0].Model); f != "" {
							addFam(f)
						}
					}
				}
				_ = rows.Close()
			}
		}
	}
	if prID != 0 && ref != "" {
		rows, err := s.db.R.QueryContext(ctx, `SELECT coalesce(model, ''), coalesce(target_family, ''), coalesce(models, ''), coalesce(slot, 0)
			FROM code_audits
			WHERE id != ? AND pr_id = ? AND (lower(ref) = lower(?) OR (to_sha != '' AND lower(to_sha) = lower(?))) AND status IN ('queued', 'running', 'done')`, auditID, prID, ref, ref)
		if err == nil {
			for rows.Next() {
				var model, tf, modelsRaw string
				var slot int
				if serr := rows.Scan(&model, &tf, &modelsRaw, &slot); serr != nil {
					s.log.WarnContext(ctx, "fleet recovery: scan PR sibling audit row", "audit", auditID, "pr", prID, "err", serr)
					continue
				}
				if tf != "" {
					addFam(tf)
				}
				if f := modelFamilyOf(model); f != "" {
					addFam(f)
				}
				var ms []AgentModel
				if json.Unmarshal([]byte(modelsRaw), &ms) == nil && len(ms) > 0 {
					idx := 0
					if slot >= 0 && slot < len(ms) {
						idx = slot
					}
					if f := modelFamilyOf(ms[idx].Model); f != "" {
						addFam(f)
					}
				}
			}
			_ = rows.Close()
		}
	}
	return fams
}

func (s *Service) sweepExpiredFleetRecoveryOverrides(now time.Time) {
	s.fleetRecoveryOverrides.Range(func(k, v any) bool {
		if ov, ok := v.(fleetRecoveryPoolOverride); !ok || !ov.expires.After(now) {
			s.fleetRecoveryOverrides.Delete(k)
		}
		return true
	})
}

// pruneResolvedFleetRecoveryLedger removes ledger entries whose target is no
// longer present in the current stalled snapshot and whose last attempt is at
// least 1 hour old, so future separate stall episodes on the same head start
// fresh instead of staying permanently escalated (Audit 7213.10).
func (s *Service) pruneResolvedFleetRecoveryLedger(ctx context.Context, snap fleetrecovery.Snapshot, ledger map[fleetrecovery.LedgerKey]fleetrecovery.LedgerEntry, now time.Time) {
	if len(ledger) == 0 {
		return
	}
	type targetKey struct {
		kind       string
		targetType string
		targetID   int64
	}
	active := make(map[targetKey]bool, len(snap.StuckAudits)+len(snap.StrandedDeferred)+len(snap.UnarmedDrafts)+len(snap.RestingBabysits)+len(snap.ObsoleteCandidates))
	for _, a := range snap.StuckAudits {
		active[targetKey{fleetrecovery.KindStuckAudit, fleetrecovery.TargetAudit, a.AuditID}] = true
	}
	for _, d := range snap.StrandedDeferred {
		active[targetKey{fleetrecovery.KindStrandedDeferred, fleetrecovery.TargetIssue, d.IssueID}] = true
	}
	for _, u := range snap.UnarmedDrafts {
		active[targetKey{fleetrecovery.KindUnarmedDraft, fleetrecovery.TargetPR, u.PRID}] = true
	}
	for _, rb := range snap.RestingBabysits {
		active[targetKey{fleetrecovery.KindRestingBabysit, fleetrecovery.TargetBabysit, rb.BabysitID}] = true
	}
	for _, oc := range snap.ObsoleteCandidates {
		active[targetKey{fleetrecovery.KindObsoleteCandidate, fleetrecovery.TargetPR, oc.PRID}] = true
	}
	staleCutoff := now.Add(-1 * time.Hour)
	var prune []fleetrecovery.LedgerKey
	for k, e := range ledger {
		if active[targetKey{k.Kind, k.TargetType, k.TargetID}] {
			continue
		}
		if e.LastAttemptAt.IsZero() || !e.LastAttemptAt.After(staleCutoff) {
			if s.isRecoveryTargetResolved(ctx, k, e.LastAttemptAt) {
				prune = append(prune, k)
			}
		}
	}
	if len(prune) == 0 {
		return
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		for _, k := range prune {
			if _, err := t.ExecContext(ctx, `DELETE FROM fleet_recovery_actions WHERE kind = ? AND target_type = ? AND target_id = ? AND fingerprint = ?`,
				k.Kind, k.TargetType, k.TargetID, k.Fingerprint); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "fleet recovery: prune resolved ledger entries", "count", len(prune), "err", err)
		return
	}
	for _, k := range prune {
		delete(ledger, k)
	}
}

// isRecoveryTargetResolved verifies from ground-truth SQLite state that a
// ledger entry's target has actually reached a terminal/resolved state rather
// than merely being absent from the stalled snapshot because a recovery job or
// live session is currently in flight (Audit 7301.1).
func (s *Service) isRecoveryTargetResolved(ctx context.Context, k fleetrecovery.LedgerKey, lastAttemptAt time.Time) bool {
	switch k.TargetType {
	case fleetrecovery.TargetIssue:
		var cat string
		err := s.db.R.QueryRowContext(ctx, `SELECT st.category FROM issues i JOIN statuses st ON st.id = i.status_id WHERE i.id = ?`, k.TargetID).Scan(&cat)
		if errors.Is(err, sql.ErrNoRows) {
			return true
		}
		if err != nil {
			return false
		}
		return cat == CatDone || cat == CatCanceled
	case fleetrecovery.TargetAudit:
		var status string
		err := s.db.R.QueryRowContext(ctx, `SELECT status FROM code_audits WHERE id = ?`, k.TargetID).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return true
		}
		if err != nil {
			return false
		}
		return status == AuditDone || status == AuditFailed || status == AuditCancelled
	case fleetrecovery.TargetPR:
		var state, ciState string
		var armedAt *int64
		err := s.db.R.QueryRowContext(ctx, `SELECT state, ci_state, armed_at FROM pull_requests WHERE id = ?`, k.TargetID).Scan(&state, &ciState, &armedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return true
		}
		if err != nil {
			return false
		}
		if state != "open" && state != "draft" {
			return true
		}
		if k.Kind == fleetrecovery.KindUnarmedDraft && armedAt != nil {
			return true
		}
		if k.Kind == fleetrecovery.KindObsoleteCandidate && ciState == CIPassed {
			return true
		}
		return false
	case fleetrecovery.TargetBabysit:
		var state string
		var endedAt *int64
		var jobID, updatedMS int64
		err := s.db.R.QueryRowContext(ctx, `SELECT state, ended_at, coalesce(job_id, 0), updated_at FROM babysits WHERE id = ?`, k.TargetID).Scan(&state, &endedAt, &jobID, &updatedMS)
		if errors.Is(err, sql.ErrNoRows) {
			return true
		}
		if err != nil {
			return false
		}
		if endedAt != nil {
			return true
		}
		return state == BabysitWatching && jobID == 0 && updatedMS > lastAttemptAt.UnixMilli()
	default:
		return false
	}
}

func (s *Service) loadFleetRecoveryLedger(ctx context.Context) (map[fleetrecovery.LedgerKey]fleetrecovery.LedgerEntry, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT kind, target_type, target_id, fingerprint, attempts, last_attempt_at, next_attempt_at, escalated_at FROM fleet_recovery_actions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[fleetrecovery.LedgerKey]fleetrecovery.LedgerEntry{}
	for rows.Next() {
		var k fleetrecovery.LedgerKey
		var e fleetrecovery.LedgerEntry
		var lastMS, nextMS, escMS int64
		if err := rows.Scan(&k.Kind, &k.TargetType, &k.TargetID, &k.Fingerprint, &e.Attempts, &lastMS, &nextMS, &escMS); err != nil {
			return nil, err
		}
		if lastMS > 0 {
			e.LastAttemptAt = msTime(lastMS)
		}
		if nextMS > 0 {
			e.NextAttemptAt = msTime(nextMS)
		}
		if escMS > 0 {
			e.EscalatedAt = msTime(escMS)
		}
		out[k] = e
	}
	return out, rows.Err()
}

func (s *Service) recordFleetRecoveryAttempt(ctx context.Context, act fleetrecovery.PlanAction, cfg fleetrecovery.Config, now time.Time, outcome, detail string) {
	nowMS := now.UnixMilli()
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		var prevAttempts int
		_ = t.QueryRowContext(ctx, `SELECT attempts FROM fleet_recovery_actions WHERE kind = ? AND target_type = ? AND target_id = ? AND fingerprint = ?`,
			act.Kind, act.TargetType, act.TargetID, act.Fingerprint).Scan(&prevAttempts)
		attempts := prevAttempts + 1
		nextMS := now.Add(fleetrecovery.BackoffDuration(cfg.BackoffBase, attempts)).UnixMilli()
		_, err := t.ExecContext(ctx, `INSERT INTO fleet_recovery_actions(kind, target_type, target_id, fingerprint, attempts, last_attempt_at, next_attempt_at, last_outcome, detail)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(kind, target_type, target_id, fingerprint) DO UPDATE SET
				attempts = excluded.attempts,
				last_attempt_at = excluded.last_attempt_at,
				next_attempt_at = excluded.next_attempt_at,
				last_outcome = excluded.last_outcome,
				detail = excluded.detail`,
			act.Kind, act.TargetType, act.TargetID, act.Fingerprint, attempts, nowMS, nextMS, outcome, excerpt(detail, 300))
		return err
	}); err != nil {
		s.log.WarnContext(ctx, "fleet recovery: record attempt", "kind", act.Kind, "target", act.TargetID, "err", err)
	}
}

func (s *Service) escalateFleetRecoveryAction(ctx context.Context, act fleetrecovery.PlanAction, now time.Time) bool {
	nowMS := now.UnixMilli()
	title := fmt.Sprintf("Fleet stall recovery exhausted (%s)", act.Kind)
	body := fmt.Sprintf("Layer 2 automated recovery exhausted its bounded attempts for %s #%d without forward progress.\nReason: %s\nFingerprint: %s",
		act.TargetType, act.TargetID, act.Reason, act.Fingerprint)
	var notified int
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE fleet_recovery_actions SET escalated_at = ?, last_outcome = 'escalated'
			WHERE kind = ? AND target_type = ? AND target_id = ? AND fingerprint = ? AND escalated_at = 0`,
			nowMS, act.Kind, act.TargetType, act.TargetID, act.Fingerprint)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		n, err := t.storeAdminNotice(ctx, NotifyJobs, title, body, "")
		if err != nil {
			return err
		}
		notified = n
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "fleet recovery: escalate exhausted action", "kind", act.Kind, "target", act.TargetID, "err", err)
		return false
	}
	if notified > 0 {
		s.log.WarnContext(ctx, "fleet recovery escalated after exhausting bounded attempts", "kind", act.Kind, "target_type", act.TargetType, "target_id", act.TargetID, "reason", act.Reason)
		return true
	}
	return false
}

func (s *Service) executeFleetRecoveryAction(ctx context.Context, act fleetrecovery.PlanAction, cfg fleetrecovery.Config, now time.Time) (outcome, detail string) {
	switch act.Action {
	case fleetrecovery.ActionRerouteAudit:
		return s.recoverStuckAudit(ctx, act, now)
	case fleetrecovery.ActionReconcileDeferredPR:
		if s.reconcileQuotaFollowupsOnPR(ctx, act.OpenPRID) > 0 {
			return "reconciled", act.Reason
		}
		return "noop", "no open follow-up to reconcile"
	case fleetrecovery.ActionDispatchDeferredResume:
		return s.recoverStrandedDeferred(ctx, act, now)
	case fleetrecovery.ActionWakeUnarmedDraft:
		return s.recoverUnarmedDraft(ctx, act)
	case fleetrecovery.ActionAutoArmGreenDraft:
		return s.recoverGreenDraft(ctx, act)
	case fleetrecovery.ActionOverrideBabysitPool:
		return s.recoverRestingBabysit(ctx, act, cfg, now)
	case fleetrecovery.ActionPlumbingMergeBase:
		return s.recoverObsoleteCandidatePR(ctx, act)
	default:
		return "", "unknown action"
	}
}

func (s *Service) hasOpenHumanRequest(ctx context.Context, issueID, prID int64) bool {
	if issueID > 0 {
		var n int
		if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM requests WHERE issue_id = ? AND state = 'open'`, issueID).Scan(&n) == nil && n > 0 {
			return true
		}
	}
	if prID > 0 {
		var n int
		if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM requests rq
			JOIN pull_requests p ON p.id = ?
			WHERE rq.state = 'open' AND (
				rq.tool_use_id LIKE ? OR rq.tool_use_id LIKE ?
				OR EXISTS(SELECT 1 FROM pr_close_requests pcr WHERE pcr.request_id = rq.id AND pcr.pr_id = p.id)
				OR (rq.issue_id IS NOT NULL AND EXISTS(SELECT 1 FROM external_links el WHERE el.issue_id = rq.issue_id AND el.kind = 'pull' AND el.url = p.url))
			)`, prID, fmt.Sprintf("%s%d:%%", parkRequestKey, prID), fmt.Sprintf("%s%d:%%", heldRequestKey, prID)).Scan(&n) == nil && n > 0 {
			return true
		}
	}
	return false
}

func (s *Service) recoverStuckAudit(ctx context.Context, act fleetrecovery.PlanAction, now time.Time) (string, string) {
	var oldJobID int64
	var modelsRaw string
	var slot int
	err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(job_id, 0), models, slot FROM code_audits WHERE id = ? AND status IN ('queued', 'running')`, act.TargetID).Scan(&oldJobID, &modelsRaw, &slot)
	if err != nil {
		return "gone", err.Error()
	}
	var models []AgentModel
	_ = json.Unmarshal([]byte(modelsRaw), &models)
	alt := AgentModel{CLI: act.TargetCLI, Model: act.TargetModel}
	altModel := auditModelName(alt)
	newSlot := len(models)
	models = append(models, alt)
	newModelsRaw, _ := json.Marshal(models)
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		if oldJobID != 0 {
			var curState string
			if err := t.QueryRowContext(ctx, `SELECT state FROM runner_jobs WHERE id = ?`, oldJobID).Scan(&curState); err != nil {
				return err
			}
			if curState != "queued" {
				return errAuditJobAlreadyClaimed
			}
			ended, err := t.endRunnerJob(ctx, oldJobID, "cancelled", nil, nil, "Layer 2 fleet recovery re-routed held audit to "+altModel)
			if err != nil {
				return err
			}
			if !ended {
				return errAuditJobAlreadyClaimed
			}
		}
		res, err := t.ExecContext(ctx, `UPDATE code_audits SET models = ?, slot = ?, job_id = NULL, status = 'queued', retry_at = NULL WHERE id = ? AND coalesce(job_id, 0) = ? AND status IN ('queued', 'running')`,
			string(newModelsRaw), newSlot, act.TargetID, oldJobID)
		if err != nil {
			return err
		}
		if n, rerr := res.RowsAffected(); rerr != nil {
			return rerr
		} else if n == 0 {
			return errAuditJobAlreadyClaimed
		}
		return nil
	})
	if errors.Is(err, errAuditJobAlreadyClaimed) {
		return "already_claimed", err.Error()
	}
	if err != nil {
		return "error", err.Error()
	}
	s.advanceAudit(ctx, act.TargetID)
	s.kickRunners()
	s.log.InfoContext(ctx, "fleet recovery: re-routed stuck audit to healthy alternate pool", "audit", act.TargetID, "old_job", oldJobID, "to", altModel)
	return "rerouted", "re-routed to " + altModel
}

func (s *Service) recoverStrandedDeferred(ctx context.Context, act fleetrecovery.PlanAction, now time.Time) (string, string) {
	enqueued, err := s.dispatchDeferredResumeJob(ctx, act.OwnerID, act.ProjectID, act.TargetID, act.OriginalIssueKey, act.IssueKey, act.Repo, act.Branch, act.HeadSHA, act.TargetCLI, act.TargetModel, "fleet_recovery", "Layer 2 fleet recovery: ")
	if err != nil {
		return "error", err.Error()
	}
	if !enqueued {
		return "already_active", "continuation job already queued or running"
	}
	if werr := s.moveDeferredFollowupInProgress(ctx, act.IssueKey, act.TargetID, act.ProjectID); werr != nil {
		s.log.WarnContext(ctx, "fleet recovery: transition stranded deferred task to In Progress", "issue", act.IssueKey, "err", werr)
	}
	s.log.InfoContext(ctx, "fleet recovery: dispatched continuation for stranded deferred task", "issue", act.IssueKey, "orig_issue", act.OriginalIssueKey, "cli", act.TargetCLI, "model", act.TargetModel)
	return "dispatched", act.TargetCLI + "/" + act.TargetModel
}

// fleetRecoveryAgentActor returns an agent-attributed actor for project/owner
// so every Layer 2 action respects all actor.IsAgent() merge safety guards,
// repo manual-merge policies, and audit attribution (never impersonating a
// human owner; WP-2999).
func (s *Service) fleetRecoveryAgentActor(ctx context.Context, projectID, ownerID int64) *Actor {
	if ownerID > 0 {
		if u, err := s.userByID(ctx, s.db.R, ownerID); err == nil && u != nil && !u.Disabled {
			return &Actor{User: u, Agent: "waypoint-fleet-recovery"}
		}
	}
	if projectID > 0 {
		var uid int64
		if err := s.db.R.QueryRowContext(ctx, `SELECT u.id FROM project_members m JOIN users u ON u.id = m.user_id
			WHERE m.project_id = ? AND m.role IN ('owner', 'editor') AND u.disabled = 0
			ORDER BY CASE m.role WHEN 'owner' THEN 0 ELSE 1 END, u.id ASC LIMIT 1`, projectID).Scan(&uid); err == nil && uid > 0 {
			if u, err := s.userByID(ctx, s.db.R, uid); err == nil && u != nil {
				return &Actor{User: u, Agent: "waypoint-fleet-recovery"}
			}
		}
	}
	sys := *SystemActor()
	sys.Agent = "waypoint-fleet-recovery"
	return &sys
}

func (s *Service) recoverUnarmedDraft(ctx context.Context, act fleetrecovery.PlanAction) (string, string) {
	actor := s.fleetRecoveryAgentActor(ctx, act.ProjectID, act.OwnerID)
	if _, err := s.StartBabysit(ctx, actor, act.TargetID, BabysitInput{Via: "automation"}); err != nil {
		return "error", err.Error()
	}
	s.nudgeBabysit(act.TargetID, false)
	s.log.InfoContext(ctx, "fleet recovery: enrolled babysitter on unarmed draft with unresolved findings/CI", "pr", act.TargetID)
	return "babysit_started", act.Reason
}

func (s *Service) recoverGreenDraft(ctx context.Context, act fleetrecovery.PlanAction) (string, string) {
	pr, err := s.prByID(ctx, s.db.R, act.TargetID)
	if err != nil || pr == nil {
		return "gone", "pr not found"
	}
	actor := s.fleetRecoveryAgentActor(ctx, act.ProjectID, act.OwnerID)
	res, err := s.MergePR(ctx, actor, pr.ID, MergeInput{WhenReady: true})
	if err != nil {
		return "error", err.Error()
	}
	if res == nil || res.ByHand || !res.Armed {
		why := "merge policy requires human arm/merge"
		if res != nil && len(res.Reasons) > 0 {
			why = strings.Join(res.Reasons, "; ")
		}
		return "by_hand", why
	}
	s.log.InfoContext(ctx, "fleet recovery: armed idle green WipAuto draft", "pr", pr.ID)
	return "armed", act.Reason
}

func (s *Service) recoverRestingBabysit(ctx context.Context, act fleetrecovery.PlanAction, cfg fleetrecovery.Config, now time.Time) (string, string) {
	ttl := cfg.OverrideTTL
	if ttl <= 0 {
		ttl = fleetrecovery.DefaultOverrideTTL
	}
	s.fleetRecoveryOverrides.Store(act.OpenPRID, fleetRecoveryPoolOverride{
		cli:     act.TargetCLI,
		model:   act.TargetModel,
		expires: now.Add(ttl),
	})
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE babysits SET state = ?, wait = '', updated_at = ? WHERE id = ? AND ended_at IS NULL AND state = ?`,
			BabysitWatching, now.UnixMilli(), act.TargetID, BabysitResting)
		return err
	})
	if err != nil {
		return "error", err.Error()
	}
	s.nudgeBabysit(act.OpenPRID, false)
	s.log.InfoContext(ctx, "fleet recovery: woke resting babysitter onto healthy alternate pool", "babysit", act.TargetID, "pr", act.OpenPRID, "cli", act.TargetCLI, "model", act.TargetModel)
	return "woke_override", act.TargetCLI + "/" + act.TargetModel
}

func (s *Service) recoverObsoleteCandidatePR(ctx context.Context, act fleetrecovery.PlanAction) (string, string) {
	pr, err := s.prByID(ctx, s.db.R, act.TargetID)
	if err != nil || pr == nil {
		return "gone", "pr not found"
	}
	res := s.syncBranchBeforeRerun(ctx, nil, pr, true)
	switch res {
	case syncUpdated, syncWaiting, syncLanded:
		if f, ferr := s.forgeByID(ctx, pr.ForgeID); ferr == nil {
			if rerr := s.refreshHead(ctx, f, pr.Repo, pr.HeadSHA); rerr != nil {
				s.log.WarnContext(ctx, "fleet recovery: refresh PR head after base merge", "pr", pr.ID, "err", rerr)
			}
		}
		s.nudgeBabysit(pr.ID, false)
		s.log.InfoContext(ctx, "fleet recovery: plumbing-merged base to clear obsolete candidate failure", "pr", pr.ID, "base", pr.BaseRef, "result", res)
		return "merged_base", fmt.Sprintf("sync=%d", res)
	default:
		return "sync_failed", fmt.Sprintf("sync=%d", res)
	}
}
