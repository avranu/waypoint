package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// otherTasks are the tasks of the pull request already open, when task
// isn't one of them: it is their work, not this task's.
func (s *Service) otherTasks(ctx context.Context, actor *Actor, prID int64, task string) []string {
	if task == "" {
		return nil
	}
	cur, err := s.GetPullRequest(ctx, actor, prID)
	if err != nil || len(cur.Issues) == 0 {
		return nil
	}
	var keys []string
	for _, i := range cur.Issues {
		if strings.EqualFold(i.Key, task) {
			return nil
		}
		keys = append(keys, i.Key)
	}
	return keys
}

// moveToBase applies --base to a pull request already open: it moves there
// or the call fails, never reporting it open with the old base (WP-1670).
// Another task's pull request isn't this ship's to move, and the notice
// says so.
func (s *Service) moveToBase(ctx context.Context, actor *Actor, prID int64, base, task string) (string, error) {
	want := strings.TrimSpace(base)
	if want == "" {
		return "", nil
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return "", err
	}
	if pr.BaseRef == want {
		return "", nil
	}
	if others := s.otherTasks(ctx, actor, prID, task); others != nil {
		return fmt.Sprintf("#%d is %s's work, so it stays open into %s. To move it anyway: `wp pr edit %d --base %s`.",
			pr.Number, strings.Join(others, ", "), pr.BaseRef, pr.Number, want), nil
	}
	if err := s.EditPullRequest(ctx, actor, pr.ID, EditPRInput{Base: &want}); err != nil {
		return "", fmt.Errorf("%s#%d is open into %s, not %s, and moving it failed: %w; fix it with wp pr edit %d --base %s",
			pr.Repo, pr.Number, pr.BaseRef, want, err, pr.Number, want)
	}
	return fmt.Sprintf("#%d was open into %s; it is now open into %s.", pr.Number, pr.BaseRef, want), nil
}

// openFrom is the pull request open from head in the repo itself (a fork's
// branch of that name is another branch), or 0. The record can lag the
// forge (a pull request closed seconds ago, its webhook not yet in), so the
// forge is asked, within fctx: one closed or merged there is recorded so
// and not reused or armed (WP-1670). A forge that doesn't answer leaves the
// record as it is.
func (s *Service) openFrom(ctx, fctx context.Context, repo *ProjectRepo, head string) int64 {
	below := int64(math.MaxInt64)
	for {
		var id int64
		_ = s.db.R.QueryRowContext(ctx, `SELECT id FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND head_ref = ? AND state IN ('open','draft') AND (head_repo = '' OR head_repo = repo COLLATE NOCASE) AND id < ? ORDER BY id DESC LIMIT 1`,
			repo.ForgeID, repo.Repo, head, below).Scan(&id)
		if id == 0 || s.forgeStillOpen(ctx, fctx, id) {
			return id
		}
		below = id
	}
}

// stillOpenBudget bounds the forge read that checks a recorded pull
// request is still open, within openPRBudget.
const stillOpenBudget = 10 * time.Second

// forgeStillOpen asks the forge whether the pull request recorded open is, and
// records what changed: false once it is closed or merged there.
func (s *Service) forgeStillOpen(ctx, forgeCtx context.Context, prID int64) bool {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return false
	}
	prc, ok := s.Forges.(ForgePRs)
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if !ok || err != nil {
		return true
	}
	fctx, cancel := context.WithTimeout(forgeCtx, stillOpenBudget)
	defer cancel()
	fp, err := prc.GetPR(fctx, f, pr.Repo, pr.Number)
	if err != nil {
		s.log.WarnContext(ctx, "read a pull request from the forge while opening one; the recorded one is reused", "repo", pr.Repo, "number", pr.Number, "err", err)
		return true
	}
	open := fp.State == "open" || fp.State == "draft"
	if !open || fp.BaseRef != pr.BaseRef {
		if _, err := s.recordPR(ctx, f, pr.Repo, fp, true); err != nil {
			s.log.WarnContext(ctx, "record a pull request read while opening one", "repo", pr.Repo, "number", pr.Number, "err", err)
		}
	}
	return open
}

// forgeEnded asks the forge whether the pull request recorded open has been
// closed or merged there, and records that if so: the record is then the
// forge's whole read of it (recordPR), not only the state. A forge that
// doesn't answer says false.
func (s *Service) forgeEnded(ctx context.Context, prID int64) bool {
	pr, err := s.prByID(ctx, s.db.R, prID)
	prc, ok := s.Forges.(ForgePRs)
	if err != nil || !ok {
		return false
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return false
	}
	fctx, cancel := context.WithTimeout(ctx, stillOpenBudget)
	defer cancel()
	fp, err := prc.GetPR(fctx, f, pr.Repo, pr.Number)
	if err != nil || (fp.State != "closed" && fp.State != "merged") {
		return false
	}
	if _, err := s.recordPR(ctx, f, pr.Repo, fp, true); err != nil {
		s.log.WarnContext(ctx, "record a pull request read before arming it", "repo", pr.Repo, "number", pr.Number, "err", err)
	}
	return true
}

// stackBase is the base for a branch built on others (nearest first): the
// first of them with a pull request open, else def. The note says so, in
// one line, and how to choose def, and the number of the pull request it is
// stacked on (0 when def). However tall the stack, the forge gets
// one stillOpenBudget to confirm them; past it the records stand.
func (s *Service) stackBase(ctx, forgeCtx context.Context, repo *ProjectRepo, head, def string, builtOn []string) (string, string, int) {
	fctx, cancel := context.WithTimeout(forgeCtx, stillOpenBudget)
	defer cancel()
	for _, b := range builtOn {
		b = strings.TrimSpace(b)
		if b == "" || b == head || b == def {
			continue
		}
		id := s.openFrom(ctx, fctx, repo, b)
		if id == 0 {
			continue
		}
		pr, err := s.prByID(ctx, s.db.R, id)
		if err != nil {
			continue
		}
		return b, fmt.Sprintf("%s is built on %s, whose pull request #%d is open, so this one opens into %s and shows only its own change. To open it into %s instead: --base %s.",
			head, b, pr.Number, b, def, def), pr.Number
	}
	return def, "", 0
}

// joinNotes joins notices, skipping empty ones.
func joinNotes(notes ...string) string {
	var out []string
	for _, n := range notes {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, " ")
}

// prsStackedOn are the pull requests open into pr's branch. A fork's branch
// of that name isn't the one they merge into.
func (s *Service) prsStackedOn(ctx context.Context, pr *PullRequest) ([]*PullRequest, error) {
	if pr.HeadRef == "" || (pr.headRepo != "" && !strings.EqualFold(pr.headRepo, pr.Repo)) {
		return nil, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prCols+` FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND state IN ('open','draft') AND id != ? ORDER BY number`,
		pr.ForgeID, pr.Repo, pr.HeadRef, pr.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PullRequest
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// keptBranchKey is the setting that remembers the forge said a branch is
// one the repo keeps.
func keptBranchKey(forgeID int64, repo, branch string) string {
	return fmt.Sprintf("kept_branch:%d:%s:%s", forgeID, strings.ToLower(repo), branch)
}

// branchKept says, from what is recorded, whether a branch is one the repo
// keeps (WP-ADR153): mergedInto reports it as a kept integration/release
// branch (conventional name, >=2 promotions, or a standalone PR merged outside
// any PR from the branch), or the forge once said it is the default or a
// protected branch. Pull requests open into such a branch aren't stacked on a
// parent's. No forge read.
func (s *Service) branchKept(ctx context.Context, q queryer, forgeID int64, repo, branch string) (bool, error) {
	if merged, err := s.mergedInto(ctx, q, forgeID, repo, branch); err != nil || merged {
		return merged, err
	}
	v, err := s.serverSetting(ctx, q, keptBranchKey(forgeID, repo, branch))
	return v != "", err
}

var longLivedVersionRE = lazyre.New(`^v?[0-9]+(?:\.[0-9]+)*(?:\.x)?$`)

// bareVersionBranchRE is the stricter form for a branch named only by a
// version: a bare number ("2024") is not enough; it needs a v prefix or a dot.
var bareVersionBranchRE = lazyre.New(`^(?:v[0-9]+(?:\.[0-9]+)*(?:\.x)?|[0-9]+(?:\.[0-9]+)*\.(?:[0-9]+|x))$`)

// isConventionalLongLivedBranch reports whether branch has a standard
// long-lived integration, environment, release, or version-line branch name
// (develop, integration, staging, qa, uat, production, release/*, release-1.0,
// 2.x, etc.). Short-lived hotfix branches and arbitrary unprotected feature
// or epic stack branches (e.g. hotfix-login-timeout, release-notes-cleanup,
// wp-2077-pipeline-foundation) must NOT be treated as permanently kept by name
// alone.
func isConventionalLongLivedBranch(branch string) bool {
	b := strings.ToLower(strings.TrimSpace(branch))
	switch b {
	case "main", "master", "develop", "dev", "development",
		"integration", "integ", "staging", "stage",
		"preprod", "pre-prod", "qa", "uat", "prod", "production",
		"release", "next", "beta", "canary", "trunk", "stable", "lts", "maint":
		return true
	}
	for _, p := range []string{"release/", "maint/", "support/", "lts/"} {
		if strings.HasPrefix(b, p) {
			return true
		}
	}
	for _, p := range []string{"release-", "maint-", "support-", "lts-"} {
		if rest, ok := strings.CutPrefix(b, p); ok && longLivedVersionRE.MatchString(rest) {
			return true
		}
	}
	return bareVersionBranchRE.MatchString(b)
}

// mergedInto says whether branch is kept based on PR merge history (the
// record's half of branchKept). Protected and default branches are detected
// via the forge regardless of name. From PR records alone, a branch with PRs
// merged into it counts as kept when any of these holds:
//   - it has a conventional long-lived integration/release/version name, OR
//   - it has been promoted (merged as head_ref into another base) at least
//     twice, OR
//   - at least one PR merged into it outside the lifetime of any PR opened
//     from this branch (e.g. a custom-named long-lived branch like live-train
//     that receives PRs before its first release PR opens or after a release
//     PR merges). By contrast, a sub-PR merged into an unprotected feature
//     branch while that branch's own PR into main is already open (e.g. #676
//     into wp-2077-pipeline-foundation while #674 was open), or a stacked
//     child opened while the parent PR was open and merged after it, does NOT
//     reclassify the feature branch as permanently kept.
func (s *Service) mergedInto(ctx context.Context, q queryer, forgeID int64, repo, branch string) (bool, error) {
	var merged bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND state = 'merged')`,
		forgeID, repo, branch).Scan(&merged); err != nil || !merged {
		return merged, err
	}
	if isConventionalLongLivedBranch(branch) {
		return true, nil
	}
	var promotions int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM pull_requests
		WHERE forge_id = ? AND repo = ? COLLATE NOCASE
		  AND head_ref = ? AND base_ref != '' AND base_ref != ?
		  AND (head_repo = '' OR head_repo = repo COLLATE NOCASE)
		  AND state = 'merged'`,
		forgeID, repo, branch, branch).Scan(&promotions); err != nil {
		return false, err
	}
	if promotions >= 2 {
		return true, nil
	}
	var standalone bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pull_requests c
		WHERE c.forge_id = ? AND c.repo = ? COLLATE NOCASE
		  AND c.base_ref = ? AND c.state = 'merged'
		  AND NOT EXISTS (
			SELECT 1 FROM pull_requests p
			WHERE p.forge_id = c.forge_id AND p.repo = c.repo COLLATE NOCASE
			  AND p.head_ref = ? AND p.base_ref != '' AND p.base_ref != ?
			  AND (p.head_repo = '' OR p.head_repo = p.repo COLLATE NOCASE)
			  AND (coalesce(p.opened_at, p.created_at) < coalesce(c.merged_at, c.updated_at)
			       OR (coalesce(p.opened_at, p.created_at) = coalesce(c.merged_at, c.updated_at) AND p.number < c.number))
			  AND (p.state IN ('open','draft')
			       OR coalesce(p.merged_at, p.closed_at, p.updated_at) > coalesce(c.opened_at, c.created_at)
			       OR (coalesce(p.merged_at, p.closed_at, p.updated_at) = coalesce(c.opened_at, c.created_at) AND p.number < c.number))
		  )
	)`, forgeID, repo, branch, branch, branch).Scan(&standalone)
	return standalone, err
}

// branchLister lists a repo's branches (the part of ForgeBranches this
// needs, as branchDeleter is of deleting).
type branchLister interface {
	Branches(ctx context.Context, f *Forge, repo string) ([]ForgeBranch, error)
}

// longLivedBranch says whether pr's head branch is one the repo keeps, and
// whether that is known. Kept: mergedInto reports it as a kept branch from PR
// history, or the forge says it is the default branch or a protected one that
// still exists; that is remembered, and asked again each time, so a branch
// that stopped being kept is forgotten. Pull requests open into a kept branch
// aren't stacked on the merged one (a develop that merges into main keeps its
// own pull requests; WP-760). When the forge can't say, the last answer
// stands, and with none it isn't known: nothing is moved on a guess.
func (s *Service) longLivedBranch(ctx context.Context, f *Forge, pr *PullRequest) (kept, known bool) {
	if m, err := s.mergedInto(ctx, s.db.R, pr.ForgeID, pr.Repo, pr.HeadRef); err != nil {
		s.log.WarnContext(ctx, "read whether a branch is merged into", "repo", pr.Repo, "branch", pr.HeadRef, "err", err)
	} else if m {
		return true, true
	}
	key := keptBranchKey(pr.ForgeID, pr.Repo, pr.HeadRef)
	unknown := func() (bool, bool) {
		v, err := s.serverSetting(ctx, s.db.R, key)
		return err == nil && v != "", err == nil && v != ""
	}
	if dc, ok := s.Forges.(ForgeCommitter); ok {
		def, err := dc.DefaultBranch(ctx, f, pr.Repo)
		if err != nil {
			s.log.WarnContext(ctx, "read the default branch before moving stacked pull requests", "repo", pr.Repo, "err", err)
			return unknown()
		}
		if def == pr.HeadRef {
			s.putSetting(ctx, key, "1")
			return true, true
		}
	}
	bl, ok := s.Forges.(branchLister)
	if !ok {
		return unknown()
	}
	list, err := bl.Branches(ctx, f, pr.Repo)
	if err != nil {
		s.log.WarnContext(ctx, "list branches before moving stacked pull requests", "repo", pr.Repo, "err", err)
		return unknown()
	}
	for _, b := range list {
		if b.Name == pr.HeadRef {
			if b.Protected {
				s.putSetting(ctx, key, "1")
				return true, true
			}
			s.dropSetting(ctx, key)
			return false, true
		}
	}
	if len(list) >= maxForgeBranches {
		s.log.WarnContext(ctx, "branch listing is at its cap; not saying the branch isn't kept", "repo", pr.Repo, "branch", pr.HeadRef)
		return unknown()
	}
	s.dropSetting(ctx, key)
	return false, true
}

// settleStack reads the forge where the record can't tell what a stacked
// pull request waits for (WP-1670): a merged parent whose children weren't
// moved is moved now, and a parent's branch the repo keeps is remembered, so
// the plain reads of the wait (branchKept) are right. It is called where a
// pull request is armed, merged or opened, and for a merged parent again
// from the armed one's pass (mergedOnly), which retries a move that was left.
func (s *Service) settleStack(ctx context.Context, pr *PullRequest, mergedOnly bool) {
	parent, err := s.stackParent(ctx, s.db.R, pr)
	if err != nil || parent == nil || parent.HeadRef == "" {
		return
	}
	if merged, err := s.mergedInto(ctx, s.db.R, pr.ForgeID, pr.Repo, pr.BaseRef); err != nil || merged {
		return
	}
	if endedBefore(parent, pr) || (mergedOnly && parent.State != "merged") {
		return
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return
	}
	if parent.State == "merged" {
		s.moveOffMerged(ctx, f, parent)
		return
	}
	s.longLivedBranch(ctx, f, parent)
}

// moveOffMerged moves the pull requests open into a merged pull request's
// branch onto its base, unless the branch is one the repo keeps. When the
// forge can't say, they stay, held as stacked on a merged pull request until
// it can (settleStack tries again).
func (s *Service) moveOffMerged(ctx context.Context, f *Forge, pr *PullRequest) {
	if pr.State != "merged" || pr.BaseRef == "" {
		return
	}
	stacked, err := s.prsStackedOn(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "list pull requests stacked on a merged branch", "repo", pr.Repo, "branch", pr.HeadRef, "err", err)
		return
	}
	if len(stacked) == 0 {
		return
	}
	if kept, known := s.longLivedBranch(ctx, f, pr); known && !kept {
		s.moveStackOff(ctx, f, pr, stacked)
	}
}

// moveStackChild moves a pull request open into its merged parent's branch
// onto the parent's base: on the forge, then in the record. It stays armed
// (its head and its diff are as they were reviewed; the parent is in that
// base now). It does nothing if the child no longer is open into that
// branch, so the merge path and the merged event can both ask.
func (s *Service) moveStackChild(ctx context.Context, f *Forge, parent, child *PullRequest, projectID int64) error {
	defer forgeLocks.lock(fmt.Sprintf("stackmove:%d", child.ID))()
	cur, err := s.prByID(ctx, s.db.R, child.ID)
	if err != nil {
		return err
	}
	if cur.BaseRef != parent.HeadRef || (cur.State != "open" && cur.State != "draft") {
		return nil
	}
	rb, ok := s.Forges.(ForgePRRetargeter)
	if !ok {
		return errors.New("this forge client can't change a pull request's base")
	}
	if err := rb.EditPRBase(ctx, f, cur.Repo, cur.Number, parent.BaseRef); err != nil {
		return err
	}
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		if err := setPRBase(ctx, t, cur.ID, parent.BaseRef, s.now()); err != nil {
			return err
		}
		t.audit(AuditEntry{Action: "pr.edit", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: cur.ID,
			Target: fmt.Sprintf("%s#%d", cur.Repo, cur.Number), URL: cur.URL, Actor: "stacked pull requests",
			Detail: fmt.Sprintf("moved the base from %s to %s of “%s”: #%d, its parent, merged", cur.BaseRef, parent.BaseRef, excerpt(cur.Title, 120), parent.Number)})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "edited", Data: map[string]any{"pr_id": cur.ID}})
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "record the move of a stacked pull request", "repo", cur.Repo, "number", cur.Number, "err", err)
		return nil
	}
	s.nudgeBabysit(cur.ID, false)
	return nil
}

// moveStackOff moves every pull request in stacked onto the merged pr's
// base (WP-ADR153). One that can't be moved would land in a branch nothing
// merges from any more, so it is disarmed. It reports whether all moved.
func (s *Service) moveStackOff(ctx context.Context, f *Forge, pr *PullRequest, stacked []*PullRequest) bool {
	ctx = context.WithoutCancel(ctx)
	projectID, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil {
		s.log.WarnContext(ctx, "read the project of a merged pull request", "repo", pr.Repo, "number", pr.Number, "err", err)
		return false
	}
	all := true
	for _, c := range stacked {
		if err := s.moveStackChild(ctx, f, pr, c, projectID); err != nil {
			all = false
			s.log.WarnContext(ctx, "move a stacked pull request off its merged parent", "repo", c.Repo, "number", c.Number, "err", err)
			if err := s.disarmLanded(ctx, c, fmt.Sprintf("#%d, the pull request it was stacked on, merged, and moving it onto %s failed", pr.Number, pr.BaseRef)); err != nil {
				s.log.WarnContext(ctx, "disarm a stacked pull request", "repo", c.Repo, "number", c.Number, "err", err)
			}
		}
	}
	return all
}

// afterStackMerge finishes a Waypoint merge that left the branch for the
// pull requests stacked on it: they move first, then the branch goes. If
// one can't move, the branch stays under it.
func (s *Service) afterStackMerge(ctx context.Context, f *Forge, pr *PullRequest, stacked []*PullRequest) {
	if len(stacked) == 0 || !s.moveStackOff(ctx, f, pr, stacked) {
		return
	}
	cl, ok := s.Forges.(branchDeleter)
	if !ok {
		return
	}
	if err := cl.DeleteBranch(context.WithoutCancel(ctx), f, pr.Repo, pr.HeadRef); err != nil {
		s.log.WarnContext(ctx, "delete a merged branch", "repo", pr.Repo, "branch", pr.HeadRef, "err", err)
	}
}

// onStackParentMerged moves the pull requests open into a merged pull
// request's branch onto its base, for a merge Waypoint didn't make itself:
// one on the forge's page, or whose answer was lost (WP-760). It never
// deletes the branch.
func (s *Service) onStackParentMerged(ctx context.Context, e *Event) {
	parent := hint[stackParentHint](e)
	if parent == 0 {
		return
	}
	s.goBG(func() {
		pr, err := s.prByID(ctx, s.db.R, int64(parent))
		if err != nil {
			return
		}
		f, err := s.forgeByID(ctx, pr.ForgeID)
		if err != nil {
			return
		}
		s.moveOffMerged(ctx, f, pr)
	})
}

const (
	// strandedLookback bounds RescueStrandedBranches to recent stranded merges
	// so deploying or running the sweep never floods ancient abandoned history
	// and settled candidates naturally age out of the candidate query.
	strandedLookback = 30 * 24 * time.Hour
	// strandedRetryBackoff spaces out retries after CreatePR errors (including
	// transient failures or an unrecorded already-existing PR) without locking
	// out the branch permanently if that PR is later closed without merging.
	strandedRetryBackoff = time.Hour
)

func strandedRescueKey(forgeID int64, repo, branch, sha string) string {
	return fmt.Sprintf("stranded_rescue:%d:%s:%s:%s", forgeID, strings.ToLower(repo), branch, sha)
}

func strandedSettledKey(forgeID int64, repo, branch string, latestChildMergedAt int64) string {
	return fmt.Sprintf("stranded_settled:%d:%s:%s:%d", forgeID, strings.ToLower(repo), branch, latestChildMergedAt)
}

func strandedRetryKey(forgeID int64, repo, branch string, latestChildMergedAt int64) string {
	return fmt.Sprintf("stranded_retry:%d:%s:%s:%d", forgeID, strings.ToLower(repo), branch, latestChildMergedAt)
}

// RescueStrandedBranches detects unprotected, non-default, non-kept
// feature/stack branches in bots-enabled repos where at least one stacked
// child PR (opened before the parent PR merged) merged into the branch AFTER
// its parent PR into the default branch had already merged, leaving commits
// stranded with no open PR to the default branch, and opens a draft rescue PR
// listing all PRs merged after the parent so those commits are never lost.
func (s *Service) RescueStrandedBranches(ctx context.Context) {
	bl, hasBranches := s.Forges.(ForgeBranches)
	dc, hasCommitter := s.Forges.(ForgeCommitter)
	if !hasBranches || !hasCommitter {
		return
	}
	nowMS := s.nowMS()
	cutoff := nowMS - strandedLookback.Milliseconds()
	type candidate struct {
		forgeID             int64
		repo                string
		branch              string
		base                string
		parentNum           int
		parentMergedAt      int64
		latestChildMergedAt int64
	}
	rows, err := s.db.R.QueryContext(ctx, `
		WITH latest_parent AS (
			SELECT forge_id, repo, head_ref, base_ref, number, coalesce(merged_at, updated_at) AS merged_at,
			       ROW_NUMBER() OVER (PARTITION BY forge_id, lower(repo), head_ref, base_ref ORDER BY coalesce(merged_at, updated_at) DESC, id DESC) AS rn,
			       COUNT(*) OVER (PARTITION BY forge_id, lower(repo), head_ref) AS promotions
			FROM pull_requests
			WHERE state = 'merged'
			  AND head_ref != '' AND base_ref != '' AND head_ref != base_ref
			  AND (head_repo = '' OR head_repo = repo COLLATE NOCASE)
		)
		SELECT p.forge_id, p.repo, p.head_ref, p.base_ref, p.number, p.merged_at,
		       (SELECT max(coalesce(c.merged_at, c.updated_at)) FROM pull_requests c
		        WHERE c.forge_id = p.forge_id AND c.repo = p.repo COLLATE NOCASE
		          AND c.base_ref = p.head_ref AND c.state = 'merged'
		          AND coalesce(c.merged_at, c.updated_at) > p.merged_at
		          AND coalesce(c.merged_at, c.updated_at) >= ?) AS latest_child
		FROM latest_parent p
		WHERE p.rn = 1
		  AND p.promotions < 2
		  AND EXISTS (
			SELECT 1 FROM project_repos r
			WHERE r.forge_id = p.forge_id AND r.repo = p.repo COLLATE NOCASE AND r.bots = 1
		  )
		  AND EXISTS (
			SELECT 1 FROM pull_requests c
			WHERE c.forge_id = p.forge_id AND c.repo = p.repo COLLATE NOCASE
			  AND c.base_ref = p.head_ref AND c.state = 'merged'
			  AND coalesce(c.merged_at, c.updated_at) > p.merged_at
			  AND coalesce(c.merged_at, c.updated_at) >= ?
			  AND coalesce(c.opened_at, c.created_at) <= p.merged_at
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM pull_requests o
			WHERE o.forge_id = p.forge_id AND o.repo = p.repo COLLATE NOCASE
			  AND o.head_ref = p.head_ref AND o.base_ref = p.base_ref
			  AND (o.head_repo = '' OR o.head_repo = o.repo COLLATE NOCASE)
			  AND o.state IN ('open','draft')
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM pull_requests cl
			WHERE cl.forge_id = p.forge_id AND cl.repo = p.repo COLLATE NOCASE
			  AND cl.head_ref = p.head_ref AND cl.base_ref = p.base_ref
			  AND (cl.head_repo = '' OR cl.head_repo = cl.repo COLLATE NOCASE)
			  AND cl.state = 'closed'
			  AND cl.title LIKE 'Rescue stranded PRs on %'
			  AND cl.created_at > p.merged_at
		  )
		ORDER BY p.forge_id, p.repo, p.head_ref`, cutoff, cutoff)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "rescue stranded branches: query candidates", "err", err)
		}
		return
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.forgeID, &c.repo, &c.branch, &c.base, &c.parentNum, &c.parentMergedAt, &c.latestChildMergedAt); err != nil {
			s.log.WarnContext(ctx, "rescue stranded branches: scan candidate", "err", err)
			continue
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil && readFault(err) {
		s.log.WarnContext(ctx, "rescue stranded branches: read candidates", "err", err)
	}
	type repoKey struct {
		forgeID int64
		repo    string
	}
	type repoCache struct {
		def      string
		branches []ForgeBranch
		failed   bool
	}
	cache := map[repoKey]*repoCache{}
	for _, c := range cands {
		if ctx.Err() != nil {
			return
		}
		// Skip kept branches (conventional long-lived branches, protected
		// branches remembered in kept_branch:*, repeatedly promoted branches,
		// and custom-named long-lived branches that received non-stacked PRs
		// outside any open release PR).
		if kept, err := s.branchKept(ctx, s.db.R, c.forgeID, c.repo, c.branch); err != nil || kept {
			continue
		}
		// Cheap settled-state and retry-backoff checks run before any forge
		// API calls so already-handled candidates cost zero forge requests.
		settledKey := strandedSettledKey(c.forgeID, c.repo, c.branch, c.latestChildMergedAt)
		if v, err := s.serverSetting(ctx, s.db.R, settledKey); err == nil && v != "" {
			continue
		}
		retryKey := strandedRetryKey(c.forgeID, c.repo, c.branch, c.latestChildMergedAt)
		if v, err := s.serverSetting(ctx, s.db.R, retryKey); err == nil && v != "" {
			if until, err := strconv.ParseInt(v, 10, 64); err == nil && until > nowMS {
				continue
			}
		}
		projectID, err := s.attachedProject(ctx, s.db.R, c.forgeID, c.repo)
		if err != nil || projectID == 0 {
			continue
		}
		f, err := s.forgeByID(ctx, c.forgeID)
		if err != nil || f.token == "" {
			continue
		}
		rk := repoKey{c.forgeID, strings.ToLower(c.repo)}
		rc, ok := cache[rk]
		if !ok {
			rc = &repoCache{}
			cache[rk] = rc
			def, err := dc.DefaultBranch(ctx, f, c.repo)
			if err != nil {
				s.log.WarnContext(ctx, "rescue stranded branches: default branch", "repo", c.repo, "err", err)
				rc.failed = true
			} else {
				rc.def = def
				branches, err := bl.Branches(ctx, f, c.repo)
				if err != nil {
					s.log.WarnContext(ctx, "rescue stranded branches: list branches", "repo", c.repo, "err", err)
					rc.failed = true
				} else {
					rc.branches = branches
				}
			}
		}
		if rc.failed {
			s.putSetting(ctx, retryKey, strconv.FormatInt(nowMS+strandedRetryBackoff.Milliseconds(), 10))
			continue
		}
		if c.branch == rc.def || c.base != rc.def {
			continue
		}
		var tip string
		var found, protected bool
		for _, b := range rc.branches {
			if b.Name == c.branch {
				found, tip, protected = true, b.SHA, b.Protected
				break
			}
		}
		if !found {
			if len(rc.branches) < maxForgeBranches {
				s.putSetting(ctx, settledKey, "gone")
			}
			continue
		}
		if protected || tip == "" {
			continue
		}
		key := strandedRescueKey(c.forgeID, c.repo, c.branch, tip)
		if v, err := s.serverSetting(ctx, s.db.R, key); err == nil && v != "" {
			s.putSetting(ctx, settledKey, v)
			continue
		}
		ahead, err := bl.Ahead(ctx, f, c.repo, c.base, tip)
		if err != nil {
			s.putSetting(ctx, retryKey, strconv.FormatInt(nowMS+strandedRetryBackoff.Milliseconds(), 10))
			s.log.WarnContext(ctx, "rescue stranded branches: check ahead", "repo", c.repo, "branch", c.branch, "err", err)
			continue
		}
		if ahead <= 0 {
			s.putSetting(ctx, key, "0")
			s.putSetting(ctx, settledKey, "0")
			continue
		}
		crows, err := s.db.R.QueryContext(ctx, `SELECT number, title FROM pull_requests
			WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND base_ref = ? AND state = 'merged'
			  AND coalesce(merged_at, updated_at) > ?
			  AND coalesce(merged_at, updated_at) >= ?
			ORDER BY number`, c.forgeID, c.repo, c.branch, c.parentMergedAt, cutoff)
		if err != nil {
			continue
		}
		var strandedLines []string
		for crows.Next() {
			var num int
			var title string
			if crows.Scan(&num, &title) == nil {
				strandedLines = append(strandedLines, fmt.Sprintf("- #%d %s", num, title))
			}
		}
		crows.Close()
		if len(strandedLines) == 0 {
			continue
		}
		managed := s.draftFirstRepo(ctx, f, c.repo, c.base)
		title := fmt.Sprintf("Rescue stranded PRs on %s (merged after #%d)", c.branch, c.parentNum)
		body := fmt.Sprintf("Branch `%s` was already merged into `%s` in #%d, but %d pull request(s) subsequently merged into `%s` with no open PR to `%s` (`%s` is %d commit(s) ahead of `%s`, which may include pre-squash commits if #%d was squash-merged):\n\n%s\n\nOpened automatically by Waypoint so these merged changes flow through CI and the review gate into `%s`.",
			c.branch, c.base, c.parentNum, len(strandedLines), c.branch, c.base, c.branch, ahead, c.base, c.parentNum, strings.Join(strandedLines, "\n"), c.base)
		fp, err := dc.CreatePR(ctx, botForge(f), c.repo, NewPR{Title: title, Body: body, Head: c.branch, Base: c.base, Draft: managed})
		if err != nil {
			s.putSetting(ctx, retryKey, strconv.FormatInt(nowMS+strandedRetryBackoff.Milliseconds(), 10))
			s.log.WarnContext(ctx, "rescue stranded branches: create rescue PR", "repo", c.repo, "branch", c.branch, "err", err)
			continue
		}
		fp.wipAuto = managed
		if fp.HeadRepo == "" && !fp.fromFork {
			fp.sameRepo = true
		}
		if fp.HeadSHA == "" {
			fp.HeadSHA = tip
		}
		ref := fmt.Sprintf("#%d", fp.Number)
		s.putSetting(ctx, key, ref)
		s.putSetting(ctx, settledKey, ref)
		s.dropSetting(ctx, retryKey)
		pr, err := s.recordPR(ctx, f, c.repo, fp, true)
		if err != nil {
			s.log.WarnContext(ctx, "rescue stranded branches: record rescue PR", "repo", c.repo, "number", fp.Number, "err", err)
		} else if pr != nil {
			if pr.Agent == "" {
				if _, werr := s.writeRows(ctx, `UPDATE pull_requests SET agent = 'stranded branches' WHERE id = ? AND agent = ''`, pr.ID); werr == nil {
					pr.Agent = "stranded branches"
				}
			}
			blockArm := s.rescueArmBlocked(ctx, pr)
			if blockArm {
				if derr := s.declineAutoArmAfter(ctx, SystemActor(), pr.ID, 0); derr != nil {
					s.log.WarnContext(ctx, "rescue stranded branches: decline auto-arm", "repo", pr.Repo, "number", pr.Number, "err", derr)
				}
			}
			s.afterPRRecorded(ctx, f, pr)
			if cur, perr := s.prByID(ctx, s.db.R, pr.ID); perr == nil && cur != nil {
				pr = cur
			}
			if !blockArm && pr.ArmedAt == nil && pr.armDeclined == 0 && !pr.Outside {
				pol, ok, perr := s.repoMergePolicy(ctx, pr.ForgeID, pr.Repo)
				if perr == nil && ok && pol.AutoMerge {
					baseWhy, known := s.autoMergeBaseSkip(ctx, pr, pol, false)
					_, _, whyBlock, berr := s.branchUnarmedBlock(ctx, pr.Repo, pr.HeadRef, pr.ID)
					if berr == nil && known && baseWhy == "" && whyBlock == "" {
						if s.armRescuePR(ctx, pr) {
							if cur, perr := s.prByID(ctx, s.db.R, pr.ID); perr == nil && cur != nil {
								pr = cur
							}
						}
					}
				}
			}
			if pr.ArmedAt != nil && !s.ensureArmedBabysit(ctx, pr) && projectID != 0 {
				if owner, oerr := s.projectFallbackRunnerOwner(ctx, projectID, "claude"); oerr == nil && owner != 0 {
					s.babysitArmedAs(ctx, pr, owner)
				}
			}
		}
		kindLabel := "rescue PR"
		if managed {
			kindLabel = "managed draft rescue PR"
		}
		s.log.WarnContext(ctx, "rescued stranded branch with automatic pull request", "repo", c.repo, "branch", c.branch, "base", c.base, "pr", fp.Number, "ahead", ahead, "stranded_prs", len(strandedLines), "managed_draft", managed)
		s.audit(ctx, SystemActor(), AuditEntry{
			Action: "pr.rescue_stranded", Category: AuditControl, ProjectID: projectID,
			TargetType: "repo", Target: fmt.Sprintf("%s#%d", c.repo, fp.Number), URL: fp.URL, Actor: "stranded branches",
			Detail: fmt.Sprintf("opened %s #%d from stranded branch %s to %s (%d commit(s) ahead from %d PR(s) merged after #%d)",
				kindLabel, fp.Number, c.branch, c.base, ahead, len(strandedLines), c.parentNum),
		})
	}
}

// rescueArmBlocked enforces fail-closed review guards before an automatic
// stranded-branch rescue PR may be armed (WP-2378, Audit #4654.2, #4654.6):
//   - blocks arming if the branch's newest pre-PR review round recorded
//     quota_unreviewed (or cannot be read);
//   - when project AuditPRs is enabled (or unreadable), synchronously queues
//     the PR audit before arming and fails closed if no audit is queued/running
//     and the head is not already audited.
func (s *Service) rescueArmBlocked(ctx context.Context, pr *PullRequest) bool {
	if pr == nil || pr.Outside || pr.armDeclined != 0 {
		return true
	}
	var missed string
	qerr := s.db.R.QueryRowContext(ctx, `SELECT coalesce(json_extract(before_pr, '$.quota_unreviewed'), '') FROM work_log
		WHERE kind = 'review' AND before_pr != '' AND json_valid(before_pr)
			AND lower(coalesce(json_extract(before_pr, '$.repo'), '')) = lower(?)
			AND coalesce(json_extract(before_pr, '$.branch'), '') = ?
		ORDER BY id DESC LIMIT 1`, pr.Repo, pr.HeadRef).Scan(&missed)
	if (qerr != nil && !errors.Is(qerr, sql.ErrNoRows)) || missed != "" {
		return true
	}
	auditOn, aerr := s.auditsWanted(ctx, pr)
	if aerr != nil {
		return true
	}
	if auditOn {
		s.requestPRAudit(ctx, pr.ID)
		going, _, gerr := s.auditGoingErr(ctx, pr.ID)
		audited, herr := s.headAudited(ctx, pr)
		if gerr != nil || herr != nil || (going == 0 && !audited) {
			return true
		}
	}
	return false
}

// armRescuePR arms an automatic stranded-branch rescue PR (open or managed
// draft-first) under mergeSettingAgent so CI, the review gate, and babysitting
// land it automatically when the repo's Merge automatically policy allows (WP-2378).
func (s *Service) armRescuePR(ctx context.Context, pr *PullRequest) bool {
	if pr == nil || pr.Outside || pr.armDeclined != 0 {
		return false
	}
	armed := false
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		projectID, err := s.attachedProject(ctx, t, pr.ForgeID, pr.Repo)
		if err != nil {
			return err
		}
		res, err := t.ExecContext(ctx, `UPDATE pull_requests
			SET armed_at = ?, armed_by = NULL, armed_agent = ?, armed_style = '', armed_note = '',
				agent = CASE WHEN agent = '' THEN 'stranded branches' ELSE agent END
			WHERE id = ? AND armed_at IS NULL AND arm_declined = 0 AND superseded_at IS NULL AND outside = 0
				AND (state = 'open' OR (state = 'draft' AND wip_auto = 1))`,
			s.nowMS(), mergeSettingAgent, pr.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		armed = true
		t.audit(AuditEntry{
			Action: "pr.arm", Category: AuditApproval, ProjectID: projectID,
			TargetType: "pr", TargetID: pr.ID, Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number),
			URL: pr.URL, Detail: "set “" + pr.Title + "” to merge when ready",
			About: "stranded branches", Actor: mergeSettingName,
		})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "armed", Data: map[string]any{"pr_id": pr.ID}})
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "rescue stranded branches: arm rescue PR", "repo", pr.Repo, "number", pr.Number, "err", err)
		return false
	}
	return armed
}
