package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// ReviewCoverageReport summarizes final-head review coverage across merged pull
// requests, grouped non-completed review round reasons, and per-repo review_gate
// settings over a lookback window (WP-2519).
type ReviewCoverageReport struct {
	Days         int                      `json:"days"`
	Project      string                   `json:"project,omitempty"`
	Summary      ReviewCoverageSummary    `json:"summary"`
	ByTier       []ReviewCoverageTier     `json:"by_tier"`
	RoundReasons []ReviewCoverageReason   `json:"round_reasons"`
	Repos        []ReviewCoverageRepoGate `json:"repos"`
	PRs          []ReviewCoveragePR       `json:"prs,omitempty"`
}

// ReviewCoverageSummary holds top-level merged-PR coverage, review round
// outcome counts, and repo review_gate totals.
type ReviewCoverageSummary struct {
	MergedPRs       int     `json:"merged_prs"`
	CoveredPRs      int     `json:"covered_prs"`
	CoveredPct      float64 `json:"covered_pct"`
	UnderReviewed   int     `json:"under_reviewed"`
	DiffCut         int     `json:"diff_cut"`
	Skipped         int     `json:"skipped"`
	Unreviewed      int     `json:"unreviewed"`
	RoundsTotal     int     `json:"rounds_total"`
	RoundsDone      int     `json:"rounds_done"`
	RoundsSkipped   int     `json:"rounds_skipped"`
	RoundsInterrupt int     `json:"rounds_interrupted"`
	RoundsFailed    int     `json:"rounds_failed"`
	RoundsInFlight  int     `json:"rounds_in_flight,omitempty"`
	ReposTotal      int     `json:"repos_total"`
	ReposGateOn     int     `json:"repos_gate_on"`
}

// ReviewCoverageTier holds merged-PR coverage counts for one stakes tier.
type ReviewCoverageTier struct {
	Tier          string  `json:"tier"`
	MergedPRs     int     `json:"merged_prs"`
	CoveredPRs    int     `json:"covered_prs"`
	CoveredPct    float64 `json:"covered_pct"`
	UnderReviewed int     `json:"under_reviewed"`
	DiffCut       int     `json:"diff_cut"`
	Skipped       int     `json:"skipped"`
	Unreviewed    int     `json:"unreviewed"`
}

// ReviewCoverageReason groups non-completed review rounds by state and
// normalized reason.
type ReviewCoverageReason struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

// ReviewCoverageRepoGate reports a repository's review_gate configuration and
// its merged-PR coverage within the window.
type ReviewCoverageRepoGate struct {
	Project              string  `json:"project"`
	Repo                 string  `json:"repo"`
	ReviewGate           bool    `json:"review_gate"`
	GateSeverity         string  `json:"gate_severity"`
	Bots                 bool    `json:"bots"`
	AutoMerge            bool    `json:"auto_merge"`
	SkipReviewOnLowQuota bool    `json:"skip_review_on_low_quota"`
	MergedPRs            int     `json:"merged_prs"`
	CoveredPRs           int     `json:"covered_prs"`
	CoveredPct           float64 `json:"covered_pct"`
}

// ReviewCoveragePR is one merged pull request's final-head coverage row.
type ReviewCoveragePR struct {
	Project       string `json:"project"`
	Repo          string `json:"repo"`
	Number        int    `json:"number"`
	Title         string `json:"title"`
	HeadSHA       string `json:"head_sha"`
	MergedAt      int64  `json:"merged_at"`
	StakesTier    string `json:"stakes_tier"`
	Status        string `json:"status"`
	ReviewSource  string `json:"review_source,omitempty"`
	ReviewerModel string `json:"reviewer_model,omitempty"`
	SkipReason    string `json:"skip_reason,omitempty"`
}

const (
	covStatusCovered       = "covered"
	covStatusUnderReviewed = "under_reviewed"
	covStatusDiffCut       = "diff_cut"
	covStatusSkipped       = "skipped"
	covStatusUnreviewed    = "unreviewed"

	branchMatchLeadMS = 7 * 24 * 3600 * 1000
	branchMatchLagMS  = 3600 * 1000
)

// GetReviewCoverageReport measures final-head review coverage across merged PRs,
// groups skipped/interrupted/failed review round reasons, and reports per-repo
// review_gate settings over the last days (default 30, max 365).
func (s *Service) GetReviewCoverageReport(ctx context.Context, actor *kernel.Actor, projectRef string, days int, withRows bool) (*ReviewCoverageReport, error) {
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		return nil, kernel.Invalid("days must be 1-365")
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

	var allowedPIDs []int64
	for _, p := range projects {
		if p.Role == "guest" {
			continue
		}
		allowedPIDs = append(allowedPIDs, p.ID)
	}

	out := &ReviewCoverageReport{
		Days:         days,
		ByTier:       []ReviewCoverageTier{},
		RoundReasons: []ReviewCoverageReason{},
		Repos:        []ReviewCoverageRepoGate{},
	}
	if projectRef != "" && len(projects) == 1 {
		out.Project = projects[0].Key
	}
	if len(allowedPIDs) == 0 {
		return out, nil
	}

	since := s.nowMS() - int64(days)*24*3600*1000
	pidClause := kernel.Placeholders(len(allowedPIDs))
	pidArgs := kernel.Int64Args(allowedPIDs)

	// 1. Load per-repo review_gate settings.
	type repoKey struct {
		forgeID int64
		repo    string
	}
	repoIndices := map[repoKey][]int{}
	{
		// #nosec G202 -- only placeholder count and constant SQL
		rows, err := s.db.R.QueryContext(ctx, `SELECT p.key, pr.forge_id, pr.repo, pr.review_gate, pr.gate_severity,
				pr.bots, pr.auto_merge, pr.skip_review_on_low_quota
			FROM project_repos pr
			JOIN projects p ON p.id = pr.project_id
			WHERE pr.project_id IN (`+pidClause+`)
			ORDER BY p.key ASC, pr.repo COLLATE NOCASE ASC, pr.id ASC`, pidArgs...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var g ReviewCoverageRepoGate
			var forgeID int64
			var gate, bots, autoMerge, lowQuota int
			if err := rows.Scan(&g.Project, &forgeID, &g.Repo, &gate, &g.GateSeverity, &bots, &autoMerge, &lowQuota); err != nil {
				_ = rows.Close()
				return nil, err
			}
			g.ReviewGate = gate != 0
			g.Bots = bots != 0
			g.AutoMerge = autoMerge != 0
			g.SkipReviewOnLowQuota = lowQuota != 0
			out.Summary.ReposTotal++
			if g.ReviewGate {
				out.Summary.ReposGateOn++
			}
			rk := repoKey{forgeID: forgeID, repo: strings.ToLower(g.Repo)}
			repoIndices[rk] = append(repoIndices[rk], len(out.Repos))
			out.Repos = append(out.Repos, g)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	// 2. Load merged PRs in allowed projects' repos within the window, deduplicated by p.id.
	type mergedPRRow struct {
		id        int64
		forgeID   int64
		repo      string
		number    int
		title     string
		url       string
		headRef   string
		headSHA   string
		createdAt int64
		mergedAt  int64
	}
	var mergedPRs []mergedPRRow
	{
		args := append(slices.Clone(pidArgs), since)
		// #nosec G202 -- only placeholder count and constant SQL
		rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT p.id, p.forge_id, p.repo, p.number, p.title, p.url,
				p.head_ref, p.head_sha, coalesce(p.opened_at, p.created_at) AS opened_at,
				coalesce(p.merged_at, p.updated_at) AS merged_at
			FROM pull_requests p
			JOIN project_repos pr ON pr.forge_id = p.forge_id AND pr.repo = p.repo COLLATE NOCASE
			WHERE pr.project_id IN (`+pidClause+`)
			  AND p.state = 'merged'
			  AND coalesce(p.merged_at, p.updated_at) >= ?
			ORDER BY merged_at DESC, p.id DESC`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pr mergedPRRow
			if err := rows.Scan(&pr.id, &pr.forgeID, &pr.repo, &pr.number, &pr.title, &pr.url, &pr.headRef, &pr.headSHA, &pr.createdAt, &pr.mergedAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			mergedPRs = append(mergedPRs, pr)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}

	tierStats := map[string]*ReviewCoverageTier{}
	for _, pr := range mergedPRs {
		rIdxs := repoIndices[repoKey{forgeID: pr.forgeID, repo: strings.ToLower(pr.repo)}]
		projKey := ""
		if len(rIdxs) > 0 {
			projKey = out.Repos[rIdxs[0]].Project
		}

		row, err := s.evaluatePRCoverage(ctx, allowedPIDs, projKey, pr.id, pr.forgeID, pr.repo, pr.number, pr.title, pr.url, pr.headRef, pr.headSHA, pr.createdAt, pr.mergedAt)
		if err != nil {
			return nil, err
		}

		out.Summary.MergedPRs++
		for _, rIdx := range rIdxs {
			out.Repos[rIdx].MergedPRs++
		}
		ts := tierStats[row.StakesTier]
		if ts == nil {
			ts = &ReviewCoverageTier{Tier: row.StakesTier}
			tierStats[row.StakesTier] = ts
		}
		ts.MergedPRs++

		switch row.Status {
		case covStatusCovered:
			out.Summary.CoveredPRs++
			ts.CoveredPRs++
			for _, rIdx := range rIdxs {
				out.Repos[rIdx].CoveredPRs++
			}
		case covStatusUnderReviewed:
			out.Summary.UnderReviewed++
			ts.UnderReviewed++
		case covStatusDiffCut:
			out.Summary.DiffCut++
			ts.DiffCut++
		case covStatusSkipped:
			out.Summary.Skipped++
			ts.Skipped++
		default:
			out.Summary.Unreviewed++
			ts.Unreviewed++
		}

		if withRows {
			out.PRs = append(out.PRs, row)
		}
	}

	out.Summary.CoveredPct = coveragePct(out.Summary.CoveredPRs, out.Summary.MergedPRs)
	for i := range out.Repos {
		out.Repos[i].CoveredPct = coveragePct(out.Repos[i].CoveredPRs, out.Repos[i].MergedPRs)
	}
	for _, tier := range []string{StakesHigh, StakesElevated, StakesNormal, StakesUnknown} {
		ts := tierStats[tier]
		if ts == nil || ts.MergedPRs == 0 {
			continue
		}
		ts.CoveredPct = coveragePct(ts.CoveredPRs, ts.MergedPRs)
		out.ByTier = append(out.ByTier, *ts)
	}

	// 3. Aggregate work_log review round outcomes and grouped reasons over the window.
	if err := s.populateRoundReasons(ctx, allowedPIDs, since, out); err != nil {
		return nil, err
	}
	return out, nil
}

type coverageAuditRow struct {
	id           int64
	status       string
	purpose      string
	requestKey   string
	instructions string
	ref          string
	toSHA        string
	weakest      string
	model        string
	attempts     string
}

type coverageRoundRow struct {
	id         int64
	issueID    int64
	state      string
	agent      string
	body       string
	reason     string
	heads      string
	auditID    int64
	auditPRID  int64
	auditNote  string
	beforePR   beforePR
	hasBefore  bool
	createdAt  int64
	stakesTier string
	triageSkip bool
	triageRaw  string
	audits     []coverageAuditRow
}

func (s *Service) evaluatePRCoverage(ctx context.Context, allowedPIDs []int64, projKey string,
	prID, forgeID int64, repo string, number int, title, prURL, headRef, headSHA string, prCreatedAt, mergedAt int64) (ReviewCoveragePR, error) {
	out := ReviewCoveragePR{
		Project:    projKey,
		Repo:       repo,
		Number:     number,
		Title:      title,
		HeadSHA:    headSHA,
		MergedAt:   mergedAt,
		StakesTier: StakesUnknown,
		Status:     covStatusUnreviewed,
	}

	// Linked issues via external_links.
	var linkedIssues []int64
	{
		rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT issue_id FROM external_links
			WHERE kind = 'pull'
			  AND ((url != '' AND url = ?) OR (repo != '' AND repo = ? COLLATE NOCASE AND number = ?))`,
			prURL, repo, number)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return out, err
			}
			linkedIssues = append(linkedIssues, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return out, err
		}
		_ = rows.Close()
	}

	// Direct PR-level code_audits (also used to discover associated rounds).
	var prAudits []coverageAuditRow
	var prAuditIDs []int64
	var prAuditRoundIDs []int64
	{
		rows, err := s.db.R.QueryContext(ctx, `SELECT id, status, purpose, ref, to_sha, weakest, model, attempts, request_key, instructions
			FROM code_audits WHERE pr_id = ? ORDER BY id DESC`, prID)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var a coverageAuditRow
			if err := rows.Scan(&a.id, &a.status, &a.purpose, &a.ref, &a.toSHA, &a.weakest, &a.model, &a.attempts, &a.requestKey, &a.instructions); err != nil {
				_ = rows.Close()
				return out, err
			}
			prAudits = append(prAudits, a)
			prAuditIDs = append(prAuditIDs, a.id)
			if rid, ok := parseReviewRoundKey(a.requestKey); ok {
				prAuditRoundIDs = append(prAuditRoundIDs, rid)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return out, err
		}
		_ = rows.Close()
	}

	branchWin, err := s.prBranchLifecycleWindow(ctx, prID, forgeID, repo, headRef, prCreatedAt, mergedAt)
	if err != nil {
		return out, err
	}
	issueWin, err := s.prIssueLifecycleWindow(ctx, prID, linkedIssues, prCreatedAt, mergedAt)
	if err != nil {
		return out, err
	}

	// Collect associated work_log review rounds via paths (a), (b), (c), (d).
	roundMap := map[int64]*coverageRoundRow{}
	addRoundRows := func(rows *sql.Rows, filterLinked bool, checkHeadsPR bool, checkBranchWin bool) error {
		defer rows.Close()
		for rows.Next() {
			var r coverageRoundRow
			var rawBP string
			var triageSkipInt int
			if err := rows.Scan(&r.id, &r.issueID, &r.state, &r.agent, &r.body, &r.reason, &r.heads,
				&r.auditID, &r.auditPRID, &r.auditNote, &rawBP, &r.createdAt, &r.stakesTier, &r.triageRaw, &triageSkipInt); err != nil {
				return err
			}
			r.triageSkip = triageSkipInt != 0
			if rawBP != "" {
				if json.Unmarshal([]byte(rawBP), &r.beforePR) == nil {
					r.hasBefore = true
				}
			}
			if checkHeadsPR && headsExcludesPR(r.heads, repo, number) {
				continue
			}
			if checkBranchWin && r.beforePR.PRID != prID {
				shaMatch := headSHA != "" && roundSelfMatchesSHA(&r, repo, number, headSHA)
				if !shaMatch && !branchWin.contains(r.createdAt) {
					continue
				}
			}
			if filterLinked {
				if r.beforePR.PRID != 0 && r.beforePR.PRID != prID {
					continue
				}
				if r.auditPRID != 0 && r.auditPRID != prID {
					continue
				}
				if r.beforePR.Repo != "" && repo != "" && !strings.EqualFold(r.beforePR.Repo, repo) {
					continue
				}
				if r.beforePR.PRID != prID {
					if r.beforePR.Branch != "" && (headRef == "" || r.beforePR.Branch != headRef) {
						continue
					}
					shaMatch := headSHA != "" && roundSelfMatchesSHA(&r, repo, number, headSHA)
					if !shaMatch {
						if r.beforePR.Branch != "" {
							if !branchWin.contains(r.createdAt) {
								continue
							}
						} else if !issueWin.contains(r.createdAt) {
							continue
						}
					}
				}
			}
			if _, exists := roundMap[r.id]; !exists {
				cp := r
				roundMap[r.id] = &cp
			}
		}
		return rows.Err()
	}

	const roundSelectCols = `SELECT w.id, coalesce(w.issue_id, 0), w.state, w.agent, w.body, w.reason, w.heads,
			coalesce(w.audit_id, 0), coalesce(wa.pr_id, 0), w.audit_note, w.before_pr, w.created_at,
			coalesce(rs.tier, ''), coalesce(t.features, ''),
			CASE WHEN coalesce(t.action, '') = 'skip' THEN 1 ELSE 0 END
		FROM work_log w
		LEFT JOIN code_audits wa ON wa.id = w.audit_id
		LEFT JOIN review_stakes rs ON rs.round_id = w.id
		LEFT JOIN review_triage t ON t.id = (SELECT max(x.id) FROM review_triage x WHERE x.round_id = w.id)`

	// (a) before_pr JSON pr_id == prID
	{
		rows, err := s.db.R.QueryContext(ctx, roundSelectCols+`
			WHERE w.kind = 'review' AND w.before_pr != '' AND json_valid(w.before_pr)
			  AND CAST(json_extract(w.before_pr, '$.pr_id') AS INTEGER) = ?`, prID)
		if err != nil {
			return out, err
		}
		if err := addRoundRows(rows, false, false, false); err != nil {
			return out, err
		}
	}

	// (b) linked issues via external_links
	if len(linkedIssues) > 0 {
		// #nosec G202 -- only placeholder count and constant SQL
		rows, err := s.db.R.QueryContext(ctx, roundSelectCols+`
			WHERE w.kind = 'review' AND w.issue_id IN (`+kernel.Placeholders(len(linkedIssues))+`)`,
			kernel.Int64Args(linkedIssues)...)
		if err != nil {
			return out, err
		}
		if err := addRoundRows(rows, true, true, false); err != nil {
			return out, err
		}
	}

	// (c) code_audits.pr_id = prID linked to w.audit_id or request_key review-round:<id>...
	if len(prAuditIDs) > 0 {
		// #nosec G202 -- only placeholder count and constant SQL
		rows, err := s.db.R.QueryContext(ctx, roundSelectCols+`
			WHERE w.kind = 'review' AND w.audit_id IN (`+kernel.Placeholders(len(prAuditIDs))+`)`,
			kernel.Int64Args(prAuditIDs)...)
		if err != nil {
			return out, err
		}
		if err := addRoundRows(rows, false, false, false); err != nil {
			return out, err
		}
	}
	if len(prAuditRoundIDs) > 0 {
		// #nosec G202 -- only placeholder count and constant SQL
		rows, err := s.db.R.QueryContext(ctx, roundSelectCols+`
			WHERE w.kind = 'review' AND w.id IN (`+kernel.Placeholders(len(prAuditRoundIDs))+`)`,
			kernel.Int64Args(prAuditRoundIDs)...)
		if err != nil {
			return out, err
		}
		if err := addRoundRows(rows, false, false, false); err != nil {
			return out, err
		}
	}

	// (d) taskless rounds matching before_pr.repo (case-insensitive) and before_pr.branch = headRef
	// within this PR's clamped lifecycle window, excluding rounds explicitly bound to a different PR.
	if headRef != "" && repo != "" && !branchWin.empty() {
		args := append(kernel.Int64Args(allowedPIDs), prID, prID, repo, headRef, branchWin.start, branchWin.end)
		// #nosec G202 -- only placeholder count and constant SQL
		rows, err := s.db.R.QueryContext(ctx, roundSelectCols+`
			WHERE w.kind = 'review' AND w.issue_id IS NULL AND w.before_pr != '' AND json_valid(w.before_pr)
			  AND coalesce(w.project_id, 0) IN (`+kernel.Placeholders(len(allowedPIDs))+`)
			  AND coalesce(CAST(json_extract(w.before_pr, '$.pr_id') AS INTEGER), 0) IN (0, ?)
			  AND coalesce(wa.pr_id, 0) IN (0, ?)
			  AND lower(coalesce(json_extract(w.before_pr, '$.repo'), '')) = lower(?)
			  AND coalesce(json_extract(w.before_pr, '$.branch'), '') = ?
			  AND w.created_at >= ? AND w.created_at <= ?`, args...)
		if err != nil {
			return out, err
		}
		if err := addRoundRows(rows, false, true, true); err != nil {
			return out, err
		}
	}

	rounds := make([]*coverageRoundRow, 0, len(roundMap))
	for _, r := range roundMap {
		rounds = append(rounds, r)
	}
	slices.SortFunc(rounds, func(a, b *coverageRoundRow) int {
		if b.id > a.id {
			return 1
		}
		if b.id < a.id {
			return -1
		}
		return 0
	})

	// Load associated audits for each round.
	for _, r := range rounds {
		audits, err := s.roundCoverageAudits(ctx, r.id, r.auditID, prID)
		if err != nil {
			return out, err
		}
		r.audits = audits
	}

	// Determine PR stakes tier.
	tier, err := s.resolvePRStakesTier(ctx, allowedPIDs, linkedIssues, prID, repo, number, headRef, headSHA, issueWin, branchWin, rounds)
	if err != nil {
		return out, err
	}
	out.StakesTier = tier

	if headSHA == "" {
		return out, nil
	}

	covered := false
	underReviewed := false
	hadDiffCut := false
	hadSkipped := false
	coveredSource, coveredModel := "", ""
	underSource, underModel := "", ""
	skipReason := ""

	recordCovered := func(src, model string) {
		if !covered {
			covered = true
			coveredSource = src
			coveredModel = model
		}
	}
	recordUnder := func(src, model string) {
		if !underReviewed {
			underReviewed = true
			underSource = src
			underModel = model
		}
	}
	recordSkipped := func(reason string) {
		hadSkipped = true
		if skipReason == "" && reason != "" {
			skipReason = reason
		}
	}

	// Coverage check 1: associated work_log review rounds covering headSHA.
	for _, r := range rounds {
		selfMatches := roundSelfMatchesSHA(r, repo, number, headSHA)
		anyAuditMatches := false
		for _, a := range r.audits {
			if isReviewCoverageAudit(a) && auditMatchesSHA(a, headSHA) {
				anyAuditMatches = true
				break
			}
		}
		coversHead := selfMatches || anyAuditMatches
		isQuotaSkipped := r.state == RoundDone && strings.HasPrefix(r.auditNote, quotaSkippedNote)

		if r.state == RoundDone && !isQuotaSkipped {
			if !coversHead {
				continue
			}
			checkedAudit := false
			for _, a := range r.audits {
				if a.status != AuditDone || !isReviewCoverageAudit(a) || attemptsReadNothing(a.attempts) {
					continue
				}
				hasAuditSHA := a.ref != "" || a.toSHA != ""
				if hasAuditSHA {
					if !auditMatchesSHA(a, headSHA) {
						continue
					}
				} else if !selfMatches {
					continue
				}
				checkedAudit = true
				model := kernel.FirstNonEmpty(a.model, a.weakest)
				if auditMeetsStakes(tier, a.weakest, a.model) {
					recordCovered("round", model)
				} else {
					recordUnder("round", model)
				}
			}
			if !checkedAudit && r.auditNote == reviewBySession && strings.TrimSpace(r.body) != "" && selfMatches {
				if auditMeetsStakes(tier, "", r.agent) {
					recordCovered("round", r.agent)
				} else {
					recordUnder("round", r.agent)
				}
			}
		} else if r.state == RoundSkipped || isQuotaSkipped {
			if coversHead || roundHasNoRecordedSHA(r) {
				st := r.state
				if isQuotaSkipped {
					st = RoundSkipped
				}
				recordSkipped(normalizeRoundReason(st, r.reason, r.auditNote, r.triageSkip))
			}
		}
	}

	// Coverage check 2: direct PR-level code_audits.
	for _, a := range prAudits {
		if a.status != AuditDone || !isReviewCoverageAudit(a) {
			continue
		}
		if attemptsReadNothing(a.attempts) || !auditMatchesSHA(a, headSHA) {
			continue
		}
		model := kernel.FirstNonEmpty(a.model, a.weakest)
		if auditMeetsStakes(tier, a.weakest, a.model) {
			recordCovered("audit", model)
		} else {
			recordUnder("audit", model)
		}
	}

	// Coverage check 3: bot_runs on this PR matching headSHA.
	{
		rows, err := s.db.R.QueryContext(ctx, `SELECT head_sha, status, summary, dropped_files, diff_cut, reviewer_models
			FROM bot_runs WHERE pr_id = ? AND kind = 'review' ORDER BY id DESC`, prID)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var brSHA, brStatus, brSummary, modelsRaw string
			var droppedFiles, diffCut int
			if err := rows.Scan(&brSHA, &brStatus, &brSummary, &droppedFiles, &diffCut, &modelsRaw); err != nil {
				_ = rows.Close()
				return out, err
			}
			if !kernel.SameSHA(brSHA, headSHA) {
				continue
			}
			switch brStatus {
			case "done":
				if diffCut != 0 || droppedFiles > 0 {
					hadDiffCut = true
					continue
				}
				var models []string
				_ = json.Unmarshal([]byte(modelsRaw), &models)
				if len(models) == 0 {
					if auditMeetsStakes(tier, "", "") {
						recordCovered("bot_run", "")
					} else {
						recordUnder("bot_run", "")
					}
					continue
				}
				matchedModel := ""
				for _, m := range models {
					if auditMeetsStakes(tier, "", m) {
						matchedModel = m
						break
					}
				}
				if matchedModel != "" {
					recordCovered("bot_run", matchedModel)
				} else {
					recordUnder("bot_run", models[0])
				}
			case "skipped":
				if brSummary == diffTooLargeSummary {
					hadDiffCut = true
				} else {
					recordSkipped(kernel.FirstNonEmpty(strings.TrimSpace(brSummary), "bot review skipped"))
				}
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return out, err
		}
		_ = rows.Close()
	}

	// Mutually exclusive PR status priority: covered > under_reviewed > diff_cut > skipped > unreviewed.
	switch {
	case covered:
		out.Status = covStatusCovered
		out.ReviewSource = coveredSource
		out.ReviewerModel = coveredModel
	case underReviewed:
		out.Status = covStatusUnderReviewed
		out.ReviewSource = underSource
		out.ReviewerModel = underModel
	case hadDiffCut:
		out.Status = covStatusDiffCut
	case hadSkipped:
		out.Status = covStatusSkipped
		out.SkipReason = skipReason
	default:
		out.Status = covStatusUnreviewed
	}
	return out, nil
}

type timeRange struct {
	start int64
	end   int64
}

// prLifecycleWindow is the exclusive timestamp set during which unbound review
// rounds or triage rows may be attributed to a pull request without bleeding
// across sequential, overlapping, open, or nested sibling PRs.
type prLifecycleWindow struct {
	start    int64
	end      int64
	excluded []timeRange
}

func newPRLifecycleWindow(prCreatedAt, mergedAt int64) prLifecycleWindow {
	return prLifecycleWindow{
		start: prCreatedAt - branchMatchLeadMS,
		end:   mergedAt + branchMatchLagMS,
	}
}

func (w prLifecycleWindow) empty() bool {
	return w.start > w.end
}

func (w prLifecycleWindow) contains(ts int64) bool {
	if ts < w.start || ts > w.end {
		return false
	}
	for _, ex := range w.excluded {
		if ts >= ex.start && ts <= ex.end {
			return false
		}
	}
	return true
}

func (w *prLifecycleWindow) clampSibling(prCreatedAt, mergedAt, otherOpen, otherEnd int64, otherClosed bool) {
	if otherClosed && otherEnd < otherOpen {
		otherEnd = otherOpen
	}
	switch {
	case otherClosed && otherEnd <= prCreatedAt:
		// Sibling finished before this PR opened.
		if otherEnd+1 > w.start {
			w.start = otherEnd + 1
		}
	case otherOpen > mergedAt:
		// Sibling opened after this PR merged.
		if otherOpen-1 < w.end {
			w.end = otherOpen - 1
		}
	case otherOpen <= prCreatedAt:
		// Sibling opened at or before this PR and overlaps it (merged after
		// prCreatedAt, or still open). Nothing up through the sibling's end can
		// be attributed exclusively to this PR.
		if !otherClosed || otherEnd >= mergedAt {
			w.start = w.end + 1
		} else if otherEnd+1 > w.start {
			w.start = otherEnd + 1
		}
	default:
		// Sibling opened strictly after prCreatedAt and at or before mergedAt.
		if !otherClosed || otherEnd >= mergedAt {
			if otherOpen-1 < w.end {
				w.end = otherOpen - 1
			}
		} else {
			w.excluded = append(w.excluded, timeRange{start: otherOpen, end: otherEnd})
		}
	}
}

func (s *Service) prBranchLifecycleWindow(ctx context.Context, prID, forgeID int64, repo, headRef string, prCreatedAt, mergedAt int64) (prLifecycleWindow, error) {
	w := newPRLifecycleWindow(prCreatedAt, mergedAt)
	if repo == "" || headRef == "" {
		return w, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT coalesce(opened_at, created_at), coalesce(merged_at, closed_at, updated_at), state
		FROM pull_requests
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND head_ref = ?
		  AND id != ?`,
		forgeID, repo, headRef, prID)
	if err != nil {
		return prLifecycleWindow{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var otherOpen, otherEnd int64
		var state string
		if err := rows.Scan(&otherOpen, &otherEnd, &state); err != nil {
			return prLifecycleWindow{}, err
		}
		w.clampSibling(prCreatedAt, mergedAt, otherOpen, otherEnd, state == "merged" || state == "closed")
	}
	return w, rows.Err()
}

func (s *Service) prIssueLifecycleWindow(ctx context.Context, prID int64, linkedIssues []int64, prCreatedAt, mergedAt int64) (prLifecycleWindow, error) {
	w := newPRLifecycleWindow(prCreatedAt, mergedAt)
	if len(linkedIssues) == 0 {
		return w, nil
	}
	ph := kernel.Placeholders(len(linkedIssues))
	args := append(kernel.Int64Args(linkedIssues), prID)
	// #nosec G202 -- only placeholder count and constant SQL
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT p.id, coalesce(p.opened_at, p.created_at), coalesce(p.merged_at, p.closed_at, p.updated_at), p.state
		FROM external_links el
		JOIN pull_requests p ON (el.url != '' AND el.url = p.url) OR (el.repo != '' AND el.repo = p.repo COLLATE NOCASE AND el.number = p.number)
		WHERE el.kind = 'pull' AND el.issue_id IN (`+ph+`)
		  AND p.id != ?`, args...)
	if err != nil {
		return prLifecycleWindow{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var otherID, otherOpen, otherEnd int64
		var state string
		if err := rows.Scan(&otherID, &otherOpen, &otherEnd, &state); err != nil {
			return prLifecycleWindow{}, err
		}
		w.clampSibling(prCreatedAt, mergedAt, otherOpen, otherEnd, state == "merged" || state == "closed")
	}
	return w, rows.Err()
}

const roundCoverageAuditsSQL = `SELECT id, coalesce(pr_id, 0), status, purpose, ref, to_sha, weakest, model, attempts, request_key, instructions
	FROM code_audits
	WHERE id = ? OR request_key IN (?, ?, ?, ?) OR (request_key >= ? AND request_key < ?)
	ORDER BY id DESC`

func (s *Service) roundCoverageAudits(ctx context.Context, roundID, primaryAuditID, prID int64) ([]coverageAuditRow, error) {
	kMain, kSonnet, kOther := roundAuditKeys(roundID)
	kOwn := kMain + ":own"
	famLo, famHi := roundFamilyRange(roundID)
	rows, err := s.db.R.QueryContext(ctx, roundCoverageAuditsSQL, primaryAuditID, kMain, kOther, kSonnet, kOwn, famLo, famHi)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []coverageAuditRow
	for rows.Next() {
		var a coverageAuditRow
		var audPRID int64
		if err := rows.Scan(&a.id, &audPRID, &a.status, &a.purpose, &a.ref, &a.toSHA, &a.weakest, &a.model, &a.attempts, &a.requestKey, &a.instructions); err != nil {
			return nil, err
		}
		if audPRID != 0 && audPRID != prID {
			continue
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Service) resolvePRStakesTier(ctx context.Context, allowedPIDs, linkedIssues []int64,
	prID int64, repo string, number int, headRef, headSHA string,
	issueWin, branchWin prLifecycleWindow, rounds []*coverageRoundRow) (string, error) {
	pickBest := func(cur, cand string) string {
		if cand == "" || cand == StakesUnknown {
			return cur
		}
		if cur == "" || cur == StakesUnknown || stakesOrder(cand) < stakesOrder(cur) {
			return cand
		}
		return cur
	}

	// 1. Prefer review_stakes.tier on rounds matching headSHA.
	bestMatched := ""
	bestAny := ""
	for _, r := range rounds {
		if r.stakesTier == "" || r.stakesTier == StakesUnknown {
			continue
		}
		bestAny = pickBest(bestAny, r.stakesTier)
		if headSHA != "" && roundMatchesSHA(r, repo, number, headSHA) {
			bestMatched = pickBest(bestMatched, r.stakesTier)
		}
	}
	if bestMatched != "" {
		return bestMatched, nil
	}
	if bestAny != "" {
		return bestAny, nil
	}

	// 2. Fallback to review_triage.features on associated rounds.
	for _, r := range rounds {
		if r.triageRaw == "" {
			continue
		}
		var f TriageFeatures
		if json.Unmarshal([]byte(r.triageRaw), &f) != nil {
			continue
		}
		t, _ := changeStakes(&f)
		if t == "" || t == StakesUnknown {
			continue
		}
		bestAny = pickBest(bestAny, t)
		if headSHA != "" && roundMatchesSHA(r, repo, number, headSHA) {
			bestMatched = pickBest(bestMatched, t)
		}
	}
	if bestMatched != "" {
		return bestMatched, nil
	}
	if bestAny != "" {
		return bestAny, nil
	}

	// 3. Fallback to review_triage rows by linked issue_id or (repo, head = headRef),
	// bounded to this PR's exclusive lifecycle windows and excluding rows bound to other PRs.
	var conds []string
	var args []any
	args = append(args, kernel.Int64Args(allowedPIDs)...)
	args = append(args, prID, prID)
	if len(linkedIssues) > 0 && !issueWin.empty() {
		conds = append(conds, `(t.issue_id IN (`+kernel.Placeholders(len(linkedIssues))+`)
			AND t.created_at >= ? AND t.created_at <= ?
			AND (? = '' OR t.repo = '' OR lower(t.repo) = lower(?))
			AND (? = '' OR t.head = '' OR t.head = ?))`)
		args = append(args, kernel.Int64Args(linkedIssues)...)
		args = append(args, issueWin.start, issueWin.end, repo, repo, headRef, headRef)
	}
	if headRef != "" && !branchWin.empty() {
		switch {
		case repo != "" && len(linkedIssues) > 0:
			conds = append(conds, `((lower(t.repo) = lower(?) OR (t.repo = '' AND t.issue_id IN (`+kernel.Placeholders(len(linkedIssues))+`)))
				AND t.head = ? AND t.created_at >= ? AND t.created_at <= ?)`)
			args = append(args, repo)
			args = append(args, kernel.Int64Args(linkedIssues)...)
			args = append(args, headRef, branchWin.start, branchWin.end)
		case repo != "":
			conds = append(conds, "(lower(t.repo) = lower(?) AND t.head = ? AND t.created_at >= ? AND t.created_at <= ?)")
			args = append(args, repo, headRef, branchWin.start, branchWin.end)
		case len(linkedIssues) > 0:
			conds = append(conds, `(t.issue_id IN (`+kernel.Placeholders(len(linkedIssues))+`)
				AND t.head = ? AND t.created_at >= ? AND t.created_at <= ?)`)
			args = append(args, kernel.Int64Args(linkedIssues)...)
			args = append(args, headRef, branchWin.start, branchWin.end)
		}
	}
	if len(conds) > 0 {
		// #nosec G202 -- only placeholder counts and constant SQL
		rows, err := s.db.R.QueryContext(ctx, `SELECT t.features, coalesce(t.issue_id, 0), t.repo, t.head, t.created_at FROM review_triage t
			LEFT JOIN work_log w ON w.id = t.round_id
			LEFT JOIN code_audits wa ON wa.id = w.audit_id
			WHERE t.project_id IN (`+kernel.Placeholders(len(allowedPIDs))+`)
			  AND (w.id IS NULL OR (
			    (w.before_pr = '' OR NOT json_valid(w.before_pr) OR coalesce(CAST(json_extract(w.before_pr, '$.pr_id') AS INTEGER), 0) IN (0, ?))
			    AND coalesce(wa.pr_id, 0) IN (0, ?)
			  ))
			  AND (`+strings.Join(conds, " OR ")+`)
			ORDER BY t.id DESC`, args...)
		if err != nil {
			return StakesUnknown, err
		}
		for rows.Next() {
			var raw, tRepo, tHead string
			var tIssueID, tCreatedAt int64
			if err := rows.Scan(&raw, &tIssueID, &tRepo, &tHead, &tCreatedAt); err != nil {
				_ = rows.Close()
				return StakesUnknown, err
			}
			matched := false
			if tHead != "" && headRef != "" && tHead == headRef &&
				(repo == "" || strings.EqualFold(tRepo, repo) || (tRepo == "" && tIssueID != 0 && slices.Contains(linkedIssues, tIssueID))) {
				matched = branchWin.contains(tCreatedAt)
			} else if tHead == "" && tIssueID != 0 && slices.Contains(linkedIssues, tIssueID) &&
				(repo == "" || tRepo == "" || strings.EqualFold(tRepo, repo)) {
				matched = issueWin.contains(tCreatedAt)
			}
			if !matched {
				continue
			}
			var f TriageFeatures
			if raw != "" && json.Unmarshal([]byte(raw), &f) == nil {
				t, _ := changeStakes(&f)
				bestAny = pickBest(bestAny, t)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return StakesUnknown, err
		}
		_ = rows.Close()
		if bestAny != "" {
			return bestAny, nil
		}
	}

	return StakesUnknown, nil
}

func (s *Service) populateRoundReasons(ctx context.Context, allowedPIDs []int64, since int64, out *ReviewCoverageReport) error {
	args := append(kernel.Int64Args(allowedPIDs), since)
	// #nosec G202 -- only placeholder count and constant SQL
	rows, err := s.db.R.QueryContext(ctx, `SELECT w.id, w.state, w.reason, w.audit_note,
			coalesce((SELECT t.action = 'skip' FROM review_triage t WHERE t.id = (SELECT max(x.id) FROM review_triage x WHERE x.round_id = w.id)), 0)
		FROM work_log w
		LEFT JOIN issues i ON i.id = w.issue_id
		WHERE coalesce(w.project_id, i.project_id) IN (`+kernel.Placeholders(len(allowedPIDs))+`)
		  AND w.kind = 'review'
		  AND w.created_at >= ?`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	type reasonKey struct {
		state  string
		reason string
	}
	counts := map[reasonKey]int{}
	for rows.Next() {
		var id int64
		var state, reason, auditNote string
		var triageSkip int
		if err := rows.Scan(&id, &state, &reason, &auditNote, &triageSkip); err != nil {
			return err
		}
		isPostPRQuotaSkip := state == RoundDone && strings.HasPrefix(auditNote, quotaSkippedNote)
		switch {
		case isPostPRQuotaSkip:
			out.Summary.RoundsTotal++
			out.Summary.RoundsSkipped++
			counts[reasonKey{state: RoundSkipped, reason: "low Claude quota (post-PR)"}]++
		case state == RoundDone:
			out.Summary.RoundsTotal++
			out.Summary.RoundsDone++
		case state == RoundSkipped:
			out.Summary.RoundsTotal++
			out.Summary.RoundsSkipped++
			counts[reasonKey{state: RoundSkipped, reason: normalizeRoundReason(state, reason, auditNote, triageSkip != 0)}]++
		case state == RoundInterrupted:
			out.Summary.RoundsTotal++
			out.Summary.RoundsInterrupt++
			counts[reasonKey{state: RoundInterrupted, reason: normalizeRoundReason(state, reason, auditNote, triageSkip != 0)}]++
		case state == RoundFailed:
			out.Summary.RoundsTotal++
			out.Summary.RoundsFailed++
			counts[reasonKey{state: RoundFailed, reason: normalizeRoundReason(state, reason, auditNote, triageSkip != 0)}]++
		case state == RoundPending || state == RoundRunning:
			out.Summary.RoundsInFlight++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for k, n := range counts {
		out.RoundReasons = append(out.RoundReasons, ReviewCoverageReason{
			State:  k.state,
			Reason: k.reason,
			Count:  n,
		})
	}
	stateOrder := func(st string) int {
		switch st {
		case RoundSkipped:
			return 0
		case RoundInterrupted:
			return 1
		case RoundFailed:
			return 2
		default:
			return 3
		}
	}
	slices.SortFunc(out.RoundReasons, func(a, b ReviewCoverageReason) int {
		if c := stateOrder(a.State) - stateOrder(b.State); c != 0 {
			return c
		}
		if c := b.Count - a.Count; c != 0 {
			return c
		}
		return strings.Compare(a.Reason, b.Reason)
	})
	return nil
}

func auditMeetsStakes(tier, weakest, model string) bool {
	switch tier {
	case "", StakesNormal, StakesUnknown:
		return true
	case StakesElevated:
		w := strings.ToLower(strings.TrimSpace(weakest))
		if w == strings.ToLower(elevatedAuditBar) || w == strings.ToLower(trustedAuditBar) {
			return true
		}
		return modelMeetsElevated(model)
	case StakesHigh:
		w := strings.ToLower(strings.TrimSpace(weakest))
		if w == strings.ToLower(trustedAuditBar) {
			return true
		}
		return modelMeetsHigh(model)
	default:
		return true
	}
}

func modelMeetsHigh(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" || strings.Contains(m, "haiku") {
		return false
	}
	for _, tok := range []string{
		"sonnet", "opus", "fable",
		"grok-4.7", "grok 4.7",
		"gemini-4-neon", "gemini-4-carbon", "gemini-4-hydrogen",
		"gemini 4 neon", "gemini 4 carbon", "gemini 4 hydrogen",
		"gpt-5", "codex",
	} {
		if strings.Contains(m, tok) {
			return true
		}
	}
	return false
}

func modelMeetsElevated(model string) bool {
	if modelMeetsHigh(model) {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	for _, tok := range []string{
		"haiku",
		"gemini-4", "gemini 4", "gemini-3.1-pro", "gemini-2.5-pro",
	} {
		if strings.Contains(m, tok) {
			return true
		}
	}
	return m == "o3" || strings.HasPrefix(m, "o3-") || strings.Contains(m, "/o3")
}

func normalizeRoundReason(state, reason, auditNote string, triageSkip bool) string {
	if strings.HasPrefix(auditNote, quotaSkippedNote) {
		return "low Claude quota (post-PR)"
	}
	r := strings.TrimSpace(reason)
	low := strings.ToLower(r)
	switch state {
	case RoundSkipped:
		switch {
		case triageSkip:
			return "triage skipped"
		case strings.HasPrefix(low, "the agent skipped it"):
			return "agent skipped (--skip-review)"
		case strings.Contains(low, "low claude quota") || strings.Contains(low, "quota"):
			return "low Claude quota"
		case strings.Contains(low, "no pull request") || strings.Contains(low, "no change to review"):
			return "no change to review"
		case strings.Contains(low, "run ended"):
			return "run ended before start"
		case strings.Contains(low, "autopilot moved on"):
			return "autopilot moved on"
		case strings.Contains(low, "no report came back"):
			return "no report came back"
		case strings.Contains(low, "another session") || strings.Contains(low, "taken"):
			return "taken by another session"
		case strings.Contains(low, "branch") && strings.Contains(low, "moved"):
			return "branch moved"
		case strings.Contains(low, "merged") || strings.Contains(low, "closed"):
			return "PR already merged or closed"
		case strings.Contains(low, "superseded"):
			return "superseded by newer round"
		case strings.HasPrefix(r, roundCancelledBy) || strings.Contains(low, "cancel"):
			return "cancelled"
		}
	case RoundInterrupted:
		switch {
		case r == roundReplaced || strings.Contains(low, "replaced by another review"):
			return "replaced by newer review"
		case r == roundRestarted || strings.Contains(low, "more was committed"):
			return "superseded by new commit"
		case strings.Contains(low, "run ended"):
			return "run ended during review"
		case strings.Contains(low, "session ended") || strings.Contains(low, "session"):
			return "session ended"
		case strings.Contains(low, "no report"):
			return "no report came back"
		case strings.Contains(low, "superseded"):
			return "superseded"
		case strings.HasPrefix(r, roundCancelledBy) || strings.Contains(low, "cancel"):
			return "cancelled"
		}
	case RoundFailed:
		switch {
		case strings.Contains(low, "went idle"):
			return "session went idle without report"
		case strings.Contains(low, "within 3 hours") || strings.Contains(low, "timeout") || strings.Contains(low, "timed out"):
			return "timed out"
		case strings.Contains(low, "gave up opening"):
			return "failed to open PR"
		case strings.Contains(low, "runner"):
			return "runner failed to start"
		case strings.Contains(low, "no report"):
			return "no report came back"
		case strings.Contains(low, "quota") || strings.Contains(low, "limit"):
			return "quota or rate limit"
		case strings.HasPrefix(r, roundCancelledBy) || strings.Contains(low, "cancel"):
			return "cancelled"
		}
	}
	if r == "" {
		r = strings.TrimSpace(auditNote)
	}
	if r == "" {
		return "unspecified"
	}
	return kernel.ClipRunes(strings.Join(strings.Fields(r), " "), 80)
}

func parseReviewRoundKey(rk string) (int64, bool) {
	rest, ok := strings.CutPrefix(rk, "review-round:")
	if !ok {
		return 0, false
	}
	numStr, _, _ := strings.Cut(rest, ":")
	id, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func attemptsReadNothing(attemptsJSON string) bool {
	if attemptsJSON == "" || attemptsJSON == "[]" {
		return false
	}
	var at []AuditAttempt
	return json.Unmarshal([]byte(attemptsJSON), &at) == nil && len(at) > 0 && at[len(at)-1].Outcome == "nothing"
}

func isCheckAuditRequestKey(rk string) bool {
	if _, _, ok := parseCheckAuditKey(rk); ok {
		return true
	}
	rest, ok := strings.CutPrefix(rk, "review-round:")
	if !ok {
		return false
	}
	_, tail, ok := strings.Cut(rest, ":")
	return ok && (tail == "check" || strings.HasPrefix(tail, "check:"))
}

// isReviewCoverageAudit reports whether a code_audits row is a full PR or
// review-round audit rather than a marks check (including carried AuditCheck
// rows whose purpose was cleared to ""), drift footprint, or objective/stage
// check.
func isReviewCoverageAudit(a coverageAuditRow) bool {
	if a.purpose != "" && a.purpose != AuditReview {
		return false
	}
	if isCheckAuditRequestKey(a.requestKey) || strings.HasPrefix(a.requestKey, "pr-footprint:") {
		return false
	}
	if strings.HasPrefix(a.instructions, checkInstructions) {
		return false
	}
	return true
}

func auditMatchesSHA(a coverageAuditRow, headSHA string) bool {
	if strings.TrimSpace(a.toSHA) != "" {
		return kernel.SameSHA(a.toSHA, headSHA)
	}
	return kernel.SameSHA(a.ref, headSHA)
}

func roundSelfMatchesSHA(r *coverageRoundRow, repo string, number int, headSHA string) bool {
	if kernel.SameSHA(r.beforePR.HeadSHA, headSHA) {
		return true
	}
	return headsReviewedSHA(r.heads, repo, number, headSHA)
}

func roundMatchesSHA(r *coverageRoundRow, repo string, number int, headSHA string) bool {
	if roundSelfMatchesSHA(r, repo, number, headSHA) {
		return true
	}
	for _, a := range r.audits {
		if isReviewCoverageAudit(a) && auditMatchesSHA(a, headSHA) {
			return true
		}
	}
	return false
}

func roundHasNoRecordedSHA(r *coverageRoundRow) bool {
	if r.beforePR.HeadSHA != "" || r.beforePR.ShippedHeadSHA != "" {
		return false
	}
	if r.heads != "" && r.heads != "{}" {
		var m map[string]any
		if json.Unmarshal([]byte(r.heads), &m) == nil && len(m) > 0 {
			return false
		}
	}
	for _, a := range r.audits {
		if isReviewCoverageAudit(a) && (a.ref != "" || a.toSHA != "") {
			return false
		}
	}
	return true
}

func headsExcludesPR(raw, repo string, number int) bool {
	if raw == "" || raw == "{}" || repo == "" || number <= 0 {
		return false
	}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil || len(m) == 0 {
		return false
	}
	want := strings.ToLower(repo) + "#" + strconv.Itoa(number)
	hasPRKey := false
	for k := range m {
		if strings.Contains(k, "#") {
			hasPRKey = true
			if strings.ToLower(k) == want {
				return false
			}
		}
	}
	return hasPRKey
}

func headsReviewedSHA(raw, repo string, number int, sha string) bool {
	if raw == "" || raw == "{}" || sha == "" {
		return false
	}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil {
		return false
	}
	want := ""
	if repo != "" && number > 0 {
		want = strings.ToLower(repo) + "#" + strconv.Itoa(number)
	}
	hasPRKey := false
	if want != "" {
		for k := range m {
			if strings.Contains(k, "#") {
				hasPRKey = true
				break
			}
		}
	}
	for k, v := range m {
		if hasPRKey && strings.ToLower(k) != want {
			continue
		}
		switch x := v.(type) {
		case string:
			if kernel.SameSHA(x, sha) {
				return true
			}
		case map[string]any:
			if s, ok := x["start"].(string); ok && kernel.SameSHA(s, sha) {
				return true
			}
		}
	}
	return false
}

func coveragePct(num, den int) float64 {
	if den <= 0 {
		return 0
	}
	return math.Round(float64(num)*1000/float64(den)) / 10
}
