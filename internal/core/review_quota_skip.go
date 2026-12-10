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
	return lowQuotaDecision(m, lim, s.now()), m, nil
}

// lowQuotaDecision is quota.NearExhaustion for the meter, except that it is
// never low while the person has turned the quota limits off: they asked
// that quota not hold work back, as autopilotPaused does.
func lowQuotaDecision(m *AutopilotMeter, lim AutopilotLimits, now time.Time) quota.ExhaustionDecision {
	if m.QuotaOffUntil != nil && m.QuotaOffUntil.After(now) {
		return quota.ExhaustionDecision{}
	}
	return quota.NearExhaustion(quota.ExhaustionInput{
		Now:          now,
		FiveHourPct:  m.FiveHour,
		FiveResetsAt: m.FiveResetsAt,
		WeekPct:      m.WeekPercent,
		WeekResetsAt: m.WeekResetsAt,
		FiveHourMax:  valueOf(lim.FiveHourMax),
		WeekMax:      valueOf(lim.WeekMax),
		WeekEndHours: valueOf(lim.WeekEndHours),
	})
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

// quotaSkipOnlyKey marks a planReview run that reviewWorkFirst let past a
// five-hour or week-max pause only so the round can skip for low quota: it
// must not start an audit, a council sibling or a Claude reviewer (WP-1363).
type quotaSkipOnlyKey struct{}

// quotaSkipOnlyWait is the plan of a quota-skip-only run that did not skip;
// reviewWorkFirst drops it and the step stays paused.
const quotaSkipOnlyWait = "paused for quota; the round waits for it to come back"

func withQuotaSkipOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, quotaSkipOnlyKey{}, true)
}

func quotaSkipOnly(ctx context.Context) bool {
	on, _ := ctx.Value(quotaSkipOnlyKey{}).(bool)
	return on
}

// roundCanQuotaSkip reports whether a pending round may be planned through a
// five-hour or week-max pause, on a pass that only lets it settle without
// spending anything: Claude quota is low, the repo allows the skip, and the
// round's audit was already started (WP-1363: a paused round starts none).
//
// It does not try to tell whether the round will skip: that is planReview's
// to decide, on the same pass, and the skip-only context keeps that pass from
// starting an audit, a council sibling or a Claude reviewer, or typing
// anything into the session (reviewWorkFirst drops any plan but done). A copy
// of planReview's decisions here drifted from it each time either changed
// (audits 3960.1, 3976.1): a round whose reviewer had read the change and
// found nothing, or whose reviewer no runner could take, stayed paused.
//
// A failed read is the caller's to hold on, not a quiet "no".
func (s *Service) roundCanQuotaSkip(ctx context.Context, st *stepRow, review *roundRow, m *AutopilotMeter, lim AutopilotLimits) (bool, error) {
	if !lowQuotaDecision(m, lim, s.now()).Low {
		return false, nil
	}
	ra, err := s.roundAuditOf(ctx, review.id)
	if err != nil || ra.id == 0 {
		return false, err
	}
	first := roundBeforePR(ctx, s.db.R, review.id)
	repo, _, _, _, err := s.roundRepoContext(ctx, review, first)
	if err != nil {
		return false, err
	}
	projectID := s.resolveQuotaProjectID(ctx, st.projectID, review.issueID, repo)
	if projectID == 0 {
		return false, nil
	}
	return s.repoAllowsLowQuotaReviewSkip(ctx, projectID, repo)
}

// lowQuotaSkipOn reports whether a low-quota skip is on for the round now:
// Claude quota is low, and the round's repo, in a project Waypoint can file
// the retrospective task in, allows it. It records nothing (the skip itself,
// maybeQuotaSkipReviewAfter, records a repo's turning it down).
func (s *Service) lowQuotaSkipOn(ctx context.Context, st *stepRow, review *roundRow, first *beforePR) (bool, error) {
	dec, _, err := s.roundQuotaDecision(ctx, st.userID, st.projectID)
	if err != nil || !dec.Low {
		return false, err
	}
	repo, _, _, _, err := s.roundRepoContext(ctx, review, first)
	if err != nil {
		return false, err
	}
	projectID := s.resolveQuotaProjectID(ctx, st.projectID, review.issueID, repo)
	if projectID == 0 {
		return false, nil
	}
	return s.repoAllowsLowQuotaReviewSkip(ctx, projectID, repo)
}

// sessionReviewsOnClaude reports whether the session's own review of a
// change spends Claude quota: a Claude Code session, or a harness running a
// Claude model on the Claude pool (sessionQuotaPool). A session not found
// counts as Claude's, as the skip assumed before (audit 4123.5).
func (s *Service) sessionReviewsOnClaude(ctx context.Context, sessionID int64) (bool, error) {
	var x AgentSession
	err := s.db.R.QueryRowContext(ctx, `SELECT cli, model FROM agent_sessions WHERE id = ?`, sessionID).Scan(&x.CLI, &x.Model)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return sessionQuotaPool(&x) == QuotaPoolClaude, nil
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
	// The skip stands in for the Claude review a round turns to when its
	// OpenLLMs audit can't do it. A round the person set to review itself
	// never asked one (planReview notes it reviewBySession): its own review
	// is what they chose, and no pass, however late, skips it (audit 4029.1).
	var auditNote string
	if err := s.db.R.QueryRowContext(ctx, `SELECT audit_note FROM work_log WHERE id = ?`, review.id).Scan(&auditNote); err != nil {
		return reviewPlan{}, false, err
	}
	if auditNote == reviewBySession {
		return reviewPlan{}, false, nil
	}
	// The skip stands in for a Claude review that would have to start or go
	// on. One a runner is running, or done with something read, is the
	// round's review: its quota is spent and the caller goes on to it
	// (audit 3960.1). One no runner has taken yet has spent nothing: the
	// skip takes its place and cancels it (audit 3976.1). Every caller
	// reaches this check here, so none can skip past a standing reviewer.
	rv, err := s.roundReviewer(ctx, review.id)
	if err != nil {
		return reviewPlan{}, false, err
	}
	if stands, err := s.reviewerStands(ctx, rv); err != nil || stands {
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

	// The retrospective task, the skipped_low_quota row and the round's close
	// are one transaction: a skip is recorded only with the task that makes up
	// for it, and a task is filed only for a round that really was skipped. If
	// the round left pending first, or anything fails, none of it is written.
	// The skipped_low_quota row's own (round_id, strategy) slot keeps it apart
	// from a mid_turn_exhausted row the round's Claude reviewer may already have
	// recorded: both happened.
	writer, in, err := s.retroReviewTaskInput(ctx, projectID, st.userID, review, repo, branch, headSHA, pr, stakesTier, trigger, dec, meter)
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

	var retroID int64
	var retroKey string
	// The write's actor is the retro task's writer, so EvIssueCreated carries
	// an actor without PermAIUse and spends no tokens.
	err = s.write(ctx, writer, func(t *tx) error {
		var pending bool
		if err := t.QueryRowContext(ctx, `SELECT state = 'pending' FROM work_log WHERE id = ?`, review.id).Scan(&pending); err != nil {
			return err
		}
		if !pending {
			return errRoundSettled
		}
		var err error
		if retroID, retroKey, err = s.createIssueIn(ctx, t, writer, in); err != nil {
			return fmt.Errorf("file retrospective review task: %w", err)
		}
		if review.key != "" {
			if err := s.relateRetroTask(ctx, t, writer, retroKey, review.key); err != nil {
				return err
			}
		}
		res, err := t.ExecContext(ctx, `UPDATE work_log SET audit_note = ?, state = 'done', body = ?, started_at = ?, ended_at = ?,
				found = 0, fixed = 0, rejected = 0, items = '[]', read_state = ?, read_by = ?, read_at = ?, updated_at = ?
			WHERE id = ? AND state = 'pending'`,
			noteText, quotaSkipRoundBody(trigger, openllmsErr, dec, retroKey), now, now, readDone, readByRules, now, now, review.id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errRoundSettled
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
	switch {
	case errors.Is(err, errRoundSettled):
		// Another path settled the round after planReview read it as pending.
		// Nothing was written; what the round is now is for the step to read.
		return reviewPlan{settled: true}, true, nil
	case err != nil:
		s.log.WarnContext(ctx, "review quota skip: cannot record the skip with its retrospective task; using Claude fallback", "round", review.id, "err", err)
		return reviewPlan{}, false, nil
	}
	// The round is done: a reviewer still waiting for a runner would only
	// spend the quota the skip saves (the orphan sweep would cancel it later).
	s.dropReviewer(ctx, rv)
	s.log.Info("review round: skipped Claude fallback for low quota and queued retro review",
		"round", review.id, "task", review.label(), "retro", retroKey, "window", dec.Window, "reset_at", dec.ResetAt)
	return reviewPlan{done: true}, true, nil
}

// errRoundSettled rolls back a low-quota skip whose round is no longer
// pending.
var errRoundSettled = errors.New("review round is no longer pending")

// retroReviewTaskInput builds the retrospective adversarial review task, held
// until Claude quota resets, and the actor that files it, using strictly zero
// LLM tokens:
//   - PermAIUse is withheld from the writer actor (no auto-estimate/auto-title).
//   - Title and description contain only Waypoint-controlled fields (no external
//     model/runner error text or unvalidated branch names), so template: true is
//     unconditionally safe and skips LLM safety screening.
//   - Hold is passed in IssueInput.Hold so it is placed in the same transaction
//     as issue creation (no unheld claim race).
//   - The original PR is NOT attached via AddLink so default PR automations
//     never move or close the retro task when the original PR opens or merges.
func (s *Service) retroReviewTaskInput(ctx context.Context, projectID, userID int64, review *roundRow, repo, branch, headSHA string, pr *PullRequest, stakesTier, trigger string, dec quota.ExhaustionDecision, meter *AutopilotMeter) (*Actor, IssueInput, error) {
	if projectID == 0 {
		return nil, IssueInput{}, invalid("retrospective review task requires a project")
	}
	owner, err := s.userByID(ctx, s.db.R, userID)
	if err != nil {
		return nil, IssueInput{}, err
	}
	// Withhold PermAIUse so EvIssueCreated triggers neither autoEstimate nor
	// autoTitle (strictly zero tokens).
	writer := &Actor{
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
	b.WriteString(retroRoundMarker(review.id) + "\n")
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
	if until := retroHoldUntil(dec, s.now()); !until.IsZero() {
		hold = &HoldInput{
			Until: until.UTC().Format(time.RFC3339),
			Note:  "Waiting for Claude quota reset before running retrospective adversarial review (WP-1081)",
		}
	}

	return writer, IssueInput{
		Project:     itoa64(projectID),
		Type:        "task",
		Agent:       "claude",
		Priority:    prio,
		Title:       title,
		Description: b.String(),
		Hold:        hold,
		template:    true,
	}, nil
}

// retroHoldUntil is when the retrospective task of a skip decided by dec may
// start: the quota's reset, or, when no reading said when that is, as long as
// the window can last (five hours) or, for the week's, quotaSkipAuditHold, the
// bound prHeadQuotaSkipped also uses (c9541). An unheld task would run on the
// quota the skip saved. Zero when the decision is not low.
func retroHoldUntil(dec quota.ExhaustionDecision, now time.Time) time.Time {
	switch {
	case !dec.Low:
		return time.Time{}
	case dec.ResetAt.After(now):
		return dec.ResetAt
	case !dec.ResetAt.IsZero():
		// Reset already past: nothing to wait for.
		return time.Time{}
	case dec.Window == "five_hour":
		return now.Add(5 * time.Hour)
	}
	return now.Add(quotaSkipAuditHold)
}

// relateRetroTask records that the retrospective task follows the task whose
// round was skipped, in the skip's transaction. An original that is gone or
// out of the owner's sight is left unrelated.
func (s *Service) relateRetroTask(ctx context.Context, t *tx, actor *Actor, retroKey, origKey string) error {
	retro, _, err := s.getIssueFor(ctx, t, actor, retroKey, RoleEditor, false)
	if err != nil {
		return err
	}
	orig, _, err := s.getIssueFor(ctx, t, actor, origKey, RoleViewer, false)
	if missingOrDenied(err) {
		s.log.WarnContext(ctx, "review quota skip: original task gone; retro task left unrelated", "retro", retroKey, "orig", origKey)
		return nil
	} else if err != nil {
		return err
	}
	_, err = s.relate(ctx, t, actor, retro, orig, "follows", "", nil)
	return err
}

// retroRoundMarker tags a retrospective review task with the review round it
// was filed for.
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
// trigger source. A failed read is an error, never "not skipped": the ship
// would arm auto-merge on an unreviewed pull request.
func (s *Service) roundQuotaSkipInfo(ctx context.Context, roundID int64) (skipped bool, retroKey, trigger string, err error) {
	if roundID == 0 {
		return false, "", "", nil
	}
	var retroID sql.NullInt64
	err = s.db.R.QueryRowContext(ctx, `SELECT retro_issue_id, trigger_source FROM review_quota_events
		WHERE round_id = ? AND strategy = ?`, roundID, QuotaStrategySkipped).Scan(&retroID, &trigger)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", "", nil
	}
	if err != nil {
		return false, "", "", fmt.Errorf("read whether the review was skipped for low quota: %w", err)
	}
	if retroID.Valid && retroID.Int64 != 0 {
		retroKey = s.issueKeyByID(ctx, retroID.Int64)
	}
	return true, retroKey, trigger, nil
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
