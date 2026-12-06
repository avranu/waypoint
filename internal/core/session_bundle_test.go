package core

import (
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestSessionBundleDeliversDecisionsAndNewsWithoutStopReprompt proves WP-1869:
// decided requests (with full context) and active/passive Waypoint news bundle
// into an active session mid-turn via SessionBundle + SessionBundleAck so the
// subsequent Stop hook does NOT inject a wasteful standalone re-prompt, while
// explicit "when you finish" tell_agent follow-ups still wait for Stop.
func TestSessionBundleDeliversDecisionsAndNewsWithoutStopReprompt(t *testing.T) {
	r := newReqEnv(t)
	iss := r.issue(r.ana, IssueInput{Project: r.p.Key, Title: "Step-through Cloudflare tick"})
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET cwd = '/projects/app/.worktrees/walls', branch = 'walls' WHERE id = ?`, r.agent.Session); err != nil {
		t.Fatal(err)
	}

	action := r.ask(RequestInput{
		Kind:  RequestAction,
		Title: "Allow the edit: Cloudflare's box ticked without waiting",
		Body:  "Add step kind 'check' in backend/stepgate.py that is recorded but never waits.",
		Issue: iss.Key,
	})
	never := r.ask(RequestInput{
		Kind:     RequestAction,
		Title:    "Rotate staging token",
		Followup: "never",
	})
	quiet := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Title:     "Tabs or spaces?",
		Questions: choiceQ(),
	})

	if _, err := r.s.DecideRequest(r.ctx, r.ana, action.Ref, RequestDecision{Decision: "done", Note: "yes, approved."}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, never.Ref, RequestDecision{Decision: "done"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, quiet.Ref, RequestDecision{Decision: "dismiss"}); err != nil {
		t.Fatal(err)
	}
	// Mark batch_until on action so we also verify SessionBundleAck clears it.
	if _, err := r.s.db.W.Exec(`UPDATE requests SET batch_until = ? WHERE id = ?`, r.clockNow().Add(time.Hour).UnixMilli(), action.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "Waypoint gave up babysitting o/r#7: CI red.", "babysit:1:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "PR #8 merged.", "shipped:8", messageFrom{}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "Now clean up the old branch.", "99:1", messageFrom{by: r.ana.ID()}, false); err != nil {
		t.Fatal(err)
	}

	b, err := r.s.SessionBundle(r.ctx, r.agent)
	if err != nil {
		t.Fatal(err)
	}
	if b.Empty() {
		t.Fatal("expected non-empty bundle")
	}
	for _, want := range []string{
		action.Ref,
		"yes, approved.",
		"task " + iss.Key,
		"branch walls",
		"/projects/app/.worktrees/walls",
		"Details: Add step kind 'check' in backend/stepgate.py",
		"Rotate staging token",
		"Waypoint gave up babysitting o/r#7",
		"PR #8 merged.",
	} {
		if !strings.Contains(b.Text, want) {
			t.Errorf("bundle text missing %q:\n%s", want, b.Text)
		}
	}
	for _, forbid := range []string{"Tabs or spaces", "Now clean up the old branch."} {
		if strings.Contains(b.Text, forbid) {
			t.Errorf("bundle text must not include %q:\n%s", forbid, b.Text)
		}
	}
	if len(b.RequestIDs) != 2 || len(b.MessageIDs) != 2 {
		t.Fatalf("got reqs=%v msgs=%v, want 2 requests and 2 messages", b.RequestIDs, b.MessageIDs)
	}

	// Unacked items remain undelivered (at-least-once safety on crash/timeout).
	again, err := r.s.SessionBundle(r.ctx, r.agent)
	if err != nil || !slices.Equal(again.RequestIDs, b.RequestIDs) || !slices.Equal(again.MessageIDs, b.MessageIDs) {
		t.Fatalf("unacked repeat = %+v %v", again, err)
	}

	// Another session cannot read or ack this session's bundle.
	stranger := *r.agent
	stranger.Session = r.agent.Session + 999
	if sb, err := r.s.SessionBundle(r.ctx, &stranger); err != nil || !sb.Empty() {
		t.Fatalf("stranger bundle = %+v %v", sb, err)
	}
	if err := r.s.SessionBundleAck(r.ctx, &stranger, b.RequestIDs, b.MessageIDs); err != nil {
		t.Fatal(err)
	}
	if still, err := r.s.SessionBundle(r.ctx, r.agent); err != nil || len(still.RequestIDs) != 2 || len(still.MessageIDs) != 2 {
		t.Fatalf("stranger ack mutated session state: %+v %v", still, err)
	}

	// Ack delivers and clears batch_until; second ack is idempotent.
	if err := r.s.SessionBundleAck(r.ctx, r.agent, b.RequestIDs, b.MessageIDs); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SessionBundleAck(r.ctx, r.agent, b.RequestIDs, b.MessageIDs); err != nil {
		t.Fatal(err)
	}
	var batchUntil sql.NullInt64
	if err := r.s.db.R.QueryRow(`SELECT batch_until FROM requests WHERE id = ?`, action.ID).Scan(&batchUntil); err != nil || batchUntil.Valid {
		t.Fatalf("batch_until after ack = %v %v, want NULL", batchUntil, err)
	}
	if empty, err := r.s.SessionBundle(r.ctx, r.agent); err != nil || !empty.Empty() {
		t.Fatalf("after ack: %+v %v", empty, err)
	}

	// Subsequent Stop does NOT re-prompt for any bundled item; only tell_agent runs.
	res := r.stop()
	if !strings.Contains(res.Text, "Now clean up the old branch.") {
		t.Fatalf("tell_agent missing at Stop: %q", res.Text)
	}
	for _, forbid := range []string{action.Ref, "Rotate staging token", "Waypoint gave up", "PR #8 merged"} {
		if strings.Contains(res.Text, forbid) {
			t.Errorf("Stop re-prompted already-bundled %q:\n%s", forbid, res.Text)
		}
	}
}

func TestSessionBundleRespectsPauseLeftAloneShipWaitsAndEndedRounds(t *testing.T) {
	a, held, round := shipNewsEnv(t)
	ag := *a.ag
	ag.Session = a.session

	reviewKey := "review:" + itoa64(round)
	if _, err := a.s.storeMessage(a.ctx, a.session, "review findings", reviewKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	roundAuditKey := a.queueNews(t, "audit:", round, "round audit news")
	if _, err := a.s.storeMessage(a.ctx, a.session, "babysit failed", "babysit:1:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Standalone audit (not review-round:*) should be bundleable when unheld.
	resAudit, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key) VALUES (?, (SELECT id FROM forges LIMIT 1), 'acme/app', 'branch', ?, ?, 'standalone:1')`,
		a.p.ID, a.admin.User.ID, a.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	standaloneID, _ := resAudit.LastInsertId()
	standaloneKey := "audit:" + itoa64(standaloneID) + ":done"
	if _, err := a.s.storeMessage(a.ctx, a.session, "standalone audit done", standaloneKey, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// While wp ship waits on held.ID, review: and round audit: stay held, but
	// unrelated babysit: and standalone audit: still bundle.
	endWait := a.s.openShipWait(a.session, held.ID)
	b, err := a.s.SessionBundle(a.ctx, &ag)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.Text, "review findings") || strings.Contains(b.Text, "round audit news") {
		t.Fatalf("shipWait-held news leaked into bundle: %q", b.Text)
	}
	if !strings.Contains(b.Text, "babysit failed") || !strings.Contains(b.Text, "standalone audit done") {
		t.Fatalf("unheld news missing from bundle: %q", b.Text)
	}
	endWait()
	a.setClock(a.clockNow().Add(shipWaitLinger + time.Second))

	// Paused session receives nothing.
	if _, err := a.s.PauseAgents(a.ctx, a.admin, "any", "hold", true); err != nil {
		t.Fatal(err)
	}
	if pb, err := a.s.SessionBundle(a.ctx, &ag); err != nil || !pb.Empty() {
		t.Fatalf("paused session got bundle: %+v %v", pb, err)
	}
	if _, err := a.s.ResumeAgents(a.ctx, a.admin, "any"); err != nil {
		t.Fatal(err)
	}

	// /wp stop (left_alone_at) receives nothing.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, a.clockNow().UnixMilli(), a.session); err != nil {
		t.Fatal(err)
	}
	if lb, err := a.s.SessionBundle(a.ctx, &ag); err != nil || !lb.Empty() {
		t.Fatalf("left-alone session got bundle: %+v %v", lb, err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = NULL WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}

	// Ended round's review: message is cancelled instead of delivered, and
	// round-bound active audit: is still excluded.
	a.s.setRoundNow(a.ctx, round, []string{RoundPending, RoundRunning}, RoundSkipped, "test")
	b, err = a.s.SessionBundle(a.ctx, &ag)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.Text, "review findings") || strings.Contains(b.Text, "round audit news") {
		t.Fatalf("ended-round/round-audit news leaked: %q", b.Text)
	}
	if st, _ := a.messageState(reviewKey); st != "cancelled" {
		t.Errorf("ended-round review message state = %s, want cancelled", st)
	}
	if st, _ := a.messageState(roundAuditKey); st != MessageQueued {
		t.Errorf("round-audit message state = %s, want queued", st)
	}
}

func TestUserPromptSubmitBundlesActiveWaypointNews(t *testing.T) {
	be := newBabysitEnv(t)
	pr := be.open()
	b := be.start(pr)
	be.s.babysitTell(be.ctx, b, pr, "gave_up", "Waypoint gave up babysitting o/r#7: CI failed.")
	if _, err := be.s.storeMessage(be.ctx, be.agent.Session, "Build stalled for 20 min.", "stalled:1:1", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.storeMessage(be.ctx, be.agent.Session, "Cross-repo task finished.", "crossrepo:1:done", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.storeMessage(be.ctx, be.agent.Session, "Next queued follow-up.", "42:1", messageFrom{by: be.admin.ID()}, false); err != nil {
		t.Fatal(err)
	}

	// UserPromptSubmit on Claude Code bundles active Waypoint news, leaving
	// tell_agent for Stop.
	res := be.hookAs("UserPromptSubmit")
	for _, want := range []string{"Waypoint gave up babysitting o/r#7", "Build stalled for 20 min.", "Cross-repo task finished."} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("UserPromptSubmit missing %q:\n%s", want, res.Text)
		}
	}
	if strings.Contains(res.Text, "Next queued follow-up.") {
		t.Errorf("UserPromptSubmit must not deliver tell_agent: %q", res.Text)
	}

	// Stop now only delivers the tell_agent follow-up — no duplicate news re-prompt.
	stopRes := be.hookAs("Stop")
	if !strings.Contains(stopRes.Text, "Next queued follow-up.") {
		t.Fatalf("tell_agent missing at Stop: %q", stopRes.Text)
	}
	if strings.Contains(stopRes.Text, "Waypoint gave up") || strings.Contains(stopRes.Text, "Build stalled") {
		t.Errorf("Stop repeated news already bundled on prompt: %q", stopRes.Text)
	}
}

func TestStopContinuationBundlesPassiveNewsAndNonWakingDecisions(t *testing.T) {
	// Part A: waking decision at Stop pulls passive news and --followup never along.
	r := newReqEnv(t)
	wake := r.ask(RequestInput{Kind: RequestAction, Title: "Approve deploy"})
	never := r.ask(RequestInput{Kind: RequestAction, Title: "Update docs later", Followup: "never"})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, wake.Ref, RequestDecision{Decision: "done"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, never.Ref, RequestDecision{Decision: "done"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "PR #12 merged cleanly.", "babysit:12:merged", messageFrom{}, true); err != nil {
		t.Fatal(err)
	}

	res := r.stop()
	for _, want := range []string{"Approve deploy", "Update docs later", "PR #12 merged cleanly."} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("Stop continuation missing bundled %q:\n%s", want, res.Text)
		}
	}
	if again := r.stop(); again.Text != "" {
		t.Errorf("second Stop had leftover text: %q", again.Text)
	}

	// Part B: waking message at Stop pulls --followup never decision along.
	never2 := r.ask(RequestInput{Kind: RequestAction, Title: "FYI note", Followup: "never"})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, never2.Ref, RequestDecision{Decision: "done"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "Babysitter needs help.", "babysit:13:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	res2 := r.stop()
	for _, want := range []string{"Babysitter needs help.", "FYI note"} {
		if !strings.Contains(res2.Text, want) {
			t.Errorf("Stop message continuation missing %q:\n%s", want, res2.Text)
		}
	}
}

func TestSessionPulseReportsPendingSessions(t *testing.T) {
	r := newReqEnv(t)
	pulse := func() *PulseResult {
		t.Helper()
		res, err := r.s.SessionPulse(r.ctx, r.agent, PulseInput{Machine: "box"})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := pulse(); res.Pending == nil || len(res.Pending) != 0 {
		t.Fatalf("clean pulse pending = %#v, want non-nil empty", res.Pending)
	}

	// Quiet dismissal should NOT trigger a pending hint.
	quiet := r.ask(RequestInput{Kind: RequestQuestion, Title: "Quiet?", Questions: choiceQ()})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, quiet.Ref, RequestDecision{Decision: "dismiss"}); err != nil {
		t.Fatal(err)
	}
	if res := pulse(); len(res.Pending) != 0 {
		t.Fatalf("quiet dismissal triggered pending: %v", res.Pending)
	}

	// Non-quiet decided request sets Pending.
	act := r.ask(RequestInput{Kind: RequestAction, Title: "Run migration"})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, act.Ref, RequestDecision{Decision: "done", Note: "done"}); err != nil {
		t.Fatal(err)
	}
	if res := pulse(); !slices.Equal(res.Pending, []string{"cli-1"}) {
		t.Fatalf("after decision pending = %v, want [cli-1]", res.Pending)
	}

	// After ack, Pending clears.
	if err := r.s.SessionBundleAck(r.ctx, r.agent, []int64{act.ID}, nil); err != nil {
		t.Fatal(err)
	}
	if res := pulse(); len(res.Pending) != 0 {
		t.Fatalf("after ack pending = %v, want empty", res.Pending)
	}

	// Active babysit message sets Pending; /wp stop suppresses it.
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "CI failed", "babysit:1:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if res := pulse(); !slices.Equal(res.Pending, []string{"cli-1"}) {
		t.Fatalf("after message pending = %v, want [cli-1]", res.Pending)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, r.clockNow().UnixMilli(), r.agent.Session); err != nil {
		t.Fatal(err)
	}
	if res := pulse(); len(res.Pending) != 0 {
		t.Fatalf("left-alone session reported pending: %v", res.Pending)
	}
}

func TestSessionOutstandingAtWaitIncludesBundleableMessages(t *testing.T) {
	r := newReqEnv(t)
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "PR #99 needs a person.", "babysit:99:needs_person", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	// Older clients (OutstandingAtWait) don't ack messages, so the server omits
	// them to avoid repeated delivery.
	oldOut, err := r.s.SessionOutstanding(r.ctx, r.agent, OutstandingAtWait)
	if err != nil {
		t.Fatal(err)
	}
	if !oldOut.Empty() || len(oldOut.MessageIDs) != 0 {
		t.Fatalf("old client wait got messages: %+v", oldOut)
	}
	// New clients (OutstandingAtWaitBundled) receive and ack bundled messages.
	o, err := r.s.SessionOutstanding(r.ctx, r.agent, OutstandingAtWaitBundled)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.MessageIDs) != 1 || !strings.Contains(o.Lines, "PR #99 needs a person.") {
		t.Fatalf("wait outstanding = %+v", o)
	}
	if err := r.s.SessionBundleAck(r.ctx, r.agent, o.RequestIDs, o.MessageIDs); err != nil {
		t.Fatal(err)
	}
	if res := r.stop(); res.Text != "" {
		t.Fatalf("Stop repeated wait-bundled message: %q", res.Text)
	}
}

func TestSessionBundleAckRejectsTellAgent(t *testing.T) {
	r := newReqEnv(t)
	m, err := r.s.storeMessage(r.ctx, r.agent.Session, "Queued follow-up task.", "77:1", messageFrom{by: r.ana.ID()}, false)
	if err != nil {
		t.Fatal(err)
	}
	// Explicitly attempting to ack a tell_agent message ID via SessionBundleAck
	// must be ignored so follow-ups cannot be silently suppressed mid-turn.
	if err := r.s.SessionBundleAck(r.ctx, r.agent, nil, []int64{m.ID}); err != nil {
		t.Fatal(err)
	}
	if res := r.stop(); !strings.Contains(res.Text, "Queued follow-up task.") {
		t.Fatalf("tell_agent was suppressed by SessionBundleAck: %q", res.Text)
	}
}

func TestSessionBundleOversizedItemDoesNotLoopPulseAndRespectsRoom(t *testing.T) {
	r := newReqEnv(t)
	big := strings.Repeat("x", bundleRoom+2000)
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, big, "babysit:55:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	b, err := r.s.SessionBundle(r.ctx, r.agent)
	if err != nil || !b.Empty() {
		t.Fatalf("oversized item should wait for Stop, got %+v %v", b, err)
	}
	// Pulse must NOT report pending for an item SessionBundle cannot fit, so
	// hooks don't spin on useless fetches every 30s.
	pr, err := r.s.SessionPulse(r.ctx, r.agent, PulseInput{
		Machine:  "box",
		Sessions: []SessionPulse{{Session: "cli-1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.Pending) != 0 {
		t.Fatalf("oversized-only session reported pending: %v", pr.Pending)
	}
	// Stop still delivers the oversized message in full.
	if res := r.stop(); !strings.Contains(res.Text, big) {
		t.Fatalf("oversized message was lost at Stop (len=%d)", len(res.Text))
	}

	// Custom smaller room excludes an item that exceeds the remaining budget.
	med := strings.Repeat("y", 600)
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, med, "babysit:56:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if tight, err := r.s.SessionBundleWithRoom(r.ctx, r.agent, 400); err != nil || !tight.Empty() {
		t.Fatalf("expected empty bundle for 400-byte room, got %+v %v", tight, err)
	}
	if wide, err := r.s.SessionBundleWithRoom(r.ctx, r.agent, 2000); err != nil || len(wide.MessageIDs) != 1 {
		t.Fatalf("expected 1 message for 2000-byte room, got %+v %v", wide, err)
	}

	// An oversized passive message is truncated to fit when bundled, so the
	// pulse must hint it rather than leave it for the next poll.
	if wide, err := r.s.SessionBundleWithRoom(r.ctx, r.agent, 2000); err != nil {
		t.Fatal(err)
	} else if err := r.s.SessionBundleAck(r.ctx, r.agent, nil, wide.MessageIDs); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, big, "babysit:57:merged", messageFrom{}, true); err != nil {
		t.Fatal(err)
	}
	pr, err = r.s.SessionPulse(r.ctx, r.agent, PulseInput{
		Machine:  "box",
		Sessions: []SessionPulse{{Session: "cli-1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pr.Pending, []string{"cli-1"}) {
		t.Fatalf("oversized passive message was not hinted: %v", pr.Pending)
	}
	if b, err := r.s.SessionBundle(r.ctx, r.agent); err != nil || len(b.MessageIDs) != 1 {
		t.Fatalf("oversized passive message not bundled: %+v %v", b, err)
	}
}

func TestDecisionsTextIncludesRichContext(t *testing.T) {
	change := &Request{
		Ref:     "WP:R-10",
		Kind:    RequestChange,
		Title:   "Update deploy config",
		Body:    "Switch timeout from 30s to 60s for slow migrations.",
		State:   RequestConflict,
		Issue:   &IssueRef{Key: "WP-42"},
		Session: &RequestSession{Branch: "fix/timeout", Cwd: "/repo/wt"},
		Files: []RequestFile{
			{Path: "deploy/config.yaml", Additions: 2, Deletions: 1},
			{Path: "deploy/new.yaml", New: true},
		},
		Result: RequestResult{Reason: "base changed"},
	}
	text := DecisionsText([]*Request{change})
	for _, want := range []string{
		"Context: task WP-42 · branch fix/timeout · /repo/wt",
		"Details: Switch timeout from 30s to 60s for slow migrations.",
		"Files: deploy/config.yaml (+2/-1), deploy/new.yaml (new)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("DecisionsText missing %q:\n%s", want, text)
		}
	}

	autoQ := &Request{
		Ref:    "WP:R-11",
		Kind:   RequestQuestion,
		Title:  "Continue?",
		Body:   "Very long assistant tail that should not repeat.",
		Auto:   true,
		State:  RequestAnswered,
		Answer: "Yes.",
	}
	if got := DecisionsText([]*Request{autoQ}); strings.Contains(got, "Details:") {
		t.Errorf("auto question should omit Details body:\n%s", got)
	}
}

func TestSessionHookDecisionBudgetLeavesOverflowForNextBundle(t *testing.T) {
	r := newReqEnv(t)
	body := strings.Repeat("b", 1200)
	for i := range 10 {
		req := r.ask(RequestInput{
			Kind:  RequestAction,
			Title: "Action #" + itoa64(int64(i+1)),
			Body:  body,
		})
		if _, err := r.s.DecideRequest(r.ctx, r.ana, req.Ref, RequestDecision{Decision: "done", Note: "ok"}); err != nil {
			t.Fatal(err)
		}
	}

	// UserPromptSubmit caps delivered decisions to bundleRoom (9000) and sets
	// BundlePending=true so the overflow stays undelivered for the next tool call.
	res, err := r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", Prompt: "go",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Text) > bundleRoom {
		t.Fatalf("UserPromptSubmit text = %d bytes, exceeds bundleRoom %d", len(res.Text), bundleRoom)
	}
	if !res.BundlePending {
		t.Fatalf("expected BundlePending=true when decisions overflowed UserPromptSubmit")
	}

	var deliveredCount int
	if err := r.s.db.R.QueryRow(`SELECT COUNT(*) FROM requests WHERE delivered_at IS NOT NULL`).Scan(&deliveredCount); err != nil {
		t.Fatal(err)
	}
	if deliveredCount == 0 || deliveredCount >= 10 {
		t.Fatalf("deliveredCount after UserPromptSubmit = %d, want partial (1..9)", deliveredCount)
	}

	// Remaining decisions are still available via SessionBundle.
	b, err := r.s.SessionBundle(r.ctx, r.agent)
	if err != nil || b.Empty() {
		t.Fatalf("overflow decisions missing from SessionBundle: %+v %v", b, err)
	}

	// SessionStart caps decisions to sessionStartDecisionRoom (7500).
	if _, err := r.s.db.W.Exec(`UPDATE requests SET delivered_at = NULL`); err != nil {
		t.Fatal(err)
	}
	startRes, err := r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "SessionStart", SessionID: "cli-1", Machine: "box", Cwd: "/work/app",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(startRes.Text) > sessionStartDecisionRoom {
		t.Fatalf("SessionStart text = %d bytes, exceeds sessionStartDecisionRoom %d", len(startRes.Text), sessionStartDecisionRoom)
	}
	if !startRes.BundlePending {
		t.Fatalf("expected BundlePending=true when decisions overflowed SessionStart")
	}
}

func TestUserPromptSubmitSetsBundlePendingForStandaloneAudit(t *testing.T) {
	a, _, _ := shipNewsEnv(t)
	ag := *a.ag
	ag.Session = a.session

	resAudit, err := a.s.db.W.Exec(
		`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, created_at, request_key) VALUES (?, (SELECT id FROM forges LIMIT 1), 'acme/app', 'branch', ?, ?, 'standalone:9')`,
		a.p.ID, a.admin.User.ID, a.clockNow().UnixMilli(),
	)
	if err != nil {
		t.Fatal(err)
	}
	auditID, _ := resAudit.LastInsertId()
	key := "audit:" + itoa64(auditID) + ":done"
	if _, err := a.s.storeMessage(a.ctx, a.session, "Standalone audit #"+itoa64(auditID)+" finished.", key, messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	res, err := a.s.SessionHook(a.ctx, &ag, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", Prompt: "continue",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "Standalone audit") {
		t.Fatalf("standalone audit should stay queued on UserPromptSubmit, got: %q", res.Text)
	}
	if !res.BundlePending {
		t.Fatalf("UserPromptSubmit must set BundlePending=true when standalone audit remains deliverable")
	}
	b, err := a.s.SessionBundle(a.ctx, &ag)
	if err != nil || !strings.Contains(b.Text, "Standalone audit") {
		t.Fatalf("SessionBundle missed standalone audit: %+v %v", b, err)
	}
}

func TestUserPromptSubmitSuppressesActiveNewsWhenPausedOrLeftAlone(t *testing.T) {
	r := newReqEnv(t)
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "Babysit needs help.", "babysit:9:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Paused: UserPromptSubmit neither delivers active news nor sets BundlePending.
	if _, err := r.s.PauseAgents(r.ctx, r.ana, "any", "hold", true); err != nil {
		t.Fatal(err)
	}
	res, err := r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", Prompt: "hi",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "Babysit needs help.") || res.BundlePending {
		t.Fatalf("paused UserPromptSubmit leaked news or pending: text=%q pending=%v", res.Text, res.BundlePending)
	}
	if _, err := r.s.ResumeAgents(r.ctx, r.ana, "any"); err != nil {
		t.Fatal(err)
	}

	// /wp stop (left_alone_at): UserPromptSubmit neither delivers active news nor sets BundlePending.
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, r.clockNow().UnixMilli(), r.agent.Session); err != nil {
		t.Fatal(err)
	}
	res, err = r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", Prompt: "hi again",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "Babysit needs help.") || res.BundlePending {
		t.Fatalf("left-alone UserPromptSubmit leaked news or pending: text=%q pending=%v", res.Text, res.BundlePending)
	}

	// Once left_alone_at is cleared, UserPromptSubmit delivers the news.
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = NULL WHERE id = ?`, r.agent.Session); err != nil {
		t.Fatal(err)
	}
	res, err = r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", Prompt: "resumed",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "Babysit needs help.") {
		t.Fatalf("expected active news on resumed UserPromptSubmit, got %q", res.Text)
	}
}

func TestSessionOutstandingWaitBundledRespectsPauseAndLeftAlone(t *testing.T) {
	r := newReqEnv(t)
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "PR #44 needs attention.", "babysit:44:needs_person", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.PauseAgents(r.ctx, r.ana, "any", "hold", true); err != nil {
		t.Fatal(err)
	}
	if o, err := r.s.SessionOutstanding(r.ctx, r.agent, OutstandingAtWaitBundled); err != nil || len(o.MessageIDs) != 0 {
		t.Fatalf("paused wait bundled leaked messages: %+v %v", o, err)
	}
	if _, err := r.s.ResumeAgents(r.ctx, r.ana, "any"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, r.clockNow().UnixMilli(), r.agent.Session); err != nil {
		t.Fatal(err)
	}
	if o, err := r.s.SessionOutstanding(r.ctx, r.agent, OutstandingAtWaitBundled); err != nil || len(o.MessageIDs) != 0 {
		t.Fatalf("left-alone wait bundled leaked messages: %+v %v", o, err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = NULL WHERE id = ?`, r.agent.Session); err != nil {
		t.Fatal(err)
	}
	if o, err := r.s.SessionOutstanding(r.ctx, r.agent, OutstandingAtWaitBundled); err != nil || len(o.MessageIDs) != 1 {
		t.Fatalf("unpaused wait bundled missed message: %+v %v", o, err)
	}
}

func TestSessionBundleCrossUserIsolationAndRoomClamp(t *testing.T) {
	r := newReqEnv(t)
	act := r.ask(RequestInput{Kind: RequestAction, Title: "Ana secret action"})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, act.Ref, RequestDecision{Decision: "done", Note: "secret"}); err != nil {
		t.Fatal(err)
	}
	msg, err := r.s.storeMessage(r.ctx, r.agent.Session, "Ana secret news.", "babysit:10:gave_up", messageFrom{}, false)
	if err != nil {
		t.Fatal(err)
	}

	// Second user bob presenting ana's session ID gets empty bundle and cannot ack ana's items.
	bob := &Actor{User: r.bob.User, Agent: "anthropic/claude-code", Session: r.agent.Session}
	if b, err := r.s.SessionBundle(r.ctx, bob); err != nil || !b.Empty() {
		t.Fatalf("cross-user SessionBundle leaked: %+v %v", b, err)
	}
	if err := r.s.SessionBundleAck(r.ctx, bob, []int64{act.ID}, []int64{msg.ID}); err != nil {
		t.Fatal(err)
	}
	if still, err := r.s.SessionBundle(r.ctx, r.agent); err != nil || len(still.RequestIDs) != 1 || len(still.MessageIDs) != 1 {
		t.Fatalf("cross-user SessionBundleAck mutated ana's items: %+v %v", still, err)
	}

	// Room clamping: <= 0 defaults to bundleRoom, > bundleRoom clamps down to bundleRoom.
	if err := r.s.SessionBundleAck(r.ctx, r.agent, []int64{act.ID}, []int64{msg.ID}); err != nil {
		t.Fatal(err)
	}
	small, err := r.s.storeMessage(r.ctx, r.agent.Session, "fits default room", "babysit:11:gave_up", messageFrom{}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, room := range []int{0, -50} {
		b, err := r.s.SessionBundleWithRoom(r.ctx, r.agent, room)
		if err != nil || len(b.MessageIDs) != 1 || b.MessageIDs[0] != small.ID {
			t.Fatalf("SessionBundleWithRoom(%d) = %+v %v, want default bundleRoom", room, b, err)
		}
	}
	if err := r.s.SessionBundleAck(r.ctx, r.agent, nil, []int64{small.ID}); err != nil {
		t.Fatal(err)
	}
	oversized := strings.Repeat("q", bundleRoom+1000)
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, oversized, "babysit:12:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if b, err := r.s.SessionBundleWithRoom(r.ctx, r.agent, bundleRoom+5000); err != nil || !b.Empty() {
		t.Fatalf("SessionBundleWithRoom(>bundleRoom) did not clamp: %+v %v", b, err)
	}
}

func TestSessionPulsePendingIsolationAndFallbackOrder(t *testing.T) {
	r := newReqEnv(t)

	// Add a second session for ana on another machine ("laptop") with pending work.
	laptopRes, err := r.s.SessionHook(r.ctx, &Actor{User: r.ana.User, Agent: "anthropic/claude-code"}, []HookEvent{{
		Event: "SessionStart", SessionID: "cli-laptop", Machine: "laptop", Cwd: "/work/app",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.storeMessage(r.ctx, laptopRes.Session, "laptop news", "babysit:1:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Add another user's session on the same machine ("box") with pending work.
	bobRes, err := r.s.SessionHook(r.ctx, &Actor{User: r.bob.User, Agent: "anthropic/claude-code"}, []HookEvent{{
		Event: "SessionStart", SessionID: "bob-box", Machine: "box", Cwd: "/work/app",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.storeMessage(r.ctx, bobRes.Session, "bob news", "babysit:2:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Add a second newer session for ana on "box" so we also verify newest-first fallback ordering.
	r.setClock(r.clockNow().Add(time.Minute))
	box2Res, err := r.s.SessionHook(r.ctx, &Actor{User: r.ana.User, Agent: "anthropic/claude-code"}, []HookEvent{{
		Event: "SessionStart", SessionID: "cli-2", Machine: "box", Cwd: "/work/app",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "cli-1 news", "babysit:3:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.storeMessage(r.ctx, box2Res.Session, "cli-2 news", "babysit:4:gave_up", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Empty Sessions exercises the fallback query (LIMIT 200, ordered by last_seen_at DESC):
	// must include ana's two "box" sessions newest-first and exclude laptop + bob.
	pr, err := r.s.SessionPulse(r.ctx, r.agent, PulseInput{Machine: "box"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pr.Pending, []string{"cli-2", "cli-1"}) {
		t.Fatalf("pulse pending = %v, want [cli-2 cli-1]", pr.Pending)
	}
}

func TestUserPromptSubmitCapsCombinedDecisionsAndMessages(t *testing.T) {
	r := newReqEnv(t)

	// Queue one decision (~1,600 bytes) plus 3 active ci: messages of 4,000 bytes each (~12,000 bytes total).
	act := r.ask(RequestInput{Kind: RequestAction, Title: "Deploy check", Body: strings.Repeat("d", 400)})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, act.Ref, RequestDecision{Decision: "done", Note: strings.Repeat("n", 1000)}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := r.s.storeMessage(r.ctx, r.agent.Session, strings.Repeat("m", 4000), "ci:"+itoa64(int64(i+1))+":fail", messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
	}

	res, err := r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", Prompt: "check status",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Text) > bundleRoom {
		t.Fatalf("UserPromptSubmit combined text = %d bytes, exceeds bundleRoom %d", len(res.Text), bundleRoom)
	}
	if !res.BundlePending {
		t.Fatalf("expected BundlePending=true when messages overflowed UserPromptSubmit")
	}

	var queuedMsgs int
	if err := r.s.db.R.QueryRow(`SELECT COUNT(*) FROM session_messages WHERE session_id = ? AND state = 'queued'`, r.agent.Session).Scan(&queuedMsgs); err != nil {
		t.Fatal(err)
	}
	if queuedMsgs == 0 {
		t.Fatalf("all 3 oversized-combined messages were marked delivered instead of leaving overflow queued")
	}
	// Overflow messages remain deliverable via SessionBundle.
	b, err := r.s.SessionBundle(r.ctx, r.agent)
	if err != nil || len(b.MessageIDs) == 0 {
		t.Fatalf("overflow messages missing from SessionBundle: %+v %v", b, err)
	}
	if err := r.s.SessionBundleAck(r.ctx, r.agent, b.RequestIDs, b.MessageIDs); err != nil {
		t.Fatal(err)
	}
	// Drain any remaining queued messages before testing a single oversized decision.
	if _, err := r.s.db.W.Exec(`UPDATE session_messages SET state = 'delivered' WHERE session_id = ?`, r.agent.Session); err != nil {
		t.Fatal(err)
	}

	// A single decision whose answer alone exceeds bundleRoom must NOT be delivered
	// into UserPromptSubmit (where Claude Code would truncate past 10k); it waits for Stop.
	huge := r.ask(RequestInput{Kind: RequestQuestion, Title: "Full spec?", Questions: []Question{{Question: "Details?"}}})
	hugeAns := strings.Repeat("a", bundleRoom+600)
	if _, err := r.s.DecideRequest(r.ctx, r.ana, huge.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: hugeAns}},
	}); err != nil {
		t.Fatal(err)
	}
	res2, err := r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", Prompt: "continue",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res2.Text, huge.Ref) || len(res2.Deliver) != 0 {
		t.Fatalf("oversized single decision was delivered on UserPromptSubmit (len=%d)", len(res2.Text))
	}
	if stopRes := r.stop(); !strings.Contains(stopRes.Text, hugeAns) {
		t.Fatalf("oversized single decision was not delivered intact at Stop (len=%d)", len(stopRes.Text))
	}
}

func TestFitDecisionsShedsAddedContextBeforeDroppingLargeDecision(t *testing.T) {
	r := newReqEnv(t)

	// A decision whose answer is 7,900 bytes + 1,200-byte body exceeds bundleRoom (9000)
	// with Details:, but fits easily once fitDecisions sheds Details: on a shallow copy.
	q := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Title:     "Migration plan",
		Body:      strings.Repeat("b", 1200),
		Questions: []Question{{Question: "How?"}},
	})
	ans := strings.Repeat("x", 7900)
	if _, err := r.s.DecideRequest(r.ctx, r.ana, q.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: ans}},
	}); err != nil {
		t.Fatal(err)
	}

	b, err := r.s.SessionBundle(r.ctx, r.agent)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.RequestIDs) != 1 || b.RequestIDs[0] != q.ID {
		t.Fatalf("large decision with 1200B body was dropped from SessionBundle: %+v", b)
	}
	if len(b.Text) > bundleRoom {
		t.Fatalf("SessionBundle text = %d bytes, exceeds bundleRoom %d", len(b.Text), bundleRoom)
	}
	if !strings.Contains(b.Text, ans) {
		t.Fatalf("SessionBundle lost the decision answer")
	}
	if strings.Contains(b.Text, "Details:") {
		t.Fatalf("expected fitDecisions to shed Details: so the decision fits")
	}

	// Pulse must also recognize this session as having a deliverable bundle.
	pr, err := r.s.SessionPulse(r.ctx, r.agent, PulseInput{Machine: "box"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pr.Pending, []string{"cli-1"}) {
		t.Fatalf("pulse pending = %v, want [cli-1]", pr.Pending)
	}

	// Also verify a 5-cell command request (5 x 1500B run output + 1200B body) fits via fitDecisions.
	exitZero := 0
	cmdReq := &Request{
		ID:    99,
		Ref:   "WP:R-99",
		Kind:  RequestCommand,
		Title: "Run checks",
		Body:  strings.Repeat("b", 1200),
		Note:  strings.Repeat("n", 300),
		State: RequestApplied,
		Cells: make([]*RequestCell, 5),
	}
	for i := range cmdReq.Cells {
		cmdReq.Cells[i] = &RequestCell{
			Command: "cmd-" + itoa64(int64(i+1)),
			Runs:    []*CellRun{{Command: "cmd", State: "done", ExitCode: &exitZero, Output: strings.Repeat("o", 1500)}},
		}
	}
	if len(DecisionsText([]*Request{cmdReq})) <= bundleRoom {
		t.Fatalf("test setup error: expected full 5-cell DecisionsText > %d, got %d", bundleRoom, len(DecisionsText([]*Request{cmdReq})))
	}
	fit := fitDecisions([]*Request{cmdReq}, bundleRoom)
	if len(fit) != 1 || len(DecisionsText(fit)) > bundleRoom {
		t.Fatalf("5-cell command decision did not fit after shedding Details: len(fit)=%d text=%d", len(fit), len(DecisionsText(fit)))
	}
}

func TestGuardStoppedStopLeavesDecisionsAndPassiveMessagesQueued(t *testing.T) {
	r := newReqEnv(t)
	wake := r.ask(RequestInput{Kind: RequestAction, Title: "Waking deploy"})
	never := r.ask(RequestInput{Kind: RequestAction, Title: "Non-waking note", Followup: "never"})
	for _, ref := range []string{wake.Ref, never.Ref} {
		if _, err := r.s.DecideRequest(r.ctx, r.ana, ref, RequestDecision{Decision: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "PR #21 merged.", "babysit:21:merged", messageFrom{}, true); err != nil {
		t.Fatal(err)
	}

	// Guard-stopped Stop must not deliver waking decisions, non-waking decisions, or passive news.
	stopRes, err := r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "Stop", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", GuardStopped: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if stopRes.Text != "" || len(stopRes.Deliver) != 0 || len(stopRes.Messages) != 0 {
		t.Fatalf("guard-stopped Stop consumed items: text=%q deliver=%d msgs=%d", stopRes.Text, len(stopRes.Deliver), len(stopRes.Messages))
	}

	// Next UserPromptSubmit delivers all three intact.
	promptRes, err := r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", Prompt: "resume",
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Waking deploy", "Non-waking note", "PR #21 merged."} {
		if !strings.Contains(promptRes.Text, want) {
			t.Errorf("UserPromptSubmit after guard-stopped Stop missed %q:\n%s", want, promptRes.Text)
		}
	}
}

func TestSessionStartRehomesOverflowDecisionsAndOrphanMessages(t *testing.T) {
	r := newReqEnv(t)
	body := strings.Repeat("b", 1200)
	for i := range 8 {
		req := r.ask(RequestInput{
			Kind:  RequestAction,
			Title: "Prior session action #" + itoa64(int64(i+1)),
			Body:  body,
		})
		if _, err := r.s.DecideRequest(r.ctx, r.ana, req.Ref, RequestDecision{Decision: "done", Note: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, "Orphaned news from session A: "+strings.Repeat("m", 1500), "stalled:77:1", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	// End session A so session B in the same worktree inherits its undelivered work.
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET state = 'ended', ended_at = ? WHERE id = ?`, r.clockNow().UnixMilli(), r.agent.Session); err != nil {
		t.Fatal(err)
	}

	// Add a LIVE sibling session C in the same worktree with its own decided request:
	// session B starting must NOT steal or rewrite session C's decision (c8295).
	agentC := &Actor{User: r.ana.User, Agent: "anthropic/claude-code"}
	cRes, err := r.s.SessionHook(r.ctx, agentC, []HookEvent{{
		Event: "SessionStart", SessionID: "cli-c", Machine: "box", Cwd: "/work/app",
	}})
	if err != nil {
		t.Fatal(err)
	}
	agentC.Session = cRes.Session
	siblingReq, _, err := r.s.CreateRequest(r.ctx, agentC, RequestInput{
		Project: r.p.Key, Kind: RequestAction, Title: "Live sibling action",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, siblingReq.Ref, RequestDecision{Decision: "done", Note: "for C"}); err != nil {
		t.Fatal(err)
	}

	// Reset session A's delivered_at (in case C's SessionStart delivered any) so B sees all 8 from A.
	if _, err := r.s.db.W.Exec(`UPDATE requests SET delivered_at = NULL WHERE session_id = ?`, r.agent.Session); err != nil {
		t.Fatal(err)
	}

	agentB := &Actor{User: r.ana.User, Agent: "anthropic/claude-code"}
	startRes, err := r.s.SessionHook(r.ctx, agentB, []HookEvent{{
		Event: "SessionStart", SessionID: "cli-b", Machine: "box", Cwd: "/work/app",
	}})
	if err != nil {
		t.Fatal(err)
	}
	agentB.Session = startRes.Session
	if len(startRes.Text) > sessionStartDecisionRoom {
		t.Fatalf("SessionStart text = %d, exceeds %d", len(startRes.Text), sessionStartDecisionRoom)
	}
	if strings.Contains(startRes.Text, "Live sibling action") {
		t.Fatalf("SessionStart stole live sibling C's decision: %q", startRes.Text)
	}
	if !startRes.BundlePending {
		t.Fatalf("expected BundlePending=true for session B with ended session A's overflow")
	}

	// Original session_id attribution on session A's requests and sibling C's request is preserved (never rewritten).
	var aOwned, cOwned int
	if err := r.s.db.R.QueryRow(`SELECT COUNT(*) FROM requests WHERE session_id = ?`, r.agent.Session).Scan(&aOwned); err != nil {
		t.Fatal(err)
	}
	if err := r.s.db.R.QueryRow(`SELECT COUNT(*) FROM requests WHERE id = ? AND session_id = ? AND delivered_at IS NULL`, siblingReq.ID, agentC.Session).Scan(&cOwned); err != nil {
		t.Fatal(err)
	}
	if aOwned != 8 || cOwned != 1 {
		t.Fatalf("session attribution mutated: aOwned=%d (want 8) cOwned=%d (want 1)", aOwned, cOwned)
	}

	// Orphaned message from ended session A was moved to session C or B (not left on A).
	var strandedMsgs int
	if err := r.s.db.R.QueryRow(`SELECT COUNT(*) FROM session_messages WHERE state = 'queued' AND session_id = ?`, r.agent.Session).Scan(&strandedMsgs); err != nil {
		t.Fatal(err)
	}
	if strandedMsgs != 0 {
		t.Fatalf("orphaned message left on ended session A: %d", strandedMsgs)
	}

	// Session B's SessionBundle delivers session A's overflow decisions (excluding live sibling C)
	// and SessionBundleAck marks them delivered while leaving sibling C untouched.
	b, err := r.s.SessionBundle(r.ctx, agentB)
	if err != nil || len(b.RequestIDs) == 0 {
		t.Fatalf("session B bundle missed ended session A's overflow: %+v %v", b, err)
	}
	if strings.Contains(b.Text, "Live sibling action") {
		t.Fatalf("session B bundle stole live sibling C's decision: %q", b.Text)
	}
	if err := r.s.SessionBundleAck(r.ctx, agentB, b.RequestIDs, b.MessageIDs); err != nil {
		t.Fatal(err)
	}
	if after, err := r.s.SessionBundle(r.ctx, agentB); err != nil || len(after.RequestIDs) != 0 {
		t.Fatalf("session B still had unacked overflow requests after ack: %+v %v", after, err)
	}
	if sibBundle, err := r.s.SessionBundle(r.ctx, agentC); err != nil || !slices.Equal(sibBundle.RequestIDs, []int64{siblingReq.ID}) {
		t.Fatalf("live sibling C lost its own decision: %+v %v", sibBundle, err)
	}
}

func TestOversizedNonWakingDecisionAndPassiveMessageAreNotStranded(t *testing.T) {
	r := newReqEnv(t)

	// 1. Oversized --followup never question (12,000-char answer) is delivered as a
	// bounded excerpt with a `wp request show` pointer instead of being stranded.
	never := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Title:     "Long architectural notes",
		Followup:  "never",
		Questions: []Question{{Question: "Notes?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, never.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: strings.Repeat("a", 12000)}},
	}); err != nil {
		t.Fatal(err)
	}
	res, err := r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", Prompt: "next",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Text) > bundleRoom {
		t.Fatalf("oversized non-waking decision text = %d, exceeds bundleRoom %d", len(res.Text), bundleRoom)
	}
	if len(res.Deliver) != 1 || !strings.Contains(res.Text, "wp request show "+never.Code) {
		t.Fatalf("expected truncated non-waking decision with show pointer, got deliver=%d text=%q", len(res.Deliver), res.Text)
	}

	// 2. Oversized passive message (10,000 chars) is delivered truncated within bundleRoom, not stranded.
	if _, err := r.s.storeMessage(r.ctx, r.agent.Session, strings.Repeat("p", 10000), "babysit:88:merged", messageFrom{}, true); err != nil {
		t.Fatal(err)
	}
	res2, err := r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", Prompt: "next 2",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Text) > bundleRoom || len(res2.Messages) != 1 || !strings.Contains(res2.Text, "truncated to fit hook context") {
		t.Fatalf("oversized passive message = len:%d msgs:%d", len(res2.Text), len(res2.Messages))
	}

	// 3. Large review:<round> findings message (>9k) on a CLI-polled harness (Antigravity)
	// still arrives intact on UserPromptSubmit even when a small passive news message
	// is queued ahead of it (WP-2139, audit #2896.1).
	a, _, round := shipNewsEnv(t)
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'antigravity' WHERE id = ?`, a.session); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, round); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.storeMessage(a.ctx, a.session, "Small passive news ahead of review.", "babysit:89:merged", messageFrom{}, true); err != nil {
		t.Fatal(err)
	}
	bigReview := strings.Repeat("r", 12000)
	if _, err := a.s.storeMessage(a.ctx, a.session, bigReview, "review:"+itoa64(round), messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	resRev, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
		Event: "UserPromptSubmit", SessionID: a.cli, Machine: "box", CLI: "antigravity", Cwd: "/work/app", Prompt: "continue",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resRev.Text, "Small passive news ahead of review.") || !strings.Contains(resRev.Text, bigReview) {
		t.Fatalf("antigravity UserPromptSubmit dropped passive or large review: message (len=%d)", len(resRev.Text))
	}
	if len(resRev.Messages) != 2 {
		t.Fatalf("expected both passive news and large review delivered, got %d messages", len(resRev.Messages))
	}
}

func TestStopSetsBundlePendingWhenDeliverableRemains(t *testing.T) {
	r := newReqEnv(t)
	act := r.ask(RequestInput{Kind: RequestAction, Title: "Pending approval"})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, act.Ref, RequestDecision{Decision: "done", Note: "approved"}); err != nil {
		t.Fatal(err)
	}
	// Stop with StopHookActive=true skips takeDecisions, so the decided request remains
	// deliverable and Stop must report BundlePending=true.
	stopRes, err := r.s.SessionHook(r.ctx, r.agent, []HookEvent{{
		Event: "Stop", SessionID: "cli-1", Machine: "box", Cwd: "/work/app", StopHookActive: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !stopRes.BundlePending {
		t.Fatalf("expected Stop to set BundlePending=true when deliverable decision remains")
	}
}
