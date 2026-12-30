package core

import (
	stdcmp "cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/prchurn"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// doctorGreenDraftIdle is how long a green, clean, unarmed draft pull request
// may sit idle before wp ci doctor flags it (WP-2220).
const doctorGreenDraftIdle = 2 * time.Hour

// armedBabysitMissingWhy diagnoses why an armed open/draft pull request has no
// eligible babysit member or Claude Code runner in its project, returning an
// actionable description naming what is missing ("" when eligible, or when the
// PR is outside/fork/superseded; WP-2220). Pure DB reads — never calls the forge.
func (s *Service) armedBabysitMissingWhy(ctx context.Context, pr *PullRequest, b *Babysit, projectID int64, projectKey string) string {
	if pr == nil || pr.ArmedAt == nil || pr.SupersededAt != nil || pr.Outside || (pr.State != "open" && pr.State != "draft") {
		return ""
	}
	if pr.headRepo != "" && !strings.EqualFold(pr.headRepo, pr.Repo) {
		return ""
	}
	projLabel := projectKey
	if projLabel == "" {
		projLabel = pr.Repo
	}

	// Active babysit (not already surfaced as needs_person): verify its owner
	// still has access and an eligible Claude Code runner (or project fallback).
	if b != nil {
		if b.State == BabysitNeedsPerson {
			return ""
		}
		if why, transient := s.babysitOwnerAccess(ctx, b); why != "" && !transient {
			return why
		}
		if ok, err := s.ownerHasClaudeRunner(ctx, b.ownerID); err == nil && ok {
			return ""
		} else if err != nil {
			return ""
		}
		// User-defined automations stay pinned to their saver (D17); others can
		// recover onto a project owner with a Claude-capable runner (WP-2152).
		if (b.Via != "automation" || b.StartedBy == "") && projectID != 0 {
			if fb, err := s.projectFallbackRunnerOwner(ctx, projectID, "claude"); err == nil && fb != 0 {
				return ""
			} else if err != nil {
				return ""
			}
		}
		who := cmp(b.Owner.Username, cmp(b.Owner.DisplayName, fmt.Sprintf("#%d", b.ownerID)))
		return s.missingRunnerDetail(ctx, b.ownerID, who, projectID, projLabel)
	}

	// Unwatched armed PR (never had a babysit).
	if projectID == 0 {
		return fmt.Sprintf("repository %s is not attached to any project", pr.Repo)
	}
	var candidate int64
	var candidateName string
	if pr.armedBy != nil {
		u, err := s.userByID(ctx, s.db.R, *pr.armedBy)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return fmt.Sprintf("armer #%d no longer exists; re-arm as an active project member", *pr.armedBy)
			}
			return ""
		}
		if u.Disabled {
			return fmt.Sprintf("armer @%s is disabled; re-arm as an active project member", u.Username)
		}
		if _, denied, transient := s.runnerOwnerAccess(ctx, u.ID, projectID); denied != "" {
			if transient {
				return ""
			}
			return fmt.Sprintf("armer @%s is not an active member of project %s", u.Username, projLabel)
		}
		candidate, candidateName = u.ID, "@"+u.Username
	} else {
		author := strings.TrimSpace(cmp(pr.forgeAuthor, pr.Author))
		if author == "" {
			return fmt.Sprintf("no armer and no pull request author recorded for project %s", projLabel)
		}
		isAgent, agentErr := s.isForgeAgentLoginErr(ctx, s.db.R, &Forge{ID: pr.ForgeID}, author)
		memberID, memErr := s.memberByForgeAuthor(ctx, projectID, author)
		if memErr != nil {
			return ""
		}
		if memberID == 0 {
			if s.openedByWaypoint(ctx, pr) {
				if fb, err := s.projectFallbackRunnerOwner(ctx, projectID, "claude"); err == nil && fb != 0 {
					return ""
				}
				return fmt.Sprintf("no owner of project %s has a registered runner with Claude Code", projLabel)
			}
			if agentErr == nil && isAgent && pr.Agent == "" {
				return fmt.Sprintf("author %s is a forge agent account and not an editor/owner of project %s", author, projLabel)
			}
			return fmt.Sprintf("author %s is not an editor or owner of project %s", author, projLabel)
		}
		if agentErr == nil && isAgent && pr.Agent == "" {
			return fmt.Sprintf("author %s is configured as a forge agent account (cannot run on a runner without an agent tag or person opt-in)", author)
		}
		candidate, candidateName = memberID, "@"+author
	}

	resolved, err := s.resolveBabysitRunnerOwner(ctx, projectID, candidate)
	if err != nil {
		return ""
	}
	if ok, err := s.ownerHasClaudeRunner(ctx, resolved); err != nil || ok {
		return ""
	}
	return s.missingRunnerDetail(ctx, resolved, candidateName, projectID, projLabel)
}

// missingRunnerDetail formats an actionable explanation when ownerID (and any
// fallback owner in projectID) has no registered Claude Code runner.
func (s *Service) missingRunnerDetail(ctx context.Context, ownerID int64, ownerName string, projectID int64, projLabel string) string {
	runners, err := s.ownerRunners(ctx, ownerID)
	if err != nil {
		return ""
	}
	if len(runners) == 0 {
		if projectID != 0 {
			return fmt.Sprintf("no runner with Claude Code is registered for %s or any owner of project %s", ownerName, projLabel)
		}
		return fmt.Sprintf("no runner with Claude Code is registered for %s", ownerName)
	}
	if projectID != 0 {
		return fmt.Sprintf("registered runner(s) for %s lack Claude Code (and no owner of project %s has one)", ownerName, projLabel)
	}
	return fmt.Sprintf("registered runner(s) for %s lack Claude Code", ownerName)
}

var parkedDraftLabels = []string{"parked", "on-hold", "on hold", "hold", "do-not-merge", "do not merge"}
var parkedDraftTitleMarkers = []string{"[parked]", "[on-hold]", "[on hold]", "[hold]", "[do-not-merge]", "[do not merge]"}

// isExplicitlyParkedDraft reports whether a draft PR is explicitly marked
// parked or on-hold via labels, title marker, or active babysit state.
func isExplicitlyParkedDraft(pr *PullRequest, b *Babysit) bool {
	for _, lbl := range pr.Labels {
		norm := strings.ToLower(strings.TrimSpace(lbl))
		if slices.Contains(parkedDraftLabels, norm) {
			return true
		}
	}
	titleLow := strings.ToLower(pr.Title)
	for _, m := range parkedDraftTitleMarkers {
		if strings.Contains(titleLow, m) {
			return true
		}
	}
	if b != nil && (b.State == BabysitNeedsPerson || b.State == BabysitResting || b.State == BabysitWorking) {
		return true
	}
	return false
}

// prHasHeldIssue reports whether pr is linked to any issue that currently has
// an active hold (WP-2220).
func (s *Service) prHasHeldIssue(ctx context.Context, pr *PullRequest, now time.Time) (bool, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM external_links el
		JOIN issues i ON i.id = el.issue_id
		WHERE el.kind = 'pull'
		  AND (el.url = ? OR (el.repo = ? COLLATE NOCASE AND el.number = ?))
		  AND i.hold_at IS NOT NULL
		  AND (i.hold_until IS NULL OR i.hold_until > ? OR i.hold_when != '')`,
		pr.URL, pr.Repo, pr.Number, now.UnixMilli()).Scan(&n)
	return n > 0, err
}

// doctorGreenDrafts flags open draft pull requests whose checks all pass and
// that have 0 unresolved findings or review comments while remaining unarmed
// for more than doctorGreenDraftIdle (>2h), excluding PRs explicitly marked
// parked or on-hold (WP-2220).
func (s *Service) doctorGreenDrafts(ctx context.Context, now time.Time, visible func(int64, string) (string, bool)) ([]CIFinding, error) {
	// #nosec G202 -- a fixed column list; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p
		WHERE p.state = 'draft' AND p.armed_at IS NULL AND p.superseded_at IS NULL AND p.outside = 0
		  AND p.ci_state = ? AND p.head_sha != '' AND p.ci_sha = p.head_sha
		ORDER BY coalesce(p.head_at, p.updated_at), p.id`, CIPassed)
	if err != nil {
		return nil, err
	}
	var prs []*PullRequest
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		prs = append(prs, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}

	var out []CIFinding
	for _, pr := range prs {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if _, ok := visible(pr.ForgeID, pr.Repo); !ok {
			continue
		}
		idleSince := pr.UpdatedAt
		if pr.headAt != nil {
			idleSince = *pr.headAt
		}
		idle := now.Sub(idleSince)
		if idle <= doctorGreenDraftIdle {
			continue
		}
		if conflict, _ := pr.mergeState(now); conflict {
			continue
		}
		if sameSHA(pr.gateSHA, pr.HeadSHA) && (pr.gateOpen > 0 || pr.GateState == "failed" || pr.GateState == "pending") {
			continue
		}
		if pr.gateOpen > 0 && pr.GateState == "failed" {
			continue
		}
		b, err := s.activeBabysit(ctx, s.db.R, pr.ID)
		if err != nil {
			return out, err
		}
		if isExplicitlyParkedDraft(pr, b) {
			continue
		}
		if held, err := s.prHasHeldIssue(ctx, pr, now); err != nil {
			return out, err
		} else if held {
			continue
		}
		if comments, err := s.reviewComments(ctx, s.db.R, pr.ID); err != nil {
			return out, err
		} else if slices.ContainsFunc(comments, func(rc *PRReviewComment) bool { return !rc.Dealt && !rc.Gone }) {
			continue
		}
		if _, going, err := s.auditGoingExceptFootprint(ctx, pr.ID); err != nil {
			return out, err
		} else if going {
			continue
		}
		if holds, _, err := s.auditHolds(ctx, pr.ID, 0); err != nil {
			return out, err
		} else if len(holds) > 0 {
			continue
		}
		out = append(out, CIFinding{
			Level: "warn",
			Kind:  "green_unarmed_draft",
			Repo:  pr.Repo,
			PR:    pr.Number,
			Title: fmt.Sprintf("%s#%d is a green unarmed draft (idle %s)", pr.Repo, pr.Number, ShortDuration(idle)),
			Detail: fmt.Sprintf("#%d %s: all checks passed on %s with 0 open findings or review comments, but it is still an unarmed draft.",
				pr.Number, clipLine(pr.Title, 100), short(pr.HeadSHA)),
			Next: fmt.Sprintf("wp pr merge %d --when-ready (or close / label it parked or on-hold)", pr.Number),
			URL:  pr.URL,
			Key:  fmt.Sprintf("green_unarmed_draft:%d:%s:%d", pr.ForgeID, strings.ToLower(pr.Repo), pr.Number),
		})
	}
	slices.SortStableFunc(out, func(a, b CIFinding) int {
		return stdcmp.Or(strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)), stdcmp.Compare(a.PR, b.PR))
	})
	return out, nil
}

// doctorPRChurn surfaces a deterministic WARN/PROBLEM finding in wp ci doctor
// for any open/draft pull request with an active Layer 1 review churn hold
// (file_churn, hunk_churn, heuristic-churn, or push_churn; WP-2232, WP-ADR170).
// Pure DB reads — zero forge or LLM calls.
func (s *Service) doctorPRChurn(ctx context.Context, visible func(int64, string) (string, bool)) ([]CIFinding, error) {
	// #nosec G202 -- a fixed column list; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p
		WHERE p.state IN ('open', 'draft') AND p.superseded_at IS NULL AND p.outside = 0
		ORDER BY p.repo COLLATE NOCASE, p.number`)
	if err != nil {
		return nil, err
	}
	var prs []*PullRequest
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		prs = append(prs, p)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}

	// One pull request whose history can't be read leaves only itself out:
	// the others' holds are still listed, and the step says how many it missed.
	var out []CIFinding
	var unread int
	var firstErr error
	for _, pr := range prs {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if _, ok := visible(pr.ForgeID, pr.Repo); !ok {
			continue
		}
		data, err := s.loadPRChurnData(ctx, pr)
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			s.log.WarnContext(ctx, "ci doctor: read a pull request's review churn", "repo", pr.Repo, "number", pr.Number, "err", err)
			unread++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !data.status.HoldActive || !data.status.Report.Tripped {
			continue
		}
		level, title, detail, next := prchurn.DoctorSummary(pr.Repo, pr.Number, pr.Title, data.status.Report)
		out = append(out, CIFinding{
			Level:  level,
			Kind:   "pr_churn",
			Repo:   pr.Repo,
			PR:     pr.Number,
			Title:  title,
			Detail: detail,
			Next:   next,
			URL:    pr.URL,
			Key:    fmt.Sprintf("pr_churn:%d:%s:%d", pr.ForgeID, strings.ToLower(pr.Repo), pr.Number),
		})
	}
	slices.SortStableFunc(out, func(a, b CIFinding) int {
		return stdcmp.Or(strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)), stdcmp.Compare(a.PR, b.PR))
	})
	if unread > 0 {
		return out, fmt.Errorf("%d pull request(s) couldn't be read: %w", unread, firstErr)
	}
	return out, nil
}

// doctorDuplicateIssuePRs flags any (repo, issue) pair that has 2+ non-stacked,
// non-superseded open/draft pull requests (WP-2511). Pure DB reads — zero forge
// or LLM calls.
func (s *Service) doctorDuplicateIssuePRs(ctx context.Context, visible func(int64, string) (string, bool)) ([]CIFinding, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT p.id, i.id, pj.key || '-' || i.number
		FROM (
			SELECT p2.id AS pid, el.issue_id FROM pull_requests p2
				JOIN external_links el ON el.url = p2.url AND el.kind = 'pull'
				WHERE p2.state IN ('open', 'draft') AND p2.superseded_at IS NULL AND p2.outside = 0
			UNION
			SELECT p2.id AS pid, el.issue_id FROM pull_requests p2
				JOIN external_links el ON el.number = p2.number AND el.repo = p2.repo COLLATE NOCASE AND el.kind = 'pull'
				LEFT JOIN forges f ON f.id = p2.forge_id
				WHERE p2.state IN ('open', 'draft') AND p2.superseded_at IS NULL AND p2.outside = 0
				  AND (el.url = '' OR coalesce(f.base_url, '') = '' OR instr(lower(el.url), lower(rtrim(f.base_url, '/')) || '/') = 1)
		) m
		JOIN pull_requests p ON p.id = m.pid
		JOIN issues i ON i.id = m.issue_id
		JOIN projects pj ON pj.id = i.project_id
		ORDER BY p.repo COLLATE NOCASE, i.id, p.number`)
	if err != nil {
		return nil, err
	}
	type linkRow struct {
		prID     int64
		issueID  int64
		issueKey string
	}
	var links []linkRow
	for rows.Next() {
		var r linkRow
		if err := rows.Scan(&r.prID, &r.issueID, &r.issueKey); err != nil {
			_ = rows.Close()
			return nil, err
		}
		links = append(links, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(links) == 0 {
		return nil, nil
	}

	prCache := map[int64]*PullRequest{}
	type groupKey struct {
		forgeID int64
		repo    string
		issueID int64
	}
	type groupVal struct {
		forgeID  int64
		repo     string
		issueKey string
		prs      []*PullRequest
		seenPR   map[int64]bool
	}
	groups := map[groupKey]*groupVal{}
	var order []groupKey
	for _, lr := range links {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		pr, ok := prCache[lr.prID]
		if !ok {
			var err error
			pr, err = s.prByID(ctx, s.db.R, lr.prID)
			if err != nil {
				if errors.Is(err, ErrNotFound) {
					continue
				}
				return nil, err
			}
			prCache[lr.prID] = pr
		}
		if _, ok := visible(pr.ForgeID, pr.Repo); !ok {
			continue
		}
		gk := groupKey{forgeID: pr.ForgeID, repo: strings.ToLower(pr.Repo), issueID: lr.issueID}
		gv := groups[gk]
		if gv == nil {
			gv = &groupVal{forgeID: pr.ForgeID, repo: pr.Repo, issueKey: lr.issueKey, seenPR: map[int64]bool{}}
			groups[gk] = gv
			order = append(order, gk)
		}
		if !gv.seenPR[pr.ID] {
			gv.seenPR[pr.ID] = true
			gv.prs = append(gv.prs, pr)
		}
	}

	stackCache := map[string]map[string]string{}
	var out []CIFinding
	for _, gk := range order {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		gv := groups[gk]
		if len(gv.prs) < 2 {
			continue
		}
		rk := ciRepoKey(gv.forgeID, gv.repo)
		headToBase, ok := stackCache[rk]
		if !ok {
			var err error
			headToBase, err = s.repoOpenStackMap(ctx, gv.forgeID, gv.repo)
			if err != nil {
				return out, err
			}
			stackCache[rk] = headToBase
		}
		dups := duplicateClusterPRs(gv.prs, headToBase)
		if len(dups) < 2 {
			continue
		}
		armedCount, babysitCount := 0, 0
		var nums []string
		var detailLines []string
		for _, pr := range dups {
			nums = append(nums, fmt.Sprintf("#%d", pr.Number))
			statusBits := []string{pr.State}
			if pr.ArmedAt != nil {
				armedCount++
				statusBits = append(statusBits, "armed")
			} else {
				statusBits = append(statusBits, "unarmed")
			}
			if b, berr := s.activeBabysit(ctx, s.db.R, pr.ID); berr == nil && b != nil &&
				(b.State == BabysitWorking || b.State == BabysitWatching || b.State == BabysitWaitingReview || b.State == BabysitReady || b.State == BabysitResting) {
				babysitCount++
				statusBits = append(statusBits, "babysit:"+b.State)
			}
			detailLines = append(detailLines, fmt.Sprintf("#%d (%s, %s): %s", pr.Number, cmp(pr.HeadRef, "unknown"), strings.Join(statusBits, ", "), clipLine(pr.Title, 90)))
		}
		level := "warn"
		if armedCount >= 2 || babysitCount >= 2 {
			level = "problem"
		}
		extra := ""
		switch {
		case armedCount >= 2 && babysitCount >= 2:
			extra = fmt.Sprintf("; %d armed, %d actively babysat", armedCount, babysitCount)
		case armedCount >= 2:
			extra = fmt.Sprintf("; %d armed", armedCount)
		case babysitCount >= 2:
			extra = fmt.Sprintf("; %d actively babysat", babysitCount)
		}
		oldest, newest := dups[0], dups[len(dups)-1]
		out = append(out, CIFinding{
			Level:  level,
			Kind:   "duplicate_issue_prs",
			Repo:   gv.repo,
			PR:     oldest.Number,
			Title:  fmt.Sprintf("%s: %s has %d duplicate open PRs (%s%s)", gv.repo, gv.issueKey, len(dups), strings.Join(nums, ", "), extra),
			Detail: strings.Join(detailLines, "\n"),
			Next:   fmt.Sprintf("wp pr supersede %d --by %d (or close the redundant PR)", oldest.Number, newest.Number),
			URL:    newest.URL,
			Key:    fmt.Sprintf("duplicate_issue_prs:%d:%s:%s", gv.forgeID, strings.ToLower(gv.repo), gv.issueKey),
		})
	}
	slices.SortStableFunc(out, func(a, b CIFinding) int {
		return stdcmp.Or(strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)), stdcmp.Compare(a.PR, b.PR))
	})
	return out, nil
}

// doctorRenumberClashes flags open/draft non-superseded pull requests where
// numbering.Plan skipped renumbering identically-suffixed numbered files on
// the PR's current head (WP-2512). Pure DB reads — zero forge calls.
func (s *Service) doctorRenumberClashes(ctx context.Context, visible func(int64, string) (string, bool)) ([]CIFinding, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.id, e.body, e.ext_id FROM pull_requests p
		JOIN pr_events e ON e.pr_id = p.id
		WHERE p.state IN ('open', 'draft') AND p.superseded_at IS NULL AND p.outside = 0
		  AND p.head_sha != '' AND e.kind = 'renumber_clash' AND e.own = 1 AND e.sha = p.head_sha
		ORDER BY p.repo COLLATE NOCASE, p.number, e.id DESC`)
	if err != nil {
		return nil, err
	}
	type item struct {
		prID  int64
		body  string
		extID string
	}
	var items []item
	seen := map[int64]bool{}
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.prID, &it.body, &it.extID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !seen[it.prID] {
			seen[it.prID] = true
			items = append(items, it)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	var out []CIFinding
	for _, it := range items {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		pr, err := s.prByID(ctx, s.db.R, it.prID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return out, err
		}
		if _, ok := visible(pr.ForgeID, pr.Repo); !ok {
			continue
		}
		// Parse targets from ext_id ("renumber_clash:<sha>:<file>:<#N|base>,...").
		// A clash remains active if it is vs base, or if any referenced #N is
		// still open/draft (non-superseded) OR already merged onto the base
		// (meaning its identically-suffixed migration is now on base; WP-2512).
		hasBase := false
		var openBy, mergedBy int
		var anyPRTarget bool
		if rest, ok := strings.CutPrefix(it.extID, "renumber_clash:"+pr.HeadSHA+":"); ok && rest != "" {
			for part := range strings.SplitSeq(rest, ",") {
				idx := strings.LastIndexByte(part, ':')
				if idx < 0 {
					continue
				}
				target := part[idx+1:]
				if target == "base" {
					hasBase = true
					continue
				}
				if numStr, ok := strings.CutPrefix(target, "#"); ok {
					if num, nerr := strconv.Atoi(numStr); nerr == nil && num > 0 {
						anyPRTarget = true
						var st string
						if qerr := s.db.R.QueryRowContext(ctx, `SELECT state FROM pull_requests
							WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND number = ? AND state IN ('open', 'draft', 'merged') AND superseded_at IS NULL
							ORDER BY id DESC LIMIT 1`,
							pr.ForgeID, pr.Repo, num).Scan(&st); qerr == nil {
							switch st {
							case "open", "draft":
								if openBy == 0 {
									openBy = num
								}
							case "merged":
								if mergedBy == 0 {
									mergedBy = num
								}
							}
						}
					}
				}
			}
		}
		if anyPRTarget && !hasBase && openBy == 0 && mergedBy == 0 {
			continue
		}
		level := "warn"
		if pr.ArmedAt != nil {
			level = "problem"
		}
		next := fmt.Sprintf("check duplicate numbered file on %s#%d and remove or rename it", pr.Repo, pr.Number)
		switch {
		case openBy > 0:
			next = fmt.Sprintf("wp pr supersede %d --by %d (or rename the migration if distinct work)", pr.Number, openBy)
		case mergedBy > 0:
			next = fmt.Sprintf("#%d already merged onto %s; remove or rename the duplicate migration on #%d (or wp pr supersede %d --by %d)", mergedBy, cmp(pr.BaseRef, "base"), pr.Number, pr.Number, mergedBy)
		}
		out = append(out, CIFinding{
			Level:  level,
			Kind:   "renumber_duplicate_suffix",
			Repo:   pr.Repo,
			PR:     pr.Number,
			Title:  fmt.Sprintf("%s#%d has duplicate-suffix numbered file(s) not auto-renumbered", pr.Repo, pr.Number),
			Detail: fmt.Sprintf("#%d %s: %s", pr.Number, clipLine(pr.Title, 90), clipLine(it.body, 180)),
			Next:   next,
			URL:    pr.URL,
			Key:    fmt.Sprintf("renumber_duplicate_suffix:%d:%s:%d", pr.ForgeID, strings.ToLower(pr.Repo), pr.Number),
		})
	}
	slices.SortStableFunc(out, func(a, b CIFinding) int {
		return stdcmp.Or(strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)), stdcmp.Compare(a.PR, b.PR))
	})
	return out, nil
}

// supersededCommentRE matches explicit statements that a pull request is
// superseded by another pull request #M (optionally qualified with owner/repo).
var supersededCommentRE = lazyre.New(`(?i)\bsupersed(?:ed|ing)\s+(?:this\s+(?:pr|pull\s+request)\s+)?(?:by|with)\s+(?:(?:pr|pull\s+request)\s+)?(?:([a-z0-9._-]+/[a-z0-9._-]+))?#(\d+)\b`)

// supersededNegateRE rejects negated or conditional statements preceding
// "superseded by #M" on the same line (e.g. "not superseded by #819",
// "if superseded by #819").
var supersededNegateRE = lazyre.New(`(?i)\b(?:not|never|isnt|arent|wont|dont|if|unless|whether|would|could|might|should)\b|n't\b`)

type supersededCommentRef struct {
	repo   string
	number int
}

// formatCanonicalSupersededNote renders a sanitized, prose-free superseded
// marker suitable for storing in pr_events.body when comment ingest blanks
// raw prose from commenters outside forge_people (WP-2513).
func formatCanonicalSupersededNote(ref supersededCommentRef) string {
	if ref.repo != "" {
		return fmt.Sprintf("Superseded by %s#%d.", ref.repo, ref.number)
	}
	return fmt.Sprintf("Superseded by #%d.", ref.number)
}

// extractSupersededRef parses a comment body for a non-negated, non-quoted,
// non-code-fenced statement that the PR is superseded by #M.
func extractSupersededRef(body string) (supersededCommentRef, bool) {
	var fenceChar byte
	fenceLen := 0
	for rawLine := range strings.SplitSeq(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if len(line) >= 3 && (line[0] == '`' || line[0] == '~') {
			ch := line[0]
			n := 0
			for n < len(line) && line[n] == ch {
				n++
			}
			if n >= 3 {
				if fenceLen == 0 {
					fenceChar, fenceLen = ch, n
					continue
				}
				if ch == fenceChar && n >= fenceLen && strings.TrimSpace(line[n:]) == "" {
					fenceChar, fenceLen = 0, 0
					continue
				}
			}
		}
		if fenceLen > 0 || line == "" || strings.HasPrefix(line, ">") {
			continue
		}
		if strings.HasSuffix(line, "?") {
			continue
		}
		loc := supersededCommentRE.FindStringSubmatchIndex(line)
		if loc == nil {
			continue
		}
		prefix := line[:loc[0]]
		if supersededNegateRE.MatchString(prefix) {
			continue
		}
		repo := ""
		if loc[2] >= 0 && loc[3] >= 0 {
			repo = line[loc[2]:loc[3]]
		}
		num, err := strconv.Atoi(line[loc[4]:loc[5]])
		if err != nil || num <= 0 {
			continue
		}
		return supersededCommentRef{repo: repo, number: num}, true
	}
	return supersededCommentRef{}, false
}

// isTrustedSupersedeCommenter reports whether a comment event on pr was written
// by a trusted internal account (Waypoint itself, a non-disabled forge_people
// member, a configured forge agent account, an active project editor/owner, a
// trusted bot login, or the PR's own non-outside non-fork author). Outside and
// mirror-relayed commenters are never trusted (WP-2513).
func (s *Service) isTrustedSupersedeCommenter(ctx context.Context, f *Forge, projectID int64, pr *PullRequest, actor string, own bool) (bool, error) {
	if own {
		return true, nil
	}
	actor = strings.TrimSpace(actor)
	if actor == "" || f == nil {
		return false, nil
	}
	if f.MirrorAccount != "" && strings.EqualFold(actor, f.MirrorAccount) {
		return false, nil
	}
	kind, _, err := s.forgeAccountErr(ctx, s.db.R, f, actor)
	if err != nil {
		return false, err
	}
	switch kind {
	case forgeLoginAgentAcct:
		return true, nil
	case forgeLoginPerson:
		var disabled bool
		err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(u.disabled, 0) FROM forge_people fp JOIN users u ON u.id = fp.user_id WHERE fp.forge_id = ? AND fp.login = ?`,
			f.ID, actor).Scan(&disabled)
		if err == nil && !disabled {
			return true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	if projectID != 0 {
		if mid, err := s.memberByForgeAuthor(ctx, projectID, actor); err != nil {
			return false, err
		} else if mid != 0 {
			return true, nil
		}
	}
	if isTrustedBotLogin(actor) {
		return true, nil
	}
	if !pr.Outside && (pr.headRepo == "" || strings.EqualFold(pr.headRepo, pr.Repo)) {
		prAuthor := strings.TrimSpace(cmp(pr.forgeAuthor, pr.Author))
		if prAuthor != "" && strings.EqualFold(actor, prAuthor) {
			return true, nil
		}
	}
	return false, nil
}

// doctorUnclosedSupersededPRs flags open/draft armed pull requests that are not
// marked superseded_at yet have a trusted-author comment stating the PR is
// superseded by an existing open, draft, or merged #M (WP-2513). Never closes
// PRs automatically; surfaces an actionable wp pr supersede command. Pure DB
// reads — zero forge or LLM calls.
func (s *Service) doctorUnclosedSupersededPRs(ctx context.Context, visible func(int64, string) (string, bool)) ([]CIFinding, error) {
	// #nosec G202 -- a fixed column list; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p
		WHERE p.state IN ('open', 'draft') AND p.armed_at IS NOT NULL AND p.superseded_at IS NULL AND p.outside = 0
		ORDER BY p.repo COLLATE NOCASE, p.number`)
	if err != nil {
		return nil, err
	}
	var prs []*PullRequest
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		prs = append(prs, p)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(prs) == 0 {
		return nil, nil
	}

	forgeCache := map[int64]*Forge{}
	projectCache := map[string]int64{}
	var out []CIFinding
	for _, pr := range prs {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if _, ok := visible(pr.ForgeID, pr.Repo); !ok {
			continue
		}
		f, ok := forgeCache[pr.ForgeID]
		if !ok {
			got, ferr := s.forgeByID(ctx, pr.ForgeID)
			if ferr != nil {
				if errors.Is(ferr, ErrNotFound) {
					forgeCache[pr.ForgeID] = nil
					continue
				}
				return out, ferr
			}
			f = got
			forgeCache[pr.ForgeID] = f
		}
		if f == nil {
			continue
		}
		rk := ciRepoKey(pr.ForgeID, pr.Repo)
		projectID, ok := projectCache[rk]
		if !ok {
			if pid, perr := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo); perr == nil {
				projectID = pid
			}
			projectCache[rk] = projectID
		}
		evRows, err := s.db.R.QueryContext(ctx, `SELECT actor, own, body FROM pr_events
			WHERE pr_id = ? AND kind = 'commented' AND body != ''
			ORDER BY created_at DESC, id DESC`, pr.ID)
		if err != nil {
			return out, err
		}
		type evItem struct {
			actor string
			own   bool
			body  string
		}
		var comments []evItem
		for evRows.Next() {
			var it evItem
			var ownInt int
			if err := evRows.Scan(&it.actor, &ownInt, &it.body); err != nil {
				_ = evRows.Close()
				return out, err
			}
			it.own = ownInt != 0
			comments = append(comments, it)
		}
		if err := evRows.Err(); err != nil {
			_ = evRows.Close()
			return out, err
		}
		_ = evRows.Close()

		for _, c := range comments {
			ref, ok := extractSupersededRef(c.body)
			if !ok {
				continue
			}
			trusted, err := s.isTrustedSupersedeCommenter(ctx, f, projectID, pr, c.actor, c.own)
			if err != nil {
				return out, err
			}
			if !trusted {
				continue
			}
			targetRepo := cmp(ref.repo, pr.Repo)
			if strings.EqualFold(targetRepo, pr.Repo) && ref.number == pr.Number {
				continue
			}
			var targetState string
			if err := s.db.R.QueryRowContext(ctx, `SELECT state FROM pull_requests
				WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND number = ? AND state IN ('open', 'draft', 'merged') AND superseded_at IS NULL
				ORDER BY id DESC LIMIT 1`,
				pr.ForgeID, targetRepo, ref.number).Scan(&targetState); err != nil {
				continue
			}
			targetRef := fmt.Sprintf("#%d", ref.number)
			targetArg := strconv.Itoa(ref.number)
			if !strings.EqualFold(targetRepo, pr.Repo) {
				targetRef = fmt.Sprintf("%s#%d", targetRepo, ref.number)
				targetArg = targetRef
			}
			who := cmp(strings.TrimSpace(c.actor), "Waypoint")
			out = append(out, CIFinding{
				Level: "problem",
				Kind:  "unclosed_superseded_pr",
				Repo:  pr.Repo,
				PR:    pr.Number,
				Title: fmt.Sprintf("%s#%d is still open and armed despite a superseded comment naming %s", pr.Repo, pr.Number, targetRef),
				Detail: fmt.Sprintf("#%d %s: %s commented %q, and %s is %s, yet #%d is not marked superseded and remains armed.",
					pr.Number, clipLine(pr.Title, 90), who, clipLine(c.body, 140), targetRef, targetState, pr.Number),
				Next: fmt.Sprintf("wp pr supersede %d --by %s", pr.Number, targetArg),
				URL:  pr.URL,
				Key:  fmt.Sprintf("unclosed_superseded_pr:%d:%s:%d", pr.ForgeID, strings.ToLower(pr.Repo), pr.Number),
			})
			break
		}
	}
	slices.SortStableFunc(out, func(a, b CIFinding) int {
		return stdcmp.Or(strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)), stdcmp.Compare(a.PR, b.PR))
	})
	return out, nil
}
