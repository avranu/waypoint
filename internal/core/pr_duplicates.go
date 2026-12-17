package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// duplicatePRConflict describes an issue that already has one or more
// non-stacked, non-superseded open/draft sibling pull requests in the same repo
// (WP-2511).
type duplicatePRConflict struct {
	IssueKey string
	Siblings []*PullRequest
}

// prsAreStacked reports whether two pull requests in the same repository belong
// to the same stack chain: one's base_ref is the other's head_ref directly, or
// transitively through open non-fork pull requests recorded in headToBase.
func prsAreStacked(aHead, aBase, bHead, bBase string, headToBase map[string]string) bool {
	if aHead == "" || bHead == "" || aHead == bHead {
		return false
	}
	reaches := func(startBase, targetHead string) bool {
		if startBase == "" || targetHead == "" {
			return false
		}
		cur := startBase
		seen := map[string]bool{}
		for cur != "" && !seen[cur] {
			if cur == targetHead {
				return true
			}
			seen[cur] = true
			cur = headToBase[cur]
		}
		return false
	}
	return reaches(aBase, bHead) || reaches(bBase, aHead)
}

// forgeURLPrefix returns the lower-cased normalized base URL prefix
// ("https://host/") for forgeID, or "" if unavailable. Used so (repo, number)
// joins against external_links never conflate identical owner/repo names on
// different forge hosts.
func (s *Service) forgeURLPrefix(ctx context.Context, q queryer, forgeID int64) string {
	if forgeID == 0 {
		return ""
	}
	var baseURL string
	if err := q.QueryRowContext(ctx, `SELECT base_url FROM forges WHERE id = ?`, forgeID).Scan(&baseURL); err != nil {
		return ""
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return ""
	}
	return strings.ToLower(baseURL) + "/"
}

// repoOpenStackMap returns head_ref -> base_ref for non-fork, non-superseded
// open/draft pull requests in one repository so duplicate checks can detect
// both direct and multi-hop stacked pull requests.
func (s *Service) repoOpenStackMap(ctx context.Context, forgeID int64, repo string) (map[string]string, error) {
	return s.repoOpenStackMapQ(ctx, s.db.R, forgeID, repo)
}

func (s *Service) repoOpenStackMapQ(ctx context.Context, q queryer, forgeID int64, repo string) (map[string]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT head_ref, base_ref FROM pull_requests
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE
		  AND state IN ('open', 'draft') AND superseded_at IS NULL
		  AND head_ref != '' AND base_ref != ''
		  AND (head_repo = '' OR head_repo = repo COLLATE NOCASE)`,
		forgeID, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var head, base string
		if err := rows.Scan(&head, &base); err != nil {
			return nil, err
		}
		if head != base {
			out[head] = base
		}
	}
	return out, rows.Err()
}

// resolveCandidateIssueIDs resolves issue references into a sorted,
// deduplicated slice of issue IDs. Missing issues are skipped, while real DB
// read errors are returned so callers fail closed.
func (s *Service) resolveCandidateIssueIDs(ctx context.Context, q queryer, refs []string) ([]int64, error) {
	seen := map[int64]bool{}
	var ids []int64
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		id, err := s.resolveIssueID(ctx, q, ref)
		if err != nil {
			if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) || IsInvalid(err) {
				continue
			}
			return nil, err
		}
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, nil
}

// lockIssueOpens acquires per-(forge, repo, issue) locks in deterministic
// ascending issue-ID order so two concurrent OpenPullRequest calls on different
// branches for the same issue serialize their duplicate check + create + link.
// Always called after branchLocks (never before) to guarantee lock ordering.
func (s *Service) lockIssueOpens(forgeID int64, repo string, issueIDs []int64) func() {
	if len(issueIDs) == 0 {
		return func() {}
	}
	sorted := slices.Clone(issueIDs)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	repoLow := strings.ToLower(repo)
	unlocks := make([]func(), 0, len(sorted))
	for _, id := range sorted {
		unlocks = append(unlocks, s.issueOpenLocks.lock(fmt.Sprintf("%d/%s/%d", forgeID, repoLow, id)))
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
}

// duplicateIssueConflicts returns any issues among issueRefs/issueIDs that
// already have a non-stacked, non-superseded internal open/draft pull request
// in the same repository on the same forge (excluding excludePRID). When
// confirmForge is true and fctx is non-nil, each candidate sibling is confirmed
// with the forge via forgeStillOpen so a pull request just closed or merged on
// the forge does not cause a false refusal.
func (s *Service) duplicateIssueConflicts(ctx, fctx context.Context, forgeID int64, repo string, excludePRID int64, headRef, baseRef string, issueRefs []string, issueIDs []int64, confirmForge bool) ([]duplicatePRConflict, error) {
	conflicts, err := s.duplicateIssueConflictsDB(ctx, s.db.R, forgeID, repo, excludePRID, headRef, baseRef, issueRefs, issueIDs)
	if err != nil || !confirmForge || fctx == nil || len(conflicts) == 0 {
		return conflicts, err
	}
	var confirmed []duplicatePRConflict
	for _, c := range conflicts {
		var openSibs []*PullRequest
		for _, sib := range c.Siblings {
			if s.forgeStillOpen(ctx, fctx, sib.ID) {
				openSibs = append(openSibs, sib)
			}
		}
		if len(openSibs) > 0 {
			confirmed = append(confirmed, duplicatePRConflict{IssueKey: c.IssueKey, Siblings: openSibs})
		}
	}
	return confirmed, nil
}

// duplicateIssueConflictsDB is the pure-DB duplicate-sibling check with no
// forge calls, safe to run inside Service.write transactions.
func (s *Service) duplicateIssueConflictsDB(ctx context.Context, q queryer, forgeID int64, repo string, excludePRID int64, headRef, baseRef string, issueRefs []string, issueIDs []int64) ([]duplicatePRConflict, error) {
	type issueTarget struct {
		id  int64
		key string
	}
	var targets []issueTarget
	seenIssue := map[int64]bool{}
	addID := func(id int64, key string) {
		if id == 0 || seenIssue[id] {
			return
		}
		seenIssue[id] = true
		targets = append(targets, issueTarget{id: id, key: key})
	}
	for _, ref := range issueRefs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		id, err := s.resolveIssueID(ctx, q, ref)
		if err != nil {
			if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) || IsInvalid(err) {
				continue
			}
			return nil, err
		}
		if id == 0 {
			continue
		}
		var key string
		if err := q.QueryRowContext(ctx, `SELECT pj.key || '-' || i.number FROM issues i JOIN projects pj ON pj.id = i.project_id WHERE i.id = ?`, id).Scan(&key); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		addID(id, key)
	}
	for _, id := range issueIDs {
		if id == 0 || seenIssue[id] {
			continue
		}
		var key string
		if err := q.QueryRowContext(ctx, `SELECT pj.key || '-' || i.number FROM issues i JOIN projects pj ON pj.id = i.project_id WHERE i.id = ?`, id).Scan(&key); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		addID(id, key)
	}
	if len(targets) == 0 {
		return nil, nil
	}

	forgePrefix := s.forgeURLPrefix(ctx, q, forgeID)
	var headToBase map[string]string
	var stackLoaded bool
	var conflicts []duplicatePRConflict

	for _, tgt := range targets {
		// #nosec G202 -- prColsAs is a fixed column list; values are bound
		rows, err := q.QueryContext(ctx, `SELECT DISTINCT `+prColsAs("p")+` FROM pull_requests p
			JOIN (
				SELECT p2.id AS pid FROM pull_requests p2
					JOIN external_links el ON el.url = p2.url AND el.kind = 'pull'
					WHERE el.issue_id = ? AND p2.forge_id = ? AND p2.repo = ? COLLATE NOCASE
					  AND p2.url != '' AND p2.state IN ('open', 'draft') AND p2.superseded_at IS NULL AND p2.outside = 0 AND p2.id != ?
				UNION
				SELECT p2.id AS pid FROM pull_requests p2
					JOIN external_links el ON el.number = p2.number AND el.repo = p2.repo COLLATE NOCASE AND el.kind = 'pull'
					WHERE el.issue_id = ? AND p2.forge_id = ? AND p2.repo = ? COLLATE NOCASE
					  AND (? = '' OR el.url = '' OR instr(lower(el.url), ?) = 1)
					  AND p2.state IN ('open', 'draft') AND p2.superseded_at IS NULL AND p2.outside = 0 AND p2.id != ?
			) m ON m.pid = p.id
			ORDER BY p.number`,
			tgt.id, forgeID, repo, excludePRID,
			tgt.id, forgeID, repo, forgePrefix, forgePrefix, excludePRID)
		if err != nil {
			return nil, err
		}
		var cands []*PullRequest
		for rows.Next() {
			p, err := scanPR(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			cands = append(cands, p)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		if len(cands) == 0 {
			continue
		}
		if !stackLoaded {
			headToBase, err = s.repoOpenStackMapQ(ctx, q, forgeID, repo)
			if err != nil {
				return nil, err
			}
			stackLoaded = true
		}
		var siblings []*PullRequest
		for _, sib := range cands {
			if prsAreStacked(headRef, baseRef, sib.HeadRef, sib.BaseRef, headToBase) {
				continue
			}
			siblings = append(siblings, sib)
		}
		if len(siblings) > 0 {
			conflicts = append(conflicts, duplicatePRConflict{IssueKey: tgt.key, Siblings: siblings})
		}
	}
	return conflicts, nil
}

// prLinkedIssueIDs returns the issue IDs linked to pr via external_links,
// probing url and forge-scoped (repo, number) via UNION so SQLite uses both
// indexes without conflating identical owner/repo names across different forges.
func (s *Service) prLinkedIssueIDs(ctx context.Context, pr *PullRequest) ([]int64, error) {
	return s.prLinkedIssueIDsQ(ctx, s.db.R, pr)
}

func (s *Service) prLinkedIssueIDsQ(ctx context.Context, q queryer, pr *PullRequest) ([]int64, error) {
	forgePrefix := s.forgeURLPrefix(ctx, q, pr.ForgeID)
	rows, err := q.QueryContext(ctx, `SELECT issue_id FROM (
			SELECT el.issue_id FROM external_links el WHERE el.kind = 'pull' AND ? != '' AND el.url = ?
			UNION
			SELECT el.issue_id FROM external_links el WHERE el.kind = 'pull' AND el.number = ? AND el.repo = ? COLLATE NOCASE
			  AND (? = '' OR el.url = '' OR instr(lower(el.url), ?) = 1)
		) ORDER BY issue_id`,
		pr.URL, pr.URL, pr.Number, pr.Repo, forgePrefix, forgePrefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// duplicateConflictsForPR finds non-stacked, non-superseded open/draft sibling
// pull requests in the same repo that share any linked issue with pr.
func (s *Service) duplicateConflictsForPR(ctx, fctx context.Context, pr *PullRequest, confirmForge bool) ([]duplicatePRConflict, error) {
	if pr == nil || pr.SupersededAt != nil {
		return nil, nil
	}
	issueIDs, err := s.prLinkedIssueIDs(ctx, pr)
	if err != nil || len(issueIDs) == 0 {
		return nil, err
	}
	return s.duplicateIssueConflicts(ctx, fctx, pr.ForgeID, pr.Repo, pr.ID, pr.HeadRef, pr.BaseRef, nil, issueIDs, confirmForge)
}

// duplicateConflictsForPRTx is duplicateConflictsForPR inside an active DB
// transaction (no forge calls), used by armByLabel inside recordPR.
func (s *Service) duplicateConflictsForPRTx(ctx context.Context, q queryer, pr *PullRequest) ([]duplicatePRConflict, error) {
	if pr == nil || pr.SupersededAt != nil {
		return nil, nil
	}
	issueIDs, err := s.prLinkedIssueIDsQ(ctx, q, pr)
	if err != nil || len(issueIDs) == 0 {
		return nil, err
	}
	return s.duplicateIssueConflictsDB(ctx, q, pr.ForgeID, pr.Repo, pr.ID, pr.HeadRef, pr.BaseRef, nil, issueIDs)
}

func formatSiblingSummary(sib *PullRequest) string {
	armed := "unarmed"
	if sib.ArmedAt != nil {
		armed = "armed"
	}
	branch := sib.HeadRef
	if branch == "" {
		branch = "unknown branch"
	}
	return fmt.Sprintf("#%d (branch %s, %s, %s)", sib.Number, branch, sib.State, armed)
}

func formatDuplicateConflictsList(conflicts []duplicatePRConflict) (string, *PullRequest) {
	var parts []string
	var first *PullRequest
	for _, c := range conflicts {
		var sibs []string
		for _, sib := range c.Siblings {
			if first == nil {
				first = sib
			}
			sibs = append(sibs, formatSiblingSummary(sib))
		}
		parts = append(parts, fmt.Sprintf("%s: %s", c.IssueKey, strings.Join(sibs, ", ")))
	}
	return strings.Join(parts, "; "), first
}

func formatDuplicateOpenError(repo string, conflicts []duplicatePRConflict) error {
	list, first := formatDuplicateConflictsList(conflicts)
	branchHint := "the existing branch"
	num := 0
	if first != nil {
		if first.HeadRef != "" {
			branchHint = first.HeadRef
		}
		num = first.Number
	}
	return invalid("duplicate open pull request in %s (%s). Push to %s instead, open with --allow-duplicate and run `wp pr supersede %d --by <new-PR>` to replace it, or pass --allow-duplicate for an intentional multi-part PR",
		repo, list, branchHint, num)
}

func formatDuplicateArmError(pr *PullRequest, conflicts []duplicatePRConflict) error {
	list, first := formatDuplicateConflictsList(conflicts)
	num := 0
	if first != nil {
		num = first.Number
	}
	return invalid("cannot arm %s#%d: duplicate open pull request in %s (%s). Run `wp pr supersede %d --by %d` to replace it, or re-run with --allow-duplicate for an intentional multi-part PR",
		pr.Repo, pr.Number, pr.Repo, list, num, pr.Number)
}

func formatDuplicateLabelNote(pr *PullRequest, conflicts []duplicatePRConflict) string {
	list, first := formatDuplicateConflictsList(conflicts)
	num := 0
	if first != nil {
		num = first.Number
	}
	return fmt.Sprintf("automerge label held: duplicate open pull request in %s (%s); run `wp pr supersede %d --by %d` or arm explicitly with `wp pr merge %d --when-ready --allow-duplicate`",
		pr.Repo, list, num, pr.Number, pr.Number)
}

func formatDuplicateLinkWarning(repo string, prNum int, conflicts []duplicatePRConflict) string {
	list, first := formatDuplicateConflictsList(conflicts)
	num := 0
	if first != nil {
		num = first.Number
	}
	return fmt.Sprintf("duplicate open pull request in %s (%s); if #%d replaces #%d, run `wp pr supersede %d --by %d`",
		repo, list, prNum, num, num, prNum)
}

// duplicateClusterPRs reports the subset of prs (already filtered to one repo
// and issue) that participate in at least one non-stacked duplicate pair, sorted
// by PR number.
func duplicateClusterPRs(prs []*PullRequest, headToBase map[string]string) []*PullRequest {
	if len(prs) < 2 {
		return nil
	}
	inConflict := make([]bool, len(prs))
	for i := 0; i < len(prs); i++ {
		for j := i + 1; j < len(prs); j++ {
			if !prsAreStacked(prs[i].HeadRef, prs[i].BaseRef, prs[j].HeadRef, prs[j].BaseRef, headToBase) {
				inConflict[i] = true
				inConflict[j] = true
			}
		}
	}
	var out []*PullRequest
	for i, ok := range inConflict {
		if ok {
			out = append(out, prs[i])
		}
	}
	slices.SortFunc(out, func(a, b *PullRequest) int { return a.Number - b.Number })
	return out
}
