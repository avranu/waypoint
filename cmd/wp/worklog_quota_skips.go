package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// cmdWorklogQuotaSkips is wp report quality quota-skips (WP-1081): low-quota
// adversarial review skips, disabled-repo fallbacks, and mid-turn Claude quota
// exhaustion impact.
func cmdWorklogQuotaSkips(c *cli, args []string) error {
	fs := c.flags()
	project := fs.String("project", "", "only `PROJECT`")
	short(fs, "p", "project")
	days := fs.Int("days", 30, "over the last `N` days (up to 365)")
	rows := fs.Bool("rows", false, "with --json, every recorded event")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	if *days < 1 || *days > 365 {
		return c.usage("--days must be 1 to 365")
	}
	q := url.Values{"days": {strconv.Itoa(*days)}}
	if *project != "" {
		q.Set("project", *project)
	}
	if *rows {
		q.Set("rows", "1")
	}
	raw, err := c.call("GET", "/api/v1/worklog/quota-skips?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	return c.emit(raw, func() string {
		type strategySummary struct {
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
			PRFixQuotaUnmeasured  int     `json:"pr_fix_quota_unmeasured"`
			RetroTasksQueued      int     `json:"retro_tasks_queued"`
			RetroTasksDone        int     `json:"retro_tasks_done"`
			RetroFindings         int     `json:"retro_findings"`
			RetroFindingsFixed    int     `json:"retro_findings_fixed"`
			RetroFixTokens        int64   `json:"retro_fix_tokens"`
			RetroFixCostUSD       float64 `json:"retro_fix_cost_usd"`
		}
		var st struct {
			Days             int             `json:"days"`
			Skipped          strategySummary `json:"skipped"`
			NotEmployed      strategySummary `json:"not_employed"`
			MidTurnExhausted struct {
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
				PostResetEfficacyPct        *float64       `json:"post_reset_efficacy_pct"`
			} `json:"mid_turn_exhausted"`
			CostNote string `json:"cost_note"`
		}
		if json.Unmarshal(raw, &st) != nil {
			return string(raw)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Low-quota review skip & exhaustion impact (last %d days)\n", st.Days)
		fmt.Fprintf(&b, "  Skipped (low quota):     %d events, %d PRs, %d bot comments (%d fixed, %d rejected), %d fix rounds ($%.2f, %.1f quota pts), %d/%d retro tasks done (%d findings, %d fixed, $%.2f)\n",
			st.Skipped.Events, st.Skipped.WithPR, st.Skipped.PRBotComments, st.Skipped.PRBotCommentsFixed, st.Skipped.PRBotCommentsRejected,
			st.Skipped.PRFixRounds, st.Skipped.PRFixCostUSD, st.Skipped.PRFixQuotaPoints,
			st.Skipped.RetroTasksDone, st.Skipped.RetroTasksQueued, st.Skipped.RetroFindings, st.Skipped.RetroFindingsFixed, st.Skipped.RetroFixCostUSD)
		if st.Skipped.PRFixQuotaUnmeasured > 0 {
			fmt.Fprintf(&b, "    (quota pts leave out %d fix jobs no quota samples covered)\n", st.Skipped.PRFixQuotaUnmeasured)
		}
		fmt.Fprintf(&b, "  Not employed (repo off): %d events (%d exhausted mid-turn), %d PRs, %d bot comments (%d fixed), $%.2f fix cost\n",
			st.NotEmployed.Events, st.NotEmployed.ExhaustedMidTurn, st.NotEmployed.WithPR, st.NotEmployed.PRBotComments, st.NotEmployed.PRBotCommentsFixed, st.NotEmployed.PRFixCostUSD)
		eff := "n/a"
		if st.MidTurnExhausted.PostResetEfficacyPct != nil {
			eff = fmt.Sprintf("%.1f%%", *st.MidTurnExhausted.PostResetEfficacyPct)
		}
		fmt.Fprintf(&b, "  Mid-turn exhaustion:     %d events, pre-exhaustion %d tok ($%.2f) -> post-reset %d tok ($%.2f), post-reset efficacy %s (reviews %d/%d fixed/rej, comments %d/%d fixed/rej)\n",
			st.MidTurnExhausted.Events, st.MidTurnExhausted.PreExhaustionTokens, st.MidTurnExhausted.PreExhaustionCostUSD,
			st.MidTurnExhausted.PostResetTokens, st.MidTurnExhausted.PostResetCostUSD, eff,
			st.MidTurnExhausted.PostResetReviewFixed, st.MidTurnExhausted.PostResetReviewRejected,
			st.MidTurnExhausted.PostResetPRCommentsFixed, st.MidTurnExhausted.PostResetPRCommentsRejected)
		if st.CostNote != "" {
			fmt.Fprintf(&b, "  Note: %s\n", st.CostNote)
		}
		return b.String()
	})
}
