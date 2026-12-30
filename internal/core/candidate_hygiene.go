package core

import (
	"context"
	"encoding/json"
	"strings"
)

// candFailDescPrefix matches the synthetic commit status description posted
// onto a PR's HeadSHA when a merge-line candidate fails and is ejected
// (merge_line.go:1587).
const candFailDescPrefix = "failed on the merge line's candidate "

// isMergeQueueCandidateCheck reports whether failed check c was mirrored onto
// the PR head from an ended merge-queue candidate run (WP-2953, WP-2999).
func isMergeQueueCandidateCheck(c PRCheck) bool {
	return strings.HasPrefix(c.Description, candFailDescPrefix)
}

// allFailedMergeQueueCandidatePush reports whether failedChecks is non-empty
// and every check in it came solely from a merge-queue candidate run.
func allFailedMergeQueueCandidatePush(failedChecks []PRCheck) bool {
	if len(failedChecks) == 0 {
		return false
	}
	for _, c := range failedChecks {
		if !isMergeQueueCandidateCheck(c) {
			return false
		}
	}
	return true
}

// obsoleteCandidateBaseSHA reports whether pr's base branch tip has moved past
// the recorded base_sha of the latest failed merge-queue candidate for
// pr.HeadSHA in queue_stacks. Returns (baseSHA, true, nil) only when a concrete
// failed queue_stacks row matches pr.HeadSHA AND current base tip differs from
// that recorded base_sha, so a PR's own branch failure or current-base
// candidate failure is never mistaken for an obsolete candidate (WP-2953, WP-2999).
func (s *Service) obsoleteCandidateBaseSHA(ctx context.Context, pr *PullRequest, tip string) (string, bool, error) {
	if pr == nil || tip == "" || pr.BaseRef == "" {
		return "", false, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT pr_id, base_sha, heads FROM queue_stacks
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND state = ?
		ORDER BY id DESC LIMIT 20`, pr.ForgeID, pr.Repo, pr.BaseRef, stackFailed)
	if err != nil {
		return "", false, err
	}
	defer rows.Close()
	for rows.Next() {
		var rowPRID int64
		var baseSHA, headsRaw string
		if err := rows.Scan(&rowPRID, &baseSHA, &headsRaw); err != nil {
			return "", false, err
		}
		var heads []stackHead
		matched := false
		if json.Unmarshal([]byte(headsRaw), &heads) == nil && len(heads) > 0 {
			for _, h := range heads {
				if h.PRID == pr.ID && sameSHA(h.SHA, pr.HeadSHA) {
					matched = true
					break
				}
			}
		} else if rowPRID == pr.ID {
			matched = true
		}
		if !matched {
			continue
		}
		if baseSHA == "" || sameSHA(baseSHA, tip) {
			return "", false, nil
		}
		return baseSHA, true, nil
	}
	if err := rows.Err(); err != nil {
		return "", false, err
	}
	return "", false, nil
}

// baseTipForPR reads the current base branch tip SHA for pr from the forge
// (empty if unavailable).
func (s *Service) baseTipForPR(ctx context.Context, pr *PullRequest) string {
	if pr == nil || pr.BaseRef == "" {
		return ""
	}
	if tip, _, err := s.baseBranchTip(ctx, pr); err == nil && tip != "" {
		return tip
	}
	return ""
}

// prFailedPRChecks returns the failed PRCheck rows for pr.
func (s *Service) prFailedPRChecks(ctx context.Context, pr *PullRequest) ([]PRCheck, error) {
	checks, err := s.prChecks(ctx, pr)
	if err != nil {
		return nil, err
	}
	var failed []PRCheck
	for _, c := range checks {
		if c.State == CheckFailed {
			failed = append(failed, c)
		}
	}
	return failed, nil
}

// prObsoleteCandidateOnly reports whether every failed check on pr is a
// merge-queue candidate failure AND pr's base branch tip has moved past the
// candidate's base_sha.
func (s *Service) prObsoleteCandidateOnly(ctx context.Context, pr *PullRequest, failedChecks []PRCheck) (string, bool) {
	if !allFailedMergeQueueCandidatePush(failedChecks) {
		return "", false
	}
	tip := s.baseTipForPR(ctx, pr)
	if tip == "" {
		return "", false
	}
	oldBase, obsolete, err := s.obsoleteCandidateBaseSHA(ctx, pr, tip)
	if err != nil || !obsolete {
		return "", false
	}
	return oldBase, true
}

// dropObsoleteCandidateChecks removes synthetic merge-line candidate (push)
// failure statuses from checks when the matching (pull_request) check passed on
// the same head AND the PR's base branch tip has moved past the failed
// candidate's base_sha (WP-2975, WP-2999). Genuine (pull_request) failures,
// current-base candidate failures, and non-PR main push failures are preserved.
func (s *Service) dropObsoleteCandidateChecks(ctx context.Context, forgeID int64, repo, sha string, checks []CommitCheck) []CommitCheck {
	if len(checks) == 0 || sha == "" {
		return checks
	}
	hasCandidatePushFail := false
	prPassed := map[string]bool{}
	for _, c := range checks {
		if job, ok := jobOf(c.Name); ok {
			if c.State == CheckSuccess && strings.HasSuffix(c.Name, " (pull_request)") {
				prPassed[job] = true
			}
			if c.State == CheckFailed && strings.HasPrefix(c.Description, candFailDescPrefix) {
				hasCandidatePushFail = true
			}
		}
	}
	if !hasCandidatePushFail || len(prPassed) == 0 {
		return checks
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, forge_id, repo, number, base_ref, head_sha FROM pull_requests
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND head_sha = ? AND state IN ('open', 'draft') AND outside = 0`,
		forgeID, repo, sha)
	if err != nil {
		return checks
	}
	var prs []*PullRequest
	for rows.Next() {
		p := &PullRequest{}
		if rows.Scan(&p.ID, &p.ForgeID, &p.Repo, &p.Number, &p.BaseRef, &p.HeadSHA) == nil {
			prs = append(prs, p)
		}
	}
	_ = rows.Close()
	if len(prs) == 0 {
		return checks
	}
	anyObsolete := false
	var obsoleteBase, currentTip string
	for _, pr := range prs {
		tip := s.baseTipForPR(ctx, pr)
		if tip == "" {
			continue
		}
		if oldBase, obs, err := s.obsoleteCandidateBaseSHA(ctx, pr, tip); err == nil && obs {
			anyObsolete = true
			obsoleteBase, currentTip = oldBase, tip
			break
		}
	}
	if !anyObsolete {
		return checks
	}
	out := make([]CommitCheck, 0, len(checks))
	var dropped []string
	for _, c := range checks {
		if job, ok := jobOf(c.Name); ok && c.State == CheckFailed && strings.HasPrefix(c.Description, candFailDescPrefix) && prPassed[job] {
			dropped = append(dropped, c.Name)
			continue
		}
		out = append(out, c)
	}
	if len(dropped) > 0 {
		s.log.InfoContext(ctx, "dropped obsolete merge-queue candidate push failures superseded by PR checks",
			"repo", repo, "sha", short(sha), "candidate_base", short(obsoleteBase), "base_tip", short(currentTip), "checks", strings.Join(dropped, ", "))
	}
	return out
}
