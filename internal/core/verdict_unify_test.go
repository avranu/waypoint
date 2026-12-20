package core

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// batchingShip is the shipping fake with a batched reply route, so a test sees
// how many reviews a set of verdict replies makes.
type batchingShip struct {
	*shipForge
	batches [][]string
}

func (b *batchingShip) ReplyToThreads(ctx context.Context, f *Forge, repo string, pr *ForgePR, replies []ThreadReply) ([]string, error) {
	var bodies, ids []string
	for i, r := range replies {
		bodies = append(bodies, r.Thread.ID+": "+r.Body)
		ids = append(ids, "batch-"+string(rune('a'+i)))
	}
	b.sm.Lock()
	b.batches = append(b.batches, bodies)
	b.sm.Unlock()
	return ids, nil
}

// personInlineEnv has two inline comments from alice (a person) on a pull
// request, each in its own thread, read and let through.
func personInlineEnv(t *testing.T) (*shipEnv, []*PRReviewComment) {
	t.Helper()
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	se.sg.sm.Lock()
	se.sg.threads = append(se.sg.threads,
		ReviewThread{ID: "TX", Path: "app/login.go", Line: 12, Comments: []ThreadComment{{ID: "9", Author: "alice", Body: "Consider logging the user id here.", At: se.s.now()}}},
		ReviewThread{ID: "TY", Path: "app/login.go", Line: 20, Comments: []ThreadComment{{ID: "10", Author: "alice", Body: "Name this better.", At: se.s.now()}}})
	se.sg.sm.Unlock()
	pr := se.pr(5)
	if _, err := se.s.syncReviewComments(se.ctx, pr); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`UPDATE outside_pr_text SET state = 'approved' WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.syncReviewComments(se.ctx, pr); err != nil {
		t.Fatal(err)
	}
	list, err := se.s.ListReviewComments(se.ctx, se.admin, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	var mine []*PRReviewComment
	for _, rc := range list {
		if rc.Kind == "inline" && rc.FindingID == 0 && rc.Author == "alice" {
			mine = append(mine, rc)
		}
	}
	if len(mine) != 2 {
		t.Fatalf("alice's inline comments = %d, want 2", len(mine))
	}
	return se, mine
}

func (se *shipEnv) threadReplies() string {
	se.sg.sm.Lock()
	defer se.sg.sm.Unlock()
	return strings.Join(se.sg.replies, "\n")
}

// A dismissal marks a person's inline comment on the forge as a rejection
// does: 👎 and the reason in the thread, the thread left open for its author
// (WP-2379); a reason that puts it off is 👀 and "Out of scope here".
func TestDismissInlineCommentReactsAndReplies(t *testing.T) {
	se, mine := personInlineEnv(t)
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	rc, err := se.s.DismissReviewComment(se.ctx, agent, mine[0].Ref, "the caller logs it already")
	if err != nil || rc.Verdict != VerdictDismissed {
		t.Fatalf("DismissReviewComment = %+v %v", rc, err)
	}
	if !slices.Contains(se.sg.reacted(), "inline:"+mine[0].extID+":-1") {
		t.Errorf("reactions = %v, want 👎", se.sg.reacted())
	}
	if r := se.threadReplies(); !strings.Contains(r, "TX: Not changing this: the caller logs it already") {
		t.Errorf("replies = %q", r)
	}
	if got := se.comment(mine[0].Ref); !slices.Contains(got.Reactions, "-1") || !got.Replied || got.Note != "the caller logs it already" {
		t.Errorf("stored comment = %+v", got)
	}
	if _, err := se.s.DismissReviewComment(se.ctx, agent, mine[1].Ref, "filed as WP-512"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(se.sg.reacted(), "inline:"+mine[1].extID+":eyes") || slices.Contains(se.sg.reacted(), "inline:"+mine[1].extID+":-1") {
		t.Errorf("reactions = %v, want 👀 only on the deferred one", se.sg.reacted())
	}
	if r := se.threadReplies(); !strings.Contains(r, "TY: Out of scope here: filed as WP-512") {
		t.Errorf("replies = %q", r)
	}
	for _, th := range se.sg.threads {
		if (th.ID == "TX" || th.ID == "TY") && th.Resolved {
			t.Errorf("a person's thread %s was resolved by a dismissal", th.ID)
		}
	}
}

// A person's bare click (no note) puts the 👎 and leaves the thread quiet.
func TestDismissInlineCommentBareClickOnlyReacts(t *testing.T) {
	se, mine := personInlineEnv(t)
	if _, err := se.s.DismissReviewComment(se.ctx, se.admin, mine[0].Ref, ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(se.sg.reacted(), "inline:"+mine[0].extID+":-1") || se.threadReplies() != "" {
		t.Errorf("reactions %v, replies %q: want 👎 and no reply", se.sg.reacted(), se.threadReplies())
	}
}

// Several comments dismissed in one call share one review on the forge.
func TestDismissReviewCommentsBatchesReplies(t *testing.T) {
	se, mine := personInlineEnv(t)
	bs := &batchingShip{shipForge: se.sg}
	se.s.Forges = bs
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	list, err := se.s.DismissReviewComments(se.ctx, agent, []string{mine[0].Ref, mine[1].Ref}, "not for this pull request")
	if err != nil || len(list) != 2 {
		t.Fatalf("DismissReviewComments = %v %v", list, err)
	}
	if len(bs.batches) != 1 || len(bs.batches[0]) != 2 || !strings.Contains(bs.batches[0][0], "Not changing this: not for this pull request") {
		t.Fatalf("batches = %v, want one review with both replies", bs.batches)
	}
	for _, rc := range list {
		if got := se.comment(rc.Ref); got.Verdict != VerdictDismissed || !got.Replied || !slices.Contains(got.Reactions, "-1") {
			t.Errorf("%s after the batch = %+v", rc.Ref, got)
		}
	}
	if r := se.threadReplies(); r != "" {
		t.Errorf("replied one by one as well: %q", r)
	}
	if _, err := se.s.DismissReviewComments(se.ctx, agent, []string{mine[0].Ref}, ""); !IsInvalid(err) {
		t.Errorf("an agent's dismissal with no reason: %v", err)
	}
}

func (se *shipEnv) comment(ref string) *PRReviewComment {
	se.t.Helper()
	se.s.Wait()
	list, err := se.s.reviewComments(se.ctx, se.s.db.R, se.pr(5).ID)
	if err != nil {
		se.t.Fatal(err)
	}
	for _, rc := range list {
		if rc.Ref == ref {
			return rc
		}
	}
	se.t.Fatalf("no comment %s", ref)
	return nil
}

// findingOnForge gives the one open finding of the shipEnv's pull request the
// inline comment on the forge it would have after Waypoint posted it.
func findingOnForge(t *testing.T, se *shipEnv) (*findingRow, *PRReviewComment) {
	t.Helper()
	fs := se.findings(5)
	if len(fs) != 1 {
		t.Fatalf("findings = %d", len(fs))
	}
	pr := se.pr(5)
	se.sg.sm.Lock()
	se.sg.threads = append(se.sg.threads, ReviewThread{ID: "TF", Path: "app/login.go", Line: 5, Comments: []ThreadComment{{ID: "77", Author: "waypoint", Body: "The nil check is inverted.", SHA: pr.HeadSHA, At: se.s.now()}}})
	se.sg.sm.Unlock()
	if _, err := se.s.db.W.Exec(`UPDATE bot_findings SET thread_id = 'TF', comment_id = '77' WHERE id = ?`, fs[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`INSERT INTO review_comments(pr_id, kind, ext_id, thread_id, finding_id, author, bot, path, line, sha, body, created_at, updated_at, seen_at)
		VALUES (?, 'inline', '77', 'TF', ?, 'waypoint', 1, 'app/login.go', 5, ?, 'The nil check is inverted.', 1, 1, 1)`, pr.ID, fs[0].ID, pr.HeadSHA); err != nil {
		t.Fatal(err)
	}
	var rc *PRReviewComment
	list, err := se.s.reviewComments(se.ctx, se.s.db.R, pr.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.Kind == "inline" && c.FindingID == fs[0].ID {
			rc = c
		}
	}
	if rc == nil {
		t.Fatal("the finding's inline comment is not listed")
	}
	return fs[0], rc
}

// Dismissing a bot's finding by its number leaves the state dismissing its
// comment does: the comment dismissed with the note, 👎 on the forge, the one
// closing reply in the thread, and the finding dismissed for the reviewer's
// feedback (a false positive).
func TestDismissFindingByNumberSyncsItsComment(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fnd, rc := findingOnForge(t, se)
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	if _, err := se.s.DismissFinding(se.ctx, agent, fnd.ID, "the caller validates it"); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	got := se.comment(rc.Ref)
	if got.Verdict != VerdictDismissed || got.Note != "the caller validates it" || !got.Dealt {
		t.Errorf("comment after dismissing its finding = verdict %s note %q dealt %v", got.Verdict, got.Note, got.Dealt)
	}
	if !slices.Contains(got.Reactions, "-1") || !slices.Contains(se.sg.reacted(), "inline:77:-1") {
		t.Errorf("reactions: stored %v, forge %v", got.Reactions, se.sg.reacted())
	}
	if n := strings.Count(se.threadReplies(), "the caller validates it"); n != 1 {
		t.Errorf("replies = %q, want the dismissal's reply once", se.threadReplies())
	}
	if after := se.findings(5); after[0].State != FindingDismissed {
		t.Errorf("finding = %s", after[0].State)
	}
}

// A fix with no note still names its commit, so a thread the forge can't
// resolve (Forgejo 17) shows where it was fixed.
func TestFixedReviewCommentsNamesCommitWithoutNote(t *testing.T) {
	se, mine := personInlineEnv(t)
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	if _, err := se.s.FixedReviewComments(se.ctx, agent, FixedInput{IDs: []string{mine[0].Ref}}); err != nil {
		t.Fatal(err)
	}
	if r := se.threadReplies(); !strings.Contains(r, "TX: Fixed in `"+short(se.pr(5).HeadSHA)+"`.") {
		t.Errorf("replies = %q", r)
	}
	if !slices.Contains(se.sg.reacted(), "inline:"+mine[0].extID+":hooray") {
		t.Errorf("reactions = %v", se.sg.reacted())
	}
}

// A bot finding's number names its comments wherever a comment id goes
// (#280 or f280): wp pr fixed 280 marks the linked comment fixed.
func TestFindingNumberNamesItsComments(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fnd, rc := findingOnForge(t, se)
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	ref := "#" + itoa64(fnd.ID)
	list, err := se.s.FixedReviewComments(se.ctx, agent, FixedInput{IDs: []string{ref, "f" + itoa64(fnd.ID), rc.Ref}})
	if err != nil || len(list) != 1 || list[0].Verdict != VerdictFixed {
		t.Fatalf("FixedReviewComments(%s) = %+v %v", ref, list, err)
	}
	if _, err := se.s.FixedReviewComments(se.ctx, agent, FixedInput{IDs: []string{"#999999"}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown finding #999999: %v, want ErrNotFound", err)
	}
	// An existing finding with no review comment on the forge tells the caller
	// to dismiss the finding itself instead of leaking across projects.
	if _, err := se.s.db.W.Exec(`DELETE FROM review_comments WHERE finding_id = ?`, fnd.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.FixedReviewComments(se.ctx, agent, FixedInput{IDs: []string{ref}}); !IsInvalid(err) {
		t.Errorf("existing finding with no comment: %v, want invalid", err)
	}
}

// DismissFinding enforces the same agent guards as DismissReviewComment:
// an agent cannot overwrite a person's verdict on the linked comment or
// dismiss a finding that is already settled.
func TestAgentDismissFindingGuardsPersonVerdictAndSettledState(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fnd, rc := findingOnForge(t, se)
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")

	// Person accepts the linked comment -> agent cannot bypass via DismissFinding.
	if _, err := se.s.AckReviewComments(se.ctx, se.admin, AckInput{IDs: []string{rc.Ref}, Verdict: VerdictAccepted}); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.DismissFinding(se.ctx, agent, fnd.ID, "false positive"); !IsInvalid(err) {
		t.Fatalf("agent bypassed person verdict via DismissFinding: %v, want invalid", err)
	}
	if after := se.findings(5); after[0].State != FindingOpen {
		t.Fatalf("finding = %s after refused dismiss, want open", after[0].State)
	}

	// Person dismisses the finding -> agent cannot re-dismiss an already-settled finding.
	if _, err := se.s.DismissFinding(se.ctx, se.admin, fnd.ID, "not needed"); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.DismissFinding(se.ctx, agent, fnd.ID, "duplicate"); !IsInvalid(err) {
		t.Fatalf("agent re-dismissed settled finding: %v, want invalid", err)
	}
}

// DismissFinding preserves an already-settled VerdictPartial comment (5327.3).
func TestDismissFindingPreservesPartialCommentVerdict(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fnd, rc := findingOnForge(t, se)
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	if _, err := se.s.AckReviewComments(se.ctx, agent, AckInput{IDs: []string{rc.Ref}, Verdict: VerdictPartial, Note: "Taking the nil guard."}); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.DismissFinding(se.ctx, se.admin, fnd.ID, "rest is fine"); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if got := se.comment(rc.Ref); got.Verdict != VerdictPartial || got.Note != "Taking the nil guard." {
		t.Errorf("comment after dismissing finding with partial verdict = %s (%q), want partial preserved", got.Verdict, got.Note)
	}
}

// Dismissing a blocking finding via its cNNN comment refreshes the review gate
// immediately (afterCommentChange -> checkPR).
func TestDismissReviewCommentsRefreshesReviewGate(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	_, rc := findingOnForge(t, se)
	if pr := se.pr(5); pr.GateState == GateSuccess {
		t.Fatalf("gate already green before dismissal: %s", pr.GateState)
	}
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	if _, err := se.s.DismissReviewComments(se.ctx, agent, []string{rc.Ref}, "false positive"); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if pr := se.pr(5); pr.GateState != GateSuccess {
		t.Fatalf("gate = %s after DismissReviewComments, want %s", pr.GateState, GateSuccess)
	}
}

// Dismissing a body-placed bot finding (no inline thread) by its number still
// posts the explanation on the pull request, matching dismissal by cNNN (5328.2).
func TestDismissBodyFindingByNumberPostsPRComment(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.gate("P2")
	se.pullHook("opened", testPR)
	se.drain()
	fs := se.findings(5)
	if len(fs) != 1 {
		t.Fatalf("findings = %+v", fs)
	}
	if _, err := se.s.db.W.Exec(`UPDATE bot_findings SET placement = 'body', thread_id = '', comment_id = '' WHERE id = ?`, fs[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.syncReviewComments(se.ctx, se.pr(5)); err != nil {
		t.Fatal(err)
	}
	before := len(se.sg.posted)
	agent := agentActorFor(se.admin, "anthropic/claude-opus-5-5")
	if _, err := se.s.DismissFinding(se.ctx, agent, fs[0].ID, "body finding is false positive"); err != nil {
		t.Fatal(err)
	}
	se.s.Wait()
	if len(se.sg.posted) <= before {
		t.Fatalf("expected PR comment for dismissed body finding; posted = %v", se.sg.posted)
	}
	got := se.sg.posted[len(se.sg.posted)-1]
	if !strings.Contains(got, "body finding is false positive") {
		t.Fatalf("posted PR comment = %q, want explanation note", got)
	}
}
