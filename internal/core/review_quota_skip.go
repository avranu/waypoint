package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
// returns false.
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
		return true, err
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
// already started has reached a fallback point while Claude quota is nearing
// exhaustion and the repo allows skipping. Used by reviewWorkFirst so an
// already-started OpenLLMs audit that fails after five_hour/week_max pauses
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
	if err != nil || ra.id == 0 {
		return false
	}
	first := roundBeforePR(ctx, s.db.R, review.id)
	repo, _, _, _, err := s.roundRepoContext(ctx, review, first)
	if err != nil {
		return false
	}
	allowed, err := s.repoAllowsLowQuotaReviewSkip(ctx, st.projectID, repo)
	if err != nil || !allowed {
		return false
	}
	a, err := s.auditRow(ctx, ra.id)
	if err != nil || a == nil {
		return false
	}
	switch a.Status {
	case AuditFailed, AuditLimited, AuditCancelled:
		return true
	case AuditDone:
		if err := s.loadFindings(ctx, a); err != nil {
			return false
		}
		return a.readNothing() && len(a.Findings) == 0
	case AuditQueued, AuditRunning:
		return now >= review.createdAt+reviewAuditPatience.Milliseconds()
	}
	return false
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
	if st.projectID == 0 {
		// No project to file a retrospective task in: never drop the review.
		return reviewPlan{}, false, nil
	}
	dec, meter, err := s.roundQuotaDecision(ctx, st.userID, st.projectID)
	if err != nil || !dec.Low {
		return reviewPlan{}, false, err
	}
	repo, branch, headSHA, pr, err := s.roundRepoContext(ctx, review, first)
	if err != nil {
		return reviewPlan{}, false, err
	}
	stakesTier := s.storedRoundTier(ctx, review.id)
	allowed, err := s.repoAllowsLowQuotaReviewSkip(ctx, st.projectID, repo)
	if err != nil {
		return reviewPlan{}, false, err
	}
	if !allowed {
		reason := dec.Reason + " (per-repo low-quota skip disabled; continuing with Claude fallback)"
		if rerr := s.recordQuotaReviewEvent(ctx, quotaReviewEventIn{
			projectID:     st.projectID,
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

	// Idempotency: if this round was already skipped for low quota, finish cleanly
	// without creating a second retrospective review task.
	var existingRetroID sql.NullInt64
	if err := s.db.R.QueryRowContext(ctx, `SELECT retro_issue_id FROM review_quota_events WHERE round_id = ? AND strategy = ? LIMIT 1`,
		review.id, QuotaStrategySkipped).Scan(&existingRetroID); err == nil {
		if review.state == RoundPending {
			body := quotaSkipRoundBody(openllmsErr, dec, "")
			if existingRetroID.Valid && existingRetroID.Int64 != 0 {
				if key := s.issueKeyByID(ctx, existingRetroID.Int64); key != "" {
					body = quotaSkipRoundBody(openllmsErr, dec, key)
				}
			}
			if err := s.endPendingRoundDone(ctx, review, body, now); err != nil {
				return reviewPlan{}, false, err
			}
		}
		return reviewPlan{done: true}, true, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return reviewPlan{}, false, err
	}

	retroID, retroKey, err := s.createRetroReviewTask(ctx, st, review, repo, branch, headSHA, pr, stakesTier, openllmsErr, dec)
	if err != nil {
		s.log.WarnContext(ctx, "review quota skip: create retrospective review task", "round", review.id, "err", err)
		return reviewPlan{}, false, err
	}

	noteText := clipText(fmt.Sprintf("%s: %s; %s", quotaSkippedNote, dec.Reason, openllmsErr), 300)
	body := quotaSkipRoundBody(openllmsErr, dec, retroKey)

	var resetMS *int64
	if !dec.ResetAt.IsZero() {
		ms := dec.ResetAt.UnixMilli()
		resetMS = &ms
	}
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO review_quota_events(
				project_id, issue_id, round_id, pr_id, retro_issue_id, session_id, user_id,
				repo, branch, head_sha, stakes_tier, strategy, trigger_source, reason, openllms_error,
				quota_window, five_hour_pct, five_hour_resets, week_pct, week_even_pct, week_resets,
				reset_at, created_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			nullZero(st.projectID), nullZero(review.issueID), review.id, nullZero(prIDOf(pr)), nullZero(retroID),
			nullZero(review.sessionID.Int64), st.userID,
			repo, branch, headSHA, stakesTier, QuotaStrategySkipped, trigger, dec.Reason, clipText(openllmsErr, 500),
			dec.Window, nullFloatPtr(meter.FiveHour), nullTimePtrMS(meter.FiveResetsAt),
			nullFloatPtr(meter.WeekPercent), nullFloatPtr(meter.WeekEven), nullTimePtrMS(meter.WeekResetsAt),
			nullInt(resetMS), now); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE work_log SET audit_note = ?, state = 'done', body = ?, started_at = ?, ended_at = ?,
				found = 0, fixed = 0, rejected = 0, items = '[]', read_state = ?, read_by = ?, read_at = ?, updated_at = ?
			WHERE id = ? AND state = 'pending'`,
			noteText, body, now, now, readDone, readByRules, now, now, review.id); err != nil {
			return err
		}
		t.emit(&Event{
			Kind:      EvReviewQuotaSkipped,
			ProjectID: st.projectID,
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
	s.log.Info("review round: skipped Claude fallback for low quota and queued retro review",
		"round", review.id, "task", review.label(), "retro", retroKey, "window", dec.Window, "reset_at", dec.ResetAt)
	return reviewPlan{done: true}, true, nil
}

// createRetroReviewTask creates the retrospective adversarial review task held
// until Claude quota resets, using zero LLM tokens (PermAIUse is withheld from
// the writer actor and trusted templates skip LLM safety screening).
func (s *Service) createRetroReviewTask(ctx context.Context, st *stepRow, review *roundRow, repo, branch, headSHA string, pr *PullRequest, stakesTier, openllmsErr string, dec quota.ExhaustionDecision) (int64, string, error) {
	if st.projectID == 0 {
		return 0, "", errors.New("review quota skip: no project for retrospective review task")
	}
	// A previous attempt may have created the task but failed to record the
	// skip; reuse it instead of filing a duplicate.
	marker := retroRoundMarker(review.id)
	var prevID int64
	if err := s.db.R.QueryRowContext(ctx, `SELECT id FROM issues WHERE project_id = ? AND description LIKE ? ORDER BY id LIMIT 1`,
		st.projectID, "%"+marker+"%").Scan(&prevID); err == nil && prevID != 0 {
		if key := s.issueKeyByID(ctx, prevID); key != "" {
			return prevID, key, nil
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, "", err
	}
	owner, err := s.userByID(ctx, s.db.R, st.userID)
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
	label := review.label()
	title := clipText("Retrospective adversarial review: "+label, 70)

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
	b.WriteString("Pre-ship adversarial review was skipped automatically because the review could not run on OpenLLMs while Claude Code quota was nearing exhaustion (WP-1081).\n\n")
	b.WriteString(marker + "\n")
	if review.key != "" {
		fmt.Fprintf(&b, "- Original task: %s\n", review.key)
	}
	if repo != "" {
		fmt.Fprintf(&b, "- Repository: `%s`\n", repo)
	}
	if branch != "" {
		fmt.Fprintf(&b, "- Branch: `%s`\n", branch)
	}
	if headSHA != "" {
		fmt.Fprintf(&b, "- Commit: `%s`\n", short(headSHA))
	}
	if pr != nil && pr.URL != "" {
		fmt.Fprintf(&b, "- Pull request: %s\n", pr.URL)
	}
	if stakesTier != "" {
		fmt.Fprintf(&b, "- Stakes tier: `%s`\n", stakesTier)
	}
	fmt.Fprintf(&b, "- Quota status at ship time: %s\n", dec.Reason)
	if openllmsErr != "" {
		fmt.Fprintf(&b, "- OpenLLMs failure: %s\n", clipText(openllmsErr, 300))
	}
	if !dec.ResetAt.IsZero() {
		fmt.Fprintf(&b, "- Quota resets at: %s\n", dec.ResetAt.UTC().Format(time.RFC3339))
	}
	b.WriteString("\nWhat to do after quota resets:\n\n")
	b.WriteString("1. Run a thorough retrospective adversarial review of the shipped diff (check the linked PR or commit).\n")
	b.WriteString("2. Fix any legitimate bugs, regressions, security issues, or missed edge cases found, or file follow-up tasks if scoped separately.\n")
	b.WriteString("3. Summarize the issues identified and fixed when shipping or closing this task.\n")

	trusted := true
	for _, name := range []string{repo, branch, headSHA} {
		if name != "" && !allPlain([]string{name}) {
			trusted = false
			break
		}
	}
	made, err := s.CreateIssue(ctx, &writer, IssueInput{
		Project:     itoa64(st.projectID),
		Type:        "task",
		Agent:       "claude",
		Priority:    prio,
		Title:       title,
		Description: b.String(),
		template:    trusted,
	})
	if err != nil {
		return 0, "", err
	}
	if !dec.ResetAt.IsZero() && dec.ResetAt.After(s.now()) {
		if _, herr := s.SetHold(ctx, &writer, made.Key, HoldInput{
			Until: dec.ResetAt.UTC().Format(time.RFC3339),
			Note:  "Waiting for Claude quota reset before running retrospective adversarial review (WP-1081)",
		}); herr != nil {
			s.log.WarnContext(ctx, "review quota skip: hold retro review task", "retro", made.Key, "err", herr)
		}
	}
	if review.key != "" {
		if rerr := s.AddRelation(ctx, &writer, made.Key, "follows", review.key); rerr != nil {
			s.log.WarnContext(ctx, "review quota skip: relate retro task to original issue", "retro", made.Key, "orig", review.key, "err", rerr)
		}
	}
	if pr != nil && pr.URL != "" {
		if _, lerr := s.AddLink(ctx, &writer, made.Key, pr.URL, ""); lerr != nil {
			s.log.WarnContext(ctx, "review quota skip: link PR to retro task", "retro", made.Key, "pr", pr.URL, "err", lerr)
		}
	}
	return made.ID, made.Key, nil
}

// retroRoundMarker tags a retrospective review task with the review round it
// was created for, so a retried skip finds it instead of filing a second one.
func retroRoundMarker(roundID int64) string {
	return fmt.Sprintf("<!-- wp-quota-skip-round:%d -->", roundID)
}

// linkQuotaSkipPR records the newly opened PR on any review_quota_events row
// for roundID and links the PR onto the retrospective adversarial review task
// so PR review comments, babysit fix cost, and retro review findings stay
// connected end-to-end.
func (s *Service) linkQuotaSkipPR(ctx context.Context, actor *Actor, roundID int64, pr *PRDetail) {
	if roundID == 0 || pr == nil || pr.ID == 0 {
		return
	}
	var retroID int64
	var userID int64
	err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(retro_issue_id, 0), user_id FROM review_quota_events WHERE round_id = ? ORDER BY id DESC LIMIT 1`, roundID).Scan(&retroID, &userID)
	if err != nil {
		return
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE review_quota_events
			SET pr_id = coalesce(pr_id, ?), head_sha = CASE WHEN head_sha = '' THEN ? ELSE head_sha END
			WHERE round_id = ?`, pr.ID, pr.HeadSHA, roundID)
		return err
	}); err != nil {
		s.log.WarnContext(ctx, "review quota skip: link opened PR to telemetry", "round", roundID, "pr", pr.ID, "err", err)
	}
	if retroID == 0 || pr.URL == "" {
		return
	}
	retroKey := s.issueKeyByID(ctx, retroID)
	if retroKey == "" {
		return
	}
	linkActor := actor
	if owner, uerr := s.userByID(ctx, s.db.R, userID); uerr == nil {
		linkActor = &Actor{
			User:      owner,
			TextAgent: "waypoint",
			Permissions: kernel.PermissionSet{
				kernel.PermIssuesRead:    true,
				kernel.PermIssuesEdit:    true,
				kernel.PermIssuesComment: true,
			},
		}
	}
	if _, lerr := s.AddLink(ctx, linkActor, retroKey, pr.URL, ""); lerr != nil {
		s.log.WarnContext(ctx, "review quota skip: link opened PR to retro task", "retro", retroKey, "pr", pr.URL, "err", lerr)
	}
}

// roundQuotaSkipInfo returns whether roundID was skipped for low Claude quota
// and the key of the retrospective review task created for it (if any).
func (s *Service) roundQuotaSkipInfo(ctx context.Context, roundID int64) (skipped bool, retroKey, trigger string) {
	if roundID == 0 {
		return false, "", ""
	}
	var retroID sql.NullInt64
	err := s.db.R.QueryRowContext(ctx, `SELECT retro_issue_id, trigger_source FROM review_quota_events WHERE round_id = ? AND strategy = ? LIMIT 1`,
		roundID, QuotaStrategySkipped).Scan(&retroID, &trigger)
	if err != nil {
		return false, "", ""
	}
	if retroID.Valid && retroID.Int64 != 0 {
		retroKey = s.issueKeyByID(ctx, retroID.Int64)
	}
	return true, retroKey, trigger
}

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
		if n, _ := res.RowsAffected(); in.exhaustedMidTurn && n > 0 {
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

// recordMidTurnQuotaExhaustion records a mid-turn Claude quota exhaustion event
// (WP-1081) where the low-quota skip strategy was not employed, so post-reset
// token usage and review/comment efficacy can be tracked. Deduplicates repeated
// readings for the same session/PR/round and reset window.
func (s *Service) recordMidTurnQuotaExhaustion(ctx context.Context, userID, projectID, issueID, roundID, prID, sessionID int64, repo, branch, headSHA, trigger, window, detail string, resetAt int64) {
	if userID == 0 {
		return
	}
	now := s.nowMS()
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

	// If a not_employed_repo_off row already exists for this round, update it
	// directly with the mid-turn exhaustion details instead of duplicating.
	if roundID != 0 {
		var existingID int64
		if s.db.R.QueryRowContext(ctx, `SELECT id FROM review_quota_events WHERE round_id = ? AND strategy = ? LIMIT 1`,
			roundID, QuotaStrategyNotEmployed).Scan(&existingID) == nil && existingID != 0 {
			if err := s.write(ctx, SystemActor(), func(t *tx) error {
				_, err := t.ExecContext(ctx, `UPDATE review_quota_events
					SET exhausted_mid_turn = 1, exhausted_at = coalesce(exhausted_at, ?),
						exhausted_detail = CASE WHEN exhausted_detail = '' THEN ? ELSE exhausted_detail END,
						reset_at = coalesce(reset_at, ?)
					WHERE id = ?`, now, clipText(detail, 500), nullZero(resetAt), existingID)
				if err != nil {
					return err
				}
				t.emit(&Event{
					Kind:      EvQuotaExhaustedMidTurn,
					ProjectID: projectID,
					IssueID:   issueID,
					UserID:    userID,
					New:       trigger,
					Data:      map[string]any{"round_id": roundID, "pr_id": prID, "session_id": sessionID, "reset_at": resetAt},
				})
				return nil
			}); err != nil {
				s.log.WarnContext(ctx, "quota exhaustion: update round event", "round", roundID, "err", err)
			}
			return
		}
	}

	// Deduplicate mid-turn exhaustion events per (user, trigger, round, session/pr, reset_at).
	{
		var exists int
		if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM review_quota_events
			WHERE user_id = ? AND strategy = ? AND trigger_source = ?
				AND coalesce(round_id, 0) = ?
				AND coalesce(session_id, 0) = ? AND coalesce(pr_id, 0) = ?
				AND ((? != 0 AND reset_at = ?) OR (? = 0 AND created_at > ?))`,
			userID, QuotaStrategyMidTurnExhausted, trigger, roundID, sessionID, prID,
			resetAt, resetAt, resetAt, now-time.Hour.Milliseconds()).Scan(&exists) == nil && exists > 0 {
			return
		}
	}

	dec := quota.ExhaustionDecision{Low: true, Window: window, Reason: detail}
	if resetAt > 0 {
		dec.ResetAt = msTime(resetAt)
	}
	if err := s.recordQuotaReviewEvent(ctx, quotaReviewEventIn{
		projectID:        projectID,
		issueID:          issueID,
		roundID:          roundID,
		prID:             prID,
		sessionID:        sessionID,
		userID:           userID,
		repo:             repo,
		branch:           branch,
		headSHA:          headSHA,
		stakesTier:       s.storedRoundTier(ctx, roundID),
		strategy:         QuotaStrategyMidTurnExhausted,
		triggerSource:    trigger,
		reason:           detail,
		dec:              dec,
		meter:            meter,
		exhaustedMidTurn: true,
		exhaustedAt:      now,
		exhaustedDetail:  detail,
		resetAt:          resetAt,
		createdAt:        now,
	}); err != nil {
		s.log.WarnContext(ctx, "quota exhaustion: record mid-turn event", "user", userID, "trigger", trigger, "err", err)
	}
}

// noteSessionMidTurnQuotaExhaustion checks if a status-line quota sample at
// >= ExhaustedPct occurred while a Claude session was actively working
// mid-turn (or running a review round), and records the exhaustion event.
func (s *Service) noteSessionMidTurnQuotaExhaustion(ctx context.Context, uid int64, span string, pct float64, resetsAt int64, machine, cliSession string) {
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
	s.recordMidTurnQuotaExhaustion(ctx, uid, projectID.Int64, issueID.Int64, roundID, 0, sessID, repo, branch, "", QuotaTriggerSessionTurn, span, detail, resetsAt)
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

func quotaSkipRoundBody(openllmsErr string, dec quota.ExhaustionDecision, retroKey string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Skipped Claude fallback adversarial review because %s after the preceding review attempt could not run (%s).", dec.Reason, clipText(openllmsErr, 200))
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
