package core

import (
	stdcmp "cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

const (
	// doctorPipelineWindowDays matches doctorWeek (7 days) for merge-queue
	// candidate yield and babysitter round efficiency windows.
	doctorPipelineWindowDays = 7
	// doctorStackDragMinPRs avoids firing stacking_drag on tiny backlogs of
	// 1-2 stacked PRs; 3+ stacked PRs representing >=50% of open PRs or
	// >=40% of open PR hours indicates systemic serialization pressure.
	doctorStackDragMinPRs   = 3
	doctorStackDragHoursPct = 40
	// doctorSpeculativeMinEnded requires at least 6 non-base_red ended
	// candidates over the 7d window before flagging speculative_low_yield
	// when <20% were merged on.
	doctorSpeculativeMinEnded    = 6
	doctorSpeculativeMinYieldPct = 20
	// doctorRoundChurnMinClassed requires at least 10 classified babysit
	// rounds over 7d; >=50% nothing_pushed+repeat surfaces info, >=65% warns.
	doctorRoundChurnMinClassed = 10
	doctorRoundChurnInfoPct    = 50
	doctorRoundChurnWarnPct    = 65
)

// CIPipelineHealth summarizes end-to-end PR pipeline health per repo: live
// open-PR stacking load (all currently open PRs) alongside 7-day merge-queue
// candidate yield and babysitter round efficiency so wp ci doctor surfaces
// converging-stage and architectural bottlenecks, not only merge-line front
// stalls and runner host variance.
type CIPipelineHealth struct {
	Repo       string `json:"repo"`
	WindowDays int    `json:"window_days"`

	// Live open-PR stacking pressure (across all currently open PRs).
	OpenPRs                int     `json:"open_prs"`
	StackedPRs             int     `json:"stacked_prs"`
	MaxStackDepth          int     `json:"max_stack_depth,omitempty"`
	StackedBlockedByParent int     `json:"stacked_blocked_by_parent,omitempty"`
	OpenHoursTotal         float64 `json:"open_hours_total,omitempty"`
	OpenHoursStacked       float64 `json:"open_hours_stacked,omitempty"`
	OpenPushesTotal        int     `json:"open_pushes_total,omitempty"`
	OpenPushesStacked      int     `json:"open_pushes_stacked,omitempty"`

	// Speculative merge-queue candidate yield over WindowDays (excluding base_red).
	CandEnded         int    `json:"cand_ended,omitempty"`
	CandMergedOn      int    `json:"cand_merged_on,omitempty"`
	CandBatchEnded    int    `json:"cand_batch_ended,omitempty"`
	CandBatchMergedOn int    `json:"cand_batch_merged_on,omitempty"`
	CandCancelled     int    `json:"cand_cancelled,omitempty"`
	CandFailed        int    `json:"cand_failed,omitempty"`
	CandConflict      int    `json:"cand_conflict,omitempty"`
	TopCancelReason   string `json:"top_cancel_reason,omitempty"`
	TopCancelCount    int    `json:"top_cancel_count,omitempty"`

	// Babysitter round efficiency over WindowDays.
	RoundsTotal         int `json:"rounds_total,omitempty"`
	RoundsClassed       int `json:"rounds_classed,omitempty"`
	RoundsNothingPushed int `json:"rounds_nothing_pushed,omitempty"`
	RoundsRepeat        int `json:"rounds_repeat,omitempty"`
	RoundsCausedByLast  int `json:"rounds_caused_by_last,omitempty"`
}

// doctorPipeline reads live open-PR stacking pressure, 7-day merge-queue
// candidate yield, and 7-day babysitter round efficiency for every visible
// repo, returning structured summaries and evidence-based findings.
func (s *Service) doctorPipeline(ctx context.Context, now time.Time, visible func(int64, string) (string, bool)) ([]CIPipelineHealth, []CIFinding, error) {
	since := now.Add(-doctorWeek)
	sinceMS := since.UnixMilli()

	type repoKey struct {
		forge int64
		repo  string
	}
	byRepo := map[repoKey]*CIPipelineHealth{}
	ensure := func(forgeID int64, repo string) *CIPipelineHealth {
		k := repoKey{forge: forgeID, repo: strings.ToLower(repo)}
		if h, ok := byRepo[k]; ok {
			return h
		}
		h := &CIPipelineHealth{Repo: repo, WindowDays: doctorPipelineWindowDays}
		byRepo[k] = h
		return h
	}

	// 1. Open/draft PRs: stacking depth, open hours, pushes, and blocked-parent
	// count. Superseded open PRs (KeepOpen=true) are loaded into byHead so
	// children stacked on them are detected and counted as blocked (matching
	// stackParent and babysit_stack_gate.go; Audit #7346.3), while excluded
	// from OpenPRs/OpenHoursTotal/OpenPushesTotal themselves. Parent matching
	// mirrors stackParent (same repo head_repo, newest PR ID wins, skipping
	// kept branches; Audit #7340.8).
	type openPRInfo struct {
		id, forgeID  int64
		repo         string
		number       int
		base, head   string
		headRepo     string
		armed        bool
		superseded   bool
		ciState      string
		mergeable    *bool
		openedAt     int64
		babysitState string
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.id, p.forge_id, p.repo, p.number, p.base_ref, p.head_ref, coalesce(p.head_repo, ''),
		p.armed_at IS NOT NULL, p.superseded_at IS NOT NULL, coalesce(p.ci_state, ''), p.mergeable, coalesce(p.opened_at, p.created_at),
		coalesce((SELECT b.state FROM babysits b WHERE b.pr_id = p.id AND b.ended_at IS NULL ORDER BY b.id DESC LIMIT 1), '')
		FROM pull_requests p
		WHERE p.state IN ('open', 'draft') AND p.outside = 0
		ORDER BY p.forge_id, lower(p.repo), p.id ASC`)
	if err != nil {
		return nil, nil, fmt.Errorf("read open pull requests for pipeline health: %w", err)
	}
	var openPRs []openPRInfo
	var openIDs []int64
	for rows.Next() {
		var p openPRInfo
		var mergeableVal *int
		if err := rows.Scan(&p.id, &p.forgeID, &p.repo, &p.number, &p.base, &p.head, &p.headRepo, &p.armed, &p.superseded, &p.ciState, &mergeableVal, &p.openedAt, &p.babysitState); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if _, ok := visible(p.forgeID, p.repo); !ok {
			continue
		}
		if mergeableVal != nil {
			v := *mergeableVal != 0
			p.mergeable = &v
		}
		openPRs = append(openPRs, p)
		if !p.superseded {
			openIDs = append(openIDs, p.id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}

	pushesByPR := map[int64]int{}
	if len(openIDs) > 0 {
		args := make([]any, len(openIDs))
		for i, id := range openIDs {
			args[i] = id
		}
		// #nosec G202 -- placeholders are fixed "?" tokens, values are bound
		pRows, perr := s.db.R.QueryContext(ctx, `SELECT pr_id, count(*) FROM pr_events WHERE kind = 'pushed' AND pr_id IN (`+kernel.Placeholders(len(openIDs))+`) GROUP BY pr_id`, args...)
		if perr != nil {
			return nil, nil, fmt.Errorf("read open pull request push counts: %w", perr)
		}
		for pRows.Next() {
			var prID int64
			var n int
			if pRows.Scan(&prID, &n) == nil {
				pushesByPR[prID] = n
			}
		}
		perr = pRows.Err()
		pRows.Close()
		if perr != nil {
			return nil, nil, perr
		}
	}

	type headKey struct {
		forge int64
		repo  string
		head  string
	}
	// Because openPRs is ordered by p.id ASC, later overwrites select the
	// newest open/draft PR per head_ref, matching stackParent. Only non-fork
	// PRs (head_repo == "" or same repo) qualify as stack parents.
	byHead := make(map[headKey]*openPRInfo, len(openPRs))
	for i := range openPRs {
		p := &openPRs[i]
		if p.head != "" && (p.headRepo == "" || strings.EqualFold(p.headRepo, p.repo)) {
			byHead[headKey{forge: p.forgeID, repo: strings.ToLower(p.repo), head: p.head}] = p
		}
	}
	keptCache := map[headKey]bool{}
	isKept := func(forgeID int64, repo, branch string) (bool, error) {
		k := headKey{forge: forgeID, repo: strings.ToLower(repo), head: branch}
		if v, ok := keptCache[k]; ok {
			return v, nil
		}
		v, err := s.branchKept(ctx, s.db.R, forgeID, repo, branch)
		if err != nil {
			return false, fmt.Errorf("read kept branch %s/%s: %w", repo, branch, err)
		}
		keptCache[k] = v
		return v, nil
	}

	for i := range openPRs {
		p := &openPRs[i]
		if p.superseded {
			continue
		}
		h := ensure(p.forgeID, p.repo)
		h.OpenPRs++
		hrs := math.Max(0, now.Sub(msTime(p.openedAt)).Hours())
		pushes := pushesByPR[p.id]
		h.OpenHoursTotal += hrs
		h.OpenPushesTotal += pushes

		// Walk open parent chain (cycle-guarded, stopping at kept branches).
		depth := 0
		blocked := false
		seen := map[int64]bool{p.id: true}
		cur := p
		for depth < stackedParentMaxDepth {
			if cur.base == "" {
				break
			}
			kept, err := isKept(cur.forgeID, cur.repo, cur.base)
			if err != nil {
				return nil, nil, err
			}
			if kept {
				break
			}
			par := byHead[headKey{forge: cur.forgeID, repo: strings.ToLower(cur.repo), head: cur.base}]
			if par == nil || seen[par.id] {
				break
			}
			seen[par.id] = true
			depth++
			if unstableParentReason(par.armed, par.superseded, par.mergeable, par.ciState, par.babysitState) != "" {
				blocked = true
			}
			cur = par
		}
		if depth == stackedParentMaxDepth && cur.base != "" {
			kept, err := isKept(cur.forgeID, cur.repo, cur.base)
			if err != nil {
				return nil, nil, err
			}
			if !kept {
				if par := byHead[headKey{forge: cur.forgeID, repo: strings.ToLower(cur.repo), head: cur.base}]; par != nil && !seen[par.id] {
					s.log.WarnContext(ctx, "ci doctor pipeline: stack depth exceeds limit; marking blocked", "repo", p.repo, "pr", p.number, "depth", stackedParentMaxDepth)
					blocked = true
				}
			}
		}
		if depth > 0 {
			h.StackedPRs++
			h.OpenHoursStacked += hrs
			h.OpenPushesStacked += pushes
			if depth > h.MaxStackDepth {
				h.MaxStackDepth = depth
			}
			if blocked {
				h.StackedBlockedByParent++
			}
		}
	}

	// 2. Speculative merge-queue candidate ROI over the last 7 days.
	type candRunAgg struct {
		forge     int64
		repo      string
		batch     bool
		used      bool
		baseRed   bool
		state     string
		endReason string
		note      string
		rows      int
	}
	candRuns := map[string]*candRunAgg{}
	sRows, err := s.db.R.QueryContext(ctx, `SELECT forge_id, repo, branch, state, coalesce(end_reason, ''), note, heads, pos
		FROM queue_stacks WHERE ended_at IS NOT NULL AND ended_at >= ? ORDER BY id`, sinceMS)
	if err != nil {
		return nil, nil, fmt.Errorf("read merge-queue candidates for pipeline health: %w", err)
	}
	for sRows.Next() {
		var forgeID int64
		var repo, branch, state, endReason, note, rawHeads string
		var pos int
		if err := sRows.Scan(&forgeID, &repo, &branch, &state, &endReason, &note, &rawHeads, &pos); err != nil {
			sRows.Close()
			return nil, nil, err
		}
		if _, ok := visible(forgeID, repo); !ok {
			continue
		}
		var heads []stackHead
		_ = json.Unmarshal([]byte(rawHeads), &heads)
		multi := pos >= 0 && len(heads) > 1
		used := state == stackMerged && strings.HasPrefix(note, ciLineMergedPrefix)
		k := fmt.Sprintf("%d|%s|%s", forgeID, strings.ToLower(repo), branch)
		agg := candRuns[k]
		if agg == nil {
			agg = &candRunAgg{forge: forgeID, repo: repo, state: state, endReason: endReason, note: note}
			candRuns[k] = agg
		}
		agg.rows++
		agg.batch = agg.batch || multi || agg.rows > 1
		agg.used = agg.used || used
		if endReason == endBaseRed {
			agg.baseRed = true
		}
		if state != "" {
			agg.state = state
		}
		if endReason != "" {
			agg.endReason = endReason
		}
		if note != "" {
			agg.note = note
		}
	}
	err = sRows.Err()
	sRows.Close()
	if err != nil {
		return nil, nil, err
	}

	cancelReasons := map[repoKey]map[string]int{}
	for _, agg := range candRuns {
		if agg.baseRed {
			continue
		}
		h := ensure(agg.forge, agg.repo)
		h.CandEnded++
		if agg.batch {
			h.CandBatchEnded++
		}
		if agg.used {
			h.CandMergedOn++
			if agg.batch {
				h.CandBatchMergedOn++
			}
			continue
		}
		switch agg.state {
		case stackConflict:
			h.CandConflict++
		case stackFailed:
			h.CandFailed++
		case stackCancelled:
			h.CandCancelled++
			rk := repoKey{forge: agg.forge, repo: strings.ToLower(agg.repo)}
			if cancelReasons[rk] == nil {
				cancelReasons[rk] = map[string]int{}
			}
			cancelReasons[rk][ciLineReason(agg.state, agg.endReason, agg.note)]++
		}
	}
	for rk, counts := range cancelReasons {
		h := byRepo[rk]
		if h == nil {
			continue
		}
		for reason, n := range counts {
			if n > h.TopCancelCount || (n == h.TopCancelCount && reason < h.TopCancelReason) {
				h.TopCancelReason, h.TopCancelCount = reason, n
			}
		}
	}

	// 3. Babysitter round efficiency over the last 7 days.
	bRows, err := s.db.R.QueryContext(ctx, `SELECT p.forge_id, p.repo, b.rounds
		FROM babysits b JOIN pull_requests p ON p.id = b.pr_id
		WHERE b.updated_at >= ?`, sinceMS)
	if err != nil {
		return nil, nil, fmt.Errorf("read babysitter rounds for pipeline health: %w", err)
	}
	for bRows.Next() {
		var forgeID int64
		var repo, raw string
		if err := bRows.Scan(&forgeID, &repo, &raw); err != nil {
			bRows.Close()
			return nil, nil, err
		}
		if _, ok := visible(forgeID, repo); !ok {
			continue
		}
		var rounds []BabysitRound
		if json.Unmarshal([]byte(raw), &rounds) != nil {
			continue
		}
		var h *CIPipelineHealth
		for _, r := range rounds {
			if r.At.Before(since) {
				continue
			}
			if h == nil {
				h = ensure(forgeID, repo)
			}
			h.RoundsTotal++
			if r.Class == "" {
				continue
			}
			h.RoundsClassed++
			switch r.Class {
			case RoundNothingPushed:
				h.RoundsNothingPushed++
			case RoundRepeat:
				h.RoundsRepeat++
			case RoundCaused:
				h.RoundsCausedByLast++
			}
		}
	}
	err = bRows.Err()
	bRows.Close()
	if err != nil {
		return nil, nil, err
	}

	var out []CIPipelineHealth
	for _, h := range byRepo {
		if h.OpenPRs == 0 && h.CandEnded == 0 && h.RoundsTotal == 0 {
			continue
		}
		out = append(out, *h)
	}
	slices.SortFunc(out, func(a, b CIPipelineHealth) int {
		return stdcmp.Or(
			stdcmp.Compare(b.OpenPRs, a.OpenPRs),
			stdcmp.Compare(b.CandEnded, a.CandEnded),
			strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)),
		)
	})
	return out, doctorPipelineFindings(out), nil
}

func doctorPipelineFindings(ps []CIPipelineHealth) []CIFinding {
	var out []CIFinding
	for _, h := range ps {
		repoLower := strings.ToLower(h.Repo)
		if h.OpenPRs > 0 && h.StackedPRs >= doctorStackDragMinPRs {
			pctOpen := 100 * h.StackedPRs / h.OpenPRs
			pctHours := 0
			if h.OpenHoursTotal > 0 {
				pctHours = int(math.Round(100 * h.OpenHoursStacked / h.OpenHoursTotal))
			}
			if h.StackedPRs*2 >= h.OpenPRs || pctHours >= doctorStackDragHoursPct {
				detail := fmt.Sprintf("%d of %d open PRs (%d%%) are git-stacked (max depth %d), holding %.0fh of %.0fh open time (%d%%)",
					h.StackedPRs, h.OpenPRs, pctOpen, h.MaxStackDepth, h.OpenHoursStacked, h.OpenHoursTotal, pctHours)
				if h.OpenPushesTotal > 0 {
					detail += fmt.Sprintf(" and %d of %d pushes (%d%%)", h.OpenPushesStacked, h.OpenPushesTotal, 100*h.OpenPushesStacked/h.OpenPushesTotal)
				}
				detail += "."
				if h.StackedBlockedByParent > 0 {
					detail += fmt.Sprintf(" %d stacked PR%s sit behind an unarmed, unsettled, or blocked parent.", h.StackedBlockedByParent, plural(h.StackedBlockedByParent))
				}
				detail += " Deep stacking serializes PRs and multiplies churn when parents move; prefer independent PRs unless code strictly depends on an open parent."
				out = append(out, CIFinding{
					Level:  "warn",
					Kind:   "stacking_drag",
					Repo:   h.Repo,
					Key:    "stacking_drag:" + repoLower,
					Title:  fmt.Sprintf("%s: %d/%d open PRs (%d%%) are git-stacked (max depth %d; %d%% of open hours)", h.Repo, h.StackedPRs, h.OpenPRs, pctOpen, h.MaxStackDepth, pctHours),
					Detail: detail,
					Next:   "wp pr flow --repo " + h.Repo,
				})
			}
		}
		if h.CandEnded >= doctorSpeculativeMinEnded && 100*h.CandMergedOn < doctorSpeculativeMinYieldPct*h.CandEnded {
			yieldPct := 100 * h.CandMergedOn / h.CandEnded
			detail := fmt.Sprintf("%d of %d ended merge-queue candidates (%d%%) were merged on in the last %dd (%d cancelled, %d failed, %d conflict",
				h.CandMergedOn, h.CandEnded, yieldPct, h.WindowDays, h.CandCancelled, h.CandFailed, h.CandConflict)
			if h.CandBatchEnded > 0 {
				detail += fmt.Sprintf("; multi-PR batches: %d/%d merged on", h.CandBatchMergedOn, h.CandBatchEnded)
			}
			detail += ")."
			if h.TopCancelReason != "" {
				detail += fmt.Sprintf(" Top cancellation cause: %s (%d).", h.TopCancelReason, h.TopCancelCount)
			}
			detail += " Low candidate yield means speculative runs are burning CI slots without landing PRs; inspect why PRs leave or reorder the line."
			out = append(out, CIFinding{
				Level:  "warn",
				Kind:   "speculative_low_yield",
				Repo:   h.Repo,
				Key:    "speculative_low_yield:" + repoLower,
				Title:  fmt.Sprintf("%s: low speculative merge-queue yield (%d/%d candidates merged on, %d%% in %dd)", h.Repo, h.CandMergedOn, h.CandEnded, yieldPct, h.WindowDays),
				Detail: detail,
				Next:   "wp report ci line --repo " + h.Repo,
			})
		}
		if h.RoundsClassed >= doctorRoundChurnMinClassed {
			waste := h.RoundsNothingPushed + h.RoundsRepeat
			wastePct := 100 * waste / h.RoundsClassed
			if wastePct >= doctorRoundChurnInfoPct {
				level := "info"
				if wastePct >= doctorRoundChurnWarnPct {
					level = "warn"
				}
				npPct := 100 * h.RoundsNothingPushed / h.RoundsClassed
				repPct := 100 * h.RoundsRepeat / h.RoundsClassed
				regPct := 100 * h.RoundsCausedByLast / h.RoundsClassed
				out = append(out, CIFinding{
					Level: level,
					Kind:  "babysit_round_churn",
					Repo:  h.Repo,
					Key:   "babysit_round_churn:" + repoLower,
					Title: fmt.Sprintf("%s: %d%% of babysitter rounds in %dd pushed nothing or repeated (%d/%d)", h.Repo, wastePct, h.WindowDays, waste, h.RoundsClassed),
					Detail: fmt.Sprintf("Of %d classified rounds (%d total): %d (%d%%) pushed nothing, %d (%d%%) repeated prior work, %d (%d%%) were caused by the previous round.",
						h.RoundsClassed, h.RoundsTotal, h.RoundsNothingPushed, npPct, h.RoundsRepeat, repPct, h.RoundsCausedByLast, regPct),
					Next: "wp pr rounds",
				})
			}
		}
	}
	return out
}
