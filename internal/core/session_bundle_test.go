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
