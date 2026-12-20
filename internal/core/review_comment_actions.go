package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// reactionNames are the emoji the forges take on a comment (GitHub's names).
var reactionNames = []string{"+1", "-1", "laugh", "hooray", "confused", "heart", "rocket", "eyes"}

// ResolveInput names review comments to resolve.
type ResolveInput struct {
	IDs  []string `json:"ids"`
	Note string   `json:"note"` // what was done: posted as a reply on the comment
}

// ListReviewComments reads a pull request's review comments from the forge
// and lists them all, dealt with or not.
func (s *Service) ListReviewComments(ctx context.Context, actor *Actor, prID int64) ([]*PRReviewComment, error) {
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	if _, err := s.prAuthority(ctx, actor, pr, RoleViewer); err != nil {
		return nil, err
	}
	if _, err := s.syncReviewComments(ctx, pr); err != nil {
		s.log.WarnContext(ctx, "read review comments", "pr", pr.ID, "err", err)
	}
	return s.reviewComments(ctx, s.db.R, pr.ID)
}

// CommentOnPullRequest posts a top-level conversation comment on a pull
// request on the forge, as Waypoint's bot, and records it in the audit log.
// Any editor of a project that has the pull request's repo (including any
// agent) may comment.
func (s *Service) CommentOnPullRequest(ctx context.Context, actor *Actor, prID int64, body string) (*ForgeComment, error) {
	if err := actor.Need(PermPullsWrite); err != nil {
		return nil, err
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, invalid("say something (a comment)")
	}
	if len(body) > maxCommentLen {
		return nil, invalid("comment is too long")
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	projectID, err := s.mayEditPRIn(ctx, actor, pr)
	if err != nil {
		return nil, err
	}
	prc, ok := s.Forges.(ForgePRs)
	if !ok {
		return nil, invalid("this forge client can't comment on pull requests")
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return nil, err
	}
	bot := botForge(f)
	if bot.token == "" {
		return nil, invalid("the forge has no API token; add one in Admin → Forges")
	}
	c, err := prc.PostPRComment(ctx, bot, pr.Repo, pr.Number, body)
	if err != nil {
		return nil, fmt.Errorf("comment on %s#%d: %w", pr.Repo, pr.Number, err)
	}
	if c == nil {
		c = &ForgeComment{Body: body}
	}
	// The comment is on the forge now: a caller that has gone away must not
	// lose its record. A failed record is only logged, because an error here
	// would have the caller post the comment again.
	if err := s.write(context.WithoutCancel(ctx), actor, func(t *tx) error {
		t.audit(AuditEntry{Action: "pr.comment", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: cmp(c.URL, pr.URL), Detail: excerpt(body, 200), About: pr.Agent})
		t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "commented", Data: map[string]any{"pr_id": pr.ID}})
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "record a pull request comment", "pr", pr.ID, "err", err)
	}
	return c, nil
}

// ReplyToReviewComment answers a comment on the forge (in its thread where
// it has one) as Waypoint's bot, and records who asked. It changes no
// verdict.
func (s *Service) ReplyToReviewComment(ctx context.Context, actor *Actor, ref, body string) (*PRReviewComment, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, invalid("say something (a reply)")
	}
	list, prs, err := s.loadComments(ctx, actor, []string{ref}, false)
	if err != nil {
		return nil, err
	}
	rc, pr := list[0], prs[list[0].prID]
	if rc.Kind == "finding" {
		return nil, invalid("%s sits in the review's body and has no thread to reply in: resolve or dismiss it with a note", rc.Ref)
	}
	if err := s.postReply(ctx, pr, rc, body, rcByActor(actor), s.roundOf(ctx, pr.ID)); err != nil {
		return nil, err
	}
	return s.reviewComment(ctx, s.db.R, rc.id)
}

// postReply answers rc on the forge and records it; an error when the forge
// refused (the comment is then not marked answered).
func (s *Service) postReply(ctx context.Context, pr *PullRequest, rc *PRReviewComment, body string, by rcBy, round int) error {
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return err
	}
	if rc.Kind != "inline" {
		body = replyLead(rc, "") + body
	}
	if rc.relayID != "" {
		body = relayMarker(rc.relayID, "reply", "") + body
	}
	id := s.replyToComment(ctx, f, botForge(f), pr, rc, body)
	if id == "" {
		return invalid("the forge didn't take the reply on %s", rc.Ref)
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		var user any
		if by.userID != 0 {
			user = by.userID
		}
		if _, err := t.ExecContext(ctx, `UPDATE review_comments SET reply_id = ? WHERE id = ?`, id, rc.id); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO review_comment_events(comment_id, pr_id, old_verdict, verdict, replied, by_kind, by_name, user_id, round, note, created_at, runner_job_id)
			VALUES (?,?,?,'',1,?,?,?,?,?,?,?)`, rc.id, pr.ID, rc.Verdict, by.kind, by.name, user, round, excerpt(body, 2000), s.nowMS(), by.runnerJob); err != nil {
			return err
		}
		projectID, err := s.attachedProject(ctx, t, pr.ForgeID, pr.Repo)
		if err != nil {
			return err
		}
		t.emit(&Event{Kind: EvBabysit, ProjectID: projectID, New: "reply", Data: map[string]any{"pr_id": pr.ID, "comment": rc.Ref}})
		return nil
	})
}

// ReactToReviewComment puts an emoji on a comment, as Waypoint's bot.
func (s *Service) ReactToReviewComment(ctx context.Context, actor *Actor, ref, emoji string) (*PRReviewComment, error) {
	emoji = strings.TrimSpace(emoji)
	emoji = cmp(map[string]string{"👍": "+1", "👎": "-1", "😄": "laugh", "🎉": "hooray", "😕": "confused", "❤️": "heart", "🚀": "rocket", "👀": "eyes",
		"thumbsup": "+1", "thumbsdown": "-1"}[emoji], emoji)
	if !slices.Contains(reactionNames, emoji) {
		return nil, invalid("emoji must be one of %s", strings.Join(reactionNames, " "))
	}
	list, prs, err := s.loadComments(ctx, actor, []string{ref}, false)
	if err != nil {
		return nil, err
	}
	rc, pr := list[0], prs[list[0].prID]
	nt, ok := s.Forges.(ForgeReviewNotes)
	if !ok || rc.Kind == "finding" || rc.Kind == "relayed" {
		return nil, invalid("%s can't take an emoji", rc.Ref)
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(rc.Reactions, emoji) {
		if err := nt.ReactTo(ctx, botForge(f), pr.Repo, pr.Number, rc.Kind, rc.extID, emoji); err != nil {
			if errors.Is(err, ErrUnsupported) {
				return nil, invalid("the forge takes no emoji on a %s", kindName(rc.Kind))
			}
			return nil, err
		}
		if err := s.recordReaction(ctx, pr, rc, emoji); err != nil {
			return nil, err
		}
	}
	return rc, nil
}

// recordReaction records in Waypoint an emoji the bot put on rc's forge
// comment (a write that announces itself: EvBabysit). Re-reads reactions inside
// the write so concurrent reactions cannot drop each other.
func (s *Service) recordReaction(ctx context.Context, pr *PullRequest, rc *PRReviewComment, emoji string) error {
	var updated []string
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		var raw string
		if err := t.QueryRowContext(ctx, `SELECT reactions FROM review_comments WHERE id = ?`, rc.id).Scan(&raw); err != nil {
			return err
		}
		var cur []string
		if raw != "" {
			_ = json.Unmarshal([]byte(raw), &cur)
		}
		if !slices.Contains(cur, emoji) {
			cur = append(cur, emoji)
			b, _ := json.Marshal(cur)
			if _, err := t.ExecContext(ctx, `UPDATE review_comments SET reactions = ? WHERE id = ?`, string(b), rc.id); err != nil {
				return err
			}
		}
		updated = cur
		projectID, err := s.attachedProject(ctx, t, pr.ForgeID, pr.Repo)
		if err != nil {
			return err
		}
		t.emit(&Event{Kind: EvBabysit, ProjectID: projectID, New: "reaction", Data: map[string]any{"pr_id": pr.ID, "comment": rc.Ref}})
		return nil
	})
	if err == nil {
		rc.Reactions = updated
	}
	return err
}

// ResolveReviewComments resolves review comments (`wp pr resolve`): the
// reply (the note), the thread resolved on the forge where it lets Waypoint,
// and always the verdict in Waypoint; a Waypoint finding it settles stops
// blocking the review gate.
func (s *Service) ResolveReviewComments(ctx context.Context, actor *Actor, in ResolveInput) ([]*PRReviewComment, error) {
	in.Note = strings.TrimSpace(in.Note)
	list, prs, err := s.commentsToSettle(ctx, actor, in.IDs)
	if err != nil {
		return nil, err
	}
	if actor.IsAgent() && in.Note == "" {
		for _, rc := range list {
			if !s.agentReplied(ctx, rc.id) {
				return nil, invalid("say what you did about %s first: reply (wp pr reply) or resolve with a note (-m); a resolved comment is closed for the person who wrote it", rc.Ref)
			}
		}
	}
	by := rcByActor(actor)
	var refused error
	for _, rc := range list {
		pr := prs[rc.prID]
		if rc.Kind == "finding" && in.Note == "" {
			return nil, invalid("%s is one of the review's findings: say why with a note", rc.Ref)
		}
		if err := s.markComment(ctx, pr, rc, VerdictResolved, in.Note, "", by, s.roundOf(ctx, pr.ID)); keepReopened(&refused, err) {
			return nil, err
		}
	}
	s.afterCommentChange(ctx, actor, prs)
	if refused != nil {
		return nil, refused
	}
	return list, nil
}

// UnresolveReviewComments takes a resolution (or a dismissal) back: the
// comment is owed again, and its finding blocks the gate again.
func (s *Service) UnresolveReviewComments(ctx context.Context, actor *Actor, ids []string) ([]*PRReviewComment, error) {
	list, prs, err := s.commentsFor(ctx, actor, ids)
	if err != nil {
		return nil, err
	}
	by := rcByActor(actor)
	for _, rc := range list {
		if err := s.unresolveReviewComment(ctx, rc, prs[rc.prID], by); err != nil {
			return nil, err
		}
	}
	s.afterCommentChange(ctx, actor, prs)
	return list, nil
}

// unresolveReviewComment reopens one comment: its forge thread, then (under
// lockThreads, like a finding's reopen in decideFinding) its verdict and its
// finding. A finding reopened with it must not keep a resolved thread on the
// forge, or the next check would close it again (reopenFindingThread).
func (s *Service) unresolveReviewComment(ctx context.Context, rc *PRReviewComment, pr *PullRequest, by rcBy) error {
	defer s.lockThreads(pr.ID)()
	// Read again under the lock: a verdict that held it until now settled the
	// comment or its finding after rc was loaded.
	cur, err := s.reviewComment(ctx, s.db.R, rc.id)
	if err != nil {
		return err
	}
	*rc = *cur
	reopened := false
	if rc.Resolved && rc.Kind == "inline" && rc.threadID != "" {
		if th, ok := s.Forges.(ForgeThreads); ok {
			f, err := s.forgeByID(ctx, pr.ForgeID)
			if err != nil {
				return err
			}
			err = th.UnresolveThread(ctx, botForge(f), pr.Repo, &ForgePR{Number: pr.Number, HeadSHA: pr.HeadSHA}, ReviewThread{ID: rc.threadID, Path: rc.Path, Line: rc.Line})
			if err != nil {
				return invalid("%s's thread is resolved on the forge and it can't be reopened from here (%v): reopen it there", rc.Ref, err)
			}
			reopened = true
		}
	}
	if rc.Verdict == VerdictNew && !rc.Resolved {
		return nil
	}
	reopenFinding := rc.FindingID != 0 && (rc.findingState == FindingResolved || rc.findingState == FindingDismissed)
	if reopenFinding {
		fnd, err := s.findingByID(ctx, s.db.R, rc.FindingID)
		if err != nil {
			return err
		}
		if !reopened || fnd.threadID != rc.threadID {
			if err := s.reopenFindingThread(ctx, pr, fnd); err != nil {
				return err
			}
		}
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		if err := s.recordVerdict(ctx, t, rc.id, pr.ID, VerdictNew, "", "", "", by, s.roundOf(ctx, pr.ID), "reopened"); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE review_comments SET resolved = 0 WHERE id = ?`, rc.id); err != nil {
			return err
		}
		if reopenFinding {
			fb := findingBy{kind: by.kind, name: by.name, userID: by.userID}
			if fb.kind == "babysitter" {
				fb.kind = "system"
			}
			if _, err := s.setFindingState(ctx, t, rc.FindingID, FindingOpen, fb, pr.HeadSHA, "reopened"); err != nil {
				return err
			}
			if err := s.reopenFindingComments(ctx, t, pr.ID, rc.FindingID, by, s.roundOf(ctx, pr.ID)); err != nil {
				return err
			}
		}
		rc.Verdict, rc.Resolved = VerdictNew, false
		projectID, err := s.attachedProject(ctx, t, pr.ForgeID, pr.Repo)
		if err != nil {
			return err
		}
		t.emit(&Event{Kind: EvBabysit, ProjectID: projectID, New: "reopened", Data: map[string]any{"pr_id": pr.ID, "comment": rc.Ref}})
		return nil
	})
}

// reopenFindingComments has the comments of a finding just reopened owed
// again, as `wp pr unresolve` does: a verdict that settled one was about the
// finding as it was, and would keep it off the list of what is left to do
// while the finding blocks the gate (WP-2379).
func (s *Service) reopenFindingComments(ctx context.Context, t *tx, prID, findingID int64, by rcBy, round int) error {
	rows, err := t.QueryContext(ctx, `SELECT id, verdict FROM review_comments WHERE finding_id = ? AND gone_at IS NULL`, findingID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		var verdict string
		if err := rows.Scan(&id, &verdict); err != nil {
			return err
		}
		if slices.Contains(settlingVerdicts, verdict) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, id := range ids {
		if err := s.recordVerdict(ctx, t, id, prID, VerdictNew, "", "", "", by, round, "its finding was reopened"); err != nil {
			return err
		}
	}
	_, err = t.ExecContext(ctx, `UPDATE review_comments SET resolved = 0 WHERE finding_id = ? AND resolved = 1`, findingID)
	return err
}

// afterCommentChange has the review gate and the babysit see what changed.
func (s *Service) afterCommentChange(ctx context.Context, actor *Actor, prs map[int64]*PullRequest) {
	s.nudgeBabysitsFor(prs, actor.RunnerJob)
	for id := range prs {
		s.goBG(func() { s.checkPR(context.WithoutCancel(ctx), id, "comment") })
	}
}

// agentReplied says whether an agent has answered a comment on the forge.
func (s *Service) agentReplied(ctx context.Context, id int64) bool {
	var n int
	_ = s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM review_comment_events WHERE comment_id = ? AND replied = 1 AND by_kind = 'agent'`, id).Scan(&n)
	return n > 0
}
