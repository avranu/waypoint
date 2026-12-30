package core

import (
	stdcmp "cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// doctorAuditHoldSlow is how long an armed pull request may wait on an active
// PR or footprint audit for its current head before wp ci doctor warns about it
// (WP-2380).
const doctorAuditHoldSlow = 90 * time.Minute

type doctorStackKey struct {
	forgeID int64
	repo    string
	baseRef string
}

type doctorActiveAuditRow struct {
	id        int64
	purpose   string
	status    string
	ref       string
	toSHA     string
	createdAt int64
	retries   int
	retryAt   int64 // ms; 0 when no retry is scheduled
}

// doctorVerifyAuditHolds inspects open/draft armed pull requests via pure DB
// reads and surfaces:
//  1. `verify_audit_exhausted` (problem): an armed PR with unverified
//     agent-marked fixes whose verifying follow-up audit asks for a person:
//     its retries are exhausted, or an outage outlasted the first few.
//  2. `audit_hold_slow` (warn): an armed PR waiting at least doctorAuditHoldSlow
//     on an active PR or footprint audit for its current head.
//
// Strictly read-only: zero forge or LLM calls (WP-2380).
func (s *Service) doctorVerifyAuditHolds(ctx context.Context, now time.Time, visible func(int64, string) (string, bool)) ([]CIFinding, error) {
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
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if len(prs) == 0 {
		return nil, nil
	}

	stackedByBranch, err := s.doctorOpenPRStacks(ctx)
	if err != nil {
		return nil, err
	}

	var out []CIFinding
	var unread int
	var firstErr error
	recordErr := func(pr *PullRequest, what string, err error) {
		s.log.WarnContext(ctx, "ci doctor: read a pull request's audit hold state", "what", what, "repo", pr.Repo, "number", pr.Number, "err", err)
		unread++
		if firstErr == nil {
			firstErr = err
		}
	}

	for _, pr := range prs {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if _, ok := visible(pr.ForgeID, pr.Repo); !ok {
			continue
		}
		if pr.HeadSHA == "" {
			continue
		}

		needed, maxDecidedAt, err := s.unverifiedFollowUpInfo(ctx, pr)
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			recordErr(pr, "read unverified follow-up audit state", err)
		} else if needed {
			if plan, ok := s.verifyRetryPlanFor(ctx, pr); ok && plan.asks {
				retryWord := "retries"
				if plan.retries == 1 {
					retryWord = "retry"
				}
				until := "merge is held until a person intervenes or reruns it."
				if note := s.verifyingRetryNote(ctx, pr, plan, maxDecidedAt); note != "" {
					until = "merge is held until a retry succeeds or a person intervenes: " + note + "."
				}
				detail := fmt.Sprintf("Verifying follow-up audit #%d %s after %d automatic %s; %s",
					plan.auditID, plan.endedWhy(), plan.retries, retryWord, until)
				if stacked := doctorStackedNote(pr, stackedByBranch); stacked != "" {
					detail += " " + stacked
				}
				out = append(out, CIFinding{
					Level:  "problem",
					Kind:   "verify_audit_exhausted",
					Repo:   pr.Repo,
					PR:     pr.Number,
					Title:  fmt.Sprintf("%s #%d is stuck on an exhausted verifying follow-up audit", pr.Repo, pr.Number),
					Detail: detail,
					Next:   fmt.Sprintf("wp pr show %d -p %s && wp audit show %d", pr.Number, pr.Repo, plan.auditID),
					URL:    pr.URL,
					Key:    fmt.Sprintf("verify_audit_exhausted:%d:%s:%d", pr.ForgeID, strings.ToLower(pr.Repo), pr.Number),
				})
				continue
			}
		}

		heads, err := s.sameChangeHeads(ctx, pr)
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			recordErr(pr, "read pull request same-change heads", err)
			continue
		}
		active, err := s.doctorActivePRAudits(ctx, pr.ID)
		if err != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			recordErr(pr, "read active pull request audits", err)
			continue
		}
		for _, a := range active {
			if a.createdAt <= 0 {
				continue
			}
			target := strings.TrimSpace(a.toSHA)
			if target == "" {
				target = strings.TrimSpace(a.ref)
			}
			if target == "" || !slices.ContainsFunc(heads, func(h string) bool { return kernel.SameSHA(target, h) }) {
				continue
			}
			age := now.Sub(time.UnixMilli(a.createdAt))
			if age < doctorAuditHoldSlow {
				continue
			}
			label := "PR"
			if a.purpose == AuditFootprint {
				label = "footprint"
			}
			detail := fmt.Sprintf("%s audit #%d has been %s for %s.",
				strings.ToUpper(label[:1])+label[1:], a.id, a.status, ShortDuration(age))
			// The age is the pull request's hold, retries included; say when
			// the audit is only waiting out a scheduled retry, so a backoff
			// that is going to plan reads apart from one stuck for good.
			if retryAt := time.UnixMilli(a.retryAt); a.status == AuditQueued && a.retryAt > 0 && retryAt.After(now) {
				detail += fmt.Sprintf(" It is waiting on retry %d, scheduled in %s.", a.retries, ShortDuration(retryAt.Sub(now)))
			} else if a.retries > 0 {
				// retries counts the passes that ended without an answer;
				// the audit is queued for, or running, the next one.
				detail += fmt.Sprintf(" It is on pass %d of its chain: %d ended without an answer.", a.retries+1, a.retries)
			}
			if stacked := doctorStackedNote(pr, stackedByBranch); stacked != "" {
				detail += " " + stacked
			}
			out = append(out, CIFinding{
				Level:  "warn",
				Kind:   "audit_hold_slow",
				Repo:   pr.Repo,
				PR:     pr.Number,
				Title:  fmt.Sprintf("%s #%d has waited %s on %s audit #%d", pr.Repo, pr.Number, ShortDuration(age), label, a.id),
				Detail: detail,
				Next:   fmt.Sprintf("wp audit show %d", a.id),
				URL:    pr.URL,
				Key:    fmt.Sprintf("audit_hold_slow:%d:%s:%d:%d", pr.ForgeID, strings.ToLower(pr.Repo), pr.Number, a.id),
			})
		}
	}

	slices.SortStableFunc(out, func(a, b CIFinding) int {
		return stdcmp.Or(
			strings.Compare(strings.ToLower(a.Repo), strings.ToLower(b.Repo)),
			stdcmp.Compare(a.PR, b.PR),
			strings.Compare(a.Kind, b.Kind),
			strings.Compare(a.Key, b.Key),
		)
	})
	if unread > 0 {
		return out, fmt.Errorf("%d pull request(s) couldn't be read: %w", unread, firstErr)
	}
	return out, nil
}

// doctorOpenPRStacks indexes open/draft non-superseded pull request numbers by
// (forge_id, lower(repo), base_ref) so stuck-PR findings can note stacked PRs.
func (s *Service) doctorOpenPRStacks(ctx context.Context) (map[doctorStackKey][]int, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT forge_id, repo, base_ref, number FROM pull_requests
		WHERE state IN ('open', 'draft') AND superseded_at IS NULL AND outside = 0 AND base_ref != ''
		ORDER BY number`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[doctorStackKey][]int{}
	for rows.Next() {
		var forgeID int64
		var repo, baseRef string
		var num int
		if err := rows.Scan(&forgeID, &repo, &baseRef, &num); err != nil {
			return nil, err
		}
		k := doctorStackKey{forgeID: forgeID, repo: strings.ToLower(repo), baseRef: baseRef}
		out[k] = append(out[k], num)
	}
	return out, rows.Err()
}

// doctorActivePRAudits reads queued/running PR and footprint audits for prID.
func (s *Service) doctorActivePRAudits(ctx context.Context, prID int64) ([]doctorActiveAuditRow, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, purpose, status, ref, to_sha, created_at, retries, coalesce(retry_at, 0) FROM code_audits
		WHERE pr_id = ? AND purpose IN ('', ?) AND status IN (?, ?) AND requeued_as IS NULL
		ORDER BY id`, prID, AuditFootprint, AuditQueued, AuditRunning)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []doctorActiveAuditRow
	for rows.Next() {
		var r doctorActiveAuditRow
		if err := rows.Scan(&r.id, &r.purpose, &r.status, &r.ref, &r.toSHA, &r.createdAt, &r.retries, &r.retryAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func doctorStackedNote(pr *PullRequest, stacked map[doctorStackKey][]int) string {
	if pr.HeadRef == "" {
		return ""
	}
	nums := stacked[doctorStackKey{forgeID: pr.ForgeID, repo: strings.ToLower(pr.Repo), baseRef: pr.HeadRef}]
	var blocked []string
	for _, n := range nums {
		if n != pr.Number {
			blocked = append(blocked, fmt.Sprintf("#%d", n))
		}
	}
	if len(blocked) == 0 {
		return ""
	}
	if len(blocked) == 1 {
		return fmt.Sprintf("Blocks stacked PR %s on %s.", blocked[0], pr.HeadRef)
	}
	return fmt.Sprintf("Blocks stacked PRs %s on %s.", strings.Join(blocked, ", "), pr.HeadRef)
}
