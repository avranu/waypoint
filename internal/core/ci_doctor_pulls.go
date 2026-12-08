package core

import (
	stdcmp "cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// doctorGreenDraftIdle is how long a green, clean, unarmed draft pull request
// may sit idle before wp ci doctor flags it (WP-2220).
const doctorGreenDraftIdle = 2 * time.Hour

// doctorUnarmedGreenIdle is how long an open, own-repo, green, clean, unarmed
// pull request may sit idle before wp ci doctor notes it as info (WP-2240).
const doctorUnarmedGreenIdle = 2 * time.Hour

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

// isExplicitlyParkedDraft reports whether a pull request is explicitly marked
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

// prHasHeldOutsideComment reports whether pr has any held outside review
// comments awaiting a person's approval (WP-ADR14, WP-2240).
func (s *Service) prHasHeldOutsideComment(ctx context.Context, prID int64) (bool, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM outside_pr_text WHERE pr_id = ? AND kind != 'pull' AND state = 'held'`, prID).Scan(&n)
	return n > 0, err
}

// prCleanForDoctor reports whether pr has no merge conflict, failed/pending
// review gate, explicit park/hold, open review comments (including held
// outside comments), running audit, or blocking audit findings. Pure DB reads.
func (s *Service) prCleanForDoctor(ctx context.Context, pr *PullRequest, now time.Time) (bool, error) {
	if conflict, _ := pr.mergeState(now); conflict {
		return false, nil
	}
	if sameSHA(pr.gateSHA, pr.HeadSHA) && (pr.gateOpen > 0 || pr.GateState == "failed" || pr.GateState == "pending") {
		return false, nil
	}
	if pr.gateOpen > 0 && pr.GateState == "failed" {
		return false, nil
	}
	b, err := s.activeBabysit(ctx, s.db.R, pr.ID)
	if err != nil {
		return false, err
	}
	if isExplicitlyParkedDraft(pr, b) {
		return false, nil
	}
	if held, err := s.prHasHeldIssue(ctx, pr, now); err != nil || held {
		return false, err
	}
	if comments, err := s.reviewComments(ctx, s.db.R, pr.ID); err != nil {
		return false, err
	} else if slices.ContainsFunc(comments, func(rc *PRReviewComment) bool { return !rc.Dealt && !rc.Gone }) {
		return false, nil
	}
	if heldOutside, err := s.prHasHeldOutsideComment(ctx, pr.ID); err != nil || heldOutside {
		return false, err
	}
	if _, going, err := s.auditGoingExceptFootprint(ctx, pr.ID); err != nil || going {
		return false, err
	}
	if holds, _, err := s.auditHolds(ctx, pr.ID, 0); err != nil || len(holds) > 0 {
		return false, err
	}
	return true, nil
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
		if clean, err := s.prCleanForDoctor(ctx, pr, now); err != nil {
			return out, err
		} else if !clean {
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
			key:  fmt.Sprintf("green_unarmed_draft:%s:%d", strings.ToLower(pr.Repo), pr.Number),
		})
	}
	slices.SortStableFunc(out, func(a, b CIFinding) int {
		return stdcmp.Or(strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)), stdcmp.Compare(a.PR, b.PR))
	})
	return out, nil
}

// doctorUnarmedGreenPRs emits strictly read-only info findings for own-repo,
// non-draft, unarmed pull requests whose checks pass on the current head with
// 0 open review comments or blocking audit findings after sitting idle for at
// least doctorUnarmedGreenIdle (>=2h). Never arms, merges, or notifies
// (WP-2240, WP-ADR166, WP-ADR14, WP-ADR11).
func (s *Service) doctorUnarmedGreenPRs(ctx context.Context, now time.Time, visible func(int64, string) (string, bool)) ([]CIFinding, error) {
	// #nosec G202 -- a fixed column list; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p
		WHERE p.state = 'open' AND p.armed_at IS NULL AND p.superseded_at IS NULL
		  AND p.outside = 0 AND (p.head_repo = '' OR p.head_repo = p.repo COLLATE NOCASE)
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
		if idle < doctorUnarmedGreenIdle {
			continue
		}
		if clean, err := s.prCleanForDoctor(ctx, pr, now); err != nil {
			return out, err
		} else if !clean {
			continue
		}
		out = append(out, CIFinding{
			Level: "info",
			Kind:  "unarmed_green_pr",
			Repo:  pr.Repo,
			PR:    pr.Number,
			Title: fmt.Sprintf("%s#%d is an unarmed green pull request (idle %s)", pr.Repo, pr.Number, ShortDuration(idle)),
			Detail: fmt.Sprintf("#%d %s: checks passed on %s with 0 open review comments or blocking audit findings, idle %s and unarmed (read-only notice; never auto-armed).",
				pr.Number, clipLine(pr.Title, 100), short(pr.HeadSHA), ShortDuration(idle)),
			Next: fmt.Sprintf("wp pr show %d --repo %s (arm manually with wp pr merge %d --repo %s --when-ready if ready)", pr.Number, pr.Repo, pr.Number, pr.Repo),
			URL:  pr.URL,
			key:  fmt.Sprintf("unarmed_green_pr:%s:%d", strings.ToLower(pr.Repo), pr.Number),
		})
	}
	slices.SortStableFunc(out, func(a, b CIFinding) int {
		return stdcmp.Or(strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)), stdcmp.Compare(a.PR, b.PR))
	})
	return out, nil
}
