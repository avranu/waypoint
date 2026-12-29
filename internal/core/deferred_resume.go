package core

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/quota"
)

type dueQuotaFollowup struct {
	issueID     int64
	projectID   int64
	issueKey    string
	userID      int64
	eventPRID   int64
	repo        string
	branch      string
	headSHA     string
	roundID     int64
	resetAtMS   int64
	holdUntil   int64
	createdAtMS int64
}

// enqueueDeferredResumeJob serializes deferred continuation job creation across
// Layer 1 (resumeDueQuotaFollowups) and Layer 2 (recoverStrandedDeferred) so
// concurrent ticks can never enqueue two agents onto the same branch (Audit 7213.20).
func (s *Service) enqueueDeferredResumeJob(ctx context.Context, issueID int64, in RunnerJobInput) (bool, error) {
	s.deferredResumeMu.Lock()
	defer s.deferredResumeMu.Unlock()
	var active int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM runner_jobs
		WHERE source IN ('quota_followup_resume', 'fleet_recovery')
			AND source_id = ? AND state IN ('queued', 'running')`, issueID).Scan(&active); err != nil {
		return false, err
	}
	if active > 0 {
		return false, nil
	}
	if _, err := s.EnqueueRunnerJob(ctx, SystemActor(), in); err != nil {
		return false, err
	}
	return true, nil
}

// listDueQuotaFollowups finds open To Do deferred "Resume review and ship:"
// tasks whose quota reset / hold_until has passed (or whose hold is cleared),
// regardless of whether autopilot is enabled on the project (WP-2999).
// Post-PR WP-1081 retrospective review tasks, human-held tasks (hold_person = 1),
// and tasks with an open needs-person request or active runner job/agent run
// are excluded.
func (s *Service) listDueQuotaFollowups(ctx context.Context, now time.Time) ([]dueQuotaFollowup, error) {
	nowMS := now.UnixMilli()
	rows, err := s.db.R.QueryContext(ctx, `SELECT e.retro_issue_id, i.project_id, p.key || '-' || i.number,
			coalesce(e.user_id, 0), coalesce(e.pr_id, 0), e.repo, e.branch, e.head_sha, coalesce(e.round_id, 0),
			coalesce(e.reset_at, 0), coalesce(i.hold_until, 0), coalesce(e.created_at, 0)
		FROM review_quota_events e
		JOIN issues i ON i.id = e.retro_issue_id
		JOIN projects p ON p.id = i.project_id
		JOIN statuses st ON st.id = i.status_id
		WHERE e.retro_issue_id IS NOT NULL
			AND e.strategy = ?
			AND i.title LIKE ?
			AND st.category = ?
			AND coalesce(i.hold_person, 0) = 0
			AND coalesce(i.claimed_by, '') = ''
			AND (i.hold_until IS NULL OR i.hold_until <= ?)
			AND (e.reset_at IS NULL OR e.reset_at = 0 OR e.reset_at <= ?)
			AND NOT EXISTS (
				SELECT 1 FROM requests rq WHERE rq.issue_id = i.id AND rq.state = 'open'
			)
			AND NOT EXISTS (
				SELECT 1 FROM agent_runs ar WHERE ar.issue_id = i.id AND ar.ended_at IS NULL
			)
			AND NOT EXISTS (
				SELECT 1 FROM runner_jobs rj WHERE rj.source IN ('quota_followup_resume', 'fleet_recovery') AND rj.source_id = i.id AND rj.state IN ('queued', 'running')
			)
		GROUP BY e.retro_issue_id
		ORDER BY coalesce(i.hold_until, e.reset_at, e.created_at) ASC
		LIMIT 20`,
		QuotaStrategySkipped, quotaFollowupTitlePrefix+"%", CatTodo, nowMS, nowMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dueQuotaFollowup
	for rows.Next() {
		var d dueQuotaFollowup
		if err := rows.Scan(&d.issueID, &d.projectID, &d.issueKey, &d.userID, &d.eventPRID, &d.repo, &d.branch, &d.headSHA, &d.roundID, &d.resetAtMS, &d.holdUntil, &d.createdAtMS); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// resumeDueQuotaFollowups is Layer 1's autopilot-independent post-reset wake
// for deferred "Resume review and ship" tasks (WP-2999). When a branch already
// has an open/merged PR it reconciles and closes the follow-up; otherwise it
// dispatches a bounded runner job using the healthiest eligible pool even when
// autopilot_settings.enabled = 0.
func (s *Service) resumeDueQuotaFollowups(ctx context.Context) int {
	now := s.now()
	due, err := s.listDueQuotaFollowups(ctx, now)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "list due quota follow-ups", "err", err)
		}
		return 0
	}
	resumed := 0
	for _, d := range due {
		if ctx.Err() != nil {
			break
		}
		if s.resumeOneQuotaFollowup(ctx, d, now, "quota_followup_resume") {
			resumed++
		}
	}
	return resumed
}

// resumeOneQuotaFollowup reconciles or dispatches one due deferred follow-up.
func (s *Service) resumeOneQuotaFollowup(ctx context.Context, d dueQuotaFollowup, now time.Time, source string) bool {
	// 1. Reconcile if a matching PR already opened or merged for (repo, branch),
	// preserving push-time deferrals on an already-open PR until it merges and
	// never closing a new deferral against an older merged PR on a reused branch.
	if d.repo != "" && d.branch != "" {
		var prID, prUpdatedMS int64
		var prState, prHeadSHA string
		err := s.db.R.QueryRowContext(ctx, `SELECT id, state, head_sha, coalesce(merged_at, updated_at) FROM pull_requests
			WHERE repo = ? COLLATE NOCASE AND head_ref = ? AND state IN ('open', 'draft', 'merged') AND outside = 0
			ORDER BY id DESC LIMIT 1`, d.repo, d.branch).Scan(&prID, &prState, &prHeadSHA, &prUpdatedMS)
		if err == nil && prMatchesDeferredFollowup(prID, prState, prHeadSHA, prUpdatedMS, d.eventPRID, d.headSHA, d.createdAtMS) {
			return s.reconcileQuotaFollowupsOnPR(ctx, prID) > 0
		}
	}
	if d.userID == 0 || d.repo == "" || d.branch == "" {
		return false
	}
	cli, model := s.pickResumeRunnerModel(ctx, d.userID, d.projectID, now)
	if cli == "" {
		return false
	}
	var forgeID int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT forge_id FROM project_repos WHERE project_id = ? AND repo = ? COLLATE NOCASE LIMIT 1`, d.projectID, d.repo).Scan(&forgeID); err != nil {
		return false
	}
	f, err := s.forgeByID(ctx, forgeID)
	if err != nil {
		return false
	}
	u, err := s.userByID(ctx, s.db.R, d.userID)
	if err != nil || u == nil {
		return false
	}
	prompt := fmt.Sprintf("Resume deferred review and ship for %s on branch `%s` in `%s` (pushed commit `%s`).\n"+
		"Quota reset has passed. Check out the existing branch, verify tests and any open audit findings, and ship via `wp ship %s`.",
		d.issueKey, d.branch, d.repo, short(d.headSHA), d.issueKey)
	jobIn := AgentJob{
		CLI:        cli,
		Model:      model,
		Repo:       (&stepRepo{Forge: f, Repo: d.repo}).cloneURL(),
		Base:       d.branch,
		Branch:     d.branch,
		Push:       true,
		Prompt:     prompt,
		Permission: AgentEditRun,
	}
	raw, err := json.Marshal(jobIn)
	if err != nil {
		return false
	}
	// Enqueue the continuation job atomically under deferredResumeMu BEFORE
	// mutating issue status so concurrent L1/L2 ticks never double-enqueue and
	// a failed enqueue never strands the task in In Progress (WP-2999, Audit 7213.20).
	enqueued, err := s.enqueueDeferredResumeJob(ctx, d.issueID, RunnerJobInput{
		OwnerID:   d.userID,
		Kind:      JobAgent,
		Source:    source,
		SourceID:  d.issueID,
		ProjectID: d.projectID,
		Input:     raw,
	})
	if err != nil {
		s.log.WarnContext(ctx, "enqueue deferred quota follow-up resume job", "issue", d.issueKey, "cli", cli, "model", model, "err", err)
		return false
	}
	if !enqueued {
		return false
	}
	inProgID, cerr := s.categoryStatusID(ctx, d.projectID, CatInProgress)
	if cerr != nil {
		s.log.WarnContext(ctx, "read in-progress status after resuming deferred follow-up", "issue", d.issueKey, "err", cerr)
	}
	if werr := s.write(ctx, SystemActor(), func(t *tx) error {
		if inProgID != 0 {
			_, err := t.ExecContext(ctx, `UPDATE issues SET status_id = ?, hold_at = NULL, hold_until = NULL, hold_note = '', hold_when = '', updated_at = ? WHERE id = ?`, inProgID, s.nowMS(), d.issueID)
			return err
		}
		_, err := t.ExecContext(ctx, `UPDATE issues SET hold_at = NULL, hold_until = NULL, hold_note = '', hold_when = '', updated_at = ? WHERE id = ?`, s.nowMS(), d.issueID)
		return err
	}); werr != nil {
		s.log.WarnContext(ctx, "clear expired hold on deferred quota follow-up", "issue", d.issueKey, "err", werr)
	}
	s.log.InfoContext(ctx, "resumed deferred quota follow-up after reset", "issue", d.issueKey, "branch", d.branch, "cli", cli, "model", model, "source", source)
	return true
}

// pickResumeRunnerModel picks the healthiest eligible CLI/model for resuming a
// deferred branch job across Claude and Antigravity pools using the unified
// quota.SelectAvailablePool domain policy (WP-2999, WP-ADR151).
func (s *Service) pickResumeRunnerModel(ctx context.Context, ownerID, projectID int64, now time.Time) (cli, model string) {
	runners, err := s.ownerRunners(ctx, ownerID)
	if err != nil {
		return "", ""
	}
	primary := quota.PoolCandidate{CLI: claudeCLI, Model: "", Pool: QuotaPoolClaude, Family: "claude"}
	fallbacks := []quota.PoolCandidate{
		{CLI: assessorCLI, Model: assessorModel, Pool: QuotaPoolAntigravityGemini, Family: "gemini"},
		{CLI: assessorCLI, Model: s.antigravitySonnetAuditModelFor(ctx, ownerID).Model, Pool: QuotaPoolAntigravity3P, Family: "claude"},
	}
	dec := s.selectAvailablePool(ctx, s.db.R, ownerID, projectID, primary, fallbacks, nil, runners, JobAgent, quota.FallbackOptions{}, now)
	if dec.Chosen == nil {
		return "", ""
	}
	return dec.Chosen.CLI, dec.Chosen.Model
}
