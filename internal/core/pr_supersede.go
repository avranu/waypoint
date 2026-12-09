package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	maxSupersedeBy         = 20
	supersededBotRunPrefix = "Superseded by "
)

type prCloser interface {
	ClosePR(ctx context.Context, f *Forge, repo string, number int) error
}

// SupersedeTarget names a replacement pull request (same repo when Repo is "").
type SupersedeTarget struct {
	Repo   string `json:"repo,omitempty"`
	Number int    `json:"number"`
}

// SupersedePRInput is what wp pr supersede takes (WP-2157).
type SupersedePRInput struct {
	// By names one or more replacement pull requests.
	By []SupersedeTarget `json:"by"`
	// KeepOpen leaves the pull request open on the forge instead of closing it.
	KeepOpen bool `json:"keep_open,omitempty"`
	// Note is an optional explanation added to the forge comment and audit log.
	Note string `json:"note,omitempty"`
}

// SupersedePRResult reports what SupersedePullRequest did.
type SupersedePRResult struct {
	PR              *PRDetail `json:"pr"`
	Disarmed        bool      `json:"disarmed"`
	StoppedBabysit  bool      `json:"stopped_babysit"`
	CancelledAudits int       `json:"cancelled_audits"`
	CancelledRuns   int       `json:"cancelled_runs"`
	Commented       bool      `json:"commented"`
	Closed          bool      `json:"closed"`
	Warning         string    `json:"warning,omitempty"`
}

// SupersedePullRequest marks prID as replaced by in.By (WP-2157): it disarms
// auto-merge and declines future auto-arming, leaves the merge queue, clears
// draft-first promotion, stops babysitting (cancelling any active round job),
// cancels queued/running PR audits (without waiving them) and bot review runs,
// posts a comment on the forge, and closes the pull request on the forge unless
// in.KeepOpen is set.
func (s *Service) SupersedePullRequest(ctx context.Context, actor *Actor, prID int64, in SupersedePRInput) (*SupersedePRResult, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	projectID, err := s.mayEditPRIn(ctx, actor, pr)
	if err != nil {
		return nil, err
	}
	var agentAuth *agentSupersedeCtx
	var needExactMergedDup bool
	if actor.WritesAsAgent() {
		agentAuth, needExactMergedDup, err = s.prepareAgentSupersede(ctx, pr)
		if err != nil {
			return nil, err
		}
	}
	if pr.State == "merged" {
		return nil, invalid("this pull request is already merged")
	}
	if len(in.By) == 0 {
		return nil, invalid("name at least one replacement pull request (--by)")
	}
	if len(in.By) > maxSupersedeBy {
		return nil, invalid("at most %d replacement pull requests may be named", maxSupersedeBy)
	}

	vis, visArgs := prVisible(actor, 0)
	refs := make([]SupersededRef, 0, len(in.By))
	replacements := make([]*PullRequest, 0, len(in.By))
	for _, target := range in.By {
		if target.Number <= 0 {
			return nil, invalid("replacement pull request number must be positive")
		}
		repo := cmp(strings.TrimSpace(target.Repo), pr.Repo)
		other, err := scanPR(s.db.R.QueryRowContext(ctx, `SELECT `+prCols+` FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND number = ?`,
			pr.ForgeID, repo, target.Number))
		unknown := notFound(fmt.Sprintf("pull request %s#%d (Waypoint knows only the repos attached to it)", repo, target.Number))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, unknown
		} else if err != nil {
			return nil, err
		}
		var n int
		// #nosec G202 -- vis is a fixed condition; values are bound
		if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM pull_requests p WHERE p.id = ? AND `+vis, append([]any{other.ID}, visArgs...)...).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, unknown
		}
		if other.ID == pr.ID {
			return nil, invalid("a pull request can't supersede itself")
		}
		if other.State == "closed" {
			return nil, invalid("%s#%d is closed without merging and can't supersede #%d", other.Repo, other.Number, pr.Number)
		}
		if other.SupersededAt != nil {
			return nil, invalid("%s#%d is itself superseded and can't supersede #%d", other.Repo, other.Number, pr.Number)
		}
		if slices.ContainsFunc(refs, func(r SupersededRef) bool { return r.PRID == other.ID }) {
			continue
		}
		var apart bool
		// #nosec G202 -- the joined SQL is fixed text; values are bound
		if err := s.db.R.QueryRowContext(ctx, `SELECT `+mergeWaitApart+` FROM pull_requests o WHERE o.id = ?`,
			pr.ForgeID, pr.Repo, pr.ForgeID, pr.Repo, other.ID).Scan(&apart); err != nil {
			return nil, err
		}
		refs = append(refs, SupersededRef{PRID: other.ID, Repo: other.Repo, Number: other.Number, Apart: apart})
		replacements = append(replacements, other)
	}
	if needExactMergedDup && !hasMergedSameHeadReplacement(pr, replacements) {
		return nil, errAgentSupersedeForbidden
	}

	note := strings.TrimSpace(excerpt(in.Note, 500))
	rawRefs, _ := json.Marshal(refs)
	byText := formatSupersededBy(pr.Repo, refs)
	res := &SupersedePRResult{}

	// Hold babysitLocks across the supersede write and babysit stop so an
	// in-flight babysitStepHeld (or the EvPRActivity wakeup from step 1)
	// cannot race ahead or queue a new round before babysit is stopped.
	unlockBabysit := s.babysitLocks.lock(pr.ID)

	// 1. Mark superseded, disarm, leave merge line, and clear draft-first under merge lock.
	var alreadySame bool
	var prState string
	unlockMerge := forgeLocks.lock(fmt.Sprintf("merge:%d", pr.ID))
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prByID(ctx, t, pr.ID)
		if err != nil {
			return err
		}
		if cur.State == "merged" {
			return invalid("this pull request is already merged")
		}
		curReplacements := make([]*PullRequest, 0, len(refs))
		for _, ref := range refs {
			other, err := s.prByID(ctx, t, ref.PRID)
			if err != nil {
				return err
			}
			if other.State == "closed" {
				return invalid("%s#%d is closed without merging and can't supersede #%d", other.Repo, other.Number, cur.Number)
			}
			if other.SupersededAt != nil {
				return invalid("%s#%d is itself superseded and can't supersede #%d", other.Repo, other.Number, cur.Number)
			}
			curReplacements = append(curReplacements, other)
		}
		if actor.WritesAsAgent() {
			curForge, err := s.scanForge(t.QueryRowContext(ctx, `SELECT `+forgeCols+` FROM forges WHERE id = ?`, cur.ForgeID))
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return notFound("forge")
				}
				return err
			}
			needDup, err := s.checkAgentSupersedeIntrinsic(ctx, t, curForge, cur, agentAuth)
			if err != nil {
				return err
			}
			if needDup && !hasMergedSameHeadReplacement(cur, curReplacements) {
				return errAgentSupersedeForbidden
			}
		}
		prState = cur.State
		res.Disarmed = cur.ArmedAt != nil
		alreadySame = cur.SupersededAt != nil && sameSupersededRefs(cur.supersededBy, refs)
		hasAutoLabel := slices.ContainsFunc(cur.Labels, func(l string) bool { return strings.EqualFold(l, automergeLabel) })
		if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET
			superseded_at = coalesce(superseded_at, ?), superseded_by = ?, superseded_note = ?,
			armed_at = NULL, armed_by = NULL, armed_agent = '', armed_style = '', armed_note = '',
			armed_label = CASE WHEN armed_label = 1 OR ? THEN 2 ELSE armed_label END,
			arm_declined = 1, merge_wake_at = NULL, merge_retry_n = 0, queued_at = NULL,
			wip_auto = 0, ready_cand = 0
			WHERE id = ?`, s.nowMS(), string(rawRefs), note, hasAutoLabel, pr.ID); err != nil {
			return err
		}
		if err := closeLineSpan(ctx, t, pr.ID, s.now(), "superseded"); err != nil {
			return err
		}
		detail := fmt.Sprintf("superseded “%s” by %s", excerpt(cur.Title, 120), byText)
		if note != "" {
			detail += ": " + excerpt(note, 200)
		}
		t.audit(AuditEntry{Action: "pr.supersede", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: detail})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "superseded", Data: map[string]any{"pr_id": pr.ID}})
		return nil
	})
	unlockMerge()
	if err != nil {
		unlockBabysit()
		return nil, err
	}

	bg := context.WithoutCancel(ctx)
	who := actorName(actor)

	// 2. Stop active or gave-up babysitting (cancelling any running round job).
	b, berr := s.latestBabysit(ctx, s.db.R, pr.ID)
	if berr == nil && b != nil && (b.Active || b.State == BabysitGaveUp) {
		if b.JobID != 0 {
			s.cancelStepJob(bg, b.JobID, fmt.Sprintf("Pull request #%d was superseded by %s (%s).", pr.Number, byText, who))
		}
		s.settleHandoffs(bg, b, pr, handoffCleared)
		if err := s.endBabysit(bg, b, pr, BabysitStopped, "superseded by "+byText); err != nil {
			s.log.WarnContext(ctx, "stop babysit for superseded pull request", "pr", pr.ID, "err", err)
		} else {
			res.StoppedBabysit = true
			s.audit(bg, actor, AuditEntry{Action: "pr.babysit", ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
				Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "stopped (superseded by " + byText + ")"})
			if !actor.WritesAsAgent() || actor.Session != b.sessionID {
				s.babysitTell(bg, b, pr, "stopped", fmt.Sprintf("Waypoint stopped babysitting %s#%d: superseded by %s (%s).", pr.Repo, pr.Number, byText, who))
			}
		}
	}
	unlockBabysit()

	// 3. Cancel queued or running PR audits on this PR using the superseded
	// auto-cancel marker + request_key release so they neither count as
	// headAudited nor shadow older audits if a person later unsupersedes it.
	// Agents cancel only automatic PR audits (pr-audit:*); never AuditCheck
	// or AuditObjective.
	auditQuery := `SELECT id FROM code_audits WHERE pr_id = ? AND purpose = '' AND status IN (?, ?) ORDER BY id`
	if actor.WritesAsAgent() {
		auditQuery = `SELECT id FROM code_audits WHERE pr_id = ? AND purpose = '' AND request_key LIKE 'pr-audit:%' AND status IN (?, ?) ORDER BY id`
	}
	if rows, qerr := s.db.R.QueryContext(ctx, auditQuery, pr.ID, AuditQueued, AuditRunning); qerr == nil {
		var auditIDs []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				auditIDs = append(auditIDs, id)
			}
		}
		_ = rows.Close()
		reason := supersededAuditPrefix + "pull request superseded by " + byText + "."
		jobReason := fmt.Sprintf("Pull request #%d was superseded by %s.", pr.Number, byText)
		for _, id := range auditIDs {
			if _, cerr := s.cancelAudit(bg, SystemActor(), id, reason, jobReason, true); cerr == nil {
				res.CancelledAudits++
			}
		}
	}

	// 4. Cancel queued or running bot review/reply runs on this PR.
	if rows, qerr := s.db.R.QueryContext(ctx, `SELECT id FROM bot_runs WHERE pr_id = ? AND status IN ('queued', 'running') ORDER BY id`, pr.ID); qerr == nil {
		var runIDs []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				runIDs = append(runIDs, id)
			}
		}
		_ = rows.Close()
		for _, id := range runIDs {
			ended, cerr := s.endBotRun(bg, id, "cancelled", supersededBotRunPrefix+byText+".", "", nil, "")
			if cerr == nil && ended {
				s.botMu.Lock()
				if cancel := s.botCancels[id]; cancel != nil {
					cancel()
				}
				s.botMu.Unlock()
				s.cancelBotRunJobs(bg, id)
				res.CancelledRuns++
			}
		}
	}

	// 5. Post forge comment and optionally close on the forge (outside locks and s.write).
	var warnings []string
	f, ferr := s.forgeByID(ctx, pr.ForgeID)
	if ferr != nil {
		warnings = append(warnings, "could not look up forge: "+ferr.Error())
	} else {
		needComment := !alreadySame
		if !needComment {
			var prior int
			if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM pr_events WHERE pr_id = ? AND own = 1 AND body LIKE 'Superseded by %'`, pr.ID).Scan(&prior) == nil && prior == 0 {
				needComment = true
			}
		}
		if needComment {
			if prc, ok := s.Forges.(ForgePRs); ok {
				comment := "Superseded by " + byText + "."
				if note != "" {
					comment += "\n\n" + note
				}
				c, cerr := prc.PostPRComment(ctx, f, pr.Repo, pr.Number, comment)
				if cerr != nil {
					s.log.WarnContext(ctx, "post supersede comment on forge", "repo", pr.Repo, "number", pr.Number, "err", cerr)
					warnings = append(warnings, "could not post forge comment: "+cerr.Error())
				} else {
					res.Commented = true
					s.noteOwnComment(bg, pr.ID, c, 0, "", "")
				}
			}
		}
		if !in.KeepOpen && prState != "closed" {
			if cl, ok := s.Forges.(prCloser); ok {
				if cerr := cl.ClosePR(ctx, f, pr.Repo, pr.Number); cerr != nil {
					s.log.WarnContext(ctx, "close superseded pull request on forge", "repo", pr.Repo, "number", pr.Number, "err", cerr)
					warnings = append(warnings, "could not close on the forge (left open and disarmed): "+cerr.Error())
				} else {
					res.Closed = true
					recordedClosed := false
					if prc, ok := s.Forges.(ForgePRs); ok {
						if fresh, gerr := prc.GetPR(bg, f, pr.Repo, pr.Number); gerr == nil && fresh != nil && fresh.State == "closed" {
							if _, rerr := s.recordPR(bg, f, pr.Repo, fresh, false); rerr != nil {
								s.log.WarnContext(ctx, "record closed superseded pull request", "repo", pr.Repo, "number", pr.Number, "err", rerr)
							} else {
								recordedClosed = true
							}
							s.applyLinkState(bg, fresh.URL, s.linkItem(bg, f, &ForgeItem{Number: fresh.Number, Title: fresh.Title, State: fresh.State, URL: fresh.URL, IsPR: true, Author: fresh.Author}))
						}
					}
					if !recordedClosed {
						now := s.nowMS()
						if werr := s.write(bg, SystemActor(), func(t *tx) error {
							if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET state = 'closed', closed_at = coalesce(closed_at, ?), updated_at = ? WHERE id = ? AND state IN ('open', 'draft')`,
								now, now, pr.ID); err != nil {
								return err
							}
							t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "closed", Data: map[string]any{"pr_id": pr.ID}})
							return nil
						}); werr != nil {
							s.log.WarnContext(ctx, "mark superseded pull request closed", "repo", pr.Repo, "number", pr.Number, "err", werr)
						}
						s.nudgeMergeWaiters(bg, pr)
						s.clearPRAuditDeferred(bg, pr.ID)
					}
				}
			} else {
				warnings = append(warnings, "this forge client can't close pull requests; left open and disarmed")
			}
		}
	}

	s.nudgeLine(bg, pr)
	res.Warning = strings.Join(warnings, "; ")
	detail, err := s.GetPullRequest(ctx, actor, pr.ID)
	if err != nil {
		return nil, err
	}
	res.PR = detail
	return res, nil
}

// UnsupersedePullRequest clears the superseded state on a pull request
// (WP-2157). Only a person may clear it so an agent cannot use supersede +
// unsupersede to cancel running reviews or lift review-comment holds.
func (s *Service) UnsupersedePullRequest(ctx context.Context, actor *Actor, prID int64) (*PRDetail, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	if actor.WritesAsAgent() {
		return nil, forbidden("only a person can clear a superseded pull request")
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	projectID, err := s.mayEditPRIn(ctx, actor, pr)
	if err != nil {
		return nil, err
	}
	unlock := forgeLocks.lock(fmt.Sprintf("merge:%d", pr.ID))
	err = s.write(ctx, actor, func(t *tx) error {
		cur, err := s.prByID(ctx, t, pr.ID)
		if err != nil {
			return err
		}
		if cur.SupersededAt == nil {
			return nil
		}
		if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET superseded_at = NULL, superseded_by = '', superseded_note = '' WHERE id = ?`, pr.ID); err != nil {
			return err
		}
		t.audit(AuditEntry{Action: "pr.unsupersede", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "cleared superseded state on “" + excerpt(cur.Title, 120) + "”"})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "unsuperseded", Data: map[string]any{"pr_id": pr.ID}})
		return nil
	})
	unlock()
	if err != nil {
		return nil, err
	}
	return s.GetPullRequest(ctx, actor, pr.ID)
}

func sameSupersededRefs(a, b []SupersededRef) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].PRID != b[i].PRID || !strings.EqualFold(a[i].Repo, b[i].Repo) || a[i].Number != b[i].Number {
			return false
		}
	}
	return true
}

// filterVisibleSuperseded strips cross-repo replacement refs the actor cannot
// see so PRDetail / PRList never leak pull requests from hidden projects.
func (s *Service) filterVisibleSuperseded(ctx context.Context, actor *Actor, prs []*PRSummary) error {
	var checkIDs []any
	seen := map[int64]bool{}
	for _, p := range prs {
		for _, r := range p.SupersededBy {
			if r.PRID != 0 && !strings.EqualFold(r.Repo, p.Repo) && !seen[r.PRID] {
				seen[r.PRID] = true
				checkIDs = append(checkIDs, r.PRID)
			}
		}
	}
	if len(checkIDs) == 0 {
		return nil
	}
	vis, visArgs := prVisible(actor, 0)
	args := append(checkIDs, visArgs...)
	// #nosec G202 -- idList and vis are fixed SQL fragments; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT p.id FROM pull_requests p WHERE p.id IN (`+idList(len(checkIDs))+`) AND `+vis, args...)
	if err != nil {
		return err
	}
	visible := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		visible[id] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range prs {
		if len(p.SupersededBy) == 0 {
			continue
		}
		var kept []SupersededRef
		for _, r := range p.SupersededBy {
			if strings.EqualFold(r.Repo, p.Repo) || r.PRID == 0 || visible[r.PRID] {
				kept = append(kept, r)
			}
		}
		p.SupersededBy = kept
	}
	return nil
}

var errAgentSupersedeForbidden = forbidden("agents can only supersede agent- or bot-authored pull requests (or exact merged duplicates of shared-account worktree pull requests); a person supersedes this one")

// agentSupersedeCtx carries forge token logins resolved outside s.write so the
// in-transaction TOCTOU re-check never performs forge HTTP calls.
type agentSupersedeCtx struct {
	botLogin string
	ownLogin string
}

// isTrustedBotLogin matches accounts that cannot be confused with ordinary
// person logins: GitHub App "[bot]" accounts and exact known automation logins.
// Unlike isBotLogin, arbitrary "-bot"/"_bot" suffixes and prefix variants are
// NOT trusted here (WP-947); custom bot accounts should be listed in
// forge_people as agent accounts (user_id NULL).
func isTrustedBotLogin(login string) bool {
	l := strings.ToLower(strings.TrimSpace(login))
	if l == "" {
		return false
	}
	if strings.HasSuffix(l, "[bot]") && len(l) > len("[bot]") {
		return true
	}
	return slices.Contains(knownBots, l)
}

// isAgentWorktreeBranch reports whether headRef carries a non-empty suffix
// under an unambiguous tool-generated worktree branch prefix (WP-2278).
func isAgentWorktreeBranch(headRef string) bool {
	ref := strings.TrimSpace(headRef)
	ref = strings.TrimPrefix(ref, "refs/heads/")
	low := strings.ToLower(ref)
	for _, p := range []string{"worktree-", "t3/"} {
		if rest, ok := strings.CutPrefix(low, p); ok && rest != "" {
			return true
		}
	}
	return false
}

// hasMergedSameHeadReplacement reports whether replacements contains an
// already-merged PR in pr.Repo whose HeadSHA matches pr.HeadSHA.
func hasMergedSameHeadReplacement(pr *PullRequest, replacements []*PullRequest) bool {
	if pr.HeadSHA == "" {
		return false
	}
	for _, r := range replacements {
		if r.State == "merged" && strings.EqualFold(r.Repo, pr.Repo) && sameSHA(pr.HeadSHA, r.HeadSHA) {
			return true
		}
	}
	return false
}

// prepareAgentSupersede resolves forge token logins outside any DB write
// transaction and checks whether pr is intrinsically eligible for an agent to
// supersede (WP-2157, WP-2278).
func (s *Service) prepareAgentSupersede(ctx context.Context, pr *PullRequest) (*agentSupersedeCtx, bool, error) {
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return nil, false, err
	}
	auth := &agentSupersedeCtx{}
	if pr.Agent == "" {
		auth.botLogin = s.forgeBotLogin(ctx, f)
		auth.ownLogin = s.forgeOwnLogin(ctx, f)
	}
	needDup, err := s.checkAgentSupersedeIntrinsic(ctx, s.db.R, f, pr, auth)
	if err != nil {
		return nil, false, err
	}
	return auth, needDup, nil
}

// checkAgentSupersedeIntrinsic decides whether an agent may supersede pr
// (WP-2157, WP-2278). Agents may supersede:
//  1. Non-outside, non-mirror, non-fork pull requests already attributed to an
//     agent (pr.Agent != "").
//  2. In-repo (head_repo == repo), non-outside, non-mirror pull requests whose
//     direct forge author is an admin-configured forge agent account
//     (forge_people with user_id NULL), Waypoint's own non-person forge token
//     account (bot or main token login when not mapped to a person), or a
//     strictly trusted non-person bot login (isTrustedBotLogin).
//  3. In-repo, non-outside, non-mirror pull requests opened under a shared
//     account (forge_people with person_only = 0) on an unambiguous worktree
//     branch (worktree-* / t3/*) — returning needExactMergedDup = true so the
//     caller requires an already-merged same-repo replacement with the exact
//     same HeadSHA.
//
// Genuine human-authored pull requests (person_only accounts, shared-account
// PRs without an exact merged duplicate on a worktree branch, forks, unknown
// headRepo, mirror copies, spoofed bodies, and unlisted non-bot contributors)
// remain protected so only a person can supersede them.
func (s *Service) checkAgentSupersedeIntrinsic(ctx context.Context, q queryer, f *Forge, pr *PullRequest, auth *agentSupersedeCtx) (needExactMergedDup bool, err error) {
	if pr.Outside {
		return false, errAgentSupersedeForbidden
	}
	author := strings.TrimSpace(pr.forgeAuthor)
	// D14 anti-mirror & anti-spoofing guards apply even when pr.Agent != ""
	// (e.g. a mirrored GitHub PR or spoofed body carrying a coding-agent trailer).
	if f.MirrorAccount != "" {
		if (author != "" && strings.EqualFold(author, f.MirrorAccount)) ||
			(pr.Author != "" && strings.EqualFold(strings.TrimSpace(pr.Author), f.MirrorAccount)) {
			return false, errAgentSupersedeForbidden
		}
	}
	if author != "" && pr.Author != "" && !strings.EqualFold(strings.TrimSpace(pr.Author), author) {
		return false, errAgentSupersedeForbidden
	}
	// Reject known fork PRs even when pr.Agent != "".
	if pr.headRepo != "" && !strings.EqualFold(pr.headRepo, pr.Repo) {
		return false, errAgentSupersedeForbidden
	}
	if pr.Agent != "" {
		return false, nil
	}
	// Inferred (pr.Agent == "") rules fail closed on unknown headRepo (e.g.
	// deleted forks) and missing direct forgeAuthor.
	if pr.headRepo == "" || author == "" {
		return false, errAgentSupersedeForbidden
	}
	kind, personOnly, err := s.forgeAccountErr(ctx, q, f, author)
	if err != nil {
		return false, err
	}
	if kind == forgeLoginAgentAcct {
		return false, nil
	}
	if kind != forgeLoginPerson {
		if auth != nil && ((auth.botLogin != "" && strings.EqualFold(author, auth.botLogin)) ||
			(auth.ownLogin != "" && strings.EqualFold(author, auth.ownLogin))) {
			return false, nil
		}
		if isTrustedBotLogin(author) {
			return false, nil
		}
	}
	if kind == forgeLoginPerson && !personOnly && isAgentWorktreeBranch(pr.HeadRef) {
		return true, nil
	}
	return false, errAgentSupersedeForbidden
}
