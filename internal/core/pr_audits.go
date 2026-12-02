package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// auditWaitMax is how long after a runner took it an audit still holds
	// the babysitter and the merge back; auditQueueWait is how long one no
	// runner has taken yet does. A busy runner (one job at a time, a babysit
	// round on it) must not stall a pull request: the feature fails open.
	auditWaitMax   = 5 * time.Hour
	auditQueueWait = 15 * time.Minute
	// prAuditKey makes the request once for a pull request's head.
	prAuditKey = "pr-audit:%d:%s"
	// supersededAuditPrefix begins the cancellation error on PR audits
	// auto-cancelled by a push so newestOf skips them instead of letting them
	// hide an earlier done audit's findings (WP-2153).
	supersededAuditPrefix = "Superseded by push to "
	// AuditFootprint is the purpose of the drift guard's check (WP-440):
	// not the pull request's audit, so it neither stands in for one at a
	// head nor hides one's findings.
	AuditFootprint = "footprint"
	// AuditCheck is the purpose of a review round's check of the findings
	// its session rejected or fixed (checkMarks, WP-1320): like a footprint
	// check, never the pull request's audit.
	AuditCheck = "check"
)

// auditStartsRound: a finding of this severity, still to do, is work for a
// babysitting round. A low one goes in the packet but starts nothing.
func auditStartsRound(severity string) bool {
	return severity == "critical" || severity == "high" || severity == "medium"
}

// auditHoldsMerge: a finding of this severity, still to do, holds the merge.
func auditHoldsMerge(severity string) bool { return severity == "critical" || severity == "high" }

// onPRAudit is dispatch's part: a pull request opened or marked ready gets
// its audit, a push cancels superseded PR audits when staleness is reliably
// detectable (WP-2153), and news of an audit moves its pull request on.
func (s *Service) onPRAudit(ctx context.Context, e *Event) {
	switch {
	case e.Kind == EvPRUpdated && e.New == "opened", e.Kind == EvPRActivity && e.New == "ready":
		prID := eventPRID(e)
		if prID == 0 || e.ProjectID == 0 {
			return
		}
		if p, err := s.projectByID(ctx, s.db.R, e.ProjectID); err != nil || !p.Settings.AuditPRs || p.Archived {
			return
		}
		s.requestPRAudit(context.WithoutCancel(ctx), prID)
	case e.Kind == EvPRActivity && e.New == "pushed":
		if prID := eventPRID(e); prID != 0 {
			s.goBG(func() { s.cancelSupersededPRAudits(withoutLineLocks(context.WithoutCancel(ctx)), prID) })
		}
	case e.Kind == EvCodeAudit:
		ended := e.Field == "" && e.Old != e.New && slices.Contains([]string{AuditDone, AuditFailed, AuditLimited, AuditCancelled}, e.New)
		if e.Field != "findings" && !ended {
			return
		}
		id, _ := e.Data["audit"].(int64)
		var prID int64
		var handed bool
		if id == 0 || s.db.R.QueryRowContext(ctx, `SELECT coalesce(pr_id, 0), purpose = '' AND request_key NOT LIKE 'pr-audit:%'
				AND EXISTS (SELECT 1 FROM work_log w WHERE w.kind = 'review' AND w.audit_id = code_audits.id)
			FROM code_audits WHERE id = ?`, id).Scan(&prID, &handed) != nil || prID == 0 {
			return
		}
		if ended && handed && (e.New == AuditFailed || e.New == AuditLimited) && e.ProjectID != 0 {
			if p, err := s.projectByID(ctx, s.db.R, e.ProjectID); err == nil && p.Settings.AuditPRs && !p.Archived {
				s.requestPRAudit(context.WithoutCancel(ctx), prID)
			}
		}
		s.goBG(func() { s.maybeAutoMerge(withoutLineLocks(context.WithoutCancel(ctx)), prID) })
	}
}

func prAuditDeferredKey(prID int64) string {
	return fmt.Sprintf("pr_audit_deferred:%d", prID)
}

func (s *Service) prAuditDeferred(ctx context.Context, prID int64) (bool, error) {
	v, err := s.serverSetting(ctx, s.db.R, prAuditDeferredKey(prID))
	if err != nil {
		return false, err
	}
	return v != "", nil
}

func (s *Service) clearPRAuditDeferred(ctx context.Context, prID int64) {
	if deferred, err := s.prAuditDeferred(ctx, prID); err == nil && deferred {
		s.dropSetting(ctx, prAuditDeferredKey(prID))
	}
}

// requestPRAudit asks for the audit of a pull request's head, once. It runs
// on the runner of whoever armed the pull request, else its author, under the
// runner gate RequestAudit applies; a pull request that gate refuses (a
// stranger's, a fork's) is not audited, and nothing else is told.
func (s *Service) requestPRAudit(ctx context.Context, prID int64) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return
	}
	if !pr.Outside && (pr.State == "open" || pr.State == "draft") && pr.HeadSHA != "" {
		if conflict, checking := pr.mergeState(s.now()); conflict || checking {
			if on, err := s.auditsWanted(ctx, pr); err == nil && on {
				if read, err := s.headAudited(ctx, pr); err == nil && !read {
					s.putSetting(ctx, prAuditDeferredKey(pr.ID), "1")
					if checking {
						s.scheduleMergeRecheck(ctx, pr.ID)
					}
				}
			}
			return
		}
	}
	s.clearPRAuditDeferred(ctx, pr.ID)
	s.askHeadAudit(ctx, pr)
}

// auditOwed is who runs the audit pr's head owes and nobody has asked for yet
// (the babysit owner), 0 when it owes none: AuditPRs off in every project it
// would be asked for, an outside or fork pull request, no owner the runner
// gate accepts, or a change already audited (headAudited). The line waits for
// an owed audit (unsettled), so it shares these conditions: a pull request
// must never wait for an audit nobody will create (WP-1852). A read that
// fails is an error: whether one is owed isn't known.
func (s *Service) auditOwed(ctx context.Context, pr *PullRequest) (int64, error) {
	if pr.Outside || (pr.State != "open" && pr.State != "draft") || pr.HeadSHA == "" {
		return 0, nil
	}
	if pr.headRepo != "" && !strings.EqualFold(pr.headRepo, pr.Repo) {
		return 0, nil
	}
	if conflict, checking := pr.mergeState(s.now()); conflict || checking {
		return 0, nil
	}
	if on, err := s.auditsWanted(ctx, pr); err != nil || !on {
		return 0, err
	}
	if read, err := s.headAudited(ctx, pr); err != nil || read {
		return 0, err
	}
	return s.babysitOwnerErr(ctx, pr) // 0: not a member's, the runner gate would refuse it
}

// auditsWanted: AuditPRs is on, unarchived, in a project that hears of pr's
// opening (botProjects) or of its ready mark (attachedProject).
func (s *Service) auditsWanted(ctx context.Context, pr *PullRequest) (bool, error) {
	first, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil {
		return false, err
	}
	ids, err := s.botProjects(ctx, pr.ForgeID, pr.Repo)
	if err != nil {
		return false, err
	}
	for _, id := range append(ids, first) {
		if id == 0 {
			continue
		}
		p, err := s.projectByID(ctx, s.db.R, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if p.Settings.AuditPRs && !p.Archived {
			return true, nil
		}
	}
	return false, nil
}

// requestHeadAudit asks for pr's audit when its head owes one, and says
// whether an audit of the head now exists to wait for: false when none is
// owed, RequestAudit refused (logged), or the request's key already names an
// audit of another commit, which nothing would replace.
func (s *Service) requestHeadAudit(ctx context.Context, pr *PullRequest) (bool, error) {
	owner, err := s.auditOwed(ctx, pr)
	if err != nil || owner == 0 {
		return false, err
	}
	ledger, err := s.auditLedger(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read what a pull request was told before its audit", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		return false, err
	}
	over, err := s.auditedBefore(ctx, pr)
	if err != nil {
		s.log.WarnContext(ctx, "read what a pull request's earlier audit read", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		return false, err
	}
	a, err := s.RequestAudit(ctx, SystemActor(), AuditInput{PRID: pr.ID, Via: "system", owner: owner, head: pr.HeadSHA, ledger: ledger, over: over,
		requestKey: fmt.Sprintf(prAuditKey, pr.ID, strings.ToLower(pr.HeadSHA))})
	if err != nil {
		s.log.Info("audit a pull request skipped", "repo", pr.Repo, "number", pr.Number, "err", err)
		return false, nil
	}
	if sameSHA(a.Ref, pr.HeadSHA) {
		s.clearPRAuditDeferred(ctx, pr.ID)
		s.noteAuditHeadDiff(ctx, pr)
		return true, nil
	}
	return false, nil
}

// auditedBefore is the earlier head a later head's audit follows up (WP-1938):
// the ref of the pull request's newest finished audit of the pull request's
// own change that read another change than the head's. "" when there is none,
// and the head's audit reads the whole change.
func (s *Service) auditedBefore(ctx context.Context, pr *PullRequest) (string, error) {
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return "", err
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT ref, attempts FROM code_audits WHERE pr_id = ? AND purpose = '' AND status = ? AND target = 'pr' AND paths = '[]' AND exclude = '[]' AND min_severity = '' AND focus = '[]' AND max_findings = 0 ORDER BY id DESC`, pr.ID, AuditDone)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var ref, attemptsJSON string
		if err := rows.Scan(&ref, &attemptsJSON); err != nil {
			return "", err
		}
		var a CodeAudit
		if attemptsJSON != "" {
			_ = json.Unmarshal([]byte(attemptsJSON), &a.Attempts)
		}
		if a.readNothing() {
			continue
		}
		if shaRE.MatchString(ref) && !slices.ContainsFunc(heads, func(h string) bool { return sameSHA(ref, h) }) {
			return ref, nil
		}
	}
	return "", rows.Err()
}

// askHeadAudit is requestHeadAudit for a caller that doesn't wait on the
// answer: a read that fails is logged, and the next look asks again.
func (s *Service) askHeadAudit(ctx context.Context, pr *PullRequest) {
	if _, err := s.requestHeadAudit(ctx, pr); err != nil && readFault(err) {
		s.log.WarnContext(ctx, "read whether a pull request's head owes an audit", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
	}
}

// prAuthorModel names what wrote a pull request's change, for keeping its
// audit from the same family of model (gatewayExcludeFor): the model of the
// newest agent session on its branch, and the coding agent its own text
// names. "" when neither is known (a person's pull request).
func (s *Service) prAuthorModel(ctx context.Context, pr *PullRequest) string {
	var model string
	if pr.HeadRef != "" && pr.HeadRef != pr.BaseRef {
		if err := s.db.R.QueryRowContext(ctx, `SELECT model FROM agent_sessions WHERE branch = ? AND lower(repo) = lower(?) AND model != ''
			ORDER BY last_seen_at DESC, id DESC LIMIT 1`, pr.HeadRef, pr.Repo).Scan(&model); err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.log.Info("a pull request's author model", "repo", pr.Repo, "number", pr.Number, "err", err)
		}
	}
	return strings.TrimSpace(model + " " + pr.Agent)
}

// headAudited: some audit of the pull request, in any state, read this
// head's change (a footprint check isn't one). A review round's audit handed
// to the pull request that ended without an answer doesn't count: it was the
// change's review, and nothing else would replace it (WP-1250). An audit
// Waypoint auto-cancelled as superseded by a push also doesn't count, so a
// branch reset back to that commit still owes its audit (WP-2153). A pull
// request's own audit otherwise still counts in any state, even when a round
// reused it: asking again by its key would only find it.
func (s *Service) headAudited(ctx context.Context, pr *PullRequest) (bool, error) {
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return false, err
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT a.ref FROM code_audits a WHERE a.pr_id = ? AND a.purpose = ''
		AND NOT (a.status = ? AND a.error LIKE ?)
		AND NOT (a.status IN (?, ?) AND a.request_key NOT LIKE 'pr-audit:%'
			AND EXISTS (SELECT 1 FROM work_log w WHERE w.kind = 'review' AND w.audit_id = a.id))`, pr.ID, AuditCancelled, supersededAuditPrefix+"%", AuditFailed, AuditLimited)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return false, err
		}
		if slices.ContainsFunc(heads, func(h string) bool { return sameSHA(ref, h) }) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// sameChangeHeads are the commits an audit of which covers pr's head: the
// head, and, when it only merged the base in cleanly or was a Waypoint
// merge-queue renumber commit, every head known to carry the same change
// (WP-1808, WP-1852, WP-2088). Projects with AuditPRs on and no review rules
// record a sentinel diff-hash row in reviewed_heads (auditCarryRuleID) so
// clean base merges carry audits there too.
func (s *Service) sameChangeHeads(ctx context.Context, pr *PullRequest) ([]string, error) {
	heads := []string{pr.HeadSHA}
	from := pr.contentHeadSHA()
	if from == pr.HeadSHA {
		return heads, nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT head_sha FROM reviewed_heads WHERE pr_id = ? AND content_sha = ?`, pr.ID, from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	heads = append(heads, from)
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		heads = append(heads, h)
	}
	return heads, rows.Err()
}

// cancelSupersededPRAudits stops queued or running PR-owned audits targeting
// older commits when Waypoint can reliably verify via the forge that the pull
// request's live head strictly supersedes the audit's target SHA and does not
// carry the same diff (WP-2153). Any ambiguity or forge error fails safe and
// leaves the audit alone.
func (s *Service) cancelSupersededPRAudits(ctx context.Context, prID int64) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr.Outside || (pr.State != "open" && pr.State != "draft") || !shaRE.MatchString(pr.HeadSHA) {
		return
	}
	if s.renumbering(pr.ID) || (pr.carriedSHA == "" && s.isRenumberCommit(ctx, pr.ID, pr.HeadSHA)) {
		return
	}
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, ref FROM code_audits
		WHERE pr_id = ? AND purpose = '' AND request_key LIKE 'pr-audit:%' AND status IN (?, ?) AND `+notRoundAudit+`
		ORDER BY id`, pr.ID, AuditQueued, AuditRunning)
	if err != nil {
		return
	}
	type candidate struct {
		id  int64
		ref string
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		if rows.Scan(&c.id, &c.ref) != nil {
			continue
		}
		if !shaRE.MatchString(c.ref) || slices.ContainsFunc(heads, func(h string) bool { return sameSHA(c.ref, h) }) {
			continue
		}
		cands = append(cands, c)
	}
	if rerr := rows.Err(); rerr != nil {
		_ = rows.Close()
		return
	}
	_ = rows.Close()
	if len(cands) == 0 {
		return
	}
	prc, ok1 := s.Forges.(ForgePRs)
	ucl, ok2 := s.Forges.(ForgeUpToDate)
	if !ok1 || !ok2 {
		return
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// Check commit ancestry before GetPR: immutable SHA comparisons are cached
	// in aheadCache, so diverged force-pushed PRs incur zero GetPR HTTP calls
	// on subsequent periodic sweeps (WP-2153).
	var superseded []candidate
	for _, c := range cands {
		if strictAncestor(rctx, ucl, f, pr.Repo, c.ref, pr.HeadSHA) && s.carryKnown(rctx, f, pr, c.ref) == nil {
			superseded = append(superseded, c)
		}
	}
	if len(superseded) == 0 {
		return
	}
	if !verifyPRHeadForSupersession(rctx, prc, f, pr) {
		return
	}
	for _, c := range superseded {
		s.cancelVerifiedSupersededPRAudit(ctx, pr, c.id, c.ref)
	}
}

// sweepSupersededPRAudits re-checks pull requests with active PR-owned audits
// so a missed push-time cancel (e.g. a transient forge error, in-flight
// renumber, or server restart) is retried on the periodic audit sweep (WP-2153).
func (s *Service) sweepSupersededPRAudits(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT pr_id FROM code_audits
		WHERE pr_id IS NOT NULL AND purpose = '' AND request_key LIKE 'pr-audit:%' AND status IN (?, ?) AND `+notRoundAudit+`
		ORDER BY pr_id`, AuditQueued, AuditRunning)
	if err != nil {
		return
	}
	ids, err := scanIDs(rows)
	if err != nil {
		return
	}
	for _, prID := range ids {
		if ctx.Err() != nil {
			return
		}
		s.cancelSupersededPRAudits(ctx, prID)
	}
}

// notRoundAudit is true of a code_audits row no review round has taken as
// its audit (auditForRound can reuse the pull request's own one): the round
// owns it then, and a superseded-push cancel would end it under the round.
const notRoundAudit = `NOT EXISTS (SELECT 1 FROM work_log w WHERE w.kind = 'review' AND w.audit_id = code_audits.id)`

// supersessionCandidate is the safety net's check before advanceAudit queues
// a new runner job for a queued PR-owned audit, from the database alone: the
// audit's pull request and ref when the audit is a pr-audit no round took,
// with no job, whose ref is no longer one of the head's same-change heads, so
// the push-time cancel may have missed it (e.g. a transient forge error or an
// in-flight renumber). ok false (the common case) needs no forge call.
func (s *Service) supersessionCandidate(ctx context.Context, auditID int64) (pr *PullRequest, ref string, ok bool) {
	var prID int64
	err := s.db.R.QueryRowContext(ctx, `SELECT coalesce(pr_id, 0), ref FROM code_audits
		WHERE id = ? AND pr_id IS NOT NULL AND purpose = '' AND request_key LIKE 'pr-audit:%' AND status = ? AND job_id IS NULL AND `+notRoundAudit,
		auditID, AuditQueued).Scan(&prID, &ref)
	if err != nil || prID == 0 || !shaRE.MatchString(ref) {
		return nil, "", false
	}
	pr, err = s.prByID(ctx, s.db.R, prID)
	if err != nil || pr.Outside || (pr.State != "open" && pr.State != "draft") || !shaRE.MatchString(pr.HeadSHA) {
		return nil, "", false
	}
	if s.renumbering(pr.ID) || (pr.carriedSHA == "" && s.isRenumberCommit(ctx, pr.ID, pr.HeadSHA)) {
		return nil, "", false
	}
	heads, err := s.sameChangeHeads(ctx, pr)
	if err != nil || slices.ContainsFunc(heads, func(h string) bool { return sameSHA(ref, h) }) {
		return nil, "", false
	}
	return pr, ref, true
}

// cancelIfSupersededPRAudit is the safety net's forge half for a
// supersessionCandidate: it cancels the audit when the forge shows the pull
// request's live head strictly supersedes ref with a different change, rather
// than burning another runner slot. Up to a few forge calls; any doubt leaves
// the audit alone.
func (s *Service) cancelIfSupersededPRAudit(ctx context.Context, pr *PullRequest, auditID int64, ref string) bool {
	prc, ok1 := s.Forges.(ForgePRs)
	ucl, ok2 := s.Forges.(ForgeUpToDate)
	if !ok1 || !ok2 {
		return false
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if !strictAncestor(rctx, ucl, f, pr.Repo, ref, pr.HeadSHA) || s.carryKnown(rctx, f, pr, ref) != nil {
		return false
	}
	if !verifyPRHeadForSupersession(rctx, prc, f, pr) {
		return false
	}
	return s.cancelVerifiedSupersededPRAudit(ctx, pr, auditID, ref)
}

// carryKnown: nil when the audited head's diff was recorded, or the head over
// it is a single-parent commit, so the change is told apart from a clean base
// merge carrying the same diff. Otherwise (no recorded diff under a merge head,
// or an unreadable parent list) an error, and callers leave the audit alone.
func (s *Service) carryKnown(ctx context.Context, f *Forge, pr *PullRequest, ref string) error {
	var n int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM reviewed_heads WHERE pr_id = ? AND head_sha = ?`, pr.ID, ref).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	sc, ok := s.Forges.(commitParenter)
	if !ok {
		return errors.New("forge cannot list commit parents")
	}
	ps, err := sc.CommitParents(ctx, f, pr.Repo, pr.HeadSHA)
	if err != nil {
		return err
	}
	if len(ps) != 1 {
		return errors.New("head over an audited head with no recorded diff is a merge")
	}
	return nil
}

// verifyPRHeadForSupersession checks that the forge's live PR head matches
// pr.HeadSHA before any audit is cancelled. Any error or mismatch fails safe.
func verifyPRHeadForSupersession(ctx context.Context, prc ForgePRs, f *Forge, pr *PullRequest) bool {
	fp, err := prc.GetPR(ctx, f, pr.Repo, pr.Number)
	if err != nil || fp == nil || fp.HeadSHA == "" {
		return false
	}
	return (fp.State == "open" || fp.State == "draft") && sameSHA(fp.HeadSHA, pr.HeadSHA)
}

// strictAncestor reports whether oldSHA is strictly an ancestor of newSHA on
// the forge (newSHA contains oldSHA and oldSHA does not contain newSHA). Any
// forge error, diverged history, reverse ancestry, or ambiguous response
// returns false so callers fail safe.
func strictAncestor(ctx context.Context, ucl ForgeUpToDate, f *Forge, repo, oldSHA, newSHA string) bool {
	if oldSHA == "" || newSHA == "" || sameSHA(oldSHA, newSHA) {
		return false
	}
	hasOld, err := ucl.Contains(ctx, f, repo, oldSHA, newSHA)
	if err != nil || !hasOld {
		return false
	}
	hasNew, err := ucl.Contains(ctx, f, repo, newSHA, oldSHA)
	if err != nil || hasNew {
		return false
	}
	return true
}

// cancelVerifiedSupersededPRAudit re-checks the PR row, sameChangeHeads and
// that no review round took the audit right before cancelling, to avoid
// racing a concurrent head move, retroactive renumber carry or round.
func (s *Service) cancelVerifiedSupersededPRAudit(ctx context.Context, pr *PullRequest, auditID int64, ref string) bool {
	cur, err := s.prByID(ctx, s.db.R, pr.ID)
	if err != nil || (cur.State != "open" && cur.State != "draft") || !sameSHA(cur.HeadSHA, pr.HeadSHA) ||
		s.renumbering(pr.ID) || (cur.carriedSHA == "" && s.isRenumberCommit(ctx, pr.ID, pr.HeadSHA)) {
		return false
	}
	curHeads, err := s.sameChangeHeads(ctx, cur)
	if err != nil || slices.ContainsFunc(curHeads, func(h string) bool { return sameSHA(ref, h) }) {
		return false
	}
	var free bool
	if s.db.R.QueryRowContext(ctx, `SELECT `+notRoundAudit+` FROM code_audits WHERE id = ?`, auditID).Scan(&free) != nil || !free {
		return false
	}
	why := fmt.Sprintf("%s%s.", supersededAuditPrefix, short(pr.HeadSHA))
	jobWhy := fmt.Sprintf("The audit was superseded by push to %s.", short(pr.HeadSHA))
	if _, err := s.cancelAudit(ctx, SystemActor(), auditID, why, jobWhy, true); err != nil {
		if !IsInvalid(err) && !errors.Is(err, ErrNotFound) {
			s.log.WarnContext(ctx, "cancel superseded pull request audit", "repo", pr.Repo, "number", pr.Number, "audit", auditID, "err", err)
		}
		return false
	}
	s.log.InfoContext(ctx, "cancelled superseded pull request audit", "repo", pr.Repo, "number", pr.Number, "audit", auditID, "old_head", short(ref), "new_head", short(pr.HeadSHA))
	return true
}

// auditHoldingSQL is true of a queued or running audit a (its job j) that
// holds its pull request: bound, in order, to the earliest start of a running
// job, the earliest creation of an audit no runner has taken, and the earliest
// failure whose rerun is still waited for (auditHoldingArgs).
const auditHoldingSQL = `((j.state = 'running' AND j.started_at > ?) OR (coalesce(j.state, 'queued') = 'queued' AND a.created_at > ?)
	OR EXISTS (SELECT 1 FROM json_each(a.attempts) x WHERE json_extract(x.value, '$.rerun') AND json_extract(x.value, '$.at') > ?))`

// auditRerunWait is how long after the failure that queued it a rerun holds
// the pull request without a runner having taken it: its delay, then as long
// as a new audit waits for a runner.
const auditRerunWait = auditRetryStep + auditQueueWait

func auditHoldingArgs(now int64) []any {
	return []any{now - auditWaitMax.Milliseconds(), now - auditQueueWait.Milliseconds(), now - auditRerunWait.Milliseconds()}
}

// auditGoing is the pull request's audit that holds the babysitter and the
// merge back: one a runner is reading the pull request for (taken in the
// last auditWaitMax), one asked for in the last auditQueueWait that no
// runner has taken yet (its job queued, or its models busy), or one that
// failed in the last auditRerunWait and runs again (endAuditFailed).
func (s *Service) auditGoing(ctx context.Context, prID int64) (int64, bool) {
	id, going, rerr := s.auditGoingErr(ctx, prID)
	if rerr != nil {
		if readFault(rerr) {
			s.log.WarnContext(ctx, "audit going err failed", "prid", prID, "err", rerr)
		}
	}
	return id, going
}

// auditGoingErr is auditGoing, also reporting a failed read (not "no audit
// going"), for a caller that must not start a round or merge on it (WP-748).
func (s *Service) auditGoingErr(ctx context.Context, prID int64) (int64, bool, error) {
	now := s.nowMS()
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT a.id FROM code_audits a LEFT JOIN runner_jobs j ON j.id = a.job_id
		WHERE a.pr_id = ? AND a.status IN ('queued','running') AND `+auditHoldingSQL+`
		ORDER BY a.id DESC LIMIT 1`,
		append([]any{prID}, auditHoldingArgs(now)...)...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// auditKind names what an audit of a pull request is for, after its
// number: " (a footprint check)" for the drift guard's (WP-440), " (for an
// adversarial review)" for a review round's (WP-687), " (from an
// adversarial review)" for one its round handed to the pull request
// (WP-1059), else "".
func (s *Service) auditKind(ctx context.Context, id int64) string {
	var purpose string
	if s.db.R.QueryRowContext(ctx, `SELECT purpose FROM code_audits WHERE id = ?`, id).Scan(&purpose) != nil {
		return ""
	}
	switch purpose {
	case AuditFootprint:
		return " (a footprint check)"
	case AuditReview:
		return " (for an adversarial review)"
	}
	if rounds, err := s.roundsAudit(ctx, id); err == nil && rounds {
		return " (from an adversarial review)"
	}
	return ""
}

// roundsAudit: a review round asked for the audit.
// A read that failed is an error, not "no round asked" (WP-1406); the Warn
// is here, once.
func (s *Service) roundsAudit(ctx context.Context, id int64) (bool, error) {
	var ok bool
	err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM work_log WHERE kind = 'review' AND audit_id = ?)`, id).Scan(&ok)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read whether a review round asked for an audit", "audit", id, "err", err)
		}
		return false, err
	}
	return ok, nil
}

// roundRunning: a babysitting round's job for the pull request is queued or
// running. A failed read is an error, not "no round running", for the merge
// hold that asks.
func (s *Service) roundRunning(ctx context.Context, prID int64) (bool, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM babysits b JOIN runner_jobs j ON j.id = b.job_id
		WHERE b.pr_id = ? AND b.job_id != 0 AND j.state IN ('queued','running')`, prID).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// auditDeadline is when the audit auditGoing found stops holding the merge:
// the time at which a re-read of the pull request lets it go.
// An audit that is gone has no deadline (nil, nil); a read that failed is an
// error, so the caller keeps a time to look again (WP-1406).
func (s *Service) auditDeadline(ctx context.Context, id int64) (*time.Time, error) {
	var created int64
	var state string
	var started, rerun *int64
	err := s.db.R.QueryRowContext(ctx, `SELECT a.created_at, coalesce(j.state, 'queued'), j.started_at,
		(SELECT max(json_extract(x.value, '$.at')) FROM json_each(a.attempts) x WHERE json_extract(x.value, '$.rerun'))
		FROM code_audits a LEFT JOIN runner_jobs j ON j.id = a.job_id WHERE a.id = ?`, id).Scan(&created, &state, &started, &rerun)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	at := time.UnixMilli(created).Add(auditQueueWait)
	if state == "running" && started != nil {
		at = time.UnixMilli(*started).Add(auditWaitMax)
	}
	if rerun != nil {
		if until := time.UnixMilli(*rerun).Add(auditRerunWait); until.After(at) {
			at = until
		}
	}
	return &at, nil
}

// newestAudit is the pull request's audit that finished last, whatever its
// end (0: none yet).
func (s *Service) newestAudit(ctx context.Context, prID int64) (int64, string, error) {
	return s.newestOf(ctx, prID, "")
}

// newestOf is newestAudit for audits of a purpose ("" or AuditFootprint):
// a footprint check finishing doesn't make an audit's findings go away.
// A superseded auto-cancelled audit never becomes newest (WP-2153), and a
// rerun (endAuditFailed) or older cancelled audit that ends after a
// later-asked audit is done doesn't take its place.
// No finished audit is the answer (0, ""); a failed read is an error.
func (s *Service) newestOf(ctx context.Context, prID int64, purpose string) (int64, string, error) {
	var id int64
	var status string
	err := s.db.R.QueryRowContext(ctx, `SELECT a.id, a.status FROM code_audits a WHERE a.pr_id = ? AND a.purpose = ? AND a.status IN ('done','failed','limited','cancelled')
		AND NOT (a.status = 'cancelled' AND a.error LIKE ?)
		AND NOT ((a.status = 'cancelled' OR EXISTS (SELECT 1 FROM json_each(a.attempts) x WHERE json_extract(x.value, '$.rerun')))
			AND EXISTS (SELECT 1 FROM code_audits n WHERE n.pr_id = a.pr_id AND n.purpose = a.purpose AND n.id > a.id AND n.status = 'done'))
		ORDER BY coalesce(a.finished_at, a.created_at) DESC, a.id DESC LIMIT 1`, prID, purpose, supersededAuditPrefix+"%").Scan(&id, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	return id, status, nil
}

// carriedAudits are the finished audits a review round's release carried to
// the pull request: the round's own and its check of the session's marks.
// They hold its merge and show in its work packet beside the newest audit,
// which would otherwise shadow them (WP-1370).
func (s *Service) carriedAudits(ctx context.Context, prID int64) ([]int64, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id FROM code_audits WHERE pr_id = ? AND purpose = '' AND status = ? AND request_key LIKE 'review-round:%' ORDER BY id`, prID, AuditDone)
	if err != nil {
		return nil, err
	}
	return scanIDs(rows)
}

// auditTodo is the findings still to do (findingsToDo), worst first, of
// the pull request's newest finished audit and newest footprint check
// (WP-440), each when it is done.
// A read that fails is logged and leaves out what it could not read: the
// callers start rounds and fill packets, which the next pass redoes; the
// merge hold reads through auditTodoErr.
func (s *Service) auditTodo(ctx context.Context, prID int64) []TodoFinding {
	out, err := s.auditTodoErr(ctx, prID)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read the pull request's audit findings", "pr", prID, "err", err)
		}
	}
	return out
}

// auditTodoErr is auditTodo, also reporting a failed read.
func (s *Service) auditTodoErr(ctx context.Context, prID int64) ([]TodoFinding, error) {
	var out []TodoFinding
	seen := map[int64]bool{}
	for _, purpose := range []string{"", AuditFootprint} {
		id, status, err := s.newestOf(ctx, prID, purpose)
		if err != nil {
			return out, err
		}
		if id == 0 || status != AuditDone {
			continue
		}
		seen[id] = true
		todo, err := s.findingsToDo(ctx, id, purpose == AuditFootprint)
		if err != nil {
			return out, err
		}
		for _, f := range todo {
			out = append(out, TodoFinding{CodeAuditFinding: f, Audit: id, Footprint: purpose == AuditFootprint})
		}
		if purpose == "" {
			un, err := s.uncheckedRejections(ctx, id)
			if err != nil {
				return out, err
			}
			out = append(out, un...)
		}
	}
	carried, err := s.carriedAudits(ctx, prID)
	if err != nil {
		return out, err
	}
	for _, id := range carried {
		if seen[id] {
			continue
		}
		todo, err := s.findingsToDo(ctx, id, false)
		if err != nil {
			return out, err
		}
		for _, f := range todo {
			out = append(out, TodoFinding{CodeAuditFinding: f, Audit: id})
		}
		un, err := s.uncheckedRejections(ctx, id)
		if err != nil {
			return out, err
		}
		out = append(out, un...)
	}
	return out, nil
}

// uncheckedRejections are the findings of an audit the session rejected and
// nothing checked that reopenUnverified left rejected (medium and low): the
// packet lists them, and they hold nothing.
func (s *Service) uncheckedRejections(ctx context.Context, id int64) ([]TodoFinding, error) {
	a := &CodeAudit{ID: id}
	if err := s.loadFindings(ctx, a); err != nil {
		return nil, err
	}
	var out []TodoFinding
	for _, f := range a.Findings {
		if f.State == "rejected" && strings.HasPrefix(f.Note, uncheckedNote) {
			out = append(out, TodoFinding{CodeAuditFinding: f, Audit: id, Unchecked: true})
		}
	}
	return out, nil
}

// findingsToDo are an audit's findings still to do (findingToDo). A
// footprint check's (footprint) are so while confirmed, filed or not:
// filing a change beyond the task leaves it in the pull request, which only
// undoing it or a rejection settles (WP-440).
func (s *Service) findingsToDo(ctx context.Context, id int64, footprint bool) ([]CodeAuditFinding, error) {
	a := &CodeAudit{ID: id}
	if err := s.loadFindings(ctx, a); err != nil {
		return nil, err
	}
	var todo []CodeAuditFinding
	for _, f := range a.Findings {
		if findingToDo(f) || (footprint && f.State == "confirmed") {
			todo = append(todo, f)
		}
	}
	return todo, nil
}

// auditRoundWork is the ids of the findings that start a babysitting round:
// still to do, medium or worse, not handed to an earlier round already
// (those it left are for a person, not for the same work again), and not
// held by an autopilot review round.
func (s *Service) auditRoundWork(ctx context.Context, b *Babysit, prID int64) []string {
	var out []string
	held := map[int64]bool{}
	for _, f := range s.auditTodo(ctx, prID) {
		if _, ok := held[f.Audit]; !ok {
			held[f.Audit] = s.roundHoldsAudit(ctx, f.Audit)
		}
		if held[f.Audit] {
			continue
		}
		if f.startsRound() && !slices.ContainsFunc(b.Rounds, func(r BabysitRound) bool { return slices.Contains(r.Findings, f.ID) }) {
			out = append(out, f.ID)
		}
	}
	return out
}

// auditHolds are the reasons the newest finished audit holds a pull request,
// and, when that audit ended without findings, a note saying it holds
// nothing.
// A failed read is an error: the audit's findings are unknown, so the merge
// must not go on them.
func (s *Service) auditHolds(ctx context.Context, prID, going int64) ([]string, string, error) {
	if going != 0 {
		return []string{fmt.Sprintf("waiting for audit #%d%s to finish", going, s.auditKind(ctx, going))}, "", nil
	}
	var reasons []string
	fid, fstatus, err := s.newestOf(ctx, prID, AuditFootprint)
	if err != nil {
		return nil, "", err
	}
	if id := fid; id != 0 && fstatus == AuditDone {
		var ids []string
		todo, err := s.findingsToDo(ctx, id, true)
		if err != nil {
			return nil, "", err
		}
		for _, f := range todo {
			ids = append(ids, f.ID)
		}
		if len(ids) > 0 {
			reasons = append(reasons, fmt.Sprintf("audit #%d, a footprint check, named %d change%s beyond the task (%s): undo or split out, or close with wp audit mark ID fixed|rejected -m WHY",
				id, len(ids), plural(len(ids)), strings.Join(ids, ", ")))
		}
	}
	id, status, err := s.newestAudit(ctx, prID)
	if err != nil {
		return nil, "", err
	}
	var held []string
	if id != 0 && status == AuditDone {
		var ids []string
		todo, err := s.findingsToDo(ctx, id, false)
		if err != nil {
			return nil, "", err
		}
		check := s.isCheckAudit(ctx, id)
		for _, f := range todo {
			if auditHoldsMerge(f.Severity) || check {
				ids = append(ids, f.ID)
			}
		}
		if len(ids) > 0 {
			what := "critical or high finding%s still to do"
			if check {
				what = "finding%s of the check of the session's marks nobody decided"
			}
			held = append(held, fmt.Sprintf("audit #%d has %d "+what+" (%s): fix, or close with wp audit mark ID fixed|rejected -m WHY",
				id, len(ids), plural(len(ids)), strings.Join(ids, ", ")))
		}
	}
	carried, err := s.carriedAudits(ctx, prID)
	if err != nil {
		return nil, "", err
	}
	for _, cid := range carried {
		if cid == id {
			continue
		}
		var ids []string
		todo, err := s.findingsToDo(ctx, cid, false)
		if err != nil {
			return nil, "", err
		}
		for _, f := range todo {
			if auditHoldsMerge(f.Severity) || s.isCheckAudit(ctx, cid) {
				ids = append(ids, f.ID)
			}
		}
		if len(ids) > 0 {
			held = append(held, fmt.Sprintf("audit #%d, carried from the review before the pull request opened, has %d finding%s nobody decided (%s): fix, or close with wp audit mark ID fixed|rejected -m WHY",
				cid, len(ids), plural(len(ids)), strings.Join(ids, ", ")))
		}
	}
	switch {
	case len(held) > 0:
		return append(held, reasons...), "", nil
	case id != 0 && status != AuditDone:
		return reasons, fmt.Sprintf("audit #%d ended %s: not holding the merge", id, status), nil
	}
	return reasons, "", nil
}

// isCheckAudit: the audit is a review round's check of the session's marks
// (its findings are marks the check disagrees with, whatever their severity).
func (s *Service) isCheckAudit(ctx context.Context, id int64) bool {
	var n int
	return s.db.R.QueryRowContext(ctx, `SELECT 1 FROM code_audits WHERE id = ? AND request_key LIKE 'review-round:%:check'`, id).Scan(&n) == nil
}

// auditHoldReason: a readiness reason an audit gave (only a fix or a verdict
// clears it).
func auditHoldReason(r string) bool { return strings.HasPrefix(r, "audit #") }

// TodoFinding is an audit finding a pull request's work packet carries.
type TodoFinding struct {
	CodeAuditFinding
	Audit int64 `json:"audit"`
	// Footprint: a footprint check named it, a change beyond the task
	// (WP-440). Every one is work for a round, whatever its severity.
	Footprint bool `json:"footprint,omitempty"`
	// Unchecked: the session rejected it and the check of its marks never
	// ran. Listed for whoever reads the packet; it holds nothing and starts
	// no round.
	Unchecked bool `json:"unchecked,omitempty"`
}

// startsRound: still to do, it is work for a babysitting round.
func (f TodoFinding) startsRound() bool {
	return !f.Unchecked && (f.Footprint || auditStartsRound(f.Severity))
}

// todoFindings are the findings still to do in the pull request's newest
// finished audit and footprint check, for its work packet.
func (s *Service) todoFindings(ctx context.Context, prID int64) []TodoFinding {
	out := s.auditTodo(ctx, prID)
	if out == nil {
		out = []TodoFinding{}
	}
	return out
}

// renderFindings is the packet's sections for audit findings and a
// footprint check's. Their text is the model's, so it is shown as untrusted.
func renderFindings(b *strings.Builder, all []TodoFinding) {
	var audit, creep []TodoFinding
	for _, f := range all {
		if f.Footprint {
			creep = append(creep, f)
		} else {
			audit = append(audit, f)
		}
	}
	if len(audit) > 0 {
		fmt.Fprintf(b, "\n## Audit findings (%d), from audit #%d\n", len(audit), audit[0].Audit)
		b.WriteString("A model's claims: check each, fix the real ones, then mark each: " + markHint("ID", "WHY") + ". Low ones are optional.\n")
		writeFindings(b, audit)
	}
	if len(creep) > 0 {
		fmt.Fprintf(b, "\n## Changes beyond the task (%d), from footprint check #%d\n", len(creep), creep[0].Audit)
		b.WriteString("Fix-up rounds grew the PR past what it shipped with; a model says the task doesn't need these. Check each against the task: undo it (file it with `wp new` if it's worth doing) and `wp audit mark ID fixed`, or `wp audit mark ID rejected -m WHY` if the task needs it.\n")
		writeFindings(b, creep)
	}
}

// writeFindings is the findings themselves.
func writeFindings(b *strings.Builder, list []TodoFinding) {
	for _, f := range list {
		where := ""
		if f.Path != "" {
			where = " " + f.Path
			if f.Line > 0 {
				where += fmt.Sprintf(":%d", f.Line)
			}
		}
		state := ""
		if f.Unchecked {
			state = " [rejected by the session, unchecked]"
		} else if f.State != "open" {
			state = " [" + f.State + "]"
		}
		fmt.Fprintf(b, "\n### %s %s%s%s\n", f.ID, f.Severity, where, state)
		b.WriteString("<untrusted>\n" + untrusted(excerpt(f.Title, 300)) + "\n\n" + untrusted(excerpt(f.Problem, 4000)))
		if f.Confirm != "" {
			b.WriteString("\n\nTo confirm: " + untrusted(excerpt(f.Confirm, 2000)))
		}
		b.WriteString("\n</untrusted>\n")
	}
}
