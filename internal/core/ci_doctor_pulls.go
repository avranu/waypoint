package core

import (
	stdcmp "cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/prchurn"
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
			key:  fmt.Sprintf("green_unarmed_draft:%s:%d", strings.ToLower(pr.Repo), pr.Number),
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
			key:    fmt.Sprintf("pr_churn:%s:%d", strings.ToLower(pr.Repo), pr.Number),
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
