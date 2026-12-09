package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
)

// ReviewQuotaStats summarizes low-quota adversarial review skips, disabled-repo
// fallbacks, and mid-turn Claude quota exhaustion episodes over a window, along
// with downstream impact on automatic PR review comments, Claude quota/cost
// spent fixing them, retrospective review findings & cost, and post-reset token
// usage and review/comment efficacy (WP-1081, WP-1082).
type ReviewQuotaStats struct {
	Days             int                    `json:"days"`
	Skipped          QuotaStrategySummary   `json:"skipped"`
	NotEmployed      QuotaStrategySummary   `json:"not_employed"`
	MidTurnExhausted QuotaExhaustionSummary `json:"mid_turn_exhausted"`
	Rows             []*ReviewQuotaEventRow `json:"rows,omitempty"`
	Truncated        bool                   `json:"truncated,omitempty"`
	CostNote         string                 `json:"cost_note,omitempty"`
}

// QuotaStrategySummary aggregates outcomes for one review quota strategy
// (skipped_low_quota vs not_employed_repo_off).
type QuotaStrategySummary struct {
	Events                int     `json:"events"`
	ExhaustedMidTurn      int     `json:"exhausted_mid_turn"`
	WithPR                int     `json:"with_pr"`
	PRBotComments         int     `json:"pr_bot_comments"`
	PRBotCommentsFixed    int     `json:"pr_bot_comments_fixed"`
	PRBotCommentsRejected int     `json:"pr_bot_comments_rejected"`
	PRFixRounds           int     `json:"pr_fix_rounds"`
	PRFixTokens           int64   `json:"pr_fix_tokens"`
	PRFixCostUSD          float64 `json:"pr_fix_cost_usd"`
	PRFixQuotaPoints      float64 `json:"pr_fix_quota_points"`
	RetroTasksQueued      int     `json:"retro_tasks_queued"`
	RetroTasksDone        int     `json:"retro_tasks_done"`
	RetroFindings         int     `json:"retro_findings"`
	RetroFindingsFixed    int     `json:"retro_findings_fixed"`
	RetroFixTokens        int64   `json:"retro_fix_tokens"`
	RetroFixCostUSD       float64 `json:"retro_fix_cost_usd"`
}

// QuotaExhaustionSummary aggregates mid-turn Claude quota exhaustion episodes
// and their post-reset token usage and review/comment efficacy once resumed.
type QuotaExhaustionSummary struct {
	Events                      int            `json:"events"`
	ByTrigger                   map[string]int `json:"by_trigger"`
	PreExhaustionTokens         int64          `json:"pre_exhaustion_tokens"`
	PreExhaustionCostUSD        float64        `json:"pre_exhaustion_cost_usd"`
	PostResetTokens             int64          `json:"post_reset_tokens"`
	PostResetCostUSD            float64        `json:"post_reset_cost_usd"`
	PostResetReviewFindings     int            `json:"post_reset_review_findings"`
	PostResetReviewFixed        int            `json:"post_reset_review_fixed"`
	PostResetReviewRejected     int            `json:"post_reset_review_rejected"`
	PostResetPRComments         int            `json:"post_reset_pr_comments"`
	PostResetPRCommentsFixed    int            `json:"post_reset_pr_comments_fixed"`
	PostResetPRCommentsRejected int            `json:"post_reset_pr_comments_rejected"`
	PostResetEfficacyPct        *float64       `json:"post_reset_efficacy_pct,omitempty"`
}

// ReviewQuotaEventRow is one recorded low-quota decision or mid-turn exhaustion
// episode with its quota snapshot and measured downstream impact.
type ReviewQuotaEventRow struct {
	ID               int64    `json:"id"`
	At               int64    `json:"at"`
	ProjectKey       string   `json:"project_key,omitempty"`
	Task             string   `json:"task,omitempty"`
	RoundID          int64    `json:"round_id,omitempty"`
	PRID             int64    `json:"pr_id,omitempty"`
	PRNumber         int      `json:"pr_number,omitempty"`
	RetroTask        string   `json:"retro_task,omitempty"`
	RetroStatus      string   `json:"retro_status,omitempty"`
	Repo             string   `json:"repo,omitempty"`
	Branch           string   `json:"branch,omitempty"`
	HeadSHA          string   `json:"head_sha,omitempty"`
	StakesTier       string   `json:"stakes_tier,omitempty"`
	Strategy         string   `json:"strategy"`
	TriggerSource    string   `json:"trigger_source,omitempty"`
	Reason           string   `json:"reason,omitempty"`
	OpenLLMsError    string   `json:"openllms_error,omitempty"`
	QuotaWindow      string   `json:"quota_window,omitempty"`
	FiveHourPct      *float64 `json:"five_hour_pct,omitempty"`
	WeekPct          *float64 `json:"week_pct,omitempty"`
	WeekEvenPct      *float64 `json:"week_even_pct,omitempty"`
	ResetAt          *int64   `json:"reset_at,omitempty"`
	ExhaustedMidTurn bool     `json:"exhausted_mid_turn"`
	ExhaustedAt      *int64   `json:"exhausted_at,omitempty"`
	ExhaustedDetail  string   `json:"exhausted_detail,omitempty"`

	// Downstream impact metrics.
	PRBotComments               int     `json:"pr_bot_comments"`
	PRBotCommentsFixed          int     `json:"pr_bot_comments_fixed"`
	PRBotCommentsRejected       int     `json:"pr_bot_comments_rejected"`
	PRFixRounds                 int     `json:"pr_fix_rounds"`
	PRFixTokens                 int64   `json:"pr_fix_tokens"`
	PRFixCostUSD                float64 `json:"pr_fix_cost_usd"`
	PRFixQuotaPoints            float64 `json:"pr_fix_quota_points"`
	RetroFindings               int     `json:"retro_findings"`
	RetroFindingsFixed          int     `json:"retro_findings_fixed"`
	RetroFixTokens              int64   `json:"retro_fix_tokens"`
	RetroFixCostUSD             float64 `json:"retro_fix_cost_usd"`
	PreExhaustionTokens         int64   `json:"pre_exhaustion_tokens,omitempty"`
	PreExhaustionCostUSD        float64 `json:"pre_exhaustion_cost_usd,omitempty"`
	PostResetTokens             int64   `json:"post_reset_tokens,omitempty"`
	PostResetCostUSD            float64 `json:"post_reset_cost_usd,omitempty"`
	PostResetReviewFindings     int     `json:"post_reset_review_findings,omitempty"`
	PostResetReviewFixed        int     `json:"post_reset_review_fixed,omitempty"`
	PostResetReviewRejected     int     `json:"post_reset_review_rejected,omitempty"`
	PostResetPRComments         int     `json:"post_reset_pr_comments,omitempty"`
	PostResetPRCommentsFixed    int     `json:"post_reset_pr_comments_fixed,omitempty"`
	PostResetPRCommentsRejected int     `json:"post_reset_pr_comments_rejected,omitempty"`
}

// canSeeUserUsage mirrors usageWho's privacy boundary (WP-ADR73): reading
// usage or personal quota data requires PermUsageRead, a non-scoped token
// (not a runner job token), and either ownership or a human admin.
func canSeeUserUsage(actor *Actor, targetUID int64) bool {
	if actor == nil || actor.User == nil || targetUID <= 0 {
		return false
	}
	if !actor.Allows(PermUsageRead) || actor.Scope != nil {
		return false
	}
	if targetUID == actor.ID() {
		return true
	}
	return actor.IsAdmin() && actor.RequireHuman("reading another person's usage") == nil
}

// GetReviewQuotaStats reports low-quota adversarial review skips, disabled-repo
// fallbacks, and mid-turn exhaustion episodes over the last days (default 30,
// max 365) with downstream PR comment, Claude quota/cost, retrospective review,
// and post-reset efficacy metrics (WP-1081).
func (s *Service) GetReviewQuotaStats(ctx context.Context, actor *Actor, projectRef string, days int, withRows bool) (*ReviewQuotaStats, error) {
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		return nil, invalid("days must be 1-365")
	}
	var projects []*Project
	if projectRef != "" {
		p, err := s.GetProject(ctx, actor, projectRef)
		if err != nil {
			return nil, err
		}
		projects = []*Project{p}
	} else {
		all, err := s.ListProjects(ctx, actor, false)
		if err != nil {
			return nil, err
		}
		projects = all
	}
	allowed := map[int64]string{}
	var pids []any
	for _, p := range projects {
		if p.Role == "guest" {
			continue
		}
		allowed[p.ID] = p.Key
		pids = append(pids, p.ID)
	}
	out := &ReviewQuotaStats{
		Days: days,
		MidTurnExhausted: QuotaExhaustionSummary{
			ByTrigger: map[string]int{},
		},
	}
	if len(pids) == 0 && projectRef != "" {
		return out, nil
	}
	since := s.nowMS() - int64(days)*24*3600*1000
	book, _, err := s.loadPrices(ctx)
	if err != nil {
		return nil, err
	}

	var where string
	var args []any
	if projectRef != "" {
		where = `e.project_id = ? AND e.created_at >= ?`
		args = []any{pids[0], since}
	} else if len(pids) > 0 {
		inClause := strings.TrimSuffix(strings.Repeat("?,", len(pids)), ",")
		where = `(e.project_id IN (` + inClause + `) OR (e.project_id IS NULL AND e.user_id = ?)) AND e.created_at >= ?`
		args = append(args, pids...)
		args = append(args, actor.ID(), since)
	} else {
		where = `e.project_id IS NULL AND e.user_id = ? AND e.created_at >= ?`
		args = []any{actor.ID(), since}
	}

	// #nosec G202 -- only placeholders and constant fragments are joined
	rows, err := s.db.R.QueryContext(ctx, `SELECT
			e.id, e.created_at, coalesce(e.project_id, 0), coalesce(p.key, ''),
			coalesce(e.issue_id, 0), coalesce(i.number, 0),
			coalesce(e.round_id, 0), coalesce(e.pr_id, 0), coalesce(pr.number, 0),
			coalesce(e.retro_issue_id, 0), coalesce(ri.number, 0), coalesce(rs.category, ''),
			coalesce(e.session_id, 0), e.user_id,
			e.repo, e.branch, e.head_sha, e.stakes_tier,
			e.strategy, e.trigger_source, e.reason, e.openllms_error,
			e.quota_window, e.five_hour_pct, e.week_pct, e.week_even_pct,
			e.reset_at, e.exhausted_mid_turn, e.exhausted_at, e.exhausted_detail
		FROM review_quota_events e
		LEFT JOIN projects p ON p.id = e.project_id
		LEFT JOIN issues i ON i.id = e.issue_id
		LEFT JOIN pull_requests pr ON pr.id = e.pr_id
		LEFT JOIN issues ri ON ri.id = e.retro_issue_id
		LEFT JOIN statuses rs ON rs.id = ri.status_id
		WHERE `+where+`
		ORDER BY e.created_at DESC, e.id DESC`, args...)
	if err != nil {
		return nil, err
	}

	type rawEvent struct {
		row          ReviewQuotaEventRow
		projectID    int64
		issueID      int64
		retroIssueID int64
		sessionID    int64
		userID       int64
		retroDone    bool
	}
	var events []*rawEvent
	for rows.Next() {
		var ev rawEvent
		var issueNum, retroNum int64
		var retroCat string
		var fivePct, weekPct, weekEven sql.NullFloat64
		var resetAt, exhaustedAt sql.NullInt64
		var exhausted int
		if err := rows.Scan(
			&ev.row.ID, &ev.row.At, &ev.projectID, &ev.row.ProjectKey,
			&ev.issueID, &issueNum,
			&ev.row.RoundID, &ev.row.PRID, &ev.row.PRNumber,
			&ev.retroIssueID, &retroNum, &retroCat,
			&ev.sessionID, &ev.userID,
			&ev.row.Repo, &ev.row.Branch, &ev.row.HeadSHA, &ev.row.StakesTier,
			&ev.row.Strategy, &ev.row.TriggerSource, &ev.row.Reason, &ev.row.OpenLLMsError,
			&ev.row.QuotaWindow, &fivePct, &weekPct, &weekEven,
			&resetAt, &exhausted, &exhaustedAt, &ev.row.ExhaustedDetail,
		); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if ev.row.ProjectKey == "" && ev.projectID != 0 {
			ev.row.ProjectKey = allowed[ev.projectID]
		}
		if ev.issueID != 0 && issueNum != 0 && ev.row.ProjectKey != "" {
			ev.row.Task = ev.row.ProjectKey + "-" + itoa64(issueNum)
		}
		if ev.retroIssueID != 0 && retroNum != 0 && ev.row.ProjectKey != "" {
			ev.row.RetroTask = ev.row.ProjectKey + "-" + itoa64(retroNum)
			ev.row.RetroStatus = retroCat
			ev.retroDone = retroCat == CatDone
		}
		if fivePct.Valid {
			v := fivePct.Float64
			ev.row.FiveHourPct = &v
		}
		if weekPct.Valid {
			v := weekPct.Float64
			ev.row.WeekPct = &v
		}
		if weekEven.Valid {
			v := weekEven.Float64
			ev.row.WeekEvenPct = &v
		}
		if resetAt.Valid && resetAt.Int64 > 0 {
			v := resetAt.Int64
			ev.row.ResetAt = &v
		}
		ev.row.ExhaustedMidTurn = exhausted != 0
		if exhaustedAt.Valid && exhaustedAt.Int64 > 0 {
			v := exhaustedAt.Int64
			ev.row.ExhaustedAt = &v
		}
		events = append(events, &ev)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	type stratSeen struct {
		prs    map[int64]bool
		retros map[int64]bool
	}
	skippedSeen := stratSeen{prs: map[int64]bool{}, retros: map[int64]bool{}}
	notEmployedSeen := stratSeen{prs: map[int64]bool{}, retros: map[int64]bool{}}

	type usageWinKey struct {
		uid         int64
		resetBucket int64
	}
	type revWinKey struct {
		projectID   int64
		resetBucket int64
	}
	type prWinKey struct {
		prID        int64
		repo        string
		resetBucket int64
	}
	seenUsageWin := map[usageWinKey]bool{}
	seenRevWin := map[revWinKey]bool{}
	seenPRWin := map[prWinKey]bool{}

	now := s.nowMS()
	privateSkipped := false
	for _, ev := range events {
		canSeeEvUsage := canSeeUserUsage(actor, ev.userID)
		if !canSeeEvUsage {
			privateSkipped = true
		}

		// 1. Automatic PR review comments & babysit Claude cost/quota.
		if ev.row.PRID != 0 {
			skippedPriv, err := s.quotaEventPRMetrics(ctx, actor, ev.row.PRID, ev.userID, book, &ev.row)
			if err != nil {
				return nil, err
			}
			if skippedPriv {
				privateSkipped = true
			}
		}

		// 2. Retrospective review findings & fix cost.
		if ev.retroIssueID != 0 {
			skippedPriv, err := s.quotaEventRetroMetrics(ctx, actor, ev.retroIssueID, ev.userID, book, &ev.row)
			if err != nil {
				return nil, err
			}
			if skippedPriv {
				privateSkipped = true
			}
		}

		// 3. Mid-turn exhaustion post-reset token usage & review/comment efficacy.
		var exResetAt int64
		if ev.row.ExhaustedMidTurn {
			var err error
			exResetAt, err = s.quotaEventExhaustionMetrics(ctx, ev.userID, ev.projectID, ev.row.PRID, ev.row.Repo, ev.row.At, ev.row.ExhaustedAt, ev.row.ResetAt, now, canSeeEvUsage, book, &ev.row)
			if err != nil {
				return nil, err
			}
		}

		// Accumulate into summaries, deduping PR-level and retro-level metrics
		// across multiple events referencing the same PR or retro task.
		switch ev.row.Strategy {
		case QuotaStrategySkipped:
			addPR := ev.row.PRID != 0 && !skippedSeen.prs[ev.row.PRID]
			if addPR {
				skippedSeen.prs[ev.row.PRID] = true
			}
			addRetro := ev.retroIssueID != 0 && !skippedSeen.retros[ev.retroIssueID]
			if addRetro {
				skippedSeen.retros[ev.retroIssueID] = true
			}
			accumulateQuotaStrategy(&out.Skipped, &ev.row, addPR, addRetro, ev.retroDone)
		case QuotaStrategyNotEmployed:
			addPR := ev.row.PRID != 0 && !notEmployedSeen.prs[ev.row.PRID]
			if addPR {
				notEmployedSeen.prs[ev.row.PRID] = true
			}
			addRetro := ev.retroIssueID != 0 && !notEmployedSeen.retros[ev.retroIssueID]
			if addRetro {
				notEmployedSeen.retros[ev.retroIssueID] = true
			}
			accumulateQuotaStrategy(&out.NotEmployed, &ev.row, addPR, addRetro, ev.retroDone)
		}
		if ev.row.ExhaustedMidTurn || ev.row.Strategy == QuotaStrategyMidTurnExhausted {
			resetBucket := exResetAt / 3_600_000
			uk := usageWinKey{uid: ev.userID, resetBucket: resetBucket}
			addUsage := !seenUsageWin[uk]
			seenUsageWin[uk] = true

			rk := revWinKey{projectID: ev.projectID, resetBucket: resetBucket}
			addRev := ev.projectID != 0 && !seenRevWin[rk]
			if addRev {
				seenRevWin[rk] = true
			}

			pk := prWinKey{prID: ev.row.PRID, resetBucket: resetBucket}
			if ev.row.PRID == 0 {
				pk.repo = strings.ToLower(ev.row.Repo)
			}
			addPRComments := (ev.row.PRID != 0 || ev.row.Repo != "") && !seenPRWin[pk]
			if addPRComments {
				seenPRWin[pk] = true
			}

			accumulateQuotaExhaustion(&out.MidTurnExhausted, &ev.row, addUsage, addRev, addPRComments)
		}

		if withRows {
			if len(out.Rows) >= triageRowLimit {
				out.Truncated = true
			} else {
				r := ev.row
				if !canSeeEvUsage {
					// Redact personal quota percentages, reset timestamps, and
					// error/exhaustion details belonging to another person.
					r.FiveHourPct = nil
					r.WeekPct = nil
					r.WeekEvenPct = nil
					r.ResetAt = nil
					r.Reason = ""
					r.OpenLLMsError = ""
					r.ExhaustedDetail = ""
				}
				out.Rows = append(out.Rows, &r)
			}
		}
	}

	if judged := out.MidTurnExhausted.PostResetReviewFixed + out.MidTurnExhausted.PostResetReviewRejected +
		out.MidTurnExhausted.PostResetPRCommentsFixed + out.MidTurnExhausted.PostResetPRCommentsRejected; judged > 0 {
		fixed := out.MidTurnExhausted.PostResetReviewFixed + out.MidTurnExhausted.PostResetPRCommentsFixed
		pct := math.Round(float64(fixed)*1000/float64(judged)) / 10
		out.MidTurnExhausted.PostResetEfficacyPct = &pct
	}
	roundQuotaStrategyCosts(&out.Skipped)
	roundQuotaStrategyCosts(&out.NotEmployed)
	out.MidTurnExhausted.PreExhaustionCostUSD = math.Round(out.MidTurnExhausted.PreExhaustionCostUSD*10000) / 10000
	out.MidTurnExhausted.PostResetCostUSD = math.Round(out.MidTurnExhausted.PostResetCostUSD*10000) / 10000
	if privateSkipped {
		out.CostNote = "some events belong to other users or lack usage.read permission; human admin access with usage.read is needed to include another person's quota and token usage"
	}
	return out, nil
}

func accumulateQuotaStrategy(dst *QuotaStrategySummary, r *ReviewQuotaEventRow, addPR, addRetro, retroDone bool) {
	dst.Events++
	if r.ExhaustedMidTurn {
		dst.ExhaustedMidTurn++
	}
	if addPR {
		dst.WithPR++
		dst.PRBotComments += r.PRBotComments
		dst.PRBotCommentsFixed += r.PRBotCommentsFixed
		dst.PRBotCommentsRejected += r.PRBotCommentsRejected
		dst.PRFixRounds += r.PRFixRounds
		dst.PRFixTokens += r.PRFixTokens
		dst.PRFixCostUSD += r.PRFixCostUSD
		dst.PRFixQuotaPoints += r.PRFixQuotaPoints
	}
	if addRetro {
		dst.RetroTasksQueued++
		if retroDone {
			dst.RetroTasksDone++
		}
		dst.RetroFindings += r.RetroFindings
		dst.RetroFindingsFixed += r.RetroFindingsFixed
		dst.RetroFixTokens += r.RetroFixTokens
		dst.RetroFixCostUSD += r.RetroFixCostUSD
	}
}

func roundQuotaStrategyCosts(dst *QuotaStrategySummary) {
	dst.PRFixCostUSD = math.Round(dst.PRFixCostUSD*10000) / 10000
	dst.PRFixQuotaPoints = math.Round(dst.PRFixQuotaPoints*100) / 100
	dst.RetroFixCostUSD = math.Round(dst.RetroFixCostUSD*10000) / 10000
}

func accumulateQuotaExhaustion(dst *QuotaExhaustionSummary, r *ReviewQuotaEventRow, addUsage, addRev, addPRComments bool) {
	dst.Events++
	if r.TriggerSource != "" {
		dst.ByTrigger[r.TriggerSource]++
	}
	if addUsage {
		dst.PreExhaustionTokens += r.PreExhaustionTokens
		dst.PreExhaustionCostUSD += r.PreExhaustionCostUSD
		dst.PostResetTokens += r.PostResetTokens
		dst.PostResetCostUSD += r.PostResetCostUSD
	}
	if addRev {
		dst.PostResetReviewFindings += r.PostResetReviewFindings
		dst.PostResetReviewFixed += r.PostResetReviewFixed
		dst.PostResetReviewRejected += r.PostResetReviewRejected
	}
	if addPRComments {
		dst.PostResetPRComments += r.PostResetPRComments
		dst.PostResetPRCommentsFixed += r.PostResetPRCommentsFixed
		dst.PostResetPRCommentsRejected += r.PostResetPRCommentsRejected
	}
}

// quotaEventPRMetrics computes automatic PR review comment counts and Claude
// Code tokens/cost/quota points spent in babysit rounds fixing them.
func (s *Service) quotaEventPRMetrics(ctx context.Context, actor *Actor, prID, fallbackUserID int64, book *priceBook, out *ReviewQuotaEventRow) (privateSkipped bool, err error) {
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*),
			coalesce(sum(CASE WHEN verdict IN ('fixed', 'verified', 'accepted') THEN 1 ELSE 0 END), 0),
			coalesce(sum(CASE WHEN verdict IN ('rejected', 'dismissed') THEN 1 ELSE 0 END), 0)
		FROM review_comments
		WHERE pr_id = ? AND bot = 1 AND gone_at IS NULL`, prID).
		Scan(&out.PRBotComments, &out.PRBotCommentsFixed, &out.PRBotCommentsRejected); err != nil {
		return false, err
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT round, rounds, owner_id FROM babysits WHERE pr_id = ?`, prID)
	if err != nil {
		return false, err
	}
	jobOwner := map[int64]int64{}
	var jobIDs []int64
	for rows.Next() {
		var rnd int
		var raw string
		var oid int64
		if err := rows.Scan(&rnd, &raw, &oid); err != nil {
			_ = rows.Close()
			return false, err
		}
		out.PRFixRounds += rnd
		if oid == 0 {
			oid = fallbackUserID
		}
		var list []BabysitRound
		if json.Unmarshal([]byte(raw), &list) == nil {
			for _, br := range list {
				if br.Job != 0 {
					if _, seen := jobOwner[br.Job]; !seen {
						jobOwner[br.Job] = oid
						jobIDs = append(jobIDs, br.Job)
					}
				}
			}
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	if len(jobIDs) == 0 {
		return false, nil
	}
	var allowedJobIDs []int64
	for _, jid := range jobIDs {
		oid := jobOwner[jid]
		if canSeeUserUsage(actor, oid) {
			allowedJobIDs = append(allowedJobIDs, jid)
		} else {
			privateSkipped = true
		}
	}
	if len(allowedJobIDs) == 0 {
		return privateSkipped, nil
	}
	args := make([]any, len(allowedJobIDs))
	for i, id := range allowedJobIDs {
		args[i] = id
	}
	// #nosec G202 -- only placeholders are joined
	jrows, err := s.db.R.QueryContext(ctx, `SELECT id, coalesce(started_at, 0), coalesce(finished_at, 0),
			coalesce(json_extract(result, '$.tokens.input'), 0),
			coalesce(json_extract(result, '$.tokens.output'), 0),
			coalesce(json_extract(result, '$.tokens.cache_write_5m'), 0),
			coalesce(json_extract(result, '$.tokens.cache_write_1h'), 0),
			coalesce(json_extract(result, '$.tokens.cache_read'), 0),
			coalesce(json_extract(result, '$.tokens.cost_usd'), 0),
			coalesce(json_extract(result, '$.session_id'), '')
		FROM runner_jobs WHERE cli = 'claude' AND id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(allowedJobIDs)), ",")+`)`, args...)
	if err != nil {
		return privateSkipped, err
	}
	type jobSpan struct {
		ownerID    int64
		start, end int64
		sess       string
		tokens     int64
		cost       float64
	}
	var spans []jobSpan
	for jrows.Next() {
		var id, start, end, inTok, outTok, cw5, cw1, cr int64
		var cost float64
		var sess string
		if err := jrows.Scan(&id, &start, &end, &inTok, &outTok, &cw5, &cw1, &cr, &cost, &sess); err != nil {
			_ = jrows.Close()
			return privateSkipped, err
		}
		spans = append(spans, jobSpan{
			ownerID: jobOwner[id],
			start:   start,
			end:     end,
			sess:    sess,
			tokens:  inTok + outTok + cw5 + cw1 + cr,
			cost:    cost,
		})
	}
	if err := errors.Join(jrows.Err(), jrows.Close()); err != nil {
		return privateSkipped, err
	}

	// Group spans sharing a Claude CLI session before taking max(jobSum,
	// claudeSessionUsage) so multi-round babysits on one session aren't
	// double-counted.
	type sessKey struct {
		ownerID int64
		sess    string
	}
	type sessTotals struct {
		tokens int64
		cost   float64
	}
	bySess := map[sessKey]*sessTotals{}
	var sessOrder []sessKey
	for _, sp := range spans {
		if sp.start > 0 && sp.end > sp.start {
			out.PRFixQuotaPoints += s.quotaDeltaInInterval(ctx, sp.ownerID, sp.start, sp.end)
		}
		if sp.sess == "" {
			out.PRFixTokens += sp.tokens
			out.PRFixCostUSD += sp.cost
			continue
		}
		k := sessKey{ownerID: sp.ownerID, sess: sp.sess}
		tot := bySess[k]
		if tot == nil {
			tot = &sessTotals{}
			bySess[k] = tot
			sessOrder = append(sessOrder, k)
		}
		tot.tokens += sp.tokens
		tot.cost += sp.cost
	}
	for _, k := range sessOrder {
		tot := bySess[k]
		toks, cost := tot.tokens, tot.cost
		stoks, scost, err := s.claudeSessionUsage(ctx, k.ownerID, k.sess, book)
		if err != nil {
			return privateSkipped, err
		}
		if stoks > toks {
			toks = stoks
		}
		if scost > cost {
			cost = scost
		}
		out.PRFixTokens += toks
		out.PRFixCostUSD += cost
	}
	out.PRFixCostUSD = math.Round(out.PRFixCostUSD*10000) / 10000
	out.PRFixQuotaPoints = math.Round(out.PRFixQuotaPoints*100) / 100
	return privateSkipped, nil
}

// quotaEventRetroMetrics measures issues identified in the retrospective review
// task (work_log findings and filed follow-up tasks) and Claude token/USD cost
// spent on the retro task and its follow-up fixes.
func (s *Service) quotaEventRetroMetrics(ctx context.Context, actor *Actor, retroIssueID, fallbackUserID int64, book *priceBook, out *ReviewQuotaEventRow) (privateSkipped bool, err error) {
	// Findings from work_log review rounds on the retro issue.
	var wlFound, wlFixed int
	if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(sum(found), 0), coalesce(sum(fixed), 0)
		FROM work_log WHERE issue_id = ? AND kind = 'review'`, retroIssueID).Scan(&wlFound, &wlFixed); err != nil {
		return false, err
	}
	// Follow-up issues filed from the retro task.
	var followups, followupsDone int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*),
			coalesce(sum(CASE WHEN st.category = ? THEN 1 ELSE 0 END), 0)
		FROM issue_relations r
		JOIN issues i ON i.id = r.source_id
		JOIN statuses st ON st.id = i.status_id
		WHERE r.target_id = ? AND r.kind = 'follows'`, CatDone, retroIssueID).Scan(&followups, &followupsDone); err != nil {
		return false, err
	}
	out.RetroFindings = wlFound + followups
	out.RetroFindingsFixed = wlFixed + followupsDone

	// Collect Claude CLI sessions that ran on the retro task or its filed follow-ups.
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT x.user_id, x.cli_id
		FROM agent_sessions x
		WHERE x.cli_id != '' AND (
			x.issue_id = ?
			OR x.id IN (SELECT session_id FROM agent_runs WHERE issue_id = ? AND session_id IS NOT NULL)
			OR x.issue_id IN (SELECT source_id FROM issue_relations WHERE target_id = ? AND kind = 'follows')
			OR x.id IN (SELECT session_id FROM agent_runs WHERE issue_id IN (SELECT source_id FROM issue_relations WHERE target_id = ? AND kind = 'follows') AND session_id IS NOT NULL)
		)`, retroIssueID, retroIssueID, retroIssueID, retroIssueID)
	if err != nil {
		return false, err
	}
	type sessRef struct {
		uid   int64
		cliID string
	}
	var sessions []sessRef
	for rows.Next() {
		var r sessRef
		if err := rows.Scan(&r.uid, &r.cliID); err != nil {
			_ = rows.Close()
			return false, err
		}
		sessions = append(sessions, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	for _, sr := range sessions {
		if sr.uid == 0 {
			sr.uid = fallbackUserID
		}
		if !canSeeUserUsage(actor, sr.uid) {
			privateSkipped = true
			continue
		}
		toks, cost, err := s.claudeSessionUsage(ctx, sr.uid, sr.cliID, book)
		if err != nil {
			return privateSkipped, err
		}
		out.RetroFixTokens += toks
		out.RetroFixCostUSD += cost
	}
	out.RetroFixCostUSD = math.Round(out.RetroFixCostUSD*10000) / 10000
	return privateSkipped, nil
}

// quotaEventExhaustionMetrics measures pre-exhaustion vs post-reset Claude
// token usage and post-reset review/comment efficacy after a mid-turn quota
// exhaustion event. Returns the effective reset timestamp used for windowing.
func (s *Service) quotaEventExhaustionMetrics(ctx context.Context, userID, projectID, prID int64, repo string, createdAt int64, exhaustedAt, resetAt *int64, now int64, canSeeUsage bool, book *priceBook, out *ReviewQuotaEventRow) (int64, error) {
	exAt := createdAt
	if exhaustedAt != nil && *exhaustedAt > 0 {
		exAt = *exhaustedAt
	}
	resAt := exAt + int64(5*time.Hour/time.Millisecond)
	if resetAt != nil && *resetAt > 0 {
		resAt = *resetAt
	}
	win5h := int64(5 * time.Hour / time.Millisecond)
	win24h := int64(24 * time.Hour / time.Millisecond)

	if canSeeUsage {
		// Prevent double-counting a shared UTC hour bucket when exAt and resAt
		// fall in the same hour: pre stops strictly before postStartHour.
		postStartHour := hourStart(resAt)
		preEnd := exAt
		if hourStart(exAt) >= postStartHour {
			preEnd = postStartHour
		}
		if preEnd > exAt-win5h {
			preTok, preCost, err := s.claudeWindowUsage(ctx, userID, repo, exAt-win5h, preEnd, book)
			if err != nil {
				return resAt, err
			}
			out.PreExhaustionTokens = preTok
			out.PreExhaustionCostUSD = math.Round(preCost*10000) / 10000
		}

		if now >= resAt {
			postTok, postCost, err := s.claudeWindowUsage(ctx, userID, repo, postStartHour, resAt+win5h, book)
			if err != nil {
				return resAt, err
			}
			out.PostResetTokens = postTok
			out.PostResetCostUSD = math.Round(postCost*10000) / 10000
		}
	}
	if now < resAt {
		return resAt, nil
	}

	// Post-reset review efficacy within 24h after quota reset.
	if projectID != 0 {
		if err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(sum(w.found), 0), coalesce(sum(w.fixed), 0), coalesce(sum(w.rejected), 0)
			FROM work_log w LEFT JOIN issues i ON i.id = w.issue_id
			WHERE w.kind = 'review' AND coalesce(w.project_id, i.project_id) = ?
				AND w.ended_at IS NOT NULL AND w.ended_at >= ? AND w.ended_at < ?`,
			projectID, resAt, resAt+win24h).
			Scan(&out.PostResetReviewFindings, &out.PostResetReviewFixed, &out.PostResetReviewRejected); err != nil {
			return resAt, err
		}
	}

	// Post-reset PR comment efficacy within 24h after quota reset.
	if prID != 0 {
		if err := s.db.R.QueryRowContext(ctx, `SELECT count(*),
				coalesce(sum(CASE WHEN e.verdict IN ('fixed', 'verified', 'accepted') THEN 1 ELSE 0 END), 0),
				coalesce(sum(CASE WHEN e.verdict IN ('rejected', 'dismissed') THEN 1 ELSE 0 END), 0)
			FROM review_comment_events e
			WHERE e.pr_id = ? AND e.created_at >= ? AND e.created_at < ?`,
			prID, resAt, resAt+win24h).
			Scan(&out.PostResetPRComments, &out.PostResetPRCommentsFixed, &out.PostResetPRCommentsRejected); err != nil {
			return resAt, err
		}
	} else if repo != "" {
		if err := s.db.R.QueryRowContext(ctx, `SELECT count(*),
				coalesce(sum(CASE WHEN e.verdict IN ('fixed', 'verified', 'accepted') THEN 1 ELSE 0 END), 0),
				coalesce(sum(CASE WHEN e.verdict IN ('rejected', 'dismissed') THEN 1 ELSE 0 END), 0)
			FROM review_comment_events e
			JOIN pull_requests pr ON pr.id = e.pr_id
			WHERE pr.repo = ? COLLATE NOCASE AND e.created_at >= ? AND e.created_at < ?`,
			repo, resAt, resAt+win24h).
			Scan(&out.PostResetPRComments, &out.PostResetPRCommentsFixed, &out.PostResetPRCommentsRejected); err != nil {
			return resAt, err
		}
	}
	return resAt, nil
}

func (s *Service) claudeSessionUsage(ctx context.Context, uid int64, cliSession string, book *priceBook) (tokens int64, costUSD float64, err error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT model, sum(input), sum(output), sum(cache_write_5m), sum(cache_write_1h), sum(cache_read)
		FROM usage_hours WHERE user_id = ? AND session = ? GROUP BY model`, uid, cliSession)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var model string
		var in, out, cw5, cw1, cr int64
		if err := rows.Scan(&model, &in, &out, &cw5, &cw1, &cr); err != nil {
			return 0, 0, err
		}
		if !isClaudeModel(model) {
			continue
		}
		tokens += in + out + cw5 + cw1 + cr
		if p, ok := book.find(model); ok {
			costUSD += p.Cost(in, out, cw5, cw1, cr)
		}
	}
	return tokens, costUSD, rows.Err()
}

func (s *Service) claudeWindowUsage(ctx context.Context, uid int64, repo string, fromMS, toMS int64, book *priceBook) (tokens int64, costUSD float64, err error) {
	fromHour := hourStart(fromMS)
	if fromHour >= toMS {
		return 0, 0, nil
	}
	var rows *sql.Rows
	if repo != "" {
		rows, err = s.db.R.QueryContext(ctx, `SELECT model, sum(input), sum(output), sum(cache_write_5m), sum(cache_write_1h), sum(cache_read)
			FROM usage_hours WHERE user_id = ? AND (repo = '' OR repo = ? COLLATE NOCASE) AND hour >= ? AND hour < ? GROUP BY model`,
			uid, repo, fromHour, toMS)
	} else {
		rows, err = s.db.R.QueryContext(ctx, `SELECT model, sum(input), sum(output), sum(cache_write_5m), sum(cache_write_1h), sum(cache_read)
			FROM usage_hours WHERE user_id = ? AND hour >= ? AND hour < ? GROUP BY model`,
			uid, fromHour, toMS)
	}
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var model string
		var in, out, cw5, cw1, cr int64
		if err := rows.Scan(&model, &in, &out, &cw5, &cw1, &cr); err != nil {
			return 0, 0, err
		}
		if !isClaudeModel(model) {
			continue
		}
		tokens += in + out + cw5 + cw1 + cr
		if p, ok := book.find(model); ok {
			costUSD += p.Cost(in, out, cw5, cw1, cr)
		}
	}
	return tokens, costUSD, rows.Err()
}

// quotaDeltaInInterval estimates five-hour Claude quota percentage points
// consumed between startMS and endMS for uid, clamped at >= 0 (returns 0 if no
// samples in the same reset window cover it).
func (s *Service) quotaDeltaInInterval(ctx context.Context, uid, startMS, endMS int64) float64 {
	var firstPct, lastPct float64
	var firstReset int64
	err1 := s.db.R.QueryRowContext(ctx, `SELECT percent, resets_at FROM quota_samples
		WHERE user_id = ? AND span = 'five_hour' AND at <= ? AND at >= ? ORDER BY at DESC, id DESC LIMIT 1`,
		uid, startMS+5*60_000, startMS-30*60_000).Scan(&firstPct, &firstReset)
	if err1 != nil {
		return 0
	}
	err2 := s.db.R.QueryRowContext(ctx, `SELECT percent FROM quota_samples
		WHERE user_id = ? AND span = 'five_hour' AND resets_at = ? AND at >= ? AND at <= ?
		ORDER BY abs(at - ?) ASC, id DESC LIMIT 1`,
		uid, firstReset, startMS, endMS+15*60_000, endMS).Scan(&lastPct)
	if err2 != nil || lastPct <= firstPct {
		return 0
	}
	return lastPct - firstPct
}

func isClaudeModel(model string) bool {
	m := strings.ToLower(model)
	return strings.Contains(m, "claude") || strings.Contains(m, "sonnet") || strings.Contains(m, "opus") || strings.Contains(m, "haiku") || strings.Contains(m, "fable")
}
