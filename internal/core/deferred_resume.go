package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/quota"
)

// DefaultShipWait is the default pre-PR ship wait timeout shared with cmd/wp
// (shipWaitDefault) and used as the headless deferred-resume JobAgent timeout
// so audit + ship does not time out prematurely (Audit 7269.1, 7287.7).
const (
	DefaultShipWait          = 90 * time.Minute
	deferredResumeJobTimeout = int(DefaultShipWait / time.Second)
)

type dueQuotaFollowup struct {
	issueID      int64
	projectID    int64
	issueKey     string
	origIssueKey string
	userID       int64
	eventPRID    int64
	repo         string
	branch       string
	headSHA      string
	roundID      int64
	resetAtMS    int64
	holdUntil    int64
	createdAtMS  int64
}

func deferredResumePrompt(prefix, origKey, followUpKey, branch, repo, headSHA string) string {
	shipCmd := "wp ship"
	targetLabel := fmt.Sprintf("branch `%s` (follow-up %s)", branch, followUpKey)
	if strings.TrimSpace(origKey) != "" {
		shipCmd = "wp ship " + strings.TrimSpace(origKey)
		targetLabel = fmt.Sprintf("%s (follow-up %s)", strings.TrimSpace(origKey), followUpKey)
	}
	return fmt.Sprintf("%sresume deferred review and ship for %s on branch `%s` in `%s` (pushed commit `%s`).\n"+
		"Quota reset has passed. Check out the existing branch, run tests, run a pre-PR adversarial audit (`wp audit --branch %s --wait`) and address any legitimate findings, then ship via `%s`.",
		prefix, targetLabel, branch, repo, short(headSHA), branch, shipCmd)
}

// dispatchDeferredResumeJob enqueues a continuation for a due deferred follow-up
// (preferring an interactive JobSession when a TaskSessionPlace is online on the
// owner's runner, falling back to a 90-minute headless JobAgent otherwise)
// atomically under deferredResumeMu (Audit 7213.20, 7269.1).
func (s *Service) dispatchDeferredResumeJob(ctx context.Context, ownerID, projectID, issueID int64, origKey, followUpKey, repo, branch, headSHA, cli, model, source, prefix string) (bool, error) {
	var forgeID int64
	var projKey string
	if err := s.db.R.QueryRowContext(ctx, `SELECT pr.forge_id, p.key FROM project_repos pr JOIN projects p ON p.id = pr.project_id WHERE pr.project_id = ? AND pr.repo = ? COLLATE NOCASE LIMIT 1`, projectID, repo).Scan(&forgeID, &projKey); err != nil {
		return false, err
	}
	f, err := s.forgeByID(ctx, forgeID)
	if err != nil {
		return false, err
	}
	u, err := s.userByID(ctx, s.db.R, ownerID)
	if err != nil || u == nil {
		return false, fmt.Errorf("owner %d not found", ownerID)
	}
	prompt := deferredResumePrompt(prefix, origKey, followUpKey, branch, repo, headSHA)

	// Prefer a real interactive JobSession ONLY when cli == claudeCLI (since
	// JobSession / execSession launches Claude Code via `claude --bg`), and
	// fall back to JobAgent if session enqueue fails (Audit 7269.1).
	if cli == claudeCLI {
		if places, perr := s.sessionPlaces(ctx, ownerID, jobNeeds{kind: JobSession, cli: claudeCLI, feature: FeatureTaskKickoff}); perr == nil {
			for _, pl := range places {
				if pl.Online && strings.EqualFold(pl.ProjectKey, projKey) {
					taskKey := cmp(strings.TrimSpace(origKey), followUpKey)
					rawSess, merr := json.Marshal(SessionJob{
						Dir:     pl.Dir,
						Kickoff: prompt,
						Task:    taskKey,
						Title:   excerpt("Resume review and ship: "+branch, 200),
						Name:    strings.TrimSpace(taskKey + " " + excerpt(branch, 60)),
					})
					if merr == nil {
						ok, serr := s.enqueueDeferredResumeJob(ctx, issueID, RunnerJobInput{
							OwnerID:   ownerID,
							RunnerID:  pl.RunnerID,
							Kind:      JobSession,
							Source:    source,
							SourceID:  issueID,
							ProjectID: projectID,
							Input:     rawSess,
						})
						if serr == nil {
							return ok, nil
						}
						s.log.WarnContext(ctx, "deferred resume JobSession enqueue failed; falling back to JobAgent", "issue", followUpKey, "runner", pl.RunnerID, "err", serr)
					}
				}
			}
		}
	}

	raw, err := json.Marshal(AgentJob{
		CLI:        cli,
		Model:      model,
		Repo:       (&stepRepo{Forge: f, Repo: repo}).cloneURL(),
		Base:       branch,
		Branch:     branch,
		Push:       true,
		Prompt:     prompt,
		Permission: AgentEditRun,
	})
	if err != nil {
		return false, err
	}
	return s.enqueueDeferredResumeJob(ctx, issueID, RunnerJobInput{
		OwnerID:   ownerID,
		Kind:      JobAgent,
		Source:    source,
		SourceID:  issueID,
		ProjectID: projectID,
		Input:     raw,
		Timeout:   deferredResumeJobTimeout,
	})
}

// moveDeferredFollowupInProgress transitions an auto-resumed deferred follow-up
// to In Progress via setStatus (emitting EvIssueStatus and clearing expired
// holds) rather than raw SQL UPDATE (Audit 7269.6).
func (s *Service) moveDeferredFollowupInProgress(ctx context.Context, issueKey string, issueID, projectID int64) error {
	inProgID, err := s.categoryStatusID(ctx, projectID, CatInProgress)
	if err != nil {
		return err
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		iss, _, err := s.getIssueFor(ctx, t, SystemActor(), issueKey, RoleEditor, false)
		if err != nil {
			return err
		}
		var sets []string
		var args []any
		if inProgID != 0 && iss.Status.Category != CatInProgress && iss.Status.Category != CatDone && iss.Status.Category != CatCanceled {
			if st, serr := s.statusByID(ctx, t, inProgID); serr == nil && st != nil {
				if err := s.setStatus(ctx, t, iss, st, &sets, &args); err != nil {
					return err
				}
			}
		}
		sets = append(sets, "hold_at = NULL", "hold_until = NULL", "hold_note = ''", "hold_when = ''", "updated_at = ?")
		args = append(args, s.nowMS(), issueID)
		_, err = t.ExecContext(ctx, `UPDATE issues SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
		return err
	})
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
	staleSessCutoff := now.Add(-20 * time.Minute).UnixMilli()
	rows, err := s.db.R.QueryContext(ctx, `SELECT e.retro_issue_id, i.project_id, p.key || '-' || i.number,
			coalesce(op.key || '-' || oi.number, ''),
			coalesce(e.user_id, 0), coalesce(e.pr_id, 0), e.repo, e.branch, e.head_sha, coalesce(e.round_id, 0),
			coalesce(e.reset_at, 0), coalesce(i.hold_until, 0), coalesce(e.created_at, 0)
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
			AND st.category = ?
			AND coalesce(i.hold_person, 0) = 0
			AND coalesce(i.claimed_by, '') = ''
			AND (i.hold_until IS NULL OR i.hold_until <= ?)
			AND (e.reset_at IS NULL OR e.reset_at = 0 OR e.reset_at <= ?)
			AND NOT EXISTS (
				SELECT 1 FROM requests rq WHERE rq.issue_id = i.id AND rq.state = 'open'
			)
			AND NOT EXISTS (
				SELECT 1 FROM agent_runs ar WHERE (ar.issue_id = i.id OR (e.issue_id IS NOT NULL AND ar.issue_id = e.issue_id)) AND ar.ended_at IS NULL
			)
			AND NOT EXISTS (
				SELECT 1 FROM runner_jobs prev
				JOIN agent_sessions s ON s.spawned_by_job = prev.id
				WHERE prev.source IN ('quota_followup_resume', 'fleet_recovery')
					AND prev.source_id = i.id
					AND s.ended_at IS NULL AND s.last_seen_at >= ?
			)
			AND NOT EXISTS (
				SELECT 1 FROM runner_jobs rj WHERE rj.source IN ('quota_followup_resume', 'fleet_recovery') AND rj.source_id = i.id AND rj.state IN ('queued', 'running')
			)
		ORDER BY coalesce(i.hold_until, e.reset_at, e.created_at) ASC
		LIMIT 20`,
		QuotaStrategySkipped, quotaFollowupTitlePrefix+"%", CatTodo, nowMS, nowMS, staleSessCutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dueQuotaFollowup
	for rows.Next() {
		var d dueQuotaFollowup
		if err := rows.Scan(&d.issueID, &d.projectID, &d.issueKey, &d.origIssueKey, &d.userID, &d.eventPRID, &d.repo, &d.branch, &d.headSHA, &d.roundID, &d.resetAtMS, &d.holdUntil, &d.createdAtMS); err != nil {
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
	enqueued, err := s.dispatchDeferredResumeJob(ctx, d.userID, d.projectID, d.issueID, d.origIssueKey, d.issueKey, d.repo, d.branch, d.headSHA, cli, model, source, "")
	if err != nil {
		s.log.WarnContext(ctx, "enqueue deferred quota follow-up resume job", "issue", d.issueKey, "cli", cli, "model", model, "err", err)
		return false
	}
	if !enqueued {
		return false
	}
	if werr := s.moveDeferredFollowupInProgress(ctx, d.issueKey, d.issueID, d.projectID); werr != nil {
		s.log.WarnContext(ctx, "transition deferred quota follow-up to In Progress", "issue", d.issueKey, "err", werr)
	}
	s.log.InfoContext(ctx, "resumed deferred quota follow-up after reset", "issue", d.issueKey, "orig_issue", d.origIssueKey, "branch", d.branch, "cli", cli, "model", model, "source", source)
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
