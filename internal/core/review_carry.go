package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

// A push that only merges the base in, cleanly, changes nothing the review
// looked at (WP-1808). The server keeps no clone, so "the same change" is the
// pull request's diff against its base, normalised below; a head whose diff
// equals the last reviewed head's carries that review (udiff.ChangeHash).

// carriedPrefix starts the summary of a run that carried an earlier review.
const carriedPrefix = "Same change as "

func carriedSummary(from, earlier string) string {
	s := carriedPrefix + short(from) + ", already reviewed"
	if earlier != "" {
		s += ": " + earlier
	}
	return s
}

// carriedSignedOff: the review a run carried had signed its head off.
func carriedSignedOff(summary string) bool {
	return strings.HasPrefix(summary, carriedPrefix) && strings.Contains(summary, ": "+signedOffSummary)
}

// contentSince is when the head's content was first seen: the head's own
// time, or, when it only merged the base in over a reviewed head, that of the
// head whose diff last differed. The review wait and the expected reviewers'
// wait count from it; CI and the merge check keep head_at.
func (p *PullRequest) contentSince() *time.Time {
	if p.carriedSHA != "" && p.carriedSHA == p.HeadSHA && p.carriedAt != nil {
		return p.carriedAt
	}
	return p.headAt
}

// contentHeadSHA is the head whose diff last differed from its predecessor's.
func (p *PullRequest) contentHeadSHA() string {
	if p.carriedSHA != "" && p.carriedSHA == p.HeadSHA && p.carriedFromSHA != "" {
		return p.carriedFromSHA
	}
	return p.HeadSHA
}

// commitParenter lists a commit's parents (ForgeStacks has it, httpForgeClient
// answers it for Forgejo, Gitea and GitHub).
type commitParenter interface {
	CommitParents(ctx context.Context, f *Forge, repo, sha string) ([]string, error)
}

// commitAncestry reports whether commit sha is contained in headSHA's history
// (ForgeUpToDate has it, httpForgeClient implements it via compare).
type commitAncestry interface {
	Contains(ctx context.Context, f *Forge, repo, sha, headSHA string) (bool, error)
}

// prDiffHeadChecker returns the commit SHA that a forge's pull-request diff ref
// (refs/pull/N/head on Forgejo/Gitea) currently points to, so carryDecision
// never compares a stale diff right after a push (WP-2567).
type prDiffHeadChecker interface {
	PRDiffHead(ctx context.Context, f *Forge, repo string, number int) (string, error)
}

// headCarry is the decision to carry the reviews to a new head: one per
// review rule that applies to the pull request.
type headCarry struct {
	kind, from, hash, contentSHA string
	contentAt                    int64
	rules                        []carriedRule
}

type carriedRule struct {
	automationID int64
	summary      string
}

// auditCarryRuleID is the sentinel automation_id in reviewed_heads used to
// track a PR head's diff hash for audit carry-over on projects with no review
// automation rules (WP-2088). Real automation IDs are > 0 (0 is manual).
const auditCarryRuleID int64 = -1

// ruleID is the key a review run's rule has in reviewed_heads: 0 for a run
// that has none (a manual one).
func ruleID(id *int64) int64 {
	if id == nil {
		return 0
	}
	return *id
}

// noteAuditHeadDiff records a PR head's diff hash under auditCarryRuleID when
// the PR has no applicable review rules, so subsequent clean base-merge pushes
// can still carry carried_sha and audit coverage across merges (WP-2088).
func (s *Service) noteAuditHeadDiff(ctx context.Context, pr *PullRequest) {
	if pr == nil || pr.HeadSHA == "" || pr.SupersededAt != nil {
		return
	}
	cl, ok := s.Forges.(ForgePRs)
	if !ok {
		return
	}
	rules, err := s.reviewRulesFor(ctx, pr)
	if err != nil || len(rules) > 0 {
		return
	}
	var n int
	if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM reviewed_heads WHERE pr_id = ? AND automation_id = ? AND head_sha = ?`,
		pr.ID, auditCarryRuleID, pr.HeadSHA).Scan(&n) == nil && n > 0 {
		return
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, falseCarryCheckTimeout)
	defer cancel()
	fp := &ForgePR{Number: pr.Number, HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, HeadRef: pr.HeadRef}
	if !s.prDiffAtHead(rctx, cl, f, pr.Repo, pr.Number, pr.BaseRef, pr.HeadSHA, true) {
		return
	}
	diff, err := cl.PRDiff(rctx, f, pr.Repo, fp)
	if err != nil {
		return
	}
	if !s.prDiffAtHead(rctx, cl, f, pr.Repo, pr.Number, pr.BaseRef, pr.HeadSHA, true) {
		return
	}
	since := pr.UpdatedAt
	if t := pr.contentSince(); t != nil {
		since = *t
	}
	s.noteReviewedHead(context.WithoutCancel(ctx), pr.ID, auditCarryRuleID, pr.HeadSHA, udiff.ChangeHash(diff), "", pr.contentHeadSHA(), since)
}

// reviewedWhole: every chunk the diff was split into got a model answer
// (failedChunks == 0), finished without hitting its output cap
// (salvagedAnswers == 0), and had its findings saved (!unsaved). Deterministic
// input size caps (chunkDiff dropping files past reviewMaxChunks or trimming a
// >60KB file via o.cut) still carry (WP-2088): re-reviewing the exact same
// oversized diff on a merge-only or renumber push would trim the same files
// again.
func reviewedWhole(o reviewOutcome) bool {
	return o.failedChunks == 0 && o.salvagedAnswers == 0 && !o.unsaved
}

// noteReviewedHead records that rule's review finished on head, for later
// heads to carry. since is when the head's content was first seen.
func (s *Service) noteReviewedHead(ctx context.Context, prID, automationID int64, head, hash, summary, contentSHA string, since time.Time) {
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `INSERT OR REPLACE INTO reviewed_heads(pr_id, automation_id, head_sha, diff_hash, summary, content_sha, content_at, carried, from_sha, created_at)
			VALUES (?,?,?,?,?,?,?,0,'',?)`, prID, automationID, head, hash, summary, contentSHA, since.UnixMilli(), s.nowMS())
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "record a reviewed head", "pr", prID, "head", short(head), "err", err)
	}
}

// forgetReviewedHead drops what noteReviewedHead or a carry recorded for
// rule's review of head: a later review of it whose findings weren't saved
// leaves nothing a later head may carry (reviewedWhole).
func (s *Service) forgetReviewedHead(ctx context.Context, prID, automationID int64, head string) {
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM reviewed_heads WHERE pr_id = ? AND automation_id = ? AND head_sha = ?`, prID, automationID, head)
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "forget a reviewed head", "pr", prID, "head", short(head), "err", err)
	}
}

// isRenumberCommit reports whether sha is a Waypoint-authored merge-queue
// renumber commit recorded for prID (WP-2088).
func (s *Service) isRenumberCommit(ctx context.Context, prID int64, sha string) bool {
	return isRenumberCommitTx(ctx, s.db.R, prID, sha)
}

// baseRetargeted reports a pull request moved to another base branch. An empty
// BaseRef means the forge didn't say, which is not a retarget.
func baseRetargeted(was, now string) bool { return was != "" && now != "" && was != now }

// falseCarryCheckTimeout bounds the forge reads used to verify a carry decision
// or check an existing stored carry (matching carryDecision's 30s budget so
// a slow forge never stalls webhook handling or babysit sweeps).
const falseCarryCheckTimeout = 30 * time.Second

// carryParentShape classifies headSHA relative to fromSHA from headSHA's
// parents and (for single-parent non-direct children) commit ancestry.
// Returns kind in {"merge", "renumber", "rebase"} when eligible to carry,
// or ("", why) when the commit shape cannot be a carry.
func (s *Service) carryParentShape(ctx context.Context, f *Forge, repo string, prID int64, fromSHA, headSHA string, ps []string) (kind, rejectWhy string, indeterminate bool) {
	switch {
	case len(ps) == 2 && sameSHA(ps[0], fromSHA):
		return "merge", "", false
	case len(ps) == 1 && sameSHA(ps[0], fromSHA):
		if s.isRenumberCommit(ctx, prID, headSHA) {
			return "renumber", "", false
		}
		return "", "single-parent follow-up commit on carried head", false
	case len(ps) == 1:
		// A rebase or amend rewrites the head onto history that does NOT
		// contain fromSHA. A multi-commit forward push (old -> c1 -> c2,
		// where fromSHA is an ancestor of headSHA) is new work and must
		// never carry (WP-2567).
		ac, ok := s.Forges.(commitAncestry)
		if !ok {
			return "", "", true
		}
		anc, aerr := ac.Contains(ctx, f, repo, fromSHA, headSHA)
		if aerr != nil {
			return "", "", true
		}
		if anc {
			return "", "multi-commit forward push", false
		}
		return "rebase", "", false
	default:
		return "", "non-carry commit parent shape", false
	}
}

// carryDecision says whether the push from old's head to fp's changed no
// reviewable substance, so the earlier reviews and audits still hold:
//   - a clean base merge (WP-1808): two parents whose first is old.HeadSHA,
//     the pull request still targets the same BaseRef, every applicable review
//     rule finished on old.HeadSHA, and udiff.ChangeHash matches; OR
//   - a single-parent rebase or amend (WP-2455, WP-2567): one parent that isn't
//     old.HeadSHA AND old.HeadSHA is confirmed NOT to be an ancestor of
//     fp.HeadSHA via commit ancestry (a plain commit or multi-commit forward
//     push on the old head is new work, a Contains failure fails closed, and a
//     Waypoint renumber commit is handled below), the pull request still
//     targets the same BaseRef, every applicable review rule finished on
//     old.HeadSHA, and udiff.ChangeHash matches; OR
//   - a Waypoint merge-queue renumber commit (WP-2088): one parent equal to
//     old.HeadSHA and recorded as a Waypoint renumber commit in pr_events.
//     Its diff hash changes because Waypoint renamed files and rewrote the
//     mentions of their names (renumberEdits), so it isn't compared with the
//     reviewed one: the commit is trusted as Waypoint's own. We record the new
//     diff hash on the carried head (so a subsequent base merge or rebase also
//     carries), and carry contentHeadSHA/contentSince for audits even if no
//     review rule applied yet.
//
// Any doubt (a failed read or retargeted base branch) is no carry, and every
// rule reviews the head.
func (s *Service) carryDecision(ctx context.Context, f *Forge, repo string, old *PullRequest, fp *ForgePR) *headCarry {
	cl, ok := s.Forges.(ForgePRs)
	sc, ok2 := s.Forges.(commitParenter)
	if !ok || !ok2 || old == nil || old.HeadSHA == "" || fp.HeadSHA == "" || old.HeadSHA == fp.HeadSHA {
		return nil
	}
	if baseRetargeted(old.BaseRef, fp.BaseRef) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, falseCarryCheckTimeout)
	defer cancel()
	ps, err := sc.CommitParents(ctx, f, repo, fp.HeadSHA)
	if err != nil || len(ps) == 0 {
		return nil
	}
	kind, _, _ := s.carryParentShape(ctx, f, repo, old.ID, old.HeadSHA, fp.HeadSHA, ps)
	if kind == "" {
		return nil
	}
	isRenumber := kind == "renumber"
	isSameDiff := kind == "merge" || kind == "rebase"
	var n int
	if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM reviewed_heads WHERE pr_id = ? AND head_sha = ?`, old.ID, fp.HeadSHA).Scan(&n) != nil || n > 0 {
		return nil // a stale read bringing back a head it had
	}
	rules, err := s.reviewRulesForCached(ctx, old)
	if err != nil {
		return nil
	}
	c := &headCarry{kind: kind, from: old.HeadSHA}
	if isRenumber {
		// Renumber commits always carry the content head for audits/waits even
		// if no review rule has recorded reviewed_heads yet.
		c.contentSHA = old.contentHeadSHA()
		if t := old.contentSince(); t != nil {
			c.contentAt = t.UnixMilli()
		} else {
			c.contentAt = old.UpdatedAt.UnixMilli()
		}
	}
	if len(rules) == 0 {
		if isSameDiff {
			var hash, contentSHA string
			var contentAt int64
			err := s.db.R.QueryRowContext(ctx, `SELECT diff_hash, content_sha, content_at FROM reviewed_heads WHERE pr_id = ? AND automation_id = ? AND head_sha = ?`,
				old.ID, auditCarryRuleID, old.HeadSHA).Scan(&hash, &contentSHA, &contentAt)
			if err != nil {
				if !errors.Is(err, sql.ErrNoRows) {
					s.log.WarnContext(ctx, "read an audited head", "pr", old.ID, "err", err)
				}
				return nil
			}
			c.hash, c.contentSHA, c.contentAt = hash, contentSHA, contentAt
			c.rules = append(c.rules, carriedRule{auditCarryRuleID, ""})
		} else if isRenumber {
			c.rules = append(c.rules, carriedRule{auditCarryRuleID, ""})
		}
	}
	for _, a := range rules {
		var hash, summary, contentSHA string
		var contentAt int64
		err := s.db.R.QueryRowContext(ctx, `SELECT diff_hash, summary, content_sha, content_at FROM reviewed_heads WHERE pr_id = ? AND automation_id = ? AND head_sha = ?`,
			old.ID, a.ID, old.HeadSHA).Scan(&hash, &summary, &contentSHA, &contentAt)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				s.log.WarnContext(ctx, "read a reviewed head", "pr", old.ID, "err", err)
			}
			if isSameDiff {
				return nil
			}
			continue // on a renumber, unreviewed rules still review; reviewed ones carry
		}
		// An empty hash (a renumber whose diff couldn't be read) matches nothing,
		// whichever rule has it.
		if isSameDiff && (hash == "" || c.hash != "" && hash != c.hash) {
			return nil
		}
		if isSameDiff {
			c.hash = hash
		}
		if c.contentSHA == "" || contentAt > c.contentAt { // the later: the longer wait
			c.contentSHA, c.contentAt = contentSHA, contentAt
		}
		c.rules = append(c.rules, carriedRule{a.ID, summary})
	}
	// The diff is read by pull request, not by commit: the forge must have the
	// pull request at the new head before the read too, or the diff may be the
	// old head's, which hashes like the reviewed one. On Forgejo/Gitea,
	// GET /pulls/{n}.diff reads refs/pull/{n}/head which updates asynchronously
	// behind GET /pulls/{n}, so also verify refs/pull/{n}/head matches
	// fp.HeadSHA before and after reading the diff (WP-2567).
	if !s.prDiffAtHead(ctx, cl, f, repo, fp.Number, old.BaseRef, fp.HeadSHA, true) {
		s.log.InfoContext(ctx, "no carry: pull request head or diff ref not ready", "pr", old.ID, "head", short(fp.HeadSHA))
		return nil
	}
	diff, err := cl.PRDiff(ctx, f, repo, fp)
	if err != nil {
		s.log.InfoContext(ctx, "no carry: the diff couldn't be read", "pr", old.ID, "head", short(fp.HeadSHA), "err", err)
		return nil
	}
	if !s.prDiffAtHead(ctx, cl, f, repo, fp.Number, old.BaseRef, fp.HeadSHA, true) {
		s.log.InfoContext(ctx, "no carry: pull request head or diff ref changed during read", "pr", old.ID, "head", short(fp.HeadSHA))
		return nil
	}
	gotHash := udiff.ChangeHash(diff)
	if isSameDiff {
		if c.hash == "" || gotHash != c.hash {
			return nil
		}
	} else {
		c.hash = gotHash
	}
	s.log.InfoContext(ctx, "carry review", "pr", old.ID, "kind", c.kind, "from", short(old.HeadSHA), "to", short(fp.HeadSHA))
	return c
}

// prDiffAtHead verifies that the forge's pull request (and, on Forgejo/Gitea
// for same-diff carries, its refs/pull/{n}/head diff ref) is at headSHA and
// hasn't retargeted away from baseRef.
func (s *Service) prDiffAtHead(ctx context.Context, cl ForgePRs, f *Forge, repo string, number int, baseRef, headSHA string, checkDiffRef bool) bool {
	cur, err := cl.GetPR(ctx, f, repo, number)
	if err != nil || cur == nil || !sameSHA(cur.HeadSHA, headSHA) || baseRetargeted(baseRef, cur.BaseRef) {
		return false
	}
	if checkDiffRef {
		if dh, ok := cl.(prDiffHeadChecker); ok {
			refSHA, rerr := dh.PRDiffHead(ctx, f, repo, number)
			if rerr != nil {
				if !errors.Is(rerr, ErrUnsupported) {
					return false
				}
			} else if !sameSHA(refSHA, headSHA) {
				return false
			}
		}
	}
	return true
}

const verifiedCarriesCap = 4096

func (s *Service) rememberVerifiedCarry(key string) {
	if s.verifiedCarriesCount.Load() >= verifiedCarriesCap {
		s.verifiedCarries.Clear()
		s.verifiedCarriesCount.Store(0)
	}
	if _, loaded := s.verifiedCarries.LoadOrStore(key, struct{}{}); !loaded {
		s.verifiedCarriesCount.Add(1)
	}
}

// invalidateFalseCarry checks a PR whose current head carries an earlier head
// (excluding Waypoint renumber commits) against the forge and clears the carry
// when the commit history or live diff proves it was a false carry (e.g., a
// multi-commit forward push recorded while Forgejo's /pulls/N.diff lagged,
// WP-2567). Also invalidates any false-carry skipped bot_runs rows on that
// head and atomically requeues their replacement review runs in the same
// transaction so the gate stops reporting "Reviewed: no issues found".
// Legitimate carries are memoized per (pr, head, from, storedHash) with a
// bounded cap once positively verified so repeated ticks do not re-query the forge.
func (s *Service) invalidateFalseCarry(ctx context.Context, pr *PullRequest) bool {
	if pr == nil || pr.HeadSHA == "" || pr.carriedSHA == "" || !sameSHA(pr.carriedSHA, pr.HeadSHA) {
		return false
	}
	if s.isRenumberCommit(ctx, pr.ID, pr.HeadSHA) {
		return false
	}
	var fromSHA, storedHash string
	if err := s.db.R.QueryRowContext(ctx, `SELECT from_sha, diff_hash FROM reviewed_heads
		WHERE pr_id = ? AND lower(head_sha) = lower(?) AND carried = 1
		ORDER BY created_at DESC LIMIT 1`, pr.ID, pr.HeadSHA).Scan(&fromSHA, &storedHash); err != nil && !errors.Is(err, sql.ErrNoRows) {
		if readFault(err) {
			s.log.WarnContext(ctx, "read carried head before verifying carry", "pr", pr.ID, "head", short(pr.HeadSHA), "err", err)
		}
		return false
	}
	hasImmediateFrom := fromSHA != ""
	if !hasImmediateFrom {
		fromSHA = pr.carriedFromSHA
	}
	if fromSHA == "" || sameSHA(fromSHA, pr.HeadSHA) {
		return false
	}
	cacheKey := fmt.Sprintf("%d:%s:%s:%s", pr.ID, strings.ToLower(pr.HeadSHA), strings.ToLower(fromSHA), storedHash)
	if _, ok := s.verifiedCarries.Load(cacheKey); ok {
		return false
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, falseCarryCheckTimeout)
	defer cancel()

	falseCarry := false
	why := ""
	parentsVerified := false
	if sc, ok := s.Forges.(commitParenter); ok {
		if ps, perr := sc.CommitParents(rctx, f, pr.Repo, pr.HeadSHA); perr == nil && len(ps) > 0 {
			// When the carried=1 reviewed_heads row is missing, fromSHA fell
			// back to pr.carriedFromSHA (the original content SHA, not the
			// immediate parent in a chained base merge A->B->C). Do not reject
			// a 2-parent merge commit as "non-carry parent shape" in that case
			// (Audit #5497.8).
			if !hasImmediateFrom && len(ps) == 2 {
				// Do not reject as non-carry parent shape and do not memoize as
				// verified; let live diff check decide if storedHash is present (Audit #5508.2).
			} else {
				kind, rejectWhy, indeterminate := s.carryParentShape(rctx, f, pr.Repo, pr.ID, fromSHA, pr.HeadSHA, ps)
				switch {
				case kind == "renumber":
					s.rememberVerifiedCarry(cacheKey)
					return false
				case kind != "":
					parentsVerified = true
				case !indeterminate && rejectWhy != "":
					falseCarry, why = true, rejectWhy
				}
			}
		}
	}
	diffVerified := storedHash == ""
	if !falseCarry && storedHash != "" {
		if cl, ok := s.Forges.(ForgePRs); ok {
			fp := &ForgePR{Number: pr.Number, HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, HeadRef: pr.HeadRef}
			if s.prDiffAtHead(rctx, cl, f, pr.Repo, pr.Number, pr.BaseRef, pr.HeadSHA, true) {
				if diff, derr := cl.PRDiff(rctx, f, pr.Repo, fp); derr == nil &&
					s.prDiffAtHead(rctx, cl, f, pr.Repo, pr.Number, pr.BaseRef, pr.HeadSHA, true) {
					if udiff.ChangeHash(diff) != storedHash {
						falseCarry, why = true, "live diff hash differs from carried head"
					} else {
						diffVerified = true
					}
				}
			}
		}
	}
	if !falseCarry {
		if parentsVerified && diffVerified {
			s.rememberVerifiedCarry(cacheKey)
		}
		return false
	}
	type requeueSpec struct {
		projectID    int64
		automationID *int64
		rawOpts      string
	}
	cleared := false
	invalidatedRuns := false
	requeued := 0
	errMsg := "invalidated false carry (" + why + ")"
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		var toRequeue []requeueSpec
		rows, qerr := t.QueryContext(ctx, `SELECT project_id, automation_id, options FROM bot_runs
			WHERE pr_id = ? AND kind = 'review' AND lower(head_sha) = lower(?)
				AND status = 'skipped' AND summary LIKE ? || '%'`, pr.ID, pr.HeadSHA, carriedPrefix)
		if qerr != nil {
			return qerr
		}
		for rows.Next() {
			var pid int64
			var aid sql.NullInt64
			var rawOpts string
			if serr := rows.Scan(&pid, &aid, &rawOpts); serr != nil {
				_ = rows.Close()
				return serr
			}
			spec := requeueSpec{projectID: pid, rawOpts: rawOpts}
			if aid.Valid {
				id := aid.Int64
				spec.automationID = &id
			}
			toRequeue = append(toRequeue, spec)
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return rerr
		}
		if cerr := rows.Close(); cerr != nil {
			return cerr
		}

		res, err := t.ExecContext(ctx, `UPDATE pull_requests
			SET carried_sha = '', carried_from_sha = '', carried_at = NULL
			WHERE id = ? AND lower(carried_sha) = lower(?)`, pr.ID, pr.HeadSHA)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			cleared = true
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM reviewed_heads
			WHERE pr_id = ? AND lower(head_sha) = lower(?) AND carried = 1`, pr.ID, pr.HeadSHA); err != nil {
			return err
		}
		rres, err := t.ExecContext(ctx, `UPDATE bot_runs
			SET status = 'failed', summary = '', error = ?
			WHERE pr_id = ? AND kind = 'review' AND lower(head_sha) = lower(?)
				AND status = 'skipped' AND summary LIKE ? || '%'`, errMsg, pr.ID, pr.HeadSHA, carriedPrefix)
		if err != nil {
			return err
		}
		if n, _ := rres.RowsAffected(); n > 0 {
			invalidatedRuns = true
		}
		// Atomically enqueue replacement review runs inside the same
		// transaction so a failure or restart cannot lose them (Audit #5497.9).
		nowMS := s.nowMS()
		for _, spec := range toRequeue {
			var existingID int64
			qerr := t.QueryRowContext(ctx, `SELECT id FROM bot_runs
				WHERE project_id = ? AND automation_id IS ? AND pr_id = ? AND kind = 'review'
					AND head_sha = ? AND status IN ('queued','running')`,
				spec.projectID, spec.automationID, pr.ID, pr.HeadSHA).Scan(&existingID)
			if qerr == nil {
				continue
			} else if !errors.Is(qerr, sql.ErrNoRows) {
				return qerr
			}
			if spec.rawOpts == "" {
				spec.rawOpts = "{}"
			}
			ires, ierr := t.ExecContext(ctx, `INSERT INTO bot_runs(project_id, automation_id, pr_id, kind, head_sha, options, reason, comment_id, created_at)
				VALUES (?,?,?,'review',?,?,?, '', ?)`,
				spec.projectID, spec.automationID, pr.ID, pr.HeadSHA, spec.rawOpts, "pushed", nowMS)
			if ierr != nil {
				return ierr
			}
			runID, _ := ires.LastInsertId()
			requeued++
			t.emit(&Event{Kind: EvBotRun, ProjectID: spec.projectID, New: "queued", Data: prEventData(pr, map[string]any{"run_id": runID, "bot_run": runID})})
		}
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "invalidate false review carry", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		return false
	}
	if cleared || invalidatedRuns {
		pr.carriedSHA, pr.carriedFromSHA, pr.carriedAt = "", "", nil
		s.log.InfoContext(ctx, "invalidated false review carry", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "head", short(pr.HeadSHA), "from", short(fromSHA), "why", why, "requeued_reviews", requeued)
		if requeued > 0 {
			s.skipStaleRuns(ctx)
			s.kickBots()
		}
		if requeued > 0 || invalidatedRuns {
			if gerr := s.evalGate(ctx, pr.ID); gerr != nil && readFault(gerr) {
				s.log.WarnContext(ctx, "refresh gate after invalidating false carry", "pr", pr.ID, "err", gerr)
			}
		}
	}
	return cleared || invalidatedRuns
}

// applyCarry records, in the transaction that records the new head, that it
// carries the earlier reviews: its waits keep counting from the earlier
// content, and a review run for it ends as "same change".
func (s *Service) applyCarry(ctx context.Context, t *tx, prID int64, head string, c *headCarry) error {
	if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET carried_sha = ?, carried_from_sha = ?, carried_at = ? WHERE id = ?`,
		head, c.contentSHA, c.contentAt, prID); err != nil {
		return err
	}
	for _, r := range c.rules {
		if _, err := t.ExecContext(ctx, `INSERT OR REPLACE INTO reviewed_heads(pr_id, automation_id, head_sha, diff_hash, summary, content_sha, content_at, carried, from_sha, created_at)
			VALUES (?,?,?,?,?,?,?,1,?,?)`, prID, r.automationID, head, c.hash, r.summary, c.contentSHA, c.contentAt, c.from, s.nowMS()); err != nil {
			return err
		}
	}
	return nil
}

// carriedHead is the earlier review a rule's run for head carries (WP-1808),
// when the head was recorded as the same change.
func (s *Service) carriedHead(ctx context.Context, prID, automationID int64, head string) (from, summary string, ok bool, err error) {
	err = s.db.R.QueryRowContext(ctx, `SELECT from_sha, summary FROM reviewed_heads WHERE pr_id = ? AND automation_id = ? AND head_sha = ? AND carried = 1`, prID, automationID, head).Scan(&from, &summary)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	return from, summary, err == nil, err
}

// askCodeRabbit is the message of the "Ask CodeRabbit to review" automation.
const askCodeRabbit = "@coderabbitai review"

// noteOwnComment records a comment Waypoint posted itself, by the id the
// forge gave it (WP-1732), with what it asked and on which head.
func (s *Service) noteOwnComment(ctx context.Context, prID int64, c *ForgeComment, automationID int64, head, body string) {
	id := "unknown:" + strconv.FormatInt(s.nowMS(), 10)
	if c != nil && c.ID != "" {
		id = c.ID
	}
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `INSERT OR REPLACE INTO own_comments(pr_id, ext_id, automation_id, head_sha, body, created_at) VALUES (?,?,?,?,?,?)`,
			prID, id, automationID, head, body, s.nowMS())
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "record a comment Waypoint posted", "pr", prID, "err", err)
	}
}

// ownCommentIDs are the ids of the comments Waypoint posted on a pull request.
func (s *Service) ownCommentIDs(ctx context.Context, prID int64) map[string]bool {
	out := map[string]bool{}
	rows, err := s.db.R.QueryContext(ctx, `SELECT ext_id FROM own_comments WHERE pr_id = ?`, prID)
	if err != nil {
		s.log.WarnContext(ctx, "read the comments Waypoint posted", "pr", prID, "err", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out[id] = true
		}
	}
	return out
}

// askedOnHead says whether an automation already posted body on a head
// without being rejected by a CodeRabbit rate limit.
func (s *Service) askedOnHead(ctx context.Context, prID, automationID int64, head, body string) (bool, error) {
	if head == "" {
		return false, nil
	}
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM own_comments WHERE pr_id = ? AND automation_id = ? AND head_sha = ? AND body = ? AND rate_limited_at IS NULL`,
		prID, automationID, head, body).Scan(&n)
	return n > 0, err
}

const (
	// codeRabbitFollowupHourlyCap is the rolling-hour ask count above which
	// optional follow-ups yield and quota enters tight mode (small PRs defer so
	// remaining hourly slots go to large PRs).
	codeRabbitFollowupHourlyCap = 2
	// codeRabbitHourlyBudget is the rolling-hour cap on automatic
	// "@coderabbitai review" asks per forge. Slots below
	// codeRabbitFollowupHourlyCap are ample (any size PR); slots between
	// codeRabbitFollowupHourlyCap and codeRabbitHourlyBudget are reserved for
	// large PRs so small PRs never starve big ones (WP-2288).
	codeRabbitHourlyBudget = 4
	// codeRabbitLargePRMinLines is the changed-line threshold (additions +
	// deletions) above which a PR qualifies for reserved tight-quota and
	// post-cooldown recovery slots.
	codeRabbitLargePRMinLines = 100
	// codeRabbitPressureWindow is how long after a rate-limit cooldown expires
	// the forge stays in tight-quota mode (prioritizing large PRs over small
	// ones until quota stability is confirmed).
	codeRabbitPressureWindow = time.Hour
	// codeRabbitMaxRateLimitRetries bounds how many times a single PR's initial
	// ask is re-queued after CodeRabbit replies with a rate-limit notice.
	codeRabbitMaxRateLimitRetries = 2
	// codeRabbitMaxDispatchFails caps consecutive PostPRComment failures in the
	// deferred sweep before pruning a broken deferred entry.
	codeRabbitMaxDispatchFails = 5
	// codeRabbitDispatchFailBaseBackoff is the initial backoff after a failed
	// deferred PostPRComment attempt (doubled on each consecutive failure).
	codeRabbitDispatchFailBaseBackoff = 2 * time.Minute
	// codeRabbitMaxSweepDiffLoads caps per-tick diff refreshes for deferred PRs
	// whose head moved on forges that omit additions/deletions.
	codeRabbitMaxSweepDiffLoads = 5
	// codeRabbitFollowupMinFixes is the minimum number of fixed/verified review
	// comments or completed babysitting rounds since the initial CodeRabbit ask
	// required to count as substantial changes worth a follow-up review.
	codeRabbitFollowupMinFixes = 2
	// codeRabbitWaitingWindow is how long an unreviewed or deferred eligible PR
	// stays eligible for deferred dispatch and holds priority over optional
	// follow-up reviews on the forge (must exceed codeRabbitRateLimitWait's 6h
	// max cooldown so rate-limited first reviews stay prioritized after the
	// limit lifts).
	codeRabbitWaitingWindow = 24 * time.Hour
)

func codeRabbitLimitedKey(forgeID int64) string {
	return fmt.Sprintf("coderabbit_limited_until:%d", forgeID)
}

// maybeNoteCodeRabbitRateLimitForRepo is maybeNoteCodeRabbitRateLimit for
// callers that know (repo, number) rather than prID, resolving prID only when
// the comment is actually a genuine CodeRabbit rate-limit notice.
func (s *Service) maybeNoteCodeRabbitRateLimitForRepo(ctx context.Context, f *Forge, repo string, number int, author, body string, at time.Time) {
	if f == nil {
		return
	}
	text, ok := codeRabbitCommentText(f, author, body)
	if !ok {
		return
	}
	wait, limited, explicit := codeRabbitRateLimitWait(text)
	if !limited {
		return
	}
	var prID int64
	if repo != "" && number > 0 {
		if pr, err := s.prByNumber(ctx, s.db.R, f.ID, repo, number); err == nil && pr != nil {
			prID = pr.ID
		}
	}
	if !explicit {
		s.log.InfoContext(ctx, "CodeRabbit rate limit detected without explicit wait; using default", "forge", f.ID, "pr", prID, "wait", wait)
	}
	if at.IsZero() {
		return
	}
	// A notice delivered after its wait elapsed sets no cooldown (that is
	// noteCodeRabbitRateLimit's check), but the ask it refused still needs
	// its retry.
	s.noteCodeRabbitRateLimit(ctx, f.ID, at, wait)
	if prID > 0 {
		s.markCodeRabbitAskRateLimited(ctx, f, prID, at)
	}
}

// maybeNoteCodeRabbitRateLimit checks whether a comment authored by author on
// forge f is a genuine CodeRabbit rate-limit status notice, records the forge
// cooldown window, and re-queues the affected PR's initial ask when applicable.
func (s *Service) maybeNoteCodeRabbitRateLimit(ctx context.Context, f *Forge, prID int64, author, body string, at time.Time) {
	if f == nil {
		return
	}
	text, ok := codeRabbitCommentText(f, author, body)
	if !ok {
		return
	}
	wait, limited, explicit := codeRabbitRateLimitWait(text)
	if !limited {
		return
	}
	if !explicit {
		s.log.InfoContext(ctx, "CodeRabbit rate limit detected without explicit wait; using default", "forge", f.ID, "pr", prID, "wait", wait)
	}
	if at.IsZero() {
		return
	}
	// A notice delivered after its wait elapsed sets no cooldown (that is
	// noteCodeRabbitRateLimit's check), but the ask it refused still needs
	// its retry.
	s.noteCodeRabbitRateLimit(ctx, f.ID, at, wait)
	if prID > 0 {
		s.markCodeRabbitAskRateLimited(ctx, f, prID, at)
	}
}

// noteCodeRabbitRateLimit remembers when CodeRabbit reported a rate limit on
// forgeID so Waypoint holds back asks until quota resets.
func (s *Service) noteCodeRabbitRateLimit(ctx context.Context, forgeID int64, at time.Time, wait time.Duration) {
	if forgeID == 0 || wait <= 0 || at.IsZero() {
		return
	}
	until := at.Add(wait)
	if until.Before(s.now()) {
		return
	}
	key := codeRabbitLimitedKey(forgeID)
	untilMS := until.UnixMilli()
	if cur, err := s.serverSetting(ctx, s.db.R, key); err == nil && cur != "" {
		if prev, err := strconv.ParseInt(cur, 10, 64); err == nil && prev >= untilMS {
			return
		}
	}
	s.putSetting(ctx, key, strconv.FormatInt(untilMS, 10))
}

// markCodeRabbitAskRateLimited atomically stamps the single most recent
// CodeRabbit ask on prID if it was not already stamped and preceded the
// rate-limit notice, and re-queues the PR in coderabbit_deferred if it still
// needs its initial review (WP-2288). Never walks backwards to earlier asks on
// duplicate or replayed notices.
func (s *Service) markCodeRabbitAskRateLimited(ctx context.Context, f *Forge, prID int64, at time.Time) {
	if f == nil || prID <= 0 || at.IsZero() {
		return
	}
	atMS := at.UnixMilli()
	if atMS <= 0 {
		return
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || pr == nil || (pr.State != "open" && pr.State != "draft") || pr.Outside || pr.SupersededAt != nil || pr.BotsPaused {
		return
	}
	const skewMS = int64(10 * time.Second / time.Millisecond)
	const windowMS = int64(2 * time.Hour / time.Millisecond)
	var stampedAutoID int64
	var requeue bool
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		var extID string
		var automationID, createdAt int64
		var rateLimitedAt sql.NullInt64
		qerr := t.QueryRowContext(ctx, `SELECT ext_id, automation_id, created_at, rate_limited_at
			FROM own_comments
			WHERE pr_id = ? AND body = ?
			ORDER BY created_at DESC LIMIT 1`, prID, askCodeRabbit).Scan(&extID, &automationID, &createdAt, &rateLimitedAt)
		if qerr != nil {
			if errors.Is(qerr, sql.ErrNoRows) {
				return nil
			}
			return qerr
		}
		// Never walk backwards if the newest ask was already stamped, or if the
		// notice predates/is far outside the newest ask's window.
		if rateLimitedAt.Valid || createdAt > atMS+skewMS || createdAt < atMS-windowMS {
			return nil
		}
		// If CodeRabbit already submitted a review after this ask was posted,
		// this ask succeeded (a later manual ask or unrelated comment hit the
		// limit) so do not corrupt it.
		reviewedAfter, rerr := s.codeRabbitPRReviewedSince(ctx, t, f.MirrorAccount, prID, createdAt)
		if rerr != nil || reviewedAfter {
			return rerr
		}
		res, uerr := t.ExecContext(ctx, `UPDATE own_comments SET rate_limited_at = ?
			WHERE pr_id = ? AND ext_id = ? AND rate_limited_at IS NULL`, atMS, prID, extID)
		if uerr != nil {
			return uerr
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if automationID <= 0 {
			return nil
		}
		reviewed, rerr := s.codeRabbitPRReviewedTx(ctx, t, f.MirrorAccount, prID)
		if rerr != nil || reviewed {
			return rerr
		}
		var effectiveCount, limitedCount int
		if serr := t.QueryRowContext(ctx, `SELECT
			coalesce(sum(CASE WHEN rate_limited_at IS NULL THEN 1 ELSE 0 END), 0),
			coalesce(sum(CASE WHEN rate_limited_at IS NOT NULL THEN 1 ELSE 0 END), 0)
			FROM own_comments WHERE pr_id = ? AND body = ?`,
			prID, askCodeRabbit).Scan(&effectiveCount, &limitedCount); serr != nil {
			return serr
		}
		if effectiveCount > 0 || limitedCount > codeRabbitMaxRateLimitRetries {
			return nil
		}
		var enabled int
		var rawRule string
		if aerr := t.QueryRowContext(ctx, `SELECT enabled, rule FROM automations WHERE id = ?`, automationID).Scan(&enabled, &rawRule); aerr != nil {
			if errors.Is(aerr, sql.ErrNoRows) {
				return nil
			}
			return aerr
		}
		var rule Rule
		if enabled == 0 || json.Unmarshal([]byte(rawRule), &rule) != nil || !isCodeRabbitAskRule(&Automation{Rule: rule}) {
			return nil
		}
		now := s.nowMS()
		_, derr := t.ExecContext(ctx, `INSERT INTO coderabbit_deferred(pr_id, automation_id, forge_id, head_sha, reason, fail_count, next_attempt_at, created_at, updated_at)
			VALUES (?,?,?,?,?,0,0,?,?)
			ON CONFLICT(pr_id, automation_id) DO UPDATE SET head_sha = excluded.head_sha, reason = excluded.reason, fail_count = 0, next_attempt_at = 0, updated_at = excluded.updated_at`,
			pr.ID, automationID, pr.ForgeID, pr.HeadSHA, "rate limited by CodeRabbit", now, now)
		if derr != nil {
			return derr
		}
		stampedAutoID, requeue = automationID, true
		return nil
	})
	if err != nil {
		s.log.WarnContext(ctx, "mark rate-limited CodeRabbit ask", "pr", prID, "err", err)
		return
	}
	if requeue {
		s.log.InfoContext(ctx, "re-queued rate-limited CodeRabbit initial ask", "pr", prID, "automation", stampedAutoID)
	}
}

// isCodeRabbitAskRule reports whether a is a dedicated "Ask CodeRabbit to
// review" automation (pr_updated with on="new" whose sole action posts
// askCodeRabbit). Multi-action rules and custom triggers (labels, commands,
// every-push rules) stay on their own trigger and per-head guard.
func isCodeRabbitAskRule(a *Automation) bool {
	if a == nil || a.Rule.Trigger.Event != "pr_updated" || a.Rule.Trigger.str("on") != "new" {
		return false
	}
	return len(a.Rule.Actions) == 1 && a.Rule.Actions[0].Type == "pr_comment" && a.Rule.Actions[0].Message == askCodeRabbit
}

// codeRabbitPRSize describes a PR's diff size for CodeRabbit quota ranking
// without making per-PR forge API calls.
type codeRabbitPRSize struct {
	tooLarge     bool
	linesKnown   bool
	lines        int
	changedFiles int
}

// codeRabbitSizeFromPR computes a PR's size symmetrically across all callers
// (open-time gating, priority comparison, and deferred sweep). When the forge
// omitted additions/deletions, it reads the head-matched cached files JSON, or
// falls back to stale cached files JSON as a size hint rather than demoting a
// known-large PR to unknown after a push.
func codeRabbitSizeFromPR(pr *PullRequest, filesJSON, filesSHA string) codeRabbitPRSize {
	var sz codeRabbitPRSize
	if pr == nil {
		return sz
	}
	if pr.ChangedFiles != nil {
		sz.changedFiles = *pr.ChangedFiles
	} else if pr.filesKnown {
		sz.changedFiles = len(pr.files)
	}
	var pf prFiles
	var hasPF bool
	if filesJSON != "" && json.Unmarshal([]byte(filesJSON), &pf) == nil {
		hasPF = true
	}
	freshPF := hasPF && pr.HeadSHA != "" && filesSHA == pr.HeadSHA
	if sz.changedFiles == 0 && freshPF && !pf.TooLarge {
		sz.changedFiles = len(pf.Paths)
	}
	if pr.tooLarge || (freshPF && pf.TooLarge) {
		sz.tooLarge = true
		return sz
	}
	if lines, ok := pr.changedLines(); ok {
		sz.linesKnown, sz.lines = true, lines
		return sz
	}
	if freshPF {
		sz.linesKnown = true
		sz.lines = pf.Additions + pf.Deletions
		return sz
	}
	// Stale cached diff fallback when head moved on a forge without PR stats.
	if hasPF {
		if pf.TooLarge {
			sz.tooLarge = true
			return sz
		}
		sz.linesKnown = true
		sz.lines = pf.Additions + pf.Deletions
		if sz.changedFiles == 0 {
			sz.changedFiles = len(pf.Paths)
		}
	}
	return sz
}

func (sz codeRabbitPRSize) isLarge() bool {
	if sz.tooLarge {
		return true
	}
	if sz.linesKnown {
		return sz.lines >= codeRabbitLargePRMinLines
	}
	if sz.changedFiles > 0 {
		return sz.changedFiles*25 >= codeRabbitLargePRMinLines
	}
	return false
}

func (sz codeRabbitPRSize) tierScore() (tier, score int) {
	if sz.tooLarge {
		return 2, 0
	}
	if sz.linesKnown {
		return 1, sz.lines
	}
	if sz.changedFiles > 0 {
		return 1, sz.changedFiles * 25
	}
	return 0, -1
}

type codeRabbitRank struct {
	prID      int64
	size      codeRabbitPRSize
	createdAt int64
}

// codeRabbitHigherPriority defines a strict total order placing larger PRs
// first (tooLarge > more changed lines > more changed files > older PR > lower
// PR ID) so open-time gating and deferred-sweep dispatch always agree.
func codeRabbitHigherPriority(a, b codeRabbitRank) bool {
	at, as := a.size.tierScore()
	bt, bs := b.size.tierScore()
	if at != bt {
		return at > bt
	}
	if as != bs {
		return as > bs
	}
	if a.size.changedFiles != b.size.changedFiles {
		return a.size.changedFiles > b.size.changedFiles
	}
	if a.createdAt != b.createdAt {
		return a.createdAt < b.createdAt
	}
	return a.prID < b.prID
}

// ensureCodeRabbitPRSize populates pr's size if the webhook/forge metadata
// omitted additions/deletions, checking the DB cache first and falling back to
// a single cached PRDiff read for this PR.
func (s *Service) ensureCodeRabbitPRSize(ctx context.Context, pr *PullRequest) {
	if pr == nil || pr.tooLarge {
		return
	}
	if _, ok := pr.changedLines(); ok {
		return
	}
	s.loadPRFiles(ctx, pr)
}

type codeRabbitQuota struct {
	limitedUntil   int64
	inCooldown     bool
	inPressure     bool
	recentAsks     int
	remainingSlots int
}

// codeRabbitQuotaLocked snapshots the forge's CodeRabbit quota state.
// Caller must hold s.codeRabbitMu.
func (s *Service) codeRabbitQuotaLocked(ctx context.Context, forgeID int64) (codeRabbitQuota, error) {
	nowMS := s.nowMS()
	var q codeRabbitQuota
	if cur, err := s.serverSetting(ctx, s.db.R, codeRabbitLimitedKey(forgeID)); err == nil && cur != "" {
		if until, err := strconv.ParseInt(cur, 10, 64); err == nil {
			q.limitedUntil = until
			if until > nowMS {
				q.inCooldown = true
			} else if until > 0 && nowMS < until+codeRabbitPressureWindow.Milliseconds() {
				q.inPressure = true
			}
		}
	}
	hourAgo := nowMS - time.Hour.Milliseconds()
	var dbRecent int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM own_comments oc JOIN pull_requests p ON p.id = oc.pr_id
		WHERE p.forge_id = ? AND oc.body = ? AND oc.rate_limited_at IS NULL AND oc.created_at >= ?`,
		forgeID, askCodeRabbit, hourAgo).Scan(&dbRecent); err != nil {
		return q, err
	}
	q.recentAsks = dbRecent + s.codeRabbitInFlight[forgeID]
	q.remainingSlots = max(0, codeRabbitHourlyBudget-q.recentAsks)
	return q, nil
}

// codeRabbitReviewedExpr returns a SQL predicate (binding mirrorAccount twice)
// that holds iff CodeRabbit has actually reviewed pull request alias (either
// via review_comments, a direct pull_request_review event, or a relayed review
// from the forge's mirror account). Plain status/rate-limit comments do not
// match.
func codeRabbitReviewedExpr(alias string) string {
	return `(
		EXISTS (
			SELECT 1 FROM review_comments rc
			WHERE rc.pr_id = ` + alias + `.id
			  AND (lower(rc.author) IN ('coderabbitai','coderabbitai[bot]')
			       OR lower(rc.relay_author) IN ('coderabbitai','coderabbitai[bot]'))
		)
		OR EXISTS (
			SELECT 1 FROM pr_events pe
			WHERE pe.pr_id = ` + alias + `.id
			  AND (
			      (lower(pe.actor) IN ('coderabbitai','coderabbitai[bot]')
			       AND pe.relayed_from = ''
			       AND pe.kind IN ('reviewed','approved','changes_requested'))
			      OR (lower(pe.relay_author) = 'coderabbitai[bot]'
			          AND pe.relayed_from NOT IN ('', 'mirror')
			          AND pe.kind IN ('reviewed','approved','changes_requested'))
			      OR (? != '' AND lower(pe.actor) = lower(?)
			          AND (lower(pe.body) LIKE '**coderabbitai[bot]** reviewed on %'
			               OR lower(pe.body) LIKE '**coderabbitai[bot]** approved on %'
			               OR lower(pe.body) LIKE '**coderabbitai[bot]** requested changes on %'
			               OR lower(pe.body) LIKE '**coderabbitai** reviewed on %'
			               OR lower(pe.body) LIKE '**coderabbitai** approved on %'
			               OR lower(pe.body) LIKE '**coderabbitai** requested changes on %'))
			  )
		)
	)`
}

func (s *Service) codeRabbitForgeMirror(ctx context.Context, forgeID int64) string {
	f, err := s.forgeByID(ctx, forgeID)
	if err != nil || f == nil {
		return ""
	}
	return f.MirrorAccount
}

func (s *Service) codeRabbitPRReviewed(ctx context.Context, mirrorAccount string, prID int64) (bool, error) {
	return s.codeRabbitPRReviewedTx(ctx, s.db.R, mirrorAccount, prID)
}

func (s *Service) codeRabbitPRReviewedTx(ctx context.Context, q queryer, mirrorAccount string, prID int64) (bool, error) {
	var n int
	// #nosec G202 -- fixed helper predicate; all values bound
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM pull_requests p WHERE p.id = ? AND `+codeRabbitReviewedExpr("p"),
		prID, mirrorAccount, mirrorAccount).Scan(&n)
	return n > 0, err
}

// codeRabbitPRReviewedSince reports whether CodeRabbit submitted a review on
// prID strictly after sinceMS (used to ensure a later rate-limit notice never
// stamps an earlier ask that already got reviewed).
func (s *Service) codeRabbitPRReviewedSince(ctx context.Context, q queryer, mirrorAccount string, prID, sinceMS int64) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM pull_requests p WHERE p.id = ? AND (
		EXISTS (
			SELECT 1 FROM review_comments rc
			WHERE rc.pr_id = p.id AND rc.created_at > ?
			  AND (lower(rc.author) IN ('coderabbitai','coderabbitai[bot]')
			       OR lower(rc.relay_author) IN ('coderabbitai','coderabbitai[bot]'))
		)
		OR EXISTS (
			SELECT 1 FROM pr_events pe
			WHERE pe.pr_id = p.id AND pe.created_at > ?
			  AND (
			      (lower(pe.actor) IN ('coderabbitai','coderabbitai[bot]')
			       AND pe.relayed_from = ''
			       AND pe.kind IN ('reviewed','approved','changes_requested'))
			      OR (lower(pe.relay_author) = 'coderabbitai[bot]'
			          AND pe.relayed_from NOT IN ('', 'mirror')
			          AND pe.kind IN ('reviewed','approved','changes_requested'))
			      OR (? != '' AND lower(pe.actor) = lower(?)
			          AND (lower(pe.body) LIKE '**coderabbitai[bot]** reviewed on %'
			               OR lower(pe.body) LIKE '**coderabbitai[bot]** approved on %'
			               OR lower(pe.body) LIKE '**coderabbitai[bot]** requested changes on %'
			               OR lower(pe.body) LIKE '**coderabbitai** reviewed on %'
			               OR lower(pe.body) LIKE '**coderabbitai** approved on %'
			               OR lower(pe.body) LIKE '**coderabbitai** requested changes on %'))
			  )
		)
	)`, prID, sinceMS, sinceMS, mirrorAccount, mirrorAccount).Scan(&n)
	return n > 0, err
}

// codeRabbitFollowupDue reports whether a "pushed" PR update should wake an
// on="new" CodeRabbit ask automation for a one-time quota-gated follow-up.
// Keeping ordinary pushes out of runAutomation avoids noisy skipped runs.
func (s *Service) codeRabbitFollowupDue(ctx context.Context, e *Event, a *Automation) (bool, error) {
	if e == nil || e.Kind != EvPRUpdated || e.New != "pushed" || !isCodeRabbitAskRule(a) {
		return false, nil
	}
	prID := dataInt(e, "pr_id")
	if prID == 0 {
		return false, nil
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return false, err
	}
	if pr.State != "open" {
		return false, nil
	}
	if a.Rule.PR != nil && a.Rule.PR.skip(pr, e.Kind) != "" {
		return false, nil
	}
	ok, why, err := s.codeRabbitAskAllowed(ctx, pr, a.ID, e.New)
	if err == nil && !ok && why != "" &&
		!strings.HasPrefix(why, "already asked") &&
		!strings.HasPrefix(why, "initial CodeRabbit") {
		s.log.InfoContext(ctx, "deferring CodeRabbit follow-up on push", "pr", pr.ID, "head", short(pr.HeadSHA), "automation", a.ID, "why", why)
	}
	return ok, err
}

// codeRabbitAskAllowed decides whether "Ask CodeRabbit to review" should post
// "@coderabbitai review" for pr on this trigger event without mutating state.
//
// Policy (WP-2288):
//  1. Target 1 CodeRabbit review per PR (including drafts) when quota has
//     headroom (no active rate limit and recent hourly asks below
//     codeRabbitFollowupHourlyCap).
//  2. When CodeRabbit is rate-limited or hourly quota is exhausted, defer
//     initial asks into coderabbit_deferred so SweepCodeRabbitAsks dispatches
//     them largest-first once quota/cooldown reopens.
//  3. When hourly quota is tight (recent asks >= codeRabbitFollowupHourlyCap or
//     within codeRabbitPressureWindow of a cooldown), small PRs (< 100 changed
//     lines) defer so large PRs get the remaining slots first, and any PR also
//     yields when enough higher-priority deferred PRs claim the remaining slots.
//  4. A PR that has already been asked gets at most one follow-up review (when
//     marked ready, reopened while open, or pushed while open on a newer head)
//     and ONLY when it has substantial fixes AND CodeRabbit quota has headroom
//     (not rate-limited, not in post-cooldown pressure, below hourly cap, and
//     no other eligible PR waiting or deferred for its first review).
func (s *Service) codeRabbitAskAllowed(ctx context.Context, pr *PullRequest, automationID int64, eventAction string) (bool, string, error) {
	s.codeRabbitMu.Lock()
	defer s.codeRabbitMu.Unlock()
	allow, _, _, why, err := s.codeRabbitAskAllowedLocked(ctx, pr, automationID, eventAction)
	return allow, why, err
}

// tryReserveCodeRabbitAsk atomically checks CodeRabbit quota/priority policy
// and reserves an in-flight slot for pr before posting "@coderabbitai review",
// recording a deferral in coderabbit_deferred when an initial ask is deferred.
func (s *Service) tryReserveCodeRabbitAsk(ctx context.Context, pr *PullRequest, automationID int64, eventAction string) (allow bool, why string, isInitial bool, release func(), err error) {
	if eventAction != "pushed" {
		var effCount int
		if qerr := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM own_comments WHERE pr_id = ? AND body = ? AND rate_limited_at IS NULL`,
			pr.ID, askCodeRabbit).Scan(&effCount); qerr == nil && effCount == 0 {
			s.ensureCodeRabbitPRSize(ctx, pr)
		}
	}
	s.codeRabbitMu.Lock()
	if s.codeRabbitPRInFlight[pr.ID] {
		s.codeRabbitMu.Unlock()
		return false, "CodeRabbit ask already in flight for this pull request", false, nil, nil
	}
	allow, isInitial, deferReason, why, err := s.codeRabbitAskAllowedLocked(ctx, pr, automationID, eventAction)
	if err != nil || !allow {
		s.codeRabbitMu.Unlock()
		if err == nil && deferReason != "" {
			// The refusal stands even if the caller goes away; so must its retry.
			s.deferCodeRabbitAsk(context.WithoutCancel(ctx), pr, automationID, deferReason)
		}
		return false, why, false, nil, err
	}
	if s.codeRabbitInFlight == nil {
		s.codeRabbitInFlight = map[int64]int{}
	}
	if s.codeRabbitPRInFlight == nil {
		s.codeRabbitPRInFlight = map[int64]bool{}
	}
	forgeID, prID := pr.ForgeID, pr.ID
	s.codeRabbitInFlight[forgeID]++
	s.codeRabbitPRInFlight[prID] = true
	s.codeRabbitMu.Unlock()
	release = func() {
		s.codeRabbitMu.Lock()
		if s.codeRabbitInFlight[forgeID] > 0 {
			s.codeRabbitInFlight[forgeID]--
		}
		delete(s.codeRabbitPRInFlight, prID)
		s.codeRabbitMu.Unlock()
	}
	return true, "", isInitial, release, nil
}

func (s *Service) codeRabbitAskAllowedLocked(ctx context.Context, pr *PullRequest, automationID int64, eventAction string) (allow, isInitial bool, deferReason, why string, err error) {
	if eventAction == "deferred" {
		// Re-verify live eligibility from DB to eliminate any TOCTOU window
		// between sweep query and startRun.
		fresh, perr := s.prByID(ctx, s.db.R, pr.ID)
		if perr != nil {
			if errors.Is(perr, ErrNotFound) {
				return false, false, "", "pull request no longer exists", nil
			}
			return false, false, "", "", perr
		}
		pr = fresh
		if (pr.State != "open" && pr.State != "draft") || pr.Outside || pr.SupersededAt != nil || pr.BotsPaused {
			return false, false, "", "pull request is no longer eligible for deferred CodeRabbit review", nil
		}
		var eligible int
		if berr := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM automations a
			JOIN project_repos r ON (a.project_id = r.project_id OR a.project_id IS NULL)
			WHERE a.id = ? AND a.enabled = 1 AND r.forge_id = ? AND lower(r.repo) = lower(?) AND r.bots = 1`,
			automationID, pr.ForgeID, pr.Repo).Scan(&eligible); berr != nil {
			return false, false, "", "", berr
		}
		if eligible == 0 {
			return false, false, "", "CodeRabbit automation or repo bots no longer enabled", nil
		}
	}

	// Count effective asks PR-wide (any automation) so multiple matching
	// CodeRabbit ask rules (e.g. project rule + global admin rule) never spend
	// two initial asks on the same PR.
	rows, err := s.db.R.QueryContext(ctx, `SELECT head_sha, created_at FROM own_comments WHERE pr_id = ? AND body = ? AND rate_limited_at IS NULL ORDER BY created_at DESC`,
		pr.ID, askCodeRabbit)
	if err != nil {
		return false, false, "", "", err
	}
	var count int
	var lastHead string
	var lastAt int64
	for rows.Next() {
		var h string
		var at int64
		if err := rows.Scan(&h, &at); err != nil {
			rows.Close()
			return false, false, "", "", err
		}
		if count == 0 {
			lastHead, lastAt = h, at
		}
		count++
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return false, false, "", "", err
	}
	rows.Close()

	if count == 0 {
		if eventAction == "pushed" {
			return false, false, "", "initial CodeRabbit review is requested on open, not push", nil
		}
		mirror := s.codeRabbitForgeMirror(ctx, pr.ForgeID)
		reviewed, err := s.codeRabbitPRReviewed(ctx, mirror, pr.ID)
		if err != nil {
			return false, false, "", "", err
		}
		if reviewed {
			return false, false, "", "CodeRabbit has already reviewed this pull request", nil
		}
		q, err := s.codeRabbitQuotaLocked(ctx, pr.ForgeID)
		if err != nil {
			return false, false, "", "", err
		}
		if q.inCooldown {
			why := "CodeRabbit is rate-limited; deferred until cooldown lifts"
			return false, false, why, why, nil
		}
		if q.remainingSlots <= 0 {
			why := "CodeRabbit hourly quota reached; deferred for priority dispatch"
			return false, false, why, why, nil
		}
		// Compute this PR's rank from PR metadata / DB-cached files without forge I/O.
		var filesJSON, filesSHA string
		var prCreatedAt int64
		if qerr := s.db.R.QueryRowContext(ctx, `SELECT coalesce(files, ''), coalesce(files_sha, ''), created_at FROM pull_requests WHERE id = ?`, pr.ID).Scan(&filesJSON, &filesSHA, &prCreatedAt); qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return false, false, "", "", qerr
		}
		selfSize := codeRabbitSizeFromPR(pr, filesJSON, filesSHA)
		selfRank := codeRabbitRank{prID: pr.ID, size: selfSize, createdAt: prCreatedAt}
		tight := q.recentAsks >= codeRabbitFollowupHourlyCap || q.inPressure
		if tight && !selfSize.isLarge() {
			why := "CodeRabbit quota is tight; deferring small pull request in favor of larger pull requests"
			return false, false, why, why, nil
		}
		// Only active, dispatchable deferred PRs compete for remainingSlots so
		// non-deferred or abandoned PRs can never starve deferred PRs.
		deferredRanks, err := s.codeRabbitDeferredRanks(ctx, pr.ForgeID, pr.ID)
		if err != nil {
			return false, false, "", "", err
		}
		higherWaiting := 0
		for _, r := range deferredRanks {
			if codeRabbitHigherPriority(r, selfRank) {
				higherWaiting++
			}
		}
		if higherWaiting >= q.remainingSlots {
			why := "deferring CodeRabbit review; larger pull requests have priority"
			return false, false, why, why, nil
		}
		return true, true, "", "", nil
	}
	if eventAction == "deferred" {
		return false, false, "", "already asked on this pull request", nil
	}
	if count >= 2 {
		return false, false, "", "already asked twice on this pull request", nil
	}
	if pr.HeadSHA != "" && sameSHA(lastHead, pr.HeadSHA) {
		return false, false, "", "already asked on " + short(pr.HeadSHA), nil
	}
	switch eventAction {
	case "ready":
	case "reopened", "pushed":
		if pr.State != "open" {
			return false, false, "", "already asked on this draft pull request", nil
		}
	default:
		return false, false, "", "already asked on this pull request", nil
	}
	substantial, err := s.codeRabbitSubstantialChanges(ctx, pr.ID, lastAt)
	if err != nil {
		return false, false, "", "", err
	}
	if !substantial {
		return false, false, "", "already asked on this pull request; no substantial fixes since initial review", nil
	}
	ok, why, err := s.codeRabbitQuotaHeadroomLocked(ctx, pr.ForgeID, pr.ID, automationID)
	if err != nil {
		return false, false, "", "", err
	}
	if !ok {
		return false, false, "", why, nil
	}
	return true, false, "", "", nil
}

// deferCodeRabbitAsk records that pr's initial CodeRabbit ask for automationID
// is waiting for quota/cooldown to reopen.
func (s *Service) deferCodeRabbitAsk(ctx context.Context, pr *PullRequest, automationID int64, reason string) {
	if pr == nil || pr.ID <= 0 || automationID <= 0 {
		return
	}
	now := s.nowMS()
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `INSERT INTO coderabbit_deferred(pr_id, automation_id, forge_id, head_sha, reason, fail_count, next_attempt_at, created_at, updated_at)
			VALUES (?,?,?,?,?,0,0,?,?)
			ON CONFLICT(pr_id, automation_id) DO UPDATE SET head_sha = excluded.head_sha, reason = excluded.reason, updated_at = excluded.updated_at`,
			pr.ID, automationID, pr.ForgeID, pr.HeadSHA, reason, now, now)
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "record deferred CodeRabbit ask", "pr", pr.ID, "automation", automationID, "err", err)
	}
}

// clearCodeRabbitDeferred removes all deferred entries for prID once
// "@coderabbitai review" has been posted on that PR.
func (s *Service) clearCodeRabbitDeferred(ctx context.Context, prID int64) {
	if prID <= 0 {
		return
	}
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM coderabbit_deferred WHERE pr_id = ?`, prID)
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "clear deferred CodeRabbit ask", "pr", prID, "err", err)
	}
}

// codeRabbitDeferredRanks returns the size ranks of other active, dispatchable
// deferred PRs on forgeID (deduped by PR, excluding entries in failure backoff)
// for open-time slot preemption. Pure DB read: never calls the forge API.
func (s *Service) codeRabbitDeferredRanks(ctx context.Context, forgeID, excludePRID int64) ([]codeRabbitRank, error) {
	nowMS := s.nowMS()
	waitSince := nowMS - codeRabbitWaitingWindow.Milliseconds()
	mirror := s.codeRabbitForgeMirror(ctx, forgeID)
	// #nosec G202 -- fixed column list and fixed helper predicate; all values bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+`, coalesce(p.files, ''), coalesce(p.files_sha, ''), p.created_at, a.rule
		FROM coderabbit_deferred d
		JOIN pull_requests p ON p.id = d.pr_id
		JOIN automations a ON a.id = d.automation_id
		WHERE d.forge_id = ? AND d.pr_id != ? AND d.created_at >= ? AND d.next_attempt_at <= ?
		  AND p.state IN ('open','draft') AND p.outside = 0 AND p.superseded_at IS NULL AND p.bots_paused = 0
		  AND a.enabled = 1
		  AND EXISTS (SELECT 1 FROM project_repos r WHERE r.forge_id = p.forge_id AND lower(r.repo) = lower(p.repo) AND r.bots = 1 AND (a.project_id IS NULL OR r.project_id = a.project_id))
		  AND NOT EXISTS (SELECT 1 FROM own_comments oc WHERE oc.pr_id = p.id AND oc.body = ? AND oc.rate_limited_at IS NULL)
		  AND NOT `+codeRabbitReviewedExpr("p"),
		forgeID, excludePRID, waitSince, nowMS, askCodeRabbit, mirror, mirror)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[int64]bool{}
	var out []codeRabbitRank
	for rows.Next() {
		var filesJSON, filesSHA, rawRule string
		var createdAt int64
		other, err := scanPR(scanPlus{rows, []any{&filesJSON, &filesSHA, &createdAt, &rawRule}})
		if err != nil {
			return nil, err
		}
		if seen[other.ID] {
			continue
		}
		var rule Rule
		if json.Unmarshal([]byte(rawRule), &rule) != nil {
			continue
		}
		auto := &Automation{Rule: rule}
		if !isCodeRabbitAskRule(auto) {
			continue
		}
		if filesJSON != "" && other.HeadSHA != "" && filesSHA == other.HeadSHA {
			var pf prFiles
			if json.Unmarshal([]byte(filesJSON), &pf) == nil {
				other.applyFiles(pf)
			}
		}
		if auto.Rule.PR != nil && auto.Rule.PR.skipExpect(other, EvPRUpdated) != "" {
			continue
		}
		seen[other.ID] = true
		out = append(out, codeRabbitRank{
			prID:      other.ID,
			size:      codeRabbitSizeFromPR(other, filesJSON, filesSHA),
			createdAt: createdAt,
		})
	}
	return out, rows.Err()
}

// codeRabbitSubstantialChanges reports whether pr has accumulated substantial
// fixes or completed babysitting rounds since lastAskAt (epoch ms).
func (s *Service) codeRabbitSubstantialChanges(ctx context.Context, prID, lastAskAt int64) (bool, error) {
	var fixed int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(DISTINCT e.comment_id)
		FROM review_comment_events e
		JOIN review_comments c ON c.id = e.comment_id
		WHERE e.pr_id = ? AND c.gone_at IS NULL
		  AND e.verdict IN ('fixed','verified')
		  AND e.created_at > ?`,
		prID, lastAskAt).Scan(&fixed); err != nil {
		return false, err
	}
	if fixed >= codeRabbitFollowupMinFixes {
		return true, nil
	}
	var commentRounds int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(DISTINCT e.round)
		FROM review_comment_events e
		JOIN review_comments c ON c.id = e.comment_id
		WHERE e.pr_id = ? AND c.gone_at IS NULL
		  AND e.round > 0 AND e.verdict IN ('fixed','verified')
		  AND e.created_at > ?`,
		prID, lastAskAt).Scan(&commentRounds); err != nil {
		return false, err
	}
	if commentRounds >= codeRabbitFollowupMinFixes {
		return true, nil
	}
	var jobRounds int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM runner_jobs
		WHERE source = ? AND state = 'done' AND finished_at > ?
		  AND source_id IN (SELECT id FROM babysits WHERE pr_id = ?)`,
		babysitSource, lastAskAt, prID).Scan(&jobRounds); err != nil {
		return false, err
	}
	return jobRounds >= codeRabbitFollowupMinFixes, nil
}

// codeRabbitHasWaitingPR reports whether another eligible open/draft PR on
// forgeID has not yet been reviewed by CodeRabbit and is awaiting its first
// review (deferred, recently opened without hitting the retry cap, or recently
// asked with an effective ask). Pure DB read: never calls the forge API.
func (s *Service) codeRabbitHasWaitingPR(ctx context.Context, forgeID, excludePRID int64) (bool, error) {
	// Load every enabled dedicated CodeRabbit ask automation on this forge
	// (including global admin rules where project_id IS NULL, by rule
	// structure rather than hard-coded name) so custom PR filters and
	// renamed automations are honored accurately.
	arows, err := s.db.R.QueryContext(ctx, `SELECT lower(r.repo), a.rule FROM project_repos r
		JOIN automations a ON (a.project_id = r.project_id OR a.project_id IS NULL)
		WHERE r.forge_id = ? AND r.bots = 1 AND a.enabled = 1`, forgeID)
	if err != nil {
		return false, err
	}
	repoRules := map[string][]*Automation{}
	for arows.Next() {
		var repo, raw string
		if err := arows.Scan(&repo, &raw); err != nil {
			arows.Close()
			return false, err
		}
		var rule Rule
		if json.Unmarshal([]byte(raw), &rule) != nil {
			continue
		}
		auto := &Automation{Rule: rule}
		if isCodeRabbitAskRule(auto) {
			repoRules[repo] = append(repoRules[repo], auto)
		}
	}
	if err := arows.Err(); err != nil {
		arows.Close()
		return false, err
	}
	arows.Close()
	if len(repoRules) == 0 {
		return false, nil
	}
	nowMS := s.nowMS()
	dayAgo := nowMS - 24*time.Hour.Milliseconds()
	waitSince := nowMS - codeRabbitWaitingWindow.Milliseconds()
	mirror := s.codeRabbitForgeMirror(ctx, forgeID)
	// #nosec G202 -- fixed column list and fixed helper predicate; all values bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+`, coalesce(p.files, ''), coalesce(p.files_sha, '')
		FROM pull_requests p
		WHERE p.forge_id = ? AND p.id != ? AND p.state IN ('open','draft') AND p.outside = 0 AND p.superseded_at IS NULL AND p.bots_paused = 0
		  AND EXISTS (SELECT 1 FROM project_repos r WHERE r.forge_id = p.forge_id AND lower(r.repo) = lower(p.repo) AND r.bots = 1)
		  AND NOT `+codeRabbitReviewedExpr("p")+`
		  AND (
		      EXISTS (SELECT 1 FROM coderabbit_deferred d WHERE d.pr_id = p.id AND d.created_at >= ?)
		      OR (p.updated_at >= ? AND p.created_at >= ?
		          AND NOT EXISTS (SELECT 1 FROM own_comments oc WHERE oc.pr_id = p.id AND oc.body = ? AND oc.rate_limited_at IS NULL)
		          AND (SELECT count(*) FROM own_comments oc WHERE oc.pr_id = p.id AND oc.body = ? AND oc.rate_limited_at IS NOT NULL) <= ?)
		      OR (p.updated_at >= ? AND EXISTS (SELECT 1 FROM own_comments oc WHERE oc.pr_id = p.id AND oc.body = ? AND oc.rate_limited_at IS NULL AND oc.created_at >= ?))
		  )`,
		forgeID, excludePRID,
		mirror, mirror,
		waitSince,
		dayAgo, dayAgo, askCodeRabbit, askCodeRabbit, codeRabbitMaxRateLimitRetries,
		dayAgo, askCodeRabbit, waitSince)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var filesJSON, filesSHA string
		other, err := scanPR(scanPlus{rows, []any{&filesJSON, &filesSHA}})
		if err != nil {
			return false, err
		}
		if filesJSON != "" && other.HeadSHA != "" && filesSHA == other.HeadSHA {
			var pf prFiles
			if json.Unmarshal([]byte(filesJSON), &pf) == nil {
				other.applyFiles(pf)
			}
		}
		for _, auto := range repoRules[strings.ToLower(other.Repo)] {
			if auto.Rule.PR == nil || auto.Rule.PR.skip(other, EvPRUpdated) == "" {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

// codeRabbitQuotaHeadroom reports whether the forge has spare CodeRabbit quota
// for an optional follow-up review without starving first reviews of other PRs.
func (s *Service) codeRabbitQuotaHeadroom(ctx context.Context, forgeID, prID, automationID int64) (bool, string, error) {
	s.codeRabbitMu.Lock()
	defer s.codeRabbitMu.Unlock()
	return s.codeRabbitQuotaHeadroomLocked(ctx, forgeID, prID, automationID)
}

func (s *Service) codeRabbitQuotaHeadroomLocked(ctx context.Context, forgeID, prID, automationID int64) (bool, string, error) {
	q, err := s.codeRabbitQuotaLocked(ctx, forgeID)
	if err != nil {
		return false, "", err
	}
	if q.inCooldown {
		return false, "CodeRabbit is rate-limited; saving quota for first reviews", nil
	}
	if q.inPressure {
		return false, "CodeRabbit recently recovered from a rate limit; saving quota for first reviews", nil
	}
	if q.recentAsks >= codeRabbitFollowupHourlyCap {
		return false, "saving CodeRabbit quota for first reviews", nil
	}
	waiting, err := s.codeRabbitHasWaitingPR(ctx, forgeID, prID)
	if err != nil {
		return false, "", err
	}
	if waiting {
		return false, "other pull requests are waiting for their first CodeRabbit review", nil
	}
	return true, "", nil
}

// SweepCodeRabbitAsks dispatches deferred initial CodeRabbit review asks once
// rate-limit cooldowns lift or hourly quota reopens, strictly largest PR first
// and at most one posted ask per forge per sweep tick so CodeRabbit can signal
// any new rate limit before another ask is sent (WP-2288).
func (s *Service) SweepCodeRabbitAsks(ctx context.Context) {
	var forgeIDs []int64
	if err := rowsOf(ctx, s.db.R, `SELECT DISTINCT forge_id FROM coderabbit_deferred ORDER BY forge_id`, nil, func(rows *sql.Rows) error {
		var fid int64
		if err := rows.Scan(&fid); err != nil {
			return err
		}
		forgeIDs = append(forgeIDs, fid)
		return nil
	}); err != nil {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "sweep CodeRabbit asks: list forges", "err", err)
		}
		return
	}
	for _, fid := range forgeIDs {
		if ctx.Err() != nil {
			return
		}
		s.sweepCodeRabbitForge(ctx, fid)
	}
}

func (s *Service) sweepCodeRabbitForge(ctx context.Context, forgeID int64) {
	s.codeRabbitMu.Lock()
	q, qerr := s.codeRabbitQuotaLocked(ctx, forgeID)
	s.codeRabbitMu.Unlock()
	if qerr != nil {
		s.log.WarnContext(ctx, "sweep CodeRabbit asks: check quota", "forge", forgeID, "err", qerr)
		return
	}
	nowMS := s.nowMS()
	waitSince := nowMS - codeRabbitWaitingWindow.Milliseconds()
	mirror := s.codeRabbitForgeMirror(ctx, forgeID)

	type candidate struct {
		pr         *PullRequest
		auto       *Automation
		rank       codeRabbitRank
		projectID  int64
		automation int64
		failCount  int
	}
	type pruneKey struct{ prID, autoID int64 }
	var toPrune []pruneKey
	var cands []candidate
	seenPR := map[int64]bool{}
	diffLoads := 0

	// #nosec G202 -- fixed column list and fixed helper predicate; all values bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+`,
		coalesce(p.files, ''), coalesce(p.files_sha, ''), p.created_at,
		d.automation_id, d.created_at, d.fail_count, d.next_attempt_at,
		a.project_id, a.name, a.enabled, a.rule,
		CASE WHEN EXISTS (SELECT 1 FROM own_comments oc WHERE oc.pr_id = p.id AND oc.body = ? AND oc.rate_limited_at IS NULL) THEN 1 ELSE 0 END,
		CASE WHEN `+codeRabbitReviewedExpr("p")+` THEN 1 ELSE 0 END,
		coalesce((SELECT r.project_id FROM project_repos r WHERE r.forge_id = p.forge_id AND lower(r.repo) = lower(p.repo) AND r.bots = 1 AND (a.project_id IS NULL OR r.project_id = a.project_id) ORDER BY r.project_id LIMIT 1), 0)
		FROM coderabbit_deferred d
		JOIN pull_requests p ON p.id = d.pr_id
		JOIN automations a ON a.id = d.automation_id
		WHERE d.forge_id = ?
		ORDER BY d.pr_id, d.automation_id`,
		askCodeRabbit, mirror, mirror, forgeID)
	if err != nil {
		s.log.WarnContext(ctx, "sweep CodeRabbit asks: query deferred", "forge", forgeID, "err", err)
		return
	}
	type rawRow struct {
		pr              *PullRequest
		filesJSON       string
		filesSHA        string
		prCreatedAt     int64
		autoID          int64
		defCreatedAt    int64
		failCount       int
		nextAttemptAt   int64
		autoProj        sql.NullInt64
		autoName        string
		autoEnabled     int
		rawRule         string
		alreadyAsked    int
		alreadyReviewed int
		matchedProj     int64
	}
	var scanned []rawRow
	for rows.Next() {
		var r rawRow
		pr, serr := scanPR(scanPlus{rows, []any{
			&r.filesJSON, &r.filesSHA, &r.prCreatedAt,
			&r.autoID, &r.defCreatedAt, &r.failCount, &r.nextAttemptAt,
			&r.autoProj, &r.autoName, &r.autoEnabled, &r.rawRule,
			&r.alreadyAsked, &r.alreadyReviewed, &r.matchedProj,
		}})
		if serr != nil {
			s.log.WarnContext(ctx, "sweep CodeRabbit asks: scan deferred", "forge", forgeID, "err", serr)
			continue
		}
		r.pr = pr
		scanned = append(scanned, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "sweep CodeRabbit asks: iterate deferred", "forge", forgeID, "err", err)
	}

	for _, r := range scanned {
		pr := r.pr
		prune := func() { toPrune = append(toPrune, pruneKey{pr.ID, r.autoID}) }
		if (pr.State != "open" && pr.State != "draft") || pr.Outside || pr.SupersededAt != nil || pr.BotsPaused ||
			r.defCreatedAt < waitSince || r.failCount >= codeRabbitMaxDispatchFails || r.autoEnabled == 0 ||
			r.alreadyAsked != 0 || r.alreadyReviewed != 0 || r.matchedProj == 0 {
			if r.defCreatedAt < waitSince && r.alreadyAsked == 0 && r.alreadyReviewed == 0 && (pr.State == "open" || pr.State == "draft") {
				s.log.InfoContext(ctx, "skipping CodeRabbit review: no quota for it within the waiting window", "pr", pr.ID, "automation", r.autoID)
			}
			prune()
			continue
		}
		var rule Rule
		if json.Unmarshal([]byte(r.rawRule), &rule) != nil {
			prune()
			continue
		}
		auto := &Automation{ID: r.autoID, ProjectID: r.autoProj.Int64, Name: r.autoName, Enabled: true, Rule: rule}
		if !isCodeRabbitAskRule(auto) {
			prune()
			continue
		}
		if auto.Rule.PR != nil && auto.Rule.PR.skipWithoutFiles(pr, EvPRUpdated) != "" {
			prune()
			continue
		}
		// Dedupe multiple matching CodeRabbit rules per PR.
		if seenPR[pr.ID] {
			continue
		}
		if r.nextAttemptAt > nowMS {
			continue
		}
		s.codeRabbitMu.Lock()
		inFlight := s.codeRabbitPRInFlight[pr.ID]
		s.codeRabbitMu.Unlock()
		if inFlight {
			continue
		}
		filesJSON, filesSHA := r.filesJSON, r.filesSHA
		if filesJSON != "" && pr.HeadSHA != "" && filesSHA == pr.HeadSHA {
			var pf prFiles
			if json.Unmarshal([]byte(filesJSON), &pf) == nil {
				pr.applyFiles(pf)
			}
		} else if pr.HeadSHA != "" && filesSHA != pr.HeadSHA && diffLoads < codeRabbitMaxSweepDiffLoads &&
			(auto.Rule.PR.needsFiles(pr) || pr.Additions == nil || pr.Deletions == nil) {
			// Head moved while deferred on a forge without PR stats or with a
			// path/size filter: refresh cached files once per head (bounded).
			diffLoads++
			s.loadPRFiles(ctx, pr)
			if pr.filesKnown || pr.tooLarge {
				filesJSON, filesSHA = "", pr.HeadSHA
			}
		}
		if auto.Rule.PR != nil {
			if auto.Rule.PR.needsFiles(pr) && !pr.filesKnown && !pr.tooLarge {
				// Transient diff-read failure: skip this tick without pruning.
				continue
			}
			if auto.Rule.PR.skip(pr, EvPRUpdated) != "" {
				prune()
				continue
			}
		}
		seenPR[pr.ID] = true
		cands = append(cands, candidate{
			pr:   pr,
			auto: auto,
			rank: codeRabbitRank{
				prID:      pr.ID,
				size:      codeRabbitSizeFromPR(pr, filesJSON, filesSHA),
				createdAt: r.prCreatedAt,
			},
			projectID:  r.matchedProj,
			automation: r.autoID,
			failCount:  r.failCount,
		})
	}
	if len(toPrune) > 0 {
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			for _, k := range toPrune {
				if _, err := t.ExecContext(ctx, `DELETE FROM coderabbit_deferred WHERE pr_id = ? AND automation_id = ?`, k.prID, k.autoID); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			s.log.WarnContext(ctx, "sweep CodeRabbit asks: prune deferred", "forge", forgeID, "err", err)
		}
	}
	if len(cands) == 0 || q.inCooldown || q.remainingSlots <= 0 {
		return
	}
	slices.SortFunc(cands, func(a, b candidate) int {
		if codeRabbitHigherPriority(a.rank, b.rank) {
			return -1
		}
		if codeRabbitHigherPriority(b.rank, a.rank) {
			return 1
		}
		return 0
	})
	tight := q.recentAsks >= codeRabbitFollowupHourlyCap || q.inPressure
	for _, cand := range cands {
		if ctx.Err() != nil {
			return
		}
		if tight && !cand.rank.size.isLarge() {
			return
		}
		// Ask the policy first: a run it would only skip still writes a run
		// row, once a minute for as long as the PR waits.
		allowed, _, aerr := s.codeRabbitAskAllowed(ctx, cand.pr, cand.automation, "deferred")
		if aerr != nil {
			s.log.WarnContext(ctx, "check deferred CodeRabbit ask", "pr", cand.pr.ID, "automation", cand.automation, "err", aerr)
		}
		if aerr != nil || !allowed {
			continue
		}
		ev := &Event{
			Kind:      EvPRUpdated,
			ProjectID: cand.projectID,
			New:       "deferred",
			Data:      prEventData(cand.pr, map[string]any{"reason": "deferred"}),
		}
		run, err := s.startRun(ctx, SystemActor(), cand.auto, ev, fireOpts{Via: "schedule", Summary: "deferred CodeRabbit review"})
		if err != nil || (run != nil && run.Status == RunFailed) {
			s.recordCodeRabbitDeferredFailure(ctx, cand.pr.ID, cand.automation, cand.failCount)
			if err != nil {
				s.log.WarnContext(ctx, "dispatch deferred CodeRabbit ask", "pr", cand.pr.ID, "automation", cand.automation, "err", err)
			}
			// Continue to the next candidate so a broken PR/repo cannot
			// head-of-line block other deferred PRs on this forge.
			continue
		}
		// If this candidate actually posted, its deferred row was cleared; stop
		// at one posted ask per forge per sweep tick.
		var stillDeferred int
		if derr := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM coderabbit_deferred WHERE pr_id = ? AND automation_id = ?`,
			cand.pr.ID, cand.automation).Scan(&stillDeferred); derr == nil && stillDeferred == 0 {
			return
		}
	}
}

func (s *Service) recordCodeRabbitDeferredFailure(ctx context.Context, prID, automationID int64, prevFails int) {
	nextFails := prevFails + 1
	now := s.nowMS()
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		if nextFails >= codeRabbitMaxDispatchFails {
			_, err := t.ExecContext(ctx, `DELETE FROM coderabbit_deferred WHERE pr_id = ? AND automation_id = ?`, prID, automationID)
			return err
		}
		backoff := codeRabbitDispatchFailBaseBackoff << min(nextFails-1, 4)
		_, err := t.ExecContext(ctx, `UPDATE coderabbit_deferred SET fail_count = ?, next_attempt_at = ?, updated_at = ? WHERE pr_id = ? AND automation_id = ?`,
			nextFails, now+backoff.Milliseconds(), now, prID, automationID)
		return err
	})
	if err != nil {
		s.log.WarnContext(ctx, "record deferred CodeRabbit failure backoff", "pr", prID, "automation", automationID, "err", err)
	}
}
