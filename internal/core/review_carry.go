package core

import (
	"context"
	"database/sql"
	"errors"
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

// headCarry is the decision to carry the reviews to a new head: one per
// review rule that applies to the pull request.
type headCarry struct {
	from, hash, contentSHA string
	contentAt              int64
	rules                  []carriedRule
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
	if pr == nil || pr.HeadSHA == "" {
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
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	fp := &ForgePR{Number: pr.Number, HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, HeadRef: pr.HeadRef}
	if cur, err := cl.GetPR(rctx, f, pr.Repo, pr.Number); err != nil || cur == nil || !sameSHA(cur.HeadSHA, pr.HeadSHA) {
		return
	}
	diff, err := cl.PRDiff(rctx, f, pr.Repo, fp)
	if err != nil {
		return
	}
	if cur, err := cl.GetPR(rctx, f, pr.Repo, pr.Number); err != nil || cur == nil || !sameSHA(cur.HeadSHA, pr.HeadSHA) {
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
	if prID == 0 || sha == "" {
		return false
	}
	var n int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM pr_events WHERE pr_id = ? AND kind = 'renumbered' AND ext_id = ? AND own = 1`,
		prID, "renumber:"+sha).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// carryDecision says whether the push from old's head to fp's changed no
// reviewable substance, so the earlier reviews and audits still hold:
//   - a clean base merge (WP-1808): two parents whose first is old.HeadSHA,
//     every applicable review rule finished on old.HeadSHA, and the diff
//     hashes the same; OR
//   - a Waypoint merge-queue renumber commit (WP-2088): one parent equal to
//     old.HeadSHA and recorded as a Waypoint renumber commit in pr_events.
//     Its diff hash changes because Waypoint renamed files and rewrote the
//     mentions of their names (renumberEdits), so it isn't compared with the
//     reviewed one: the commit is trusted as Waypoint's own. We record the new
//     diff hash on the carried head (so a subsequent base merge also carries),
//     and carry contentHeadSHA/contentSince for audits even if no review rule
//     applied yet.
//
// Any doubt (a failed read) is no carry, and every rule reviews the head.
func (s *Service) carryDecision(ctx context.Context, f *Forge, repo string, old *PullRequest, fp *ForgePR) *headCarry {
	cl, ok := s.Forges.(ForgePRs)
	sc, ok2 := s.Forges.(commitParenter)
	if !ok || !ok2 || old == nil || old.HeadSHA == "" || fp.HeadSHA == "" || old.HeadSHA == fp.HeadSHA {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ps, err := sc.CommitParents(ctx, f, repo, fp.HeadSHA)
	if err != nil || len(ps) == 0 || !sameSHA(ps[0], old.HeadSHA) {
		return nil
	}
	isMerge := len(ps) == 2
	isRenumber := len(ps) == 1 && s.isRenumberCommit(ctx, old.ID, fp.HeadSHA)
	if !isMerge && !isRenumber {
		return nil
	}
	var n int
	if s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM reviewed_heads WHERE pr_id = ? AND head_sha = ?`, old.ID, fp.HeadSHA).Scan(&n) != nil || n > 0 {
		return nil // a stale read bringing back a head it had
	}
	rules, err := s.reviewRulesFor(ctx, old)
	if err != nil {
		return nil
	}
	c := &headCarry{from: old.HeadSHA}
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
		if isMerge {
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
			if isMerge {
				return nil
			}
			continue // on a renumber, unreviewed rules still review; reviewed ones carry
		}
		if isMerge && c.hash != "" && hash != c.hash {
			return nil
		}
		if isMerge {
			c.hash = hash
		}
		if c.contentSHA == "" || contentAt > c.contentAt { // the later: the longer wait
			c.contentSHA, c.contentAt = contentSHA, contentAt
		}
		c.rules = append(c.rules, carriedRule{a.ID, summary})
	}
	// The diff is read by pull request, not by commit: the forge must have the
	// pull request at the new head before the read too, or the diff may be the
	// old head's, which hashes like the reviewed one.
	if cur, err := cl.GetPR(ctx, f, repo, fp.Number); err != nil || cur == nil || !sameSHA(cur.HeadSHA, fp.HeadSHA) {
		return nil
	}
	diff, err := cl.PRDiff(ctx, f, repo, fp)
	if err != nil {
		s.log.InfoContext(ctx, "no carry: the diff couldn't be read", "pr", old.ID, "head", short(fp.HeadSHA), "err", err)
		return nil
	}
	if cur, err := cl.GetPR(ctx, f, repo, fp.Number); err != nil || cur == nil || !sameSHA(cur.HeadSHA, fp.HeadSHA) {
		return nil
	}
	gotHash := udiff.ChangeHash(diff)
	if isMerge {
		if gotHash != c.hash {
			return nil
		}
	} else {
		c.hash = gotHash
	}
	return c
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

// askedOnHead says whether an automation already posted body on a head.
func (s *Service) askedOnHead(ctx context.Context, prID, automationID int64, head, body string) (bool, error) {
	if head == "" {
		return false, nil
	}
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM own_comments WHERE pr_id = ? AND automation_id = ? AND head_sha = ? AND body = ?`,
		prID, automationID, head, body).Scan(&n)
	return n > 0, err
}
