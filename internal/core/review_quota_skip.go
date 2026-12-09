package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/quota"
)

const (
	// EvReviewQuotaSkipped is emitted when a review round skips its Claude
	// fallback review due to low Claude quota and queues a retrospective review
	// task for after quota resets (WP-1081).
	EvReviewQuotaSkipped = "review.quota_skipped"
	// EvQuotaExhaustedMidTurn is emitted when Claude quota is exhausted mid-turn
	// where the low-quota skip strategy was not employed (WP-1081).
	EvQuotaExhaustedMidTurn = "review.quota_exhausted_mid_turn"

	// quotaSkippedNote marks work_log.audit_note for rounds skipped under WP-1081
	// so decideRound, roundBehind, shipRound, and review_stakes recognize them
	// without spending tokens.
	quotaSkippedNote = "skipped for low Claude quota"

	// quotaSkipLockBase offsets per-round lock keys in Service.auditLocks away
	// from positive audit IDs, negative round IDs, and prAuditPairLockBase.
	quotaSkipLockBase int64 = -(1 << 42)

	// review_quota_events.strategy values.
	QuotaStrategySkipped          = "skipped_low_quota"
	QuotaStrategyNotEmployed      = "not_employed_repo_off"
	QuotaStrategyMidTurnExhausted = "mid_turn_exhausted"

	// review_quota_events.trigger_source values.
	QuotaTriggerOpenLLMsFailed  = "openllms_failed"
	QuotaTriggerOpenLLMsRefused = "openllms_refused"
	QuotaTriggerOpenLLMsTimeout = "openllms_timeout"
	QuotaTriggerOpenLLMsEmpty   = "openllms_empty"
	QuotaTriggerReviewAudit     = "review_audit"
	QuotaTriggerBabysitRound    = "babysit_round"
	QuotaTriggerSessionTurn     = "session_turn"
)

// SetRepoLowQuotaReviewSkip turns skipping Claude fallback adversarial reviews
// when Claude quota is nearing exhaustion on or off for an attached repository
// (WP-1081).
func (s *Service) SetRepoLowQuotaReviewSkip(ctx context.Context, actor *Actor, projectRef string, id int64, on bool) error {
	p, err := s.projectByRef(ctx, s.db.R, projectRef)
	if err != nil {
		return err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleOwner); err != nil {
		return err
	}
	if err := actor.RequireHuman("changing low-quota review skip settings"); err != nil {
		return err
	}
	if err := actor.CanWrite(); err != nil {
		return err
	}
	return s.write(ctx, actor, func(t *tx) error {
		var repo string
		if err := t.QueryRowContext(ctx, `SELECT repo FROM project_repos WHERE id = ? AND project_id = ?`, id, p.ID).Scan(&repo); err != nil {
			return notFound("project repo")
		}
		if _, err := t.ExecContext(ctx, `UPDATE project_repos SET skip_review_on_low_quota = ? WHERE id = ?`, boolInt(on), id); err != nil {
			return err
		}
		t.audit(AuditEntry{
			Action:     "repo.low_quota_review_skip",
			Category:   AuditSettings,
			ProjectID:  p.ID,
			TargetType: "repo",
			TargetID:   id,
			Target:     repo,
			Detail:     map[bool]string{true: "turned on", false: "turned off"}[on] + " skipping Claude fallback reviews on low quota for " + repo,
		})
		return nil
	})
}

// repoAllowsLowQuotaReviewSkip reports whether the repo allows skipping a
// Claude fallback review when Claude quota is nearing exhaustion. Defaults to
// true when no repo row exists; if any matching attachment toggled it off,
// returns false. Fails closed (false) on database errors.
func (s *Service) repoAllowsLowQuotaReviewSkip(ctx context.Context, projectID int64, repo string) (bool, error) {
	var minVal int
	var err error
	switch {
	case repo != "" && projectID != 0:
		err = s.db.R.QueryRowContext(ctx, `SELECT coalesce(min(skip_review_on_low_quota), 1) FROM project_repos WHERE project_id = ? AND repo = ? COLLATE NOCASE`, projectID, repo).Scan(&minVal)
	case repo != "":
		err = s.db.R.QueryRowContext(ctx, `SELECT coalesce(min(skip_review_on_low_quota), 1) FROM project_repos WHERE repo = ? COLLATE NOCASE`, repo).Scan(&minVal)
	case projectID != 0:
		err = s.db.R.QueryRowContext(ctx, `SELECT coalesce(min(skip_review_on_low_quota), 1) FROM project_repos WHERE project_id = ?`, projectID).Scan(&minVal)
	default:
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return minVal != 0, nil
}

// roundQuotaDecision evaluates (with zero tokens) whether the user's Claude
// quota is nearing exhaustion for a review round.
func (s *Service) roundQuotaDecision(ctx context.Context, uid, projectID int64) (quota.ExhaustionDecision, *AutopilotMeter, error) {
	_, lim, err := s.autopilotFor(ctx, s.db.R, uid, projectID)
	if err != nil {
		return quota.ExhaustionDecision{}, nil, err
	}
	m, err := s.autopilotMeter(ctx, uid)
	if err != nil {
		return quota.ExhaustionDecision{}, nil, err
	}
	dec := quota.NearExhaustion(quota.ExhaustionInput{
		Now:          s.now(),
		FiveHourPct:  m.FiveHour,
		FiveResetsAt: m.FiveResetsAt,
		WeekPct:      m.WeekPercent,
		WeekResetsAt: m.WeekResetsAt,
		FiveHourMax:  valueOf(lim.FiveHourMax),
		WeekMax:      valueOf(lim.WeekMax),
		WeekEndHours: valueOf(lim.WeekEndHours),
	})
	return dec, m, nil
}

// roundRepoContext resolves the repository, branch, head SHA, and open PR (if
// any) associated with a review round without making external calls.
func (s *Service) roundRepoContext(ctx context.Context, review *roundRow, first *beforePR) (repo, branch, headSHA string, pr *PullRequest, err error) {
	if first != nil {
		return first.Repo, first.Branch, first.HeadSHA, nil, nil
	}
	if review.issueID != 0 {
		pr, err = s.roundOpenPR(ctx, review.issueID)
		if err != nil {
			return "", "", "", nil, err
		}
		if pr != nil {
			return pr.Repo, pr.HeadRef, pr.HeadSHA, pr, nil
		}
	}
	return "", review.branch, "", nil, nil
}

// roundCanQuotaSkip reports whether a pending round whose OpenLLMs audit was
// already started has reached a terminal fallback point while Claude quota is
// nearing exhaustion and the repo allows skipping. Used by reviewWorkFirst so
// an already-started OpenLLMs audit that fails after five_hour/week_max pauses
// can still skip and ship with zero tokens without violating WP-1363's rule
// that fresh audits don't start when paused.
func (s *Service) roundCanQuotaSkip(ctx context.Context, st *stepRow, review *roundRow, m *AutopilotMeter, lim AutopilotLimits, now int64) bool {
	dec := quota.NearExhaustion(quota.ExhaustionInput{
		Now:          s.now(),
		FiveHourPct:  m.FiveHour,
		FiveResetsAt: m.FiveResetsAt,
		WeekPct:      m.WeekPercent,
		WeekResetsAt: m.WeekResetsAt,
		FiveHourMax:  valueOf(lim.FiveHourMax),
		WeekMax:      valueOf(lim.WeekMax),
		WeekEndHours: valueOf(lim.WeekEndHours),
	})
	if !dec.Low {
		return false
	}
	ra, err := s.roundAuditOf(ctx, review.id)
	if err != nil || ra.id == 0 || ra.note != "" {
		return false
	}
	first := roundBeforePR(ctx, s.db.R, review.id)
	repo, _, _, _, err := s.roundRepoContext(ctx, review, first)
	if err != nil {
		return false
	}
	projectID := s.resolveQuotaProjectID(ctx, st.projectID, review.issueID, repo)
	if projectID == 0 {
		return false
	}
	allowed, err := s.repoAllowsLowQuotaReviewSkip(ctx, projectID, repo)
	if err != nil || !allowed {
		return false
	}
	a, err := s.auditRow(ctx, ra.id)
	if err != nil || a == nil {
		return false
	}
	for range 8 {
		if a.Status != AuditCancelled || a.RequeuedAs == nil {
			break
		}
		next, nerr := s.auditRow(ctx, *a.RequeuedAs)
		if nerr != nil || next == nil {
			break
		}
		a = next
	}
	stakes, err := s.roundStakes(ctx, review.id)
	if err != nil {
		return false
	}
	rv, err := s.roundReviewer(ctx, review.id)
	if err != nil {
		return false
	}
	tried := a.targetFamily == "" && a.Weakest == stakes.barFor(reviewOtherAuditKey) &&
		!slices.ContainsFunc(auditModelNames(s.defaultAuditChain(ctx)), func(m string) bool { return !slices.Contains(a.Models, m) })
	switch a.Status {
	case AuditCancelled:
		return true
	case AuditFailed, AuditLimited:
		return ra.alt != "" || tried
	case AuditDone:
		if err := s.loadFindings(ctx, a); err != nil {
			return false
		}
		return a.readNothing() && len(a.Findings) == 0
	case AuditQueued, AuditRunning:
		sameAsReviewer := strings.EqualFold(auditActiveModel(a), auditModelName(stakes.reviewer()))
		return rv == nil && !sameAsReviewer && now >= review.createdAt+reviewAuditPatience.Milliseconds()
	}
	return false
}

func (s *Service) resolveQuotaProjectID(ctx context.Context, projectID, issueID int64, repo string) int64 {
	if projectID != 0 {
		return projectID
	}
	if issueID != 0 {
		if err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, issueID).Scan(&projectID); err == nil && projectID != 0 {
			return projectID
		}
	}
	if repo != "" {
		if err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM project_repos WHERE repo = ? COLLATE NOCASE ORDER BY id LIMIT 1`, repo).Scan(&projectID); err == nil && projectID != 0 {
			return projectID
		}
	}
	return 0
}

// maybeQuotaSkipReview checks (with zero tokens) whether a review round that
// would otherwise fall back to Claude Code quota should skip the adversarial
// review, ship anyway, and queue a retrospective adversarial review task held
// until Claude quota resets (WP-1081).
//
// If Claude quota is nearing exhaustion and the repo has disabled this setting,
// it records a not_employed_repo_off telemetry row and returns handled=false so
// the normal Claude fallback proceeds and its exhaustion impact can be tracked.
func (s *Service) maybeQuotaSkipReview(ctx context.Context, st *stepRow, review *roundRow, first *beforePR, trigger, openllmsErr string, now int64) (reviewPlan, bool, error) {
	return s.maybeQuotaSkipReviewAfter(ctx, st, review, first, trigger, openllmsErr, now, nil)
}

// maybeQuotaSkipReviewAfter is maybeQuotaSkipReview with beforeSkip, which runs
// only once the round is certain to be skipped and can hand back another plan
// (handled=true) in its place, so a caller's alternative to the Claude fallback
// is tried only where the skip would otherwise drop the review.
func (s *Service) maybeQuotaSkipReviewAfter(ctx context.Context, st *stepRow, review *roundRow, first *beforePR, trigger, openllmsErr string, now int64, beforeSkip func() (reviewPlan, bool, error)) (reviewPlan, bool, error) {
	dec, meter, err := s.roundQuotaDecision(ctx, st.userID, st.projectID)
	if err != nil || !dec.Low {
		return reviewPlan{}, false, err
	}
	repo, branch, headSHA, pr, err := s.roundRepoContext(ctx, review, first)
	if err != nil {
		return reviewPlan{}, false, err
	}
	projectID := s.resolveQuotaProjectID(ctx, st.projectID, review.issueID, repo)
	stakesTier := s.storedRoundTier(ctx, review.id)
	allowed, err := s.repoAllowsLowQuotaReviewSkip(ctx, projectID, repo)
	if err != nil {
		return reviewPlan{}, false, err
	}
	if !allowed {
		reason := dec.Reason + " (per-repo low-quota skip disabled; continuing with Claude fallback)"
		if rerr := s.recordQuotaReviewEvent(ctx, quotaReviewEventIn{
			projectID:     projectID,
			issueID:       review.issueID,
			roundID:       review.id,
			prID:          prIDOf(pr),
			sessionID:     review.sessionID.Int64,
			userID:        st.userID,
			repo:          repo,
			branch:        branch,
			headSHA:       headSHA,
			stakesTier:    stakesTier,
			strategy:      QuotaStrategyNotEmployed,
			triggerSource: trigger,
			reason:        reason,
			openllmsErr:   openllmsErr,
			dec:           dec,
			meter:         meter,
			createdAt:     now,
		}); rerr != nil {
			s.log.WarnContext(ctx, "review quota skip: record disabled-repo event", "round", review.id, "err", rerr)
		}
		return reviewPlan{}, false, nil
	}
	if projectID == 0 {
		s.log.WarnContext(ctx, "review quota skip: cannot queue retro task without project", "round", review.id, "repo", repo)
		return reviewPlan{}, false, nil
	}
	if beforeSkip != nil {
		if plan, handled, err := beforeSkip(); err != nil || handled {
			return plan, handled, err
		}
	}

	unlock := s.auditLocks.lock(quotaSkipLockBase - review.id)
	defer unlock()

	// The skipped_low_quota row is written in the same transaction that closes
	// the round, so it exists only for a round that was really skipped. Its own
	// (round_id, strategy) slot keeps it apart from a mid_turn_exhausted row the
	// round's Claude reviewer may already have recorded: both happened.
	var pending bool
	if err := s.db.R.QueryRowContext(ctx, `SELECT state = 'pending' FROM work_log WHERE id = ?`, review.id).Scan(&pending); err != nil {
		return reviewPlan{}, false, err
	}
	if !pending {
		// Another pass already settled the round under this lock.
		return reviewPlan{done: true}, true, nil
	}

	// File the retrospective task before skipping: a skip without one would
	// drop the review. createRetroReviewTask finds a task an earlier attempt
	// filed for this round (its marker), so a failed write below is retried
	// without a duplicate. If no task can be filed, the round is not skipped and
	// the Claude fallback runs as it would without WP-1081.
	retroID, retroKey, err := s.createRetroReviewTask(ctx, projectID, st.userID, review, repo, branch, headSHA, pr, stakesTier, trigger, dec, meter)
	if err != nil {
		s.log.WarnContext(ctx, "review quota skip: cannot queue retrospective review task; using Claude fallback", "round", review.id, "err", err)
		return reviewPlan{}, false, nil
	}

	var resetMS *int64
	if !dec.ResetAt.IsZero() {
		ms := dec.ResetAt.UnixMilli()
		resetMS = &ms
	}
	noteText := clipText(fmt.Sprintf("%s: %s; %s", quotaSkippedNote, dec.Reason, openllmsErr), 300)
	body := quotaSkipRoundBody(trigger, openllmsErr, dec, retroKey)

	var settledElsewhere bool
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		settledElsewhere = false
		res, err := t.ExecContext(ctx, `UPDATE work_log SET audit_note = ?, state = 'done', body = ?, started_at = ?, ended_at = ?,
				found = 0, fixed = 0, rejected = 0, items = '[]', read_state = ?, read_by = ?, read_at = ?, updated_at = ?
			WHERE id = ? AND state = 'pending'`,
			noteText, body, now, now, readDone, readByRules, now, now, review.id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			settledElsewhere = true
			return nil
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO review_quota_events(
				project_id, issue_id, round_id, pr_id, retro_issue_id, session_id, user_id,
				repo, branch, head_sha, stakes_tier, strategy, trigger_source, reason, openllms_error,
				quota_window, five_hour_pct, five_hour_resets, week_pct, week_even_pct, week_resets,
				reset_at, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			nullZero(projectID), nullZero(review.issueID), review.id, nullZero(prIDOf(pr)), retroID,
			nullZero(review.sessionID.Int64), st.userID,
			repo, branch, headSHA, stakesTier, QuotaStrategySkipped, trigger, dec.Reason, clipText(openllmsErr, 500),
			dec.Window, nullFloatPtr(meter.FiveHour), nullTimePtrMS(meter.FiveResetsAt),
			nullFloatPtr(meter.WeekPercent), nullFloatPtr(meter.WeekEven), nullTimePtrMS(meter.WeekResetsAt),
			nullInt(resetMS), now); err != nil {
			return err
		}
		s.emitWorkLog(ctx, t, review.issueID, review.id, RoundDone)
		t.emit(&Event{
			Kind:      EvReviewQuotaSkipped,
			ProjectID: projectID,
			IssueID:   review.issueID,
			IssueKey:  review.key,
			New:       retroKey,
			Data: map[string]any{
				"round_id":        review.id,
				"retro_issue_id":  retroID,
				"retro_issue_key": retroKey,
				"window":          dec.Window,
				"reason":          dec.Reason,
				"trigger":         trigger,
			},
		})
		return nil
	})
	if err != nil {
		return reviewPlan{}, false, err
	}
	if settledElsewhere {
		// A path outside this lock settled the round between the pending check
		// and the guarded write, so nothing was skipped: no skip row, and the
		// retrospective task filed for it would review a round that ran.
		s.withdrawOrphanRetroTask(ctx, review.id, retroID, retroKey)
		return reviewPlan{done: true}, true, nil
	}
	s.log.Info("review round: skipped Claude fallback for low quota and queued retro review",
		"round", review.id, "task", review.label(), "retro", retroKey, "window", dec.Window, "reset_at", dec.ResetAt)
	return reviewPlan{done: true}, true, nil
}

// createRetroReviewTask creates the retrospective adversarial review task held
// atomically until Claude quota resets, using strictly zero LLM tokens:
//   - PermAIUse is withheld from the writer actor (no auto-estimate/auto-title).
//   - Title and description contain only Waypoint-controlled fields (no external
//     model/runner error text or unvalidated branch names), so template: true is
//     unconditionally safe and skips LLM safety screening.
//   - Hold is passed in IssueInput.Hold so it is placed in the same transaction
//     as issue creation (no unheld claim race).
//   - The original PR is NOT attached via AddLink so default PR automations
//     never move or close the retro task when the original PR opens or merges.
func (s *Service) createRetroReviewTask(ctx context.Context, projectID, userID int64, review *roundRow, repo, branch, headSHA string, pr *PullRequest, stakesTier, trigger string, dec quota.ExhaustionDecision, meter *AutopilotMeter) (int64, string, error) {
	if projectID == 0 {
		return 0, "", invalid("retrospective review task requires a project")
	}
	// A previous attempt may have created the task before recording
	// retro_issue_id on review_quota_events; reuse it instead of duplicating.
	marker := retroRoundMarker(review.id)
	var prevID int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT id FROM issues WHERE project_id = ? AND description LIKE ? ORDER BY id LIMIT 1`,
		projectID, "%"+marker+"%").Scan(&prevID); err == nil && prevID != 0 {
		if key := s.issueKeyByID(ctx, prevID); key != "" {
			return prevID, key, nil
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, "", err
	}
	owner, err := s.userByID(ctx, s.db.R, userID)
	if err != nil {
		return 0, "", err
	}
	// Withhold PermAIUse so EvIssueCreated triggers neither autoEstimate nor
	// autoTitle (strictly zero tokens).
	writer := Actor{
		User:      owner,
		TextAgent: "waypoint",
		Permissions: kernel.PermissionSet{
			kernel.PermIssuesRead:    true,
			kernel.PermIssuesCreate:  true,
			kernel.PermIssuesEdit:    true,
			kernel.PermIssuesComment: true,
			kernel.PermAgentsManage:  true,
		},
	}
	titleTarget := fmt.Sprintf("round #%d", review.id)
	if review.key != "" && allPlain([]string{review.key}) {
		titleTarget = review.key
	}
	title := clipText("Retrospective adversarial review: "+titleTarget, 70)

	prio := "medium"
	if stakesTier == StakesHigh {
		prio = "high"
	} else if review.issueID != 0 {
		var p int
		if s.db.R.QueryRowContext(ctx, `SELECT priority FROM issues WHERE id = ?`, review.issueID).Scan(&p) == nil {
			switch p {
			case 1, 2:
				prio = "high"
			case 3:
				prio = "medium"
			case 4:
				prio = "low"
			}
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Pre-ship adversarial review was skipped automatically because %s while Claude Code quota was nearing exhaustion (WP-1081).\n\n", quotaSkipTriggerPhrase(trigger))
	b.WriteString(marker + "\n")
	if review.key != "" && allPlain([]string{review.key}) {
		fmt.Fprintf(&b, "- Original task: %s\n", review.key)
	}
	if repo != "" && allPlain([]string{repo}) {
		fmt.Fprintf(&b, "- Repository: `%s`\n", repo)
	}
	if branch != "" && allPlain([]string{branch}) {
		fmt.Fprintf(&b, "- Branch: `%s`\n", branch)
	}
	if headSHA != "" && allPlain([]string{headSHA}) {
		fmt.Fprintf(&b, "- Commit: `%s`\n", short(headSHA))
	}
	if pr != nil && pr.Number > 0 && allPlain([]string{pr.Repo}) {
		fmt.Fprintf(&b, "- Pull request: `%s#%d`\n", pr.Repo, pr.Number)
	}
	if stakesTier != "" && allPlain([]string{stakesTier}) {
		fmt.Fprintf(&b, "- Stakes tier: `%s`\n", stakesTier)
	}
	if dec.Window != "" {
		fmt.Fprintf(&b, "- Triggering quota window: `%s`", dec.Window)
		if meter != nil {
			var parts []string
			if meter.FiveHour != nil {
				parts = append(parts, fmt.Sprintf("5h %.0f%%", *meter.FiveHour))
			}
			if meter.WeekPercent != nil {
				parts = append(parts, fmt.Sprintf("7d %.0f%%", *meter.WeekPercent))
			}
			if len(parts) > 0 {
				fmt.Fprintf(&b, " (%s)", strings.Join(parts, ", "))
			}
		}
		b.WriteByte('\n')
	}
	if !dec.ResetAt.IsZero() {
		fmt.Fprintf(&b, "- Quota resets at: %s\n", dec.ResetAt.UTC().Format(time.RFC3339))
	}
	b.WriteString("\nWhat to do after quota resets:\n\n")
	b.WriteString("1. Run a thorough retrospective adversarial review of the shipped diff (check the referenced PR or commit).\n")
	b.WriteString("2. Fix any legitimate bugs, regressions, security issues, or missed edge cases found, or file follow-up tasks if scoped separately.\n")
	b.WriteString("3. Summarize the issues identified and fixed when shipping or closing this task.\n")

	var hold *HoldInput
	if !dec.ResetAt.IsZero() && dec.ResetAt.After(s.now()) {
		hold = &HoldInput{
			Until: dec.ResetAt.UTC().Format(time.RFC3339),
			Note:  "Waiting for Claude quota reset before running retrospective adversarial review (WP-1081)",
		}
	}

	made, err := s.CreateIssue(ctx, &writer, IssueInput{
		Project:     itoa64(projectID),
		Type:        "task",
		Agent:       "claude",
		Priority:    prio,
		Title:       title,
		Description: b.String(),
		Hold:        hold,
		template:    true,
	})
	if err != nil {
		return 0, "", err
	}
	if review.key != "" {
		if rerr := s.AddRelation(ctx, &writer, made.Key, "follows", review.key); rerr != nil {
			s.log.WarnContext(ctx, "review quota skip: relate retro task to original issue", "retro", made.Key, "orig", review.key, "err", rerr)
		}
	}
	return made.ID, made.Key, nil
}

// withdrawOrphanRetroTask deletes the retrospective task filed for a round
// that was settled elsewhere before it could be skipped. It leaves the task
// alone once any skip row points at it or someone has started or closed it.
func (s *Service) withdrawOrphanRetroTask(ctx context.Context, roundID, retroID int64, retroKey string) {
	var untouched bool
	err := s.db.R.QueryRowContext(ctx, `SELECT st.category IN (?, ?)
			AND NOT EXISTS (SELECT 1 FROM review_quota_events e WHERE e.retro_issue_id = i.id)
		FROM issues i JOIN statuses st ON st.id = i.status_id WHERE i.id = ?`,
		CatBacklog, CatTodo, retroID).Scan(&untouched)
	if err != nil || !untouched {
		s.log.InfoContext(ctx, "review quota skip: round settled elsewhere before skip; keeping its retro task",
			"round", roundID, "retro", retroKey, "err", err)
		return
	}
	if err := s.DeleteIssue(ctx, SystemActor(), retroKey, false); err != nil {
		s.log.WarnContext(ctx, "review quota skip: withdraw orphan retro task", "round", roundID, "retro", retroKey, "err", err)
		return
	}
	s.log.InfoContext(ctx, "review quota skip: round settled elsewhere before skip; withdrew its retro task",
		"round", roundID, "retro", retroKey)
}

// retroRoundMarker tags a retrospective review task with the review round it
// was created for, so a retried skip finds it instead of filing a second one.
func retroRoundMarker(roundID int64) string {
	return fmt.Sprintf("<!-- wp-quota-skip-round:%d -->", roundID)
}

// linkQuotaSkipPR records the newly opened PR on any review_quota_events row
// for roundID and notes the PR reference in a comment on the retrospective
// adversarial review task (without attaching a pull external_link, which would
// cause default PR automations to move or close the retro task before quota
// resets).
func (s *Service) linkQuotaSkipPR(ctx context.Context, actor *Actor, roundID int64, pr *PRDetail) {
	if roundID == 0 || pr == nil || pr.ID == 0 {
		return
	}
	var retroID int64
	var userID int64
	err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(retro_issue_id, 0), user_id FROM review_quota_events
		WHERE round_id = ? ORDER BY strategy = ? DESC, id DESC LIMIT 1`, roundID, QuotaStrategySkipped).Scan(&retroID, &userID)
	if err != nil {
		return
	}
	newlyLinked := false
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE review_quota_events
			SET pr_id = ?, head_sha = CASE WHEN head_sha = '' THEN ? ELSE head_sha END
			WHERE round_id = ? AND pr_id IS NULL`, pr.ID, pr.HeadSHA, roundID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			newlyLinked = true
		}
		if !newlyLinked && pr.HeadSHA != "" {
			if _, err := t.ExecContext(ctx, `UPDATE review_quota_events SET head_sha = ? WHERE round_id = ? AND head_sha = ''`, pr.HeadSHA, roundID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "review quota skip: link opened PR to telemetry", "round", roundID, "pr", pr.ID, "err", err)
		return
	}
	if !newlyLinked || retroID == 0 || pr.URL == "" {
		return
	}
	retroKey := s.issueKeyByID(ctx, retroID)
	if retroKey == "" {
		return
	}
	commentActor := actor
	if owner, uerr := s.userByID(ctx, s.db.R, userID); uerr == nil {
		commentActor = &Actor{
			User:      owner,
			TextAgent: "waypoint",
			Permissions: kernel.PermissionSet{
				kernel.PermIssuesRead:    true,
				kernel.PermIssuesComment: true,
			},
		}
	}
	note := fmt.Sprintf("Pull request opened for retrospective review: `%s#%d` (%s).", pr.Repo, pr.Number, pr.URL)
	if _, cerr := s.AddComment(ctx, commentActor, retroKey, note); cerr != nil {
		s.log.WarnContext(ctx, "review quota skip: comment PR on retro task", "retro", retroKey, "pr", pr.URL, "err", cerr)
	}
}

// roundQuotaSkipInfo returns whether roundID was skipped for low Claude quota,
// the key of the retrospective review task created for it (if any), and its
// trigger source.
func (s *Service) roundQuotaSkipInfo(ctx context.Context, roundID int64) (skipped bool, retroKey, trigger string) {
	if roundID == 0 {
		return false, "", ""
	}
	var retroID sql.NullInt64
	err := s.db.R.QueryRowContext(ctx, `SELECT retro_issue_id, trigger_source FROM review_quota_events
		WHERE round_id = ? AND strategy = ?`, roundID, QuotaStrategySkipped).Scan(&retroID, &trigger)
	if err != nil {
		return false, "", ""
	}
	if retroID.Valid && retroID.Int64 != 0 {
		retroKey = s.issueKeyByID(ctx, retroID.Int64)
	}
	return true, retroKey, trigger
}

// prHeadQuotaSkipped reports whether pr's current head was intentionally
// skipped under WP-1081 while Claude quota has not yet reset, so opening the PR
// does not immediately trigger another PR audit (potentially spending Claude
// quota) before the reset. A skip whose reset time was not known holds the
// audit back for quotaSkipAuditHold at most.
func (s *Service) prHeadQuotaSkipped(ctx context.Context, pr *PullRequest) (bool, error) {
	if pr == nil || pr.HeadSHA == "" {
		return false, nil
	}
	now := s.nowMS()
	var found bool
	err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM review_quota_events
		WHERE strategy = ?
			AND coalesce(reset_at, created_at + ?) > ?
			AND (head_sha = '' OR lower(head_sha) = lower(?))
			AND (pr_id = ? OR (repo = ? COLLATE NOCASE AND branch = ? AND created_at >= ?))
	)`, QuotaStrategySkipped, quotaSkipAuditHold.Milliseconds(), now, pr.HeadSHA,
		pr.ID, pr.Repo, pr.HeadRef, now-quotaSkipAuditHold.Milliseconds()).Scan(&found)
	return found, err
}

// quotaSkipAuditHold bounds how long a low-quota skip holds back the PR audit
// of its head when the quota's reset time is unknown, and how far back a skip
// recorded before its PR existed is matched by repository and branch.
const quotaSkipAuditHold = 24 * time.Hour

type quotaReviewEventIn struct {
	projectID        int64
	issueID          int64
	roundID          int64
	prID             int64
	retroIssueID     int64
	sessionID        int64
	userID           int64
	repo             string
	branch           string
	headSHA          string
	stakesTier       string
	strategy         string
	triggerSource    string
	reason           string
	openllmsErr      string
	dec              quota.ExhaustionDecision
	meter            *AutopilotMeter
	exhaustedMidTurn bool
	exhaustedAt      int64
	exhaustedDetail  string
	resetAt          int64
	createdAt        int64
}

func (s *Service) recordQuotaReviewEvent(ctx context.Context, in quotaReviewEventIn) error {
	if in.userID == 0 {
		return nil
	}
	if in.createdAt == 0 {
		in.createdAt = s.nowMS()
	}
	resetAt := in.resetAt
	if resetAt == 0 && !in.dec.ResetAt.IsZero() {
		resetAt = in.dec.ResetAt.UnixMilli()
	}
	var fivePct, weekPct, weekEven any
	var fiveResets, weekResets any
	if in.meter != nil {
		fivePct = nullFloatPtr(in.meter.FiveHour)
		fiveResets = nullTimePtrMS(in.meter.FiveResetsAt)
		weekPct = nullFloatPtr(in.meter.WeekPercent)
		weekEven = nullFloatPtr(in.meter.WeekEven)
		weekResets = nullTimePtrMS(in.meter.WeekResetsAt)
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		res, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO review_quota_events(
				project_id, issue_id, round_id, pr_id, retro_issue_id, session_id, user_id,
				repo, branch, head_sha, stakes_tier, strategy, trigger_source, reason, openllms_error,
				quota_window, five_hour_pct, five_hour_resets, week_pct, week_even_pct, week_resets,
				reset_at, exhausted_mid_turn, exhausted_at, exhausted_detail, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			nullZero(in.projectID), nullZero(in.issueID), nullZero(in.roundID), nullZero(in.prID), nullZero(in.retroIssueID),
			nullZero(in.sessionID), in.userID,
			in.repo, in.branch, in.headSHA, in.stakesTier, in.strategy, in.triggerSource,
			clipText(in.reason, 500), clipText(in.openllmsErr, 500),
			in.dec.Window, fivePct, fiveResets, weekPct, weekEven, weekResets,
			nullZero(resetAt), boolInt(in.exhaustedMidTurn), nullZero(in.exhaustedAt), clipText(in.exhaustedDetail, 500), in.createdAt)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 && in.exhaustedMidTurn {
			t.emit(&Event{
				Kind:      EvQuotaExhaustedMidTurn,
				ProjectID: in.projectID,
				IssueID:   in.issueID,
				UserID:    in.userID,
				New:       in.triggerSource,
				Data: map[string]any{
					"round_id":   in.roundID,
					"pr_id":      in.prID,
					"session_id": in.sessionID,
					"reset_at":   resetAt,
					"detail":     clipText(in.exhaustedDetail, 200),
				},
			})
		}
		return nil
	})
}

const quotaResetDedupeWindowMS = int64(time.Hour / time.Millisecond)

// recordMidTurnQuotaExhaustion records a mid-turn Claude quota exhaustion event
// (WP-1081) where the low-quota skip strategy was not employed, so post-reset
// token usage and review/comment efficacy can be tracked. Deduplicates repeated
// readings before reading the meter and again atomically inside the write
// transaction.
func (s *Service) recordMidTurnQuotaExhaustion(ctx context.Context, userID, projectID, issueID, roundID, prID, sessionID int64, repo, branch, headSHA, trigger, window, detail string, resetAt int64) {
	s.recordMidTurnQuotaExhaustionAt(ctx, userID, projectID, issueID, roundID, prID, sessionID, repo, branch, headSHA, trigger, window, detail, resetAt, s.nowMS())
}

func (s *Service) recordMidTurnQuotaExhaustionAt(ctx context.Context, userID, projectID, issueID, roundID, prID, sessionID int64, repo, branch, headSHA, trigger, window, detail string, resetAt, at int64) {
	if userID == 0 {
		return
	}
	now := at
	if now == 0 {
		now = s.nowMS()
	}

	// Fast-path dedupe before computing autopilotMeter.
	if s.midTurnExhaustionExists(ctx, s.db.R, userID, roundID, prID, sessionID, trigger, resetAt, now) {
		return
	}

	meter, err := s.autopilotMeter(ctx, userID)
	if err != nil {
		s.log.WarnContext(ctx, "quota exhaustion: read meter", "user", userID, "err", err)
		meter = &AutopilotMeter{}
	}
	if resetAt == 0 {
		if meter.FiveResetsAt != nil && meter.FiveResetsAt.UnixMilli() > now && meter.FiveHour != nil && *meter.FiveHour >= quota.ExhaustedPct {
			resetAt = meter.FiveResetsAt.UnixMilli()
			if window == "" {
				window = "five_hour"
			}
		}
		if meter.WeekResetsAt != nil && meter.WeekResetsAt.UnixMilli() > now && meter.WeekPercent != nil && *meter.WeekPercent >= quota.ExhaustedPct {
			if meter.WeekResetsAt.UnixMilli() > resetAt {
				resetAt = meter.WeekResetsAt.UnixMilli()
			}
			switch window {
			case "five_hour":
				window = "both"
			case "":
				window = "seven_day"
			}
		}
	}
	if projectID == 0 && issueID != 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, issueID).Scan(&projectID)
	}
	if projectID == 0 && prID != 0 {
		_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(project_id, 0) FROM pull_requests WHERE id = ?`, prID).Scan(&projectID)
		if projectID == 0 {
			var fID int64
			var rName string
			if s.db.R.QueryRowContext(ctx, `SELECT forge_id, repo FROM pull_requests WHERE id = ?`, prID).Scan(&fID, &rName) == nil {
				pid, perr := s.attachedProject(ctx, s.db.R, fID, rName)
				if perr != nil {
					s.log.WarnContext(ctx, "quota exhaustion: read attached project for PR", "pr", prID, "err", perr)
				} else {
					projectID = pid
				}
			}
		}
	}

	stakesTier := s.storedRoundTier(ctx, roundID)
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		// If a not_employed_repo_off row already exists for this round, update
		// it atomically with the mid-turn exhaustion details (emitting only on
		// the 0 -> 1 transition).
		if roundID != 0 {
			var existingID int64
			if t.QueryRowContext(ctx, `SELECT id FROM review_quota_events WHERE round_id = ? AND strategy = ? LIMIT 1`,
				roundID, QuotaStrategyNotEmployed).Scan(&existingID) == nil && existingID != 0 {
				res, err := t.ExecContext(ctx, `UPDATE review_quota_events
					SET exhausted_mid_turn = 1, exhausted_at = coalesce(exhausted_at, ?),
						exhausted_detail = CASE WHEN exhausted_detail = '' THEN ? ELSE exhausted_detail END,
						reset_at = coalesce(reset_at, ?)
					WHERE id = ? AND exhausted_mid_turn = 0`, now, clipText(detail, 500), nullZero(resetAt), existingID)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					t.emit(&Event{
						Kind:      EvQuotaExhaustedMidTurn,
						ProjectID: projectID,
						IssueID:   issueID,
						UserID:    userID,
						New:       trigger,
						Data:      map[string]any{"round_id": roundID, "pr_id": prID, "session_id": sessionID, "reset_at": resetAt},
					})
				}
				return nil
			}
		}
		if s.midTurnExhaustionExists(ctx, t, userID, roundID, prID, sessionID, trigger, resetAt, now) {
			return nil
		}
		res, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO review_quota_events(
				project_id, issue_id, round_id, pr_id, retro_issue_id, session_id, user_id,
				repo, branch, head_sha, stakes_tier, strategy, trigger_source, reason, openllms_error,
				quota_window, five_hour_pct, five_hour_resets, week_pct, week_even_pct, week_resets,
				reset_at, exhausted_mid_turn, exhausted_at, exhausted_detail, created_at)
			VALUES (?,?,?,?,NULL,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			nullZero(projectID), nullZero(issueID), nullZero(roundID), nullZero(prID),
			nullZero(sessionID), userID,
			repo, branch, headSHA, stakesTier, QuotaStrategyMidTurnExhausted, trigger,
			clipText(detail, 500), "",
			window, nullFloatPtr(meter.FiveHour), nullTimePtrMS(meter.FiveResetsAt),
			nullFloatPtr(meter.WeekPercent), nullFloatPtr(meter.WeekEven), nullTimePtrMS(meter.WeekResetsAt),
			nullZero(resetAt), 1, now, clipText(detail, 500), now)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			t.emit(&Event{
				Kind:      EvQuotaExhaustedMidTurn,
				ProjectID: projectID,
				IssueID:   issueID,
				UserID:    userID,
				New:       trigger,
				Data: map[string]any{
					"round_id":   roundID,
					"pr_id":      prID,
					"session_id": sessionID,
					"reset_at":   resetAt,
					"detail":     clipText(detail, 200),
				},
			})
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "quota exhaustion: record mid-turn event", "user", userID, "trigger", trigger, "err", err)
	}
}

func (s *Service) midTurnExhaustionExists(ctx context.Context, q queryer, userID, roundID, prID, sessionID int64, trigger string, resetAt, now int64) bool {
	var exists int
	if roundID != 0 {
		if q.QueryRowContext(ctx, `SELECT count(*) FROM review_quota_events
			WHERE round_id = ? AND (strategy = ? OR (strategy = ? AND exhausted_mid_turn = 1))`,
			roundID, QuotaStrategyMidTurnExhausted, QuotaStrategyNotEmployed).Scan(&exists) == nil && exists > 0 {
			return true
		}
		return false
	}
	if q.QueryRowContext(ctx, `SELECT count(*) FROM review_quota_events
		WHERE user_id = ? AND strategy = ? AND trigger_source = ?
			AND coalesce(session_id, 0) = ? AND coalesce(pr_id, 0) = ?
			AND (
				(? != 0 AND reset_at IS NOT NULL AND abs(reset_at - ?) <= ?)
				OR (? = 0 AND created_at > ?)
			)`,
		userID, QuotaStrategyMidTurnExhausted, trigger, sessionID, prID,
		resetAt, resetAt, quotaResetDedupeWindowMS, resetAt, now-quotaResetDedupeWindowMS).Scan(&exists) == nil && exists > 0 {
		return true
	}
	return false
}

// noteSessionMidTurnQuotaExhaustion checks if a status-line quota sample at
// >= ExhaustedPct occurred while a Claude session was actively working
// mid-turn (or running a review round), and records the exhaustion event.
func (s *Service) noteSessionMidTurnQuotaExhaustion(ctx context.Context, uid int64, span string, pct float64, resetsAt, at int64, machine, cliSession string) {
	if pct < quota.ExhaustedPct || cliSession == "" {
		return
	}
	var sessID int64
	var projectID, issueID sql.NullInt64
	var cli, state, repo, branch string
	err := s.db.R.QueryRowContext(ctx, `SELECT id, coalesce(cli, ''), state, project_id, issue_id, repo, branch
		FROM agent_sessions WHERE user_id = ? AND machine = ? AND cli_id = ? AND ended_at IS NULL ORDER BY id DESC LIMIT 1`,
		uid, machine, cliSession).Scan(&sessID, &cli, &state, &projectID, &issueID, &repo, &branch)
	if err != nil {
		return
	}
	if cli != "" && cli != "claude" {
		return
	}
	var roundID int64
	_ = s.db.R.QueryRowContext(ctx, `SELECT id FROM work_log WHERE session_id = ? AND kind = 'review' AND state = 'running' ORDER BY id DESC LIMIT 1`, sessID).Scan(&roundID)
	if state != SessionWorking && roundID == 0 {
		return
	}
	detail := fmt.Sprintf("Claude %s quota reached %.0f%% mid-turn during active session", span, pct)
	if roundID != 0 {
		detail = fmt.Sprintf("Claude %s quota reached %.0f%% mid-turn during adversarial review round #%d", span, pct, roundID)
	}
	s.recordMidTurnQuotaExhaustionAt(ctx, uid, projectID.Int64, issueID.Int64, roundID, 0, sessID, repo, branch, "", QuotaTriggerSessionTurn, span, detail, resetsAt, at)
}

func (s *Service) storedRoundTier(ctx context.Context, roundID int64) string {
	if roundID == 0 {
		return ""
	}
	var tier string
	_ = s.db.R.QueryRowContext(ctx, `SELECT tier FROM review_stakes WHERE round_id = ?`, roundID).Scan(&tier)
	return tier
}

func (s *Service) issueKeyByID(ctx context.Context, id int64) string {
	if id == 0 {
		return ""
	}
	var key string
	_ = s.db.R.QueryRowContext(ctx, `SELECT p.key || '-' || i.number FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id = ?`, id).Scan(&key)
	return key
}

func quotaSkipTriggerPhrase(trigger string) string {
	switch trigger {
	case QuotaTriggerOpenLLMsTimeout:
		return "the OpenLLMs audit timed out"
	case QuotaTriggerOpenLLMsRefused:
		return "no OpenLLMs model could audit the change"
	case QuotaTriggerOpenLLMsEmpty:
		return "OpenLLMs returned no reviewable diff"
	case QuotaTriggerReviewAudit:
		return "the pre-PR reviewer could not complete"
	default:
		return "OpenLLMs failed to run"
	}
}

func quotaSkipRoundBody(trigger, openllmsErr string, dec quota.ExhaustionDecision, retroKey string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Skipped Claude fallback adversarial review because %s after %s", dec.Reason, quotaSkipTriggerPhrase(trigger))
	if openllmsErr != "" {
		fmt.Fprintf(&b, " (%s)", clipText(openllmsErr, 200))
	}
	b.WriteByte('.')
	if retroKey != "" {
		fmt.Fprintf(&b, " Queued retrospective adversarial review task %s", retroKey)
		if !dec.ResetAt.IsZero() {
			fmt.Fprintf(&b, " (held until quota resets at %s)", dec.ResetAt.UTC().Format("2006-01-02 15:04 UTC"))
		}
		b.WriteString(".")
	}
	return b.String()
}

func prIDOf(pr *PullRequest) int64 {
	if pr == nil {
		return 0
	}
	return pr.ID
}

func nullZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func nullFloatPtr(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullTimePtrMS(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}
