package core

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// cliReviewEnv sets up an Antigravity (cliPolledSession) task whose ship is
// held for pre-PR adversarial review, runs its reviewer audit to completion
// with one high finding, and delivers it via deliverCLIReview (queuing
// review:<roundID> and moving the round to RoundRunning).
func cliReviewEnv(t *testing.T, cliID string) (*apEnv, *shipForge, *Actor, *IssueDetail, int64, int64) {
	t.Helper()
	a, _, g := firstEnv(t)
	// Remove the local tmux runner on box; keep only the remote auditbox runner
	// (FeatureAudit), matching how CLI-polled harnesses run.
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, cliID, "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI review failover test", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == "" || res.Pull != nil {
		t.Fatalf("expected held ship, got %+v", res)
	}

	// Queue the review audit and complete it with one high finding.
	a.tick(time.Second)
	var auditID, roundID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatalf("review round: %v", err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&auditID); err != nil {
		t.Fatalf("review audit: %v", err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 issue', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Unhandled nil response', 'internal/core/client.go', 42, 'high', 'Response dereferenced before nil check.')`, auditID); err != nil {
		t.Fatal(err)
	}
	// deliverCLIReview runs on the next tick, queuing review:<roundID>.
	a.tick(reviewAuditRecheck + time.Second)

	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil || state != RoundRunning {
		t.Fatalf("round %d state = %q (err=%v), want %q", roundID, state, err, RoundRunning)
	}
	return a, g, ag, task, roundID, auditID
}

// WP-2094: When a CLI-polled session ships without waiting (e.g. wp ship --no-wait)
// and never picks up its queued review:<roundID> findings, Waypoint holds the
// round for the bounded grace window, then fails over by opening the PR unarmed
// with findings carried to its review gate, starting babysitting, notifying the
// person, cancelling the stale queued message, and stopping the autopilot step.
func TestCLIReviewUndeliveredFailsOverAfterGraceWindow(t *testing.T) {
	a, g, _, task, roundID, auditID := cliReviewEnv(t, "ag-undelivered-1")

	// Inside the grace window (5m and 14m30s): still waiting for the CLI session
	// to pick up findings; no PR opened yet.
	a.tick(5 * time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened at 5m before grace window elapsed: %+v", created)
	}
	a.tick(9*time.Minute + 30*time.Second)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened at 14m30s before grace window elapsed: %+v", created)
	}

	// Past the grace window (15m30s total): failover opens the PR unarmed, carries
	// the audit to the PR review gate, notifies the person, cancels the queued
	// review message, and stops the autopilot step.
	a.tick(time.Minute)

	created, _, _, _ := g.snapshot()
	if len(created) != 1 {
		t.Fatalf("created %d PRs after grace window, want 1", len(created))
	}
	if !strings.Contains(created[0].Body, "without the adversarial review's findings being given to the session") {
		t.Errorf("PR body does not explain undelivered review failover:\n%s", created[0].Body)
	}

	var prID int64
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT id, armed_at FROM pull_requests WHERE head_ref = 'wp-cli-failover' ORDER BY id DESC LIMIT 1`).Scan(&prID, &armedAt); err != nil {
		t.Fatalf("PR row: %v", err)
	}
	if armedAt != nil {
		t.Fatalf("failover PR was armed for auto-merge, want unarmed")
	}

	var carriedPR int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR != prID {
		t.Fatalf("audit %d pr_id = %d, want %d (carried to PR review gate)", auditID, carriedPR, prID)
	}

	var msgState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, "review:"+itoa64(roundID)).Scan(&msgState); err != nil {
		t.Fatal(err)
	}
	if msgState != "cancelled" {
		t.Fatalf("stale review message state = %q, want cancelled", msgState)
	}

	var stepState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE review_id = ? ORDER BY id DESC LIMIT 1`, roundID).Scan(&stepState); err != nil {
		t.Fatal(err)
	}
	if stepState != StepStopped {
		t.Fatalf("step state = %q, want %q", stepState, StepStopped)
	}

	notice := a.lastNotice()
	if !strings.Contains(notice, "opened without the review's findings given to its session") {
		t.Errorf("notice = %q, want undelivered review failover notice", notice)
	}

	var status string
	if err := a.s.db.R.QueryRow(`SELECT s.name FROM issues i JOIN statuses s ON s.id = i.status_id WHERE i.id = ?`, task.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "In Review" {
		t.Errorf("task status = %q, want In Review", status)
	}

	var babysitState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM babysits WHERE pr_id = ?`, prID).Scan(&babysitState); err != nil {
		t.Fatalf("expected babysit row for failover PR %d: %v", prID, err)
	}
	if babysitState != BabysitWatching {
		t.Fatalf("babysit state = %q for failover PR %d, want %q", babysitState, prID, BabysitWatching)
	}
}

// WP-2094: When a CLI-polled session DOES receive its review findings via
// AwaitShipNews, it keeps the full reviewRunMax window to fix them (not cut
// short at 15m), and if it still never reports back past reviewRunMax,
// advanceStep breaks out of its loop and opens the PR unarmed instead of
// looping forever.
func TestCLIReviewDeliveredKeepsReviewRunMaxThenFailsOver(t *testing.T) {
	a, g, ag, task, _, auditID := cliReviewEnv(t, "ag-delivered-1")

	news, err := a.s.AwaitShipNews(a.ctx, ag, "ag-delivered-1", "laptop", task.Key, 50*time.Millisecond)
	if err != nil || news.Outcome != ShipNewsFindings || len(news.IDs) == 0 {
		t.Fatalf("AwaitShipNews = %+v, err=%v", news, err)
	}
	if err := a.s.AckShipNews(a.ctx, ag, "ag-delivered-1", "laptop", task.Key, news.IDs); err != nil {
		t.Fatal(err)
	}

	// 25m after delivery (> 15m undelivered grace window): still Running, no PR.
	a.tick(25 * time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened while CLI session was actively addressing delivered findings: %+v", created)
	}

	// Past reviewRunMax + autopilotNothingRetry: advanceStep must not loop
	// forever on doRelease; it must fail over and open the PR unarmed.
	a.tick(reviewRunMax + autopilotNothingRetry)
	created, _, _, _ := g.snapshot()
	if len(created) != 1 {
		t.Fatalf("created %d PRs past reviewRunMax, want 1", len(created))
	}
	var prID int64
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT id, armed_at FROM pull_requests WHERE head_ref = 'wp-cli-failover' ORDER BY id DESC LIMIT 1`).Scan(&prID, &armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("failover PR was armed, want unarmed")
	}
	var carriedPR int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR != prID {
		t.Fatalf("audit %d pr_id = %d, want %d", auditID, carriedPR, prID)
	}
}

// WP-2094: If an Antigravity (or other hook-enabled CLI) session hits a Stop
// hook while review:<roundID> is queued, the hook delivers the findings and
// marks the message delivered so the session gets the full reviewRunMax window.
func TestCLIReviewDeliveredByHarnessHookPreventsPrematureFailover(t *testing.T) {
	a, g, ag, _, roundID, _ := cliReviewEnv(t, "ag-hook-1")

	res, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
		SessionID: "ag-hook-1",
		Machine:   "laptop",
		CLI:       "antigravity",
		Cwd:       "/work/app",
		Event:     "Stop",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "Unhandled nil response") {
		t.Fatalf("Stop hook did not deliver queued review findings; got text=%q", res.Text)
	}

	// Past the 15m undelivered window: round must stay Running because the hook
	// delivered the findings.
	a.tick(25 * time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened after hook delivered findings: %+v", created)
	}
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("round state = %q, want %q", state, RoundRunning)
	}
}

// WP-2094: Re-running plain wp ship while review:<roundID> is queued shows the
// undecided findings directly and marks the queued review message delivered so
// the agent isn't prematurely timed out while fixing them.
func TestCLIReviewDeliveredByReShipPreventsPrematureFailover(t *testing.T) {
	a, g, ag, task, roundID, _ := cliReviewEnv(t, "ag-reship-1")
	sub := a.s.Hub.Subscribe(a.admin.User.ID)
	defer a.s.Hub.Unsubscribe(sub)

	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Held, "Unhandled nil response") {
		t.Fatalf("re-ship held text = %q, want finding listed", res.Held)
	}
	var msgState, msgVia string
	if err := a.s.db.R.QueryRow(`SELECT state, via FROM session_messages WHERE step_key = ?`, "review:"+itoa64(roundID)).Scan(&msgState, &msgVia); err != nil {
		t.Fatal(err)
	}
	if msgState != MessageDelivered || msgVia != "ship" {
		t.Fatalf("review message after re-ship = (%q, %q), want (%q, %q)", msgState, msgVia, MessageDelivered, "ship")
	}
	gotMsgEv := false
	for drain := true; drain; {
		select {
		case ev := <-sub.C:
			if ev.Kind == EvSessionMessage && ev.Data["session"] == ag.Session {
				gotMsgEv = true
			}
		default:
			drain = false
		}
	}
	if !gotMsgEv {
		t.Fatalf("expected EvSessionMessage event on ship-hold delivery")
	}

	// Past the 15m undelivered window: round stays Running because re-ship
	// handed the findings to the agent.
	a.tick(25 * time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened after re-ship delivered findings: %+v", created)
	}
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("round state = %q, want %q", state, RoundRunning)
	}
}

// WP-2094: While a CLI-polled session has an active AwaitShipNews wait open,
// queued review findings do not count as undelivered and postToSession never
// enqueues tmux socket messages for non-Claude sessions.
func TestCLIReviewActivePollerAndNoSocketJob(t *testing.T) {
	a, g, ag, task, roundID, _ := cliReviewEnv(t, "ag-poller-1")

	// Register an active ship wait for (session, task) and advance past the
	// undelivered grace window: round must stay Running while polled.
	endWait := a.s.openShipWait(ag.Session, task.ID)

	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened while AwaitShipNews poller was active: %+v", created)
	}
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("round state = %q, want %q", state, RoundRunning)
	}

	// End the ship wait, let shipWaitLinger expire, and bring a runner online on
	// "laptop" so every precondition of postToSession (idle session, online
	// runner, unheld queued message) holds except IsCLIPolledHarness (Audit 2462.11).
	endWait()
	a.setClock(a.clockNow().Add(shipWaitLinger + time.Second))
	a.runner(a.admin, "laptop", func(r *RunnerRegistration) {
		r.CLIs = []RunnerCLI{{Name: "claude"}}
	})
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = 'idle' WHERE id = ?`, ag.Session); err != nil {
		t.Fatal(err)
	}
	a.s.postToSession(a.ctx, ag.Session, false)
	var msgJobs int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE kind = ?`, JobMessage).Scan(&msgJobs); err != nil {
		t.Fatal(err)
	}
	if msgJobs != 0 {
		t.Fatalf("enqueued %d tmux JobMessage jobs for non-Claude CLI session, want 0", msgJobs)
	}
}

// WP-2094 (Audit 2447.1): A CLI-polled `wp ship --review` on a branch whose PR
// is already open must NOT short-circuit to doFinish/shipReviewed while findings
// are pending (arming auto-merge and dropping findings). While inside the grace
// window the round stays Running and the queued review message remains available;
// if findings go undelivered past the grace window, failover disarms any existing
// auto-merge on the open PR and carries the audit to its review gate.
func TestCLIReviewOnAlreadyOpenPRDoesNotFinishEarlyAndDisarmsOnFailover(t *testing.T) {
	a, _, g := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-openpr-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI review on open PR", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}

	// Open and arm the PR first (e.g. previous ship or --skip-review).
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial OpenPullRequest = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatalf("MergePR arm: %v", err)
	}

	// Now ask for a pre-PR review on the already-open PR with Review: ShipReview.
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("ShipReview on open PR = %+v, err=%v", res, err)
	}

	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 critical issue', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Auth bypass', 'internal/api/auth.go', 10, 'critical', 'Missing permission check.')`, auditID); err != nil {
		t.Fatal(err)
	}
	// deliverCLIReview moves round to Running and queues review:<roundID>.
	a.tick(reviewAuditRecheck + time.Second)
	// Next step tick inside grace window must keep round Running and NOT finish
	// as reviewed or cancel the queued findings.
	a.tick(reviewAuditRecheck + time.Second)

	var state, msgState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("after one tick on open PR, round state = %q, want %q", state, RoundRunning)
	}
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, "review:"+itoa64(roundID)).Scan(&msgState); err != nil {
		t.Fatal(err)
	}
	if msgState != MessageQueued {
		t.Fatalf("after one tick on open PR, review message state = %q, want %q", msgState, MessageQueued)
	}

	// Past the 15m undelivered grace window: failover must disarm auto-merge on
	// the open PR, carry the audit to the PR review gate, cancel the stale
	// message, and never open a duplicate PR.
	a.tick(CLIReviewUndeliveredWait + time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("created %d PRs total, want 1 (no duplicate)", len(created))
	}
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("open PR %d remained armed after undelivered review failover", prID)
	}
	var carriedPR int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR != prID {
		t.Fatalf("audit %d pr_id = %d, want %d (carried to open PR)", auditID, carriedPR, prID)
	}
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, "review:"+itoa64(roundID)).Scan(&msgState); err != nil {
		t.Fatal(err)
	}
	if msgState != "cancelled" {
		t.Fatalf("stale review message state = %q, want cancelled", msgState)
	}
}

// WP-2094 (Audit 2447.2): When a marks-check disagreement is shown directly by
// re-running `wp ship`, the queued check:<audit>:* message is marked delivered
// so the CLI session keeps the full heldScreenWait (2h) window instead of
// failing over after 15m.
func TestCLICheckDisagreementDeliveredByReShipPreventsPrematureFailover(t *testing.T) {
	a, g, ag, task, roundID, auditID := cliReviewEnv(t, "ag-check-reship-1")

	// Deliver and ack the initial review findings, then reject the finding so a
	// marks check runs.
	news, err := a.s.AwaitShipNews(a.ctx, ag, "ag-check-reship-1", "laptop", task.Key, 50*time.Millisecond)
	if err != nil || news.Outcome != ShipNewsFindings {
		t.Fatalf("AwaitShipNews = %+v, err=%v", news, err)
	}
	if err := a.s.AckShipNews(a.ctx, ag, "ag-check-reship-1", "laptop", task.Key, news.IDs); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
		IDs: []string{itoa64(auditID) + ".1"}, State: "rejected", Note: "not reachable",
	}); err != nil {
		t.Fatal(err)
	}
	// Re-ship queues the marks check audit.
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest for check = %+v, err=%v", res, err)
	}
	a.s.Wait()
	var checkID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":check").Scan(&checkID); err != nil {
		t.Fatalf("check audit: %v", err)
	}
	// Settle the check audit with a disagreement finding and queue check news
	// (simulating no active AwaitShipNews poller).
	now := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Disagrees', finished_at = ?, settled_at = ?, session_id = ? WHERE id = ?`,
		now, now, ag.Session, checkID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Rejection is wrong', 'internal/core/client.go', 42, 'high', 'Nil path is reachable.')`, checkID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.queueMessage(a.ctx, ag.Session, "check disagreed", "check:"+itoa64(checkID)+":done", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	// Agent re-runs wp ship and receives the check disagreement directly.
	res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || !strings.Contains(res2.Held, "Rejection is wrong") {
		t.Fatalf("re-ship check hold = %+v, err=%v", res2, err)
	}

	// Past the 15m undelivered window AND well into the 2h heldScreenWait window
	// (20m and 90m): round must stay Running and no PR opened because re-ship
	// delivered the check disagreement to the agent (Audit 2462.28).
	a.tick(20 * time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened at 20m after re-ship delivered check disagreement: %+v", created)
	}
	a.tick(70 * time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened at 90m (under 2h heldScreenWait): %+v", created)
	}
	// Past heldScreenWait (2h): check disagreement finally fails over and opens
	// the PR unarmed.
	a.tick(40 * time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("created %d PRs past 2h heldScreenWait, want 1", len(created))
	}
}

// WP-2094 (Audit 2447.3): A paused autopilot (e.g. hourly cost cap) must not
// block failover of an undelivered CLI review round, because opening the PR
// unarmed spends no model quota.
func TestCLIReviewUndeliveredFailsOverWhileAutopilotPaused(t *testing.T) {
	a, g, _, _, roundID, auditID := cliReviewEnv(t, "ag-paused-1")

	// Trigger a hard five-hour autopilot quota pause.
	a.exec2(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", 99.0, a.clockNow().Add(4*time.Hour).UnixMilli(), "laptop")

	// Advance past the 15m grace window: failover must still open the PR unarmed
	// and carry the audit despite the autopilot spend pause.
	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)

	created, _, _, _ := g.snapshot()
	if len(created) != 1 {
		t.Fatalf("created %d PRs while autopilot paused, want 1", len(created))
	}
	var prID int64
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT id, armed_at FROM pull_requests WHERE head_ref = 'wp-cli-failover' ORDER BY id DESC LIMIT 1`).Scan(&prID, &armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("failover PR was armed while paused, want unarmed")
	}
	var carriedPR int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR != prID {
		t.Fatalf("audit %d pr_id = %d, want %d", auditID, carriedPR, prID)
	}
	var stepState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE review_id = ? ORDER BY id DESC LIMIT 1`, roundID).Scan(&stepState); err != nil {
		t.Fatal(err)
	}
	if stepState != StepStopped {
		t.Fatalf("step state = %q, want %q", stepState, StepStopped)
	}
}

// WP-2094 (Audit 2453.1): When failover runs on an already-open, armed PR
// after ship authority has gone (e.g. another agent claimed the task),
// shipAuthorize must still disarm auto-merge, carry undecided audit findings
// to the open PR's review gate, cancel the stale review message, and report
// that failover stopped on the open PR rather than saying no PR was opened.
func TestCLIReviewOnOpenPRDisarmsAndCarriesAuditWhenAuthorityGone(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-openpr-noauth-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI review open PR no auth", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}

	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr-noauth", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial OpenPullRequest = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatalf("MergePR arm: %v", err)
	}

	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr-noauth", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("ShipReview on open PR = %+v, err=%v", res, err)
	}

	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 critical issue', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Auth bypass', 'internal/api/auth.go', 10, 'critical', 'Missing permission check.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	// Revoke ship authority by moving the task claim to another agent.
	if _, err := a.s.db.W.Exec(`UPDATE issues SET claimed_by = 'other/agent' WHERE id = ?`, task.ID); err != nil {
		t.Fatal(err)
	}

	// Past grace window: failover stops on missing authority, but MUST still
	// disarm the open PR, carry the audit to its review gate, and cancel the
	// stale queued review message.
	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)

	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("open PR %d remained armed after authority-stopped failover", prID)
	}
	var carriedPR int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR != prID {
		t.Fatalf("audit %d pr_id = %d, want %d (carried to open PR)", auditID, carriedPR, prID)
	}
	var msgState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, "review:"+itoa64(roundID)).Scan(&msgState); err != nil {
		t.Fatal(err)
	}
	if msgState != "cancelled" {
		t.Fatalf("stale review message state = %q, want cancelled", msgState)
	}
	if notice := a.lastNotice(); strings.Contains(notice, "did not open the pull request") || !strings.Contains(notice, "open pull request") {
		t.Errorf("notice = %q, want open pull request failover notice", notice)
	}
}

// WP-2094 (Audit 2453.2): While autopilot is paused on a quota limit, a
// Pending CLI-polled review whose first audit ended without usable findings
// (e.g. read-nothing) must stay paused instead of entering planReview and
// queueing a second paid reviewer audit.
func TestCLIReviewPendingRoundDoesNotStartPaidAuditWhileAutopilotPaused(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-pending-paused-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI pending paused test", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-pending-paused", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, err=%v", res, err)
	}

	// Queue the first audit, then mark it done with read_nothing (0 tool calls,
	// empty summary) so planReview would normally request a fallback paid audit.
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = '', attempts = '[{"outcome":"nothing"}]', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}

	// Now trigger a five-hour autopilot quota pause BEFORE the next step tick.
	a.exec2(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", 99.0, a.clockNow().Add(4*time.Hour).UnixMilli(), "laptop")

	a.tick(reviewAuditRecheck + time.Second)

	var audits int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key LIKE ?`, "review-round:"+itoa64(roundID)+"%").Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("queued %d audits for pending round while autopilot was paused, want 1", audits)
	}
	var stepReason string
	if err := a.s.db.R.QueryRow(`SELECT reason FROM autopilot_steps WHERE review_id = ? ORDER BY id DESC LIMIT 1`, roundID).Scan(&stepReason); err != nil {
		t.Fatal(err)
	}
	if stepReason != PauseFiveHour {
		t.Fatalf("step reason = %q, want %q", stepReason, PauseFiveHour)
	}
}

// WP-2094 (Audit 2462.1): An open-PR CLI review whose step is stopped (e.g.
// by UserPromptSubmit) must NOT be finished as reviewed by shipSettledRounds
// while findings are queued/undecided; instead it stays Running inside the
// grace window and disarms + carries findings on failover past the grace window.
func TestCLIReviewOnOpenPRWithStoppedStepDoesNotFinishAsReviewed(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-openpr-prompt-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI open PR prompt stop", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr-prompt", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial OpenPullRequest = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatalf("MergePR arm: %v", err)
	}

	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr-prompt", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("ShipReview on open PR = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 critical', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'SQL injection', 'internal/db/q.go', 12, 'critical', 'Unescaped input.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	// UserPromptSubmit stops the autopilot step while review:<roundID> stays queued.
	if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
		SessionID: "ag-openpr-prompt-1",
		Machine:   "laptop",
		CLI:       "antigravity",
		Cwd:       "/work/app",
		Event:     "UserPromptSubmit",
		Prompt:    "check status",
	}}); err != nil {
		t.Fatal(err)
	}

	// Sweep inside grace window: must NOT finish as reviewed or cancel findings.
	a.tick(2 * time.Minute)
	var state, msgState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("with stopped step inside grace window, round state = %q, want %q", state, RoundRunning)
	}
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE step_key = ?`, "review:"+itoa64(roundID)).Scan(&msgState); err != nil {
		t.Fatal(err)
	}
	if msgState != MessageQueued {
		t.Fatalf("with stopped step inside grace window, review message state = %q, want %q", msgState, MessageQueued)
	}

	// Past grace window: sweep releases via shipRound(why), disarming the open PR
	// and carrying the audit to its review gate.
	a.tick(CLIReviewUndeliveredWait + time.Minute)
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("open PR %d remained armed after sweep failover", prID)
	}
	var carriedPR int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR != prID {
		t.Fatalf("audit %d pr_id = %d, want %d (carried to open PR)", auditID, carriedPR, prID)
	}
}

// WP-2094 (Audit 2462.2): When another agent takes over a task (or the task
// is released) while an old CLI review round on an open PR is still Running,
// the old session's step must only mark its round Interrupted and must NOT
// disarm the PR or attach stale findings to it.
func TestCLIReviewOnOpenPRReleasedOrTakenDoesNotDisarmPR(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-openpr-taken-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI open PR taken", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr-taken", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial OpenPullRequest = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatalf("MergePR arm: %v", err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr-taken", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Stale finding', 'internal/a.go', 1, 'high', 'Old.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	// Another agent takes over the task (ending the old run's hold).
	other := &Actor{User: a.admin.User, Agent: "openai/codex"}
	if _, err := a.s.AgentRelease(a.ctx, ag, task.Key, ReleaseInput{Comment: "handing off"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.AgentTake(a.ctx, other, task.Key, ""); err != nil {
		t.Fatal(err)
	}

	a.tick(reviewAuditRecheck + time.Second)

	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil {
		t.Fatalf("open PR %d was disarmed by old session's step after another agent took the task", prID)
	}
	var carriedPR int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR != 0 {
		t.Fatalf("old audit %d was carried to PR %d after another agent took the task", auditID, carriedPR)
	}
}

// WP-2094 (Audit 2462.3): When a CLI session's round uses ReviewModelSession
// (so reviewAgain returns reportHold rather than needMarks), re-running wp ship
// must mark the queued review:<round> message delivered so failover does not
// fire after 15 minutes while the session is running its own review.
func TestCLIReviewSessionModelReportHoldMarksDelivered(t *testing.T) {
	a, _, g := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
		Merge:  true,
		Limits: AutopilotLimits{ReviewModel: ptrOf(ReviewModelSession)},
	}); err != nil {
		t.Fatal(err)
	}

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-session-model-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI session model review", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-sess-model", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, err=%v", res, err)
	}
	// deliverCLIReview queues review:<round> with the session-review prompt.
	a.tick(time.Second)
	var queuedBody string
	if err := a.s.db.R.QueryRow(`SELECT body FROM session_messages WHERE session_id = ? AND step_key LIKE 'review:%' AND state = 'queued' ORDER BY id DESC LIMIT 1`, ag.Session).Scan(&queuedBody); err != nil {
		t.Fatal(err)
	}

	// Re-run wp ship: reviewAgain returns reportHold (needReport) AND includes
	// the queued review brief so it is not lost when marked delivered (2491.4).
	res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-sess-model", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || !strings.Contains(res2.Held, "wp audit report") || !strings.Contains(res2.Held, queuedBody) {
		t.Fatalf("re-ship reportHold missing queued brief or report instructions: err=%v\nheld=%s", err, res2.Held)
	}

	// Past the 15m undelivered window: PR must NOT open because reportHold
	// delivered the prompt to the agent.
	a.tick(20 * time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened while session was running its own review after reportHold: %+v", created)
	}
}

// WP-2094 (Audit 2462.5): Even when a still-Pending CLI review round is overdue
// under a usage-limit pause, advanceStep must keep it paused instead of clearing
// pending and entering planReview to queue a second paid reviewer audit.
func TestCLIReviewOverduePendingRoundStaysPausedUnderQuotaLimit(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-overdue-paused-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI overdue pending paused", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-overdue-paused", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, err=%v", res, err)
	}

	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = '', attempts = '[{"outcome":"nothing"}]', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	// Make the Pending round overdue (older than heldScreenWait + roundLimitWait)
	// while a weekly usage-limit pause is active.
	oldAt := a.clockNow().Add(-(heldScreenWait + roundLimitWait + time.Hour)).UnixMilli()
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET created_at = ?, updated_at = ? WHERE id = ?`, oldAt, oldAt, roundID); err != nil {
		t.Fatal(err)
	}
	a.exec2(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", 99.0, a.clockNow().Add(4*time.Hour).UnixMilli(), "laptop")

	a.tick(reviewAuditRecheck + time.Second)

	var audits int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key LIKE ?`, "review-round:"+itoa64(roundID)+"%").Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("queued %d audits for overdue pending round while paused, want 1", audits)
	}
}

// WP-2094 (Audit 2462.14): Holding an active AwaitShipNews wait on the check
// session clears CLIUndelivered in roundInOf for a checkDisagreed round; once
// the wait ends and shipWaitLinger expires, CLIUndelivered becomes true.
func TestCLICheckDisagreementActiveShipWaitClearsCLIUndelivered(t *testing.T) {
	a, _, ag, task, roundID, auditID := cliReviewEnv(t, "ag-check-poller-1")

	news, err := a.s.AwaitShipNews(a.ctx, ag, "ag-check-poller-1", "laptop", task.Key, 50*time.Millisecond)
	if err != nil || news.Outcome != ShipNewsFindings {
		t.Fatalf("AwaitShipNews = %+v, err=%v", news, err)
	}
	if err := a.s.AckShipNews(a.ctx, ag, "ag-check-poller-1", "laptop", task.Key, news.IDs); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
		IDs: []string{itoa64(auditID) + ".1"}, State: "rejected", Note: "not reachable",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	var checkID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":check").Scan(&checkID); err != nil {
		t.Fatalf("check audit: %v", err)
	}
	now := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Disagrees', finished_at = ?, settled_at = ?, session_id = ? WHERE id = ?`,
		now, now, ag.Session, checkID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Rejection is wrong', 'internal/core/client.go', 42, 'high', 'Nil path is reachable.')`, checkID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.queueMessage(a.ctx, ag.Session, "check disagreed", "check:"+itoa64(checkID)+":done", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	endWait := a.s.openShipWait(ag.Session, task.ID)
	in, err := a.s.roundInOf(a.ctx, roundID)
	if err != nil {
		t.Fatal(err)
	}
	if in.Check != checkDisagreed {
		t.Fatalf("in.Check = %q, want %q", in.Check, checkDisagreed)
	}
	if in.CLIUndelivered {
		t.Fatalf("CLIUndelivered = true while check session held an active ship wait, want false")
	}

	endWait()
	a.setClock(a.clockNow().Add(shipWaitLinger + time.Second))
	in2, err := a.s.roundInOf(a.ctx, roundID)
	if err != nil {
		t.Fatal(err)
	}
	if !in2.CLIUndelivered {
		t.Fatalf("CLIUndelivered = false after ship wait ended and lingered out, want true")
	}
}

// WP-2094 (Audit 2462.15): A Claude Code session (cli = "claude") with a queued
// review:<id> message must NOT be flagged CLIUndelivered and must NOT fail over
// after CLIReviewUndeliveredWait.
func TestClaudeSessionQueuedReviewDoesNotTriggerCLIFailover(t *testing.T) {
	a, _, g := firstEnv(t)

	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET cli = 'claude', state = ? WHERE id = ?`, SessionWorking, a.ag.Session); err != nil {
		t.Fatal(err)
	}
	ag := a.ag

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Claude queued review", Agent: "claude"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-claude-review", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, err=%v", res, err)
	}
	var roundID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	now := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, started_at = ?, updated_at = ? WHERE id = ?`, RoundRunning, now, now, roundID); err != nil {
		t.Fatal(err)
	}
	// Stop the step as happens once a Claude session receives its review prompt
	// and starts working; shipSettledRounds now owns monitoring the Running round.
	if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ? WHERE review_id = ?`, StepStopped, roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.queueMessage(a.ctx, ag.Session, "review findings", "review:"+itoa64(roundID), messageFrom{}, false); err != nil {
		t.Fatal(err)
	}

	a.tick(CLIReviewUndeliveredWait + 5*time.Minute)
	in, err := a.s.roundInOf(a.ctx, roundID)
	if err != nil {
		t.Fatal(err)
	}
	if in.CLIUndelivered {
		t.Fatalf("Claude session flagged CLIUndelivered = true, want false")
	}
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("Claude session failed over after CLIReviewUndeliveredWait: %+v", created)
	}
}

// WP-2094 (Audit 2462.18): reviewFirst emits CLI-specific wait text naming
// `wp ship` (new PR) or `wp ship --review` (existing PR) without --no-wait and
// the configured failover window.
func TestCLIReviewFirstWaitTextNewAndExistingPR(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-wait-text-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI wait text new PR", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	resNew, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-wait-new", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || resNew.Held == "" {
		t.Fatalf("new PR ship = %+v, err=%v", resNew, err)
	}
	for _, want := range []string{"Run `wp ship` (without --no-wait) to receive findings here", "unarmed after 15 minutes", "carried to its review gate"} {
		if !strings.Contains(resNew.Held, want) {
			t.Errorf("new-PR CLI held text missing %q:\n%s", want, resNew.Held)
		}
	}

	task2 := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI wait text existing PR", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task2.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-wait-existing", Title: task2.Title, Body: "Initial.",
		Issue: task2.Key, For: task2.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	resExist, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-wait-existing", Title: task2.Title, Body: "Updated.",
		Issue: task2.Key, For: task2.Key, Review: ShipReview, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || resExist.Held == "" {
		t.Fatalf("existing PR ShipReview = %+v, err=%v", resExist, err)
	}
	for _, want := range []string{"Run `wp ship --review` (without --no-wait) to receive findings here", "disarms auto-merge after 15 minutes", "carries findings to its review gate"} {
		if !strings.Contains(resExist.Held, want) {
			t.Errorf("existing-PR CLI held text missing %q:\n%s", want, resExist.Held)
		}
	}
}

// WP-2094 (Audit 2462.19): expireOrphanNews cancels queued review:<id> messages
// belonging to an ended session past orphanMessageAge while leaving unrelated
// queued messages untouched.
func TestExpireOrphanNewsCancelsEndedSessionReviewMessage(t *testing.T) {
	a, _, _ := firstEnv(t)
	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-orphan-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	if _, err := a.s.queueMessage(a.ctx, sid, "stale review", "review:999", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.queueMessage(a.ctx, sid, "keep me", "note:999", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	endedAt := a.clockNow().UnixMilli()
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ?, ended_at = ? WHERE id = ?`, SessionEnded, endedAt, sid); err != nil {
		t.Fatal(err)
	}

	a.tick(orphanMessageAge + time.Hour)
	a.s.RunWorkLog(a.ctx)
	a.s.Wait()

	var reviewState, noteState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = 'review:999'`, sid).Scan(&reviewState); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = 'note:999'`, sid).Scan(&noteState); err != nil {
		t.Fatal(err)
	}
	if reviewState != "cancelled" {
		t.Fatalf("orphan review:999 state = %q, want %q", reviewState, "cancelled")
	}
	if noteState != MessageQueued {
		t.Fatalf("unrelated note:999 state = %q, want %q", noteState, MessageQueued)
	}
}

// WP-2094 (Audit 2484.2): Releasing a task whose CLI --review round ran on an
// already-open PR that has no external_link to the task must NOT fall through
// decideEnded into releaseEnded/shipRound (which would disarm auto-merge,
// start babysitting, and move the released task to In Review).
func TestCLIReviewOnUnlinkedOpenPRReleasedDoesNotDisarmOrShip(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-unlinked-release-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI unlinked open PR release", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-unlinked-openpr", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial OpenPullRequest = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatalf("MergePR arm: %v", err)
	}
	// Remove the pull external link so in.Linked is false in decideEnded.
	if _, err := a.s.db.W.Exec(`DELETE FROM external_links WHERE issue_id = ?`, task.ID); err != nil {
		t.Fatal(err)
	}

	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-unlinked-openpr", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Stale finding', 'internal/a.go', 1, 'high', 'Old.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	// Release the task without another agent claiming it: run ends, round becomes
	// Interrupted, and decideEnded must leave the already-open PR alone.
	if _, err := a.s.AgentRelease(a.ctx, ag, task.Key, ReleaseInput{Comment: "releasing"}); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)
	a.tick(reviewAuditRecheck + time.Second)

	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt == nil {
		t.Fatalf("unlinked open PR %d was disarmed after task release", prID)
	}
	var status string
	if err := a.s.db.R.QueryRow(`SELECT s.name FROM issues i JOIN statuses s ON s.id = i.status_id WHERE i.id = ?`, task.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status == "In Review" {
		t.Fatalf("released task moved to In Review unexpectedly")
	}
}

// WP-2094 (Audit 2484.1): When failover stops on an open PR and carrying the
// round's audit to the PR fails, the recorded body/notice must report the carry
// failure rather than claiming findings were carried to its review gate.
func TestCLIReviewStopOnOpenPRReportsCarryFailure(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-openpr-carryfail-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI open PR carry fail", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr-carryfail", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial OpenPullRequest = %+v, err=%v", opened, err)
	}
	if _, err := a.s.MergePR(a.ctx, ag, opened.Pull.ID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr-carryfail", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Bug', 'internal/a.go', 1, 'high', 'Broken.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	// Force handOverRoundAudit's UPDATE on code_audits to fail, and revoke ship
	// authority so shipAuthorize takes the stopped-failover path.
	if _, err := a.s.db.W.Exec(`CREATE TRIGGER fail_audit_carry BEFORE UPDATE ON code_audits WHEN NEW.pr_id IS NOT NULL BEGIN SELECT RAISE(ABORT, 'audit carry blocked'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE issues SET claimed_by = 'other/agent' WHERE id = ?`, task.ID); err != nil {
		t.Fatal(err)
	}

	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)

	var body string
	if err := a.s.db.R.QueryRow(`SELECT body FROM work_log WHERE id = ?`, roundID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "were carried to its review gate") || !strings.Contains(body, "couldn't carry all review findings to its review gate") {
		t.Fatalf("round body misreported carry failure:\n%s", body)
	}
}

// WP-2094 (Audit 2491.1): A transient forge error during failover must NOT
// commit the round as Skipped or stop its step before CreatePR succeeds:
// plain wp ship must keep holding, and once the forge recovers, retry must
// open the PR unarmed with findings carried.
func TestCLIReviewFailoverForgeErrorRetriesAndStillHoldsPlainShip(t *testing.T) {
	a, g, ag, task, roundID, auditID := cliReviewEnv(t, "ag-forge-err-1")

	g.sm.Lock()
	g.createErr = errors.New("forge 503 unavailable")
	g.sm.Unlock()

	// Failover attempt past 15m fails transiently on CreatePR.
	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("expected 0 PRs while forge failing, got %d", len(created))
	}
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("round state after transient forge error = %q, want %q", state, RoundRunning)
	}
	// While the round is still waiting to retry, plain wp ship must still hold
	// instead of bypassing the review and arming an unreviewed PR.
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" || res.Pull != nil {
		t.Fatalf("plain wp ship after transient failover error = %+v, err=%v; want held", res, err)
	}

	// Re-queue review:<round> (re-ship delivered it) or test recovery directly:
	// let's check a fresh undelivered round's retry recovery in a subtest too.
	g.sm.Lock()
	g.createErr = nil
	g.sm.Unlock()

	// Re-tick past retry backoff on a second round where no re-ship intervened.
	a2, g2, _, _, round2, audit2 := cliReviewEnv(t, "ag-forge-err-2")
	g2.sm.Lock()
	g2.createErr = errors.New("forge 503 unavailable")
	g2.sm.Unlock()
	a2.tick(CLIReviewUndeliveredWait + 2*time.Minute)
	g2.sm.Lock()
	g2.createErr = nil
	g2.sm.Unlock()
	a2.tick(5 * time.Minute)
	if created, _, _, _ := g2.snapshot(); len(created) != 1 {
		t.Fatalf("after forge recovered, created %d PRs for round %d, want 1", len(created), round2)
	}
	var carriedPR int64
	if err := a2.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, audit2).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR == 0 {
		t.Fatalf("recovered failover did not carry audit %d (initial audit %d)", audit2, auditID)
	}
}

// WP-2094 (Audit 2491.2): On an already-open PR with an active --review round,
// both `wp ship --review` and plain `wp ship` (ShipAuto) must route through
// reviewAgain / checkMarks rather than saying "under way" or bypassing the
// review hold and arming auto-merge unchecked.
func TestCLIReviewOnOpenPRCanReportMarksViaPlainOrReviewShip(t *testing.T) {
	for _, intent := range []string{ShipReview, ShipAuto} {
		t.Run("intent_"+intent, func(t *testing.T) {
			a, _, _ := firstEnv(t)
			_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

			ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
			cliID := "ag-openpr-report-" + intent
			sid := a.s.EnsureCLISession(a.ctx, ag, cliID, "laptop", "antigravity", "/work/app")
			if sid == 0 {
				t.Fatal("EnsureCLISession returned 0")
			}
			ag.Session = sid

			task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI open PR report " + intent, Agent: "google/antigravity"})
			if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
				t.Fatal(err)
			}
			branch := "wp-cli-openpr-report-" + intent
			opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Initial.",
				Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
				HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			})
			if err != nil || opened.Pull == nil {
				t.Fatalf("initial open = %+v, err=%v", opened, err)
			}
			res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Updated.",
				Issue: task.Key, For: task.Key, Review: ShipReview,
				HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			})
			if err != nil || res.Held == "" {
				t.Fatalf("ShipReview = %+v, err=%v", res, err)
			}
			a.tick(time.Second)
			var roundID, auditID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
				t.Fatal(err)
			}
			if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
				VALUES (?, 1, 'Missing nil check', 'internal/a.go', 1, 'high', 'Nil deref.')`, auditID); err != nil {
				t.Fatal(err)
			}
			a.tick(reviewAuditRecheck + time.Second)

			news, err := a.s.AwaitShipNews(a.ctx, ag, cliID, "laptop", task.Key, 50*time.Millisecond)
			if err != nil || news.Outcome != ShipNewsFindings {
				t.Fatalf("AwaitShipNews = %+v, err=%v", news, err)
			}
			if err := a.s.AckShipNews(a.ctx, ag, cliID, "laptop", task.Key, news.IDs); err != nil {
				t.Fatal(err)
			}
			if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
				IDs: []string{itoa64(auditID) + ".1"}, State: "rejected", Note: "guarded by caller",
			}); err != nil {
				t.Fatal(err)
			}

			// Report marks via intent (ShipReview or ShipAuto): must hold for
			// the marks check and request a check audit (not "under way" and
			// not returning Pull with no check!).
			res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: branch, Title: task.Title, Body: "Updated.",
				Issue: task.Key, For: task.Key, Review: intent,
				HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			})
			if err != nil || res2.Held == "" || res2.Pull != nil {
				t.Fatalf("report ship (%s) = %+v, err=%v; want held for marks check", intent, res2, err)
			}
			if strings.Contains(res2.Held, "under way") {
				t.Fatalf("report ship (%s) stuck on 'under way': %s", intent, res2.Held)
			}
			var checkID int64
			if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)+":check").Scan(&checkID); err != nil || checkID == 0 {
				t.Fatalf("report ship (%s) did not request marks check audit: id=%d err=%v", intent, checkID, err)
			}
		})
	}
}

// WP-2094 (Audit 2491.3): During failover on an already-open armed PR, auto-merge
// must be disarmed and the audit must be carried to the PR BEFORE the round ends
// (lifting reviewHold), so there is no window where an armed PR has neither hold.
func TestCLIReviewFailoverOnArmedOpenPRDisarmsAndCarriesBeforeEndingRound(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-openpr-order-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI open PR disarm order", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr-order", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-openpr-order", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 critical', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Critical bug', 'internal/a.go', 1, 'critical', 'Bad.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	// Observe the exact moment the round ends (EvWorkLog -> RoundSkipped/RoundFailed):
	// both disarm and audit carryover MUST already be committed!
	sawRoundEnd := false
	var armedWhenEnded *int64
	var carriedWhenEnded int64
	a.s.Hub.observe = func(e *Event) {
		if e.Kind == EvIssueWorkLog && e.New != RoundPending && e.New != RoundRunning {
			if id, ok := e.Data["entry"].(int64); ok && id == roundID {
				sawRoundEnd = true
				_ = a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedWhenEnded)
				_ = a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedWhenEnded)
			}
		}
	}
	defer func() { a.s.Hub.observe = nil }()

	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)
	if !sawRoundEnd {
		t.Fatalf("did not observe EvWorkLog ending round %d", roundID)
	}
	if armedWhenEnded != nil {
		t.Fatalf("PR %d was STILL ARMED at the moment round %d ended (reviewHold lifted before disarm)", prID, roundID)
	}
	if carriedWhenEnded != prID {
		t.Fatalf("audit %d had pr_id=%d at the moment round %d ended, want %d (reviewHold lifted before carry)", auditID, carriedWhenEnded, roundID, prID)
	}
}

// WP-2094 (Audit 2491.5): Having one finding already decided (e.g. dismissed on
// the web audit page or marked before delivery) must NOT disable 15-minute
// undelivered failover while review:<round> remains queued with no poller.
func TestCLIReviewUndeliveredWithOneFindingDecidedStillFailsOver(t *testing.T) {
	a, g, _, _, _, auditID := cliReviewEnv(t, "ag-partial-decided-1")
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 2, 'Second finding', 'internal/core/client.go', 99, 'high', 'Also broken.')`, auditID); err != nil {
		t.Fatal(err)
	}
	// Person dismisses finding 1 on the audit page while review:<round> stays
	// queued and un-acked for the CLI session.
	if _, err := a.s.MarkAuditFindings(a.ctx, a.admin, MarkFindings{
		IDs: []string{itoa64(auditID) + ".1"}, State: "rejected", Note: "person dismissed",
	}); err != nil {
		t.Fatal(err)
	}

	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("created %d PRs with 1 finding already decided, want 1", len(created))
	}
}

// WP-2094 (Audit 2491.6): When a CLI session reads and marks all findings
// outside the queue (without acking review:<round>) and then runs wp ship
// (which starts the marks check), review:<round> must be marked delivered so
// the next AwaitShipNews does not immediately return the stale review prompt.
func TestCLIReviewMarkedOutsideQueueDoesNotReturnStalePromptOnNextWait(t *testing.T) {
	a, _, ag, task, _, auditID := cliReviewEnv(t, "ag-outside-queue-1")

	if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
		IDs: []string{itoa64(auditID) + ".1"}, State: "fixed", Note: "fixed it",
	}); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, err=%v", res, err)
	}

	news, err := a.s.AwaitShipNews(a.ctx, ag, "ag-outside-queue-1", "laptop", task.Key, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if news.Outcome != ShipNewsWaiting {
		t.Fatalf("AwaitShipNews after marking outside queue returned outcome=%q (text=%q), want %q", news.Outcome, news.Text, ShipNewsWaiting)
	}
}

// WP-2094 (Audit 2502.1): If DisarmMerge fails during failover on an armed
// open PR, shipRecord must NOT end the round (which would lift reviewHold
// while the PR is still armed); it must keep the round Running and retry once
// disarm succeeds.
func TestCLIReviewFailoverFailedDisarmKeepsRoundRunningAndReviewHold(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-disarm-fail-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI disarm fail fail-closed", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-disarm-fail", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-disarm-fail", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 critical', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Critical bug', 'internal/a.go', 1, 'critical', 'Bad.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	// Force DisarmMerge to fail transiently.
	if _, err := a.s.db.W.Exec(`CREATE TRIGGER fail_pr_disarm BEFORE UPDATE ON pull_requests WHEN OLD.armed_at IS NOT NULL AND NEW.armed_at IS NULL BEGIN SELECT RAISE(ABORT, 'disarm blocked'); END`); err != nil {
		t.Fatal(err)
	}

	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)

	// Because disarm failed, the round must stay Running (keeping reviewHold
	// active while the PR is still armed).
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("round state after failed disarm = %q, want %q (must keep reviewHold active)", state, RoundRunning)
	}

	// Drop the trigger and tick past backoff: retry succeeds, disarms the PR,
	// carries the audit, and ends the round Skipped.
	if _, err := a.s.db.W.Exec(`DROP TRIGGER fail_pr_disarm`); err != nil {
		t.Fatal(err)
	}
	a.tick(5 * time.Minute)
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("PR %d remained armed after retry succeeded", prID)
	}
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundSkipped {
		t.Fatalf("round state after retry succeeded = %q, want %q", state, RoundSkipped)
	}
}

// WP-2094 (Audit 2511.1): When a CLI session ends (SessionEnd) or moves on to
// another task while its --review round on an armed open PR is still Running
// (and the task is still claimed by that agent), Waypoint must keep reviewHold
// active until it disarms auto-merge and carries the audit to the PR.
func TestCLIReviewOnOpenPRSessionEndOrMovedOnDisarmsAndCarries(t *testing.T) {
	setup := func(t *testing.T, cliID, branch string) (*apEnv, *Actor, *IssueDetail, int64, int64, int64) {
		t.Helper()
		a, _, _ := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, cliID, "laptop", "antigravity", "/work/app")
		if sid == 0 {
			t.Fatal("EnsureCLISession returned 0")
		}
		ag.Session = sid
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI open PR abandon " + cliID, Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Initial.",
			Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || opened.Pull == nil {
			t.Fatalf("initial open = %+v, err=%v", opened, err)
		}
		prID := opened.Pull.ID
		if _, err := a.s.db.W.Exec(`UPDATE external_links SET kind = 'pull', repo = ?, number = ? WHERE issue_id = ?`, opened.Pull.Repo, opened.Pull.Number, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
			t.Fatal(err)
		}
		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Updated.",
			Issue: task.Key, For: task.Key, Review: ShipReview,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || res.Held == "" {
			t.Fatalf("ShipReview = %+v, err=%v", res, err)
		}
		a.tick(time.Second)
		var roundID, auditID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
			t.Fatal(err)
		}
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 critical', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
			VALUES (?, 1, 'Critical leak', 'internal/a.go', 1, 'critical', 'Bad.')`, auditID); err != nil {
			t.Fatal(err)
		}
		a.tick(reviewAuditRecheck + time.Second)
		return a, ag, task, prID, roundID, auditID
	}

	t.Run("session_end", func(t *testing.T) {
		a, ag, _, prID, _, auditID := setup(t, "ag-openpr-end-1", "wp-cli-openpr-end")
		if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			SessionID: "ag-openpr-end-1", Machine: "laptop", CLI: "antigravity", Cwd: "/work/app", Event: "SessionEnd",
		}}); err != nil {
			t.Fatal(err)
		}
		pr, err := a.s.prByID(a.ctx, a.s.db.R, prID)
		if err != nil {
			t.Fatal(err)
		}
		// Immediately after SessionEnd, before failover runs, reviewHold must
		// still hold the armed PR (or it must already be disarmed).
		if pr.ArmedAt != nil {
			if why, _, herr := a.s.reviewHold(a.ctx, pr); herr != nil || why == "" {
				t.Fatalf("after SessionEnd, armed PR %d lost reviewHold before disarm (why=%q err=%v)", prID, why, herr)
			}
		}
		a.tick(time.Minute)
		var armedAt *int64
		if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("PR %d remained armed after SessionEnd", prID)
		}
		var carriedPR int64
		if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
			t.Fatal(err)
		}
		if carriedPR != prID {
			t.Fatalf("audit %d pr_id = %d after SessionEnd, want %d", auditID, carriedPR, prID)
		}
	})

	t.Run("moved_on_to_other_task", func(t *testing.T) {
		a, ag, _, prID, _, auditID := setup(t, "ag-openpr-move-1", "wp-cli-openpr-move")
		other := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other task", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, other.Key, ""); err != nil {
			t.Fatal(err)
		}
		a.tick(4 * time.Minute)
		var armedAt *int64
		if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("PR %d remained armed after session moved to another task", prID)
		}
		var carriedPR int64
		if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
			t.Fatal(err)
		}
		if carriedPR != prID {
			t.Fatalf("audit %d pr_id = %d after move-on, want %d", auditID, carriedPR, prID)
		}
	})
}

// WP-2094 (Audit 2511.2): reviewHold on a Running round must stay active for
// the full reviewRunMax+autopilotNothingRetry window (not expire at 2h while
// failover doesn't disarm until 3h05m).
func TestCLIReviewHoldCoversFullRunningFailoverWindow(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-hold-window-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI hold window", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-hold-window", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.db.W.Exec(`UPDATE external_links SET kind = 'pull', repo = ?, number = ? WHERE issue_id = ?`, opened.Pull.Repo, opened.Pull.Number, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-hold-window", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Bug', 'internal/a.go', 1, 'high', 'Broken.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	news, err := a.s.AwaitShipNews(a.ctx, ag, "ag-hold-window-1", "laptop", task.Key, 50*time.Millisecond)
	if err != nil || news.Outcome != ShipNewsFindings {
		t.Fatalf("AwaitShipNews = %+v, err=%v", news, err)
	}
	if err := a.s.AckShipNews(a.ctx, ag, "ag-hold-window-1", "laptop", task.Key, news.IDs); err != nil {
		t.Fatal(err)
	}

	// Advance 2h05m (past the old 2h reviewHoldRunning, still before 3h05m failover).
	a.tick(2*time.Hour + 5*time.Minute)
	pr, err := a.s.prByID(a.ctx, a.s.db.R, prID)
	if err != nil {
		t.Fatal(err)
	}
	why, _, err := a.s.reviewHold(a.ctx, pr)
	if err != nil || why == "" {
		t.Fatalf("at 2h05m while round is still Running, reviewHold = (%q, err=%v), want non-empty hold", why, err)
	}
}

// WP-2094 (Audit 2511.3): If failover opens a brand-new PR and carryAuditsErr
// fails so shipRecord retries, the retry must NOT treat the failover-opened PR
// as PROpen -> doFinish -> shipReviewed (which would arm the PR!).
func TestCLIReviewFailoverRetryOnNewlyOpenedPRStaysUnarmed(t *testing.T) {
	a, g, _, _, roundID, auditID := cliReviewEnv(t, "ag-retry-newpr-1")

	if _, err := a.s.db.W.Exec(`CREATE TRIGGER fail_newpr_carry BEFORE UPDATE ON code_audits WHEN NEW.pr_id IS NOT NULL BEGIN SELECT RAISE(ABORT, 'carry blocked'); END`); err != nil {
		t.Fatal(err)
	}
	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)

	// PR was opened unarmed, but carry failed so the round stays Running.
	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("expected 1 PR opened, got %d", len(created))
	}
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("round state after failed carry = %q, want %q", state, RoundRunning)
	}

	// Drop the trigger and tick past backoff: retry must carry the audit and
	// leave the PR UNARMED (not take doFinish/shipReviewed and arm it!).
	if _, err := a.s.db.W.Exec(`DROP TRIGGER fail_newpr_carry`); err != nil {
		t.Fatal(err)
	}
	a.tick(5 * time.Minute)

	var prID int64
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT id, armed_at FROM pull_requests WHERE head_ref = 'wp-cli-failover' ORDER BY id DESC LIMIT 1`).Scan(&prID, &armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("failover-opened PR %d was ARMED on retry, want unarmed", prID)
	}
	var carriedPR int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR != prID {
		t.Fatalf("audit %d pr_id = %d after retry, want %d", auditID, carriedPR, prID)
	}
}

// WP-2094 (Audit 2511.4): Running plain wp ship after an undelivered failover
// opened the PR unarmed with undecided carried findings must hold and show the
// findings rather than returning open=true and letting the CLI arm the PR.
func TestCLIReviewPlainShipAfterFailoverHoldsWithFindingsAndDoesNotArm(t *testing.T) {
	a, _, ag, task, _, auditID := cliReviewEnv(t, "ag-post-failover-1")

	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)

	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == "" || res.Pull != nil || !strings.Contains(res.Held, "Unhandled nil response") || !strings.Contains(res.Held, "--skip-review") || strings.Contains(res.Held, "--pr") {
		t.Fatalf("plain wp ship after failover with undecided findings = %+v; want held listing finding and --skip-review", res)
	}

	// Advised --skip-review override bypasses the failover hold as documented (Audit 2523.1).
	resSkip, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "arming explicitly",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || resSkip.Held != "" || resSkip.Pull == nil {
		t.Fatalf("ShipSkip after failover = %+v, err=%v; want open PR", resSkip, err)
	}

	// Once the finding is marked, plain wp ship proceeds normally.
	if _, err := a.s.MarkAuditFindings(a.ctx, ag, MarkFindings{
		IDs: []string{itoa64(auditID) + ".1"}, State: "fixed", Note: "fixed it",
	}); err != nil {
		t.Fatal(err)
	}
	res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res2.Held != "" || res2.Pull == nil {
		t.Fatalf("plain wp ship after marking carried findings = %+v, err=%v; want open PR", res2, err)
	}
}

// WP-2094 (Audit 2511.5): Plain wp ship (ShipAuto) on an already-open PR with
// no active review round and no open run must NOT claim the task, open a new
// agent_run, or change its status.
func TestPlainShipOnExistingPRWithNoActiveReviewDoesNotClaimOrOpenRun(t *testing.T) {
	a, _, _ := firstEnv(t)
	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Existing PR no claim", Agent: "claude"})
	if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, a.ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-existing-noclaim", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	if _, err := a.s.AgentRelease(a.ctx, a.ag, task.Key, ReleaseInput{Comment: "done for now"}); err != nil {
		t.Fatal(err)
	}
	var runsBefore int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM agent_runs WHERE issue_id = ?`, task.ID).Scan(&runsBefore); err != nil {
		t.Fatal(err)
	}

	res, err := a.s.OpenPullRequest(a.ctx, a.ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-existing-noclaim", Title: task.Title, Body: "Pushed.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held != "" || res.Pull == nil {
		t.Fatalf("ShipAuto on existing PR with no active review = %+v, err=%v", res, err)
	}
	var claimedBy string
	var runsAfter int
	if err := a.s.db.R.QueryRow(`SELECT coalesce(claimed_by, '') FROM issues WHERE id = ?`, task.ID).Scan(&claimedBy); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM agent_runs WHERE issue_id = ?`, task.ID).Scan(&runsAfter); err != nil {
		t.Fatal(err)
	}
	if claimedBy != "" {
		t.Fatalf("plain ShipAuto on existing PR claimed task as %q, want unclaimed", claimedBy)
	}
	if runsAfter != runsBefore {
		t.Fatalf("plain ShipAuto on existing PR opened a new run (%d -> %d)", runsBefore, runsAfter)
	}
}

// WP-2094 (Audit 2527.1): When the round's first audit failed/slowed (setting
// audit_note) and the fallback reviewer audit (review-round:<id>:sonnet)
// produced findings, undelivered failover must carry the :sonnet reviewer audit
// to the PR review gate, and a later plain wp ship must hold on its findings.
func TestCLIReviewFailoverCarriesSonnetReviewerAuditAndHoldsPlainShip(t *testing.T) {
	a, g, ag, task, roundID, firstAuditID := cliReviewEnv(t, "ag-sonnet-carry-1")

	now := a.s.nowMS()
	// Mark the first audit failed with audit_note set, and insert the finished
	// review-round:<id>:sonnet reviewer audit with a critical finding.
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'failed', finished_at = ? WHERE id = ?`, now, firstAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_note = 'first audit failed' WHERE id = ?`, roundID); err != nil {
		t.Fatal(err)
	}
	resAud, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, owner_id, instructions, status, purpose, request_key, model, summary, created_at, finished_at)
		VALUES (?, 1, 'acme/app', 'branch', 'wp-cli-failover', 'main', ?, 'review', 'done', ?, ?, 'claude/sonnet', 'Found 1 critical', ?, ?)`,
		a.p.ID, a.admin.User.ID, AuditReview, "review-round:"+itoa64(roundID)+":sonnet", now, now)
	if err != nil {
		t.Fatal(err)
	}
	sonnetAuditID, err := resAud.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Sonnet critical bug', 'internal/core/review.go', 77, 'critical', 'Critical defect.')`, sonnetAuditID); err != nil {
		t.Fatal(err)
	}

	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("expected 1 failover PR, got %d", len(created))
	}
	var prID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE head_ref = 'wp-cli-failover' ORDER BY id DESC LIMIT 1`).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	var carriedPR int64
	var purpose string
	if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0), purpose FROM code_audits WHERE id = ?`, sonnetAuditID).Scan(&carriedPR, &purpose); err != nil {
		t.Fatal(err)
	}
	if carriedPR != prID || purpose != "" {
		t.Fatalf("sonnet reviewer audit %d = (pr_id=%d, purpose=%q), want (pr_id=%d, purpose=\"\")", sonnetAuditID, carriedPR, purpose, prID)
	}

	// Plain wp ship after failover must hold and show the Sonnet reviewer's finding.
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == "" || res.Pull != nil || !strings.Contains(res.Held, "Sonnet critical bug") {
		t.Fatalf("plain wp ship after sonnet failover = %+v; want held listing 'Sonnet critical bug'", res)
	}
}

// WP-2094 (Audit 2527.2): Even when autopilot Review is off by default, plain
// wp ship (ShipAuto) on an open PR with an active --review round must still go
// through the active review gate instead of bypassing it and arming the PR.
func TestCLIReviewPlainShipOnOpenPRStillHoldsWhenReviewsOffByDefault(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
		Merge:  true,
		Limits: AutopilotLimits{Review: ptrOf(false)},
	}); err != nil {
		t.Fatal(err)
	}

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-revoff-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI review off default", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-revoff", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-revoff", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Hidden defect', 'internal/a.go', 1, 'high', 'Broken.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-revoff", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Held == "" || res2.Pull != nil || !strings.Contains(res2.Held, "Hidden defect") {
		t.Fatalf("plain ShipAuto with Review=false and active --review round = %+v; want held listing 'Hidden defect'", res2)
	}
}

// WP-2094 (Audit 2527.3): When a CLI session ends or moves on to another task
// while its --review round on an armed open PR is still Pending (audit still
// running), Waypoint must keep reviewHold active until it disarms the PR.
func TestCLIReviewPendingOnOpenPRSessionEndOrMovedOnDisarmsPR(t *testing.T) {
	setup := func(t *testing.T, cliID, branch string) (*apEnv, *Actor, *IssueDetail, int64) {
		t.Helper()
		a, _, _ := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, cliID, "laptop", "antigravity", "/work/app")
		if sid == 0 {
			t.Fatal("EnsureCLISession returned 0")
		}
		ag.Session = sid
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI pending abandon " + cliID, Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Initial.",
			Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || opened.Pull == nil {
			t.Fatalf("initial open = %+v, err=%v", opened, err)
		}
		prID := opened.Pull.ID
		if _, err := a.s.db.W.Exec(`UPDATE external_links SET kind = 'pull', repo = ?, number = ? WHERE issue_id = ?`, opened.Pull.Repo, opened.Pull.Number, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
			t.Fatal(err)
		}
		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Updated.",
			Issue: task.Key, For: task.Key, Review: ShipReview,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || res.Held == "" {
			t.Fatalf("ShipReview = %+v, err=%v", res, err)
		}
		// Tick 1s so audit is queued/running while round stays RoundPending.
		a.tick(time.Second)
		return a, ag, task, prID
	}

	t.Run("session_end", func(t *testing.T) {
		a, ag, _, prID := setup(t, "ag-pend-end-1", "wp-cli-pend-end")
		if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			SessionID: "ag-pend-end-1", Machine: "laptop", CLI: "antigravity", Cwd: "/work/app", Event: "SessionEnd",
		}}); err != nil {
			t.Fatal(err)
		}
		pr, err := a.s.prByID(a.ctx, a.s.db.R, prID)
		if err != nil {
			t.Fatal(err)
		}
		if pr.ArmedAt != nil {
			if why, _, herr := a.s.reviewHold(a.ctx, pr); herr != nil || why == "" {
				t.Fatalf("after SessionEnd on Pending round, armed PR %d lost reviewHold before disarm", prID)
			}
		}
		a.tick(time.Minute)
		var armedAt *int64
		if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("PR %d remained armed after SessionEnd on Pending round", prID)
		}
	})

	t.Run("moved_on", func(t *testing.T) {
		a, ag, _, prID := setup(t, "ag-pend-move-1", "wp-cli-pend-move")
		other := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other task", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, other.Key, ""); err != nil {
			t.Fatal(err)
		}
		a.tick(4 * time.Minute)
		var armedAt *int64
		if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if armedAt != nil {
			t.Fatalf("PR %d remained armed after moving on during Pending round", prID)
		}
	})
}

// WP-2094 (Audit 2527.4): After a no-audit-runner failover leaves the round
// Failed and opens the PR unarmed, a later plain wp ship must hold rather than
// silently arming the unreviewed PR.
func TestCLIReviewNoRunnerFailoverHoldsLaterPlainShip(t *testing.T) {
	a, _, g := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-norunner-hold-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI no-runner hold", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-norunner-hold", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, err=%v", res, err)
	}
	// Take the audit runner offline and advance past heldNoRunnerWait without
	// reviving runners (a.tick updates runners.last_seen_at).
	a.s.Wait()
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = 0`); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(heldNoRunnerWait + 2*time.Minute))
	a.s.RunAutopilot(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("expected 1 PR opened on no-runner failover, got %d", len(created))
	}

	res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-norunner-hold", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Held == "" || res2.Pull != nil {
		t.Fatalf("plain ShipAuto after no-runner failover = %+v; want held", res2)
	}
}

// WP-2094 (Audit 2527.5): No-runner failover on an already-open armed PR must
// disarm auto-merge BEFORE marking the Pending round Failed (lifting reviewHold),
// and keep the round Pending if disarm fails.
func TestCLIReviewNoRunnerFailoverOnArmedOpenPRDisarmsBeforeEndingRound(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-norunner-arm-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "CLI no-runner armed PR", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-norunner-arm", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.db.W.Exec(`UPDATE external_links SET kind = 'pull', repo = ?, number = ? WHERE issue_id = ?`, opened.Pull.Repo, opened.Pull.Number, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-norunner-arm", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	var roundID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}

	// Take audit runner offline and block disarm transiently (don't call a.tick,
	// which refreshes runners.last_seen_at).
	a.s.Wait()
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = 0`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`CREATE TRIGGER fail_norunner_disarm BEFORE UPDATE ON pull_requests WHEN OLD.armed_at IS NOT NULL AND NEW.armed_at IS NULL BEGIN SELECT RAISE(ABORT, 'disarm blocked'); END`); err != nil {
		t.Fatal(err)
	}

	a.setClock(a.clockNow().Add(heldNoRunnerWait + 2*time.Minute))
	a.s.RunAutopilot(a.ctx)
	a.s.Wait()

	// Because disarm failed, the Pending round must stay Pending so reviewHold
	// stays active while the PR is still armed.
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundPending {
		t.Fatalf("round state after failed no-runner disarm = %q, want %q", state, RoundPending)
	}

	// Drop trigger and advance clock past retry without reviving runners:
	// PR disarms and round ends.
	if _, err := a.s.db.W.Exec(`DROP TRIGGER fail_norunner_disarm`); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(5 * time.Minute))
	a.s.RunAutopilot(a.ctx)
	a.s.Wait()
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("PR %d remained armed after no-runner disarm retry", prID)
	}
}

// WP-2094 (Audit 2539.1): wp ship --review on an already-open PR must still
// hold on an active Pending/Running review round or an existing failover hold
// even when no audit runner is currently online (g.no != ""), rather than
// returning open=true and letting the CLI arm auto-merge.
func TestCLIReviewShipReviewOnOpenPRStillHoldsWhenNoRunnerOnline(t *testing.T) {
	t.Run("active_running_round", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, "ag-rev-norun-1", "laptop", "antigravity", "/work/app")
		if sid == 0 {
			t.Fatal("EnsureCLISession returned 0")
		}
		ag.Session = sid

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "ShipReview active hold", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-cli-rev-norun", Title: task.Title, Body: "Initial.",
			Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || opened.Pull == nil {
			t.Fatalf("initial open = %+v, err=%v", opened, err)
		}
		if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-cli-rev-norun", Title: task.Title, Body: "Updated.",
			Issue: task.Key, For: task.Key, Review: ShipReview,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		}); err != nil || res.Held == "" {
			t.Fatalf("ShipReview = %+v, err=%v", res, err)
		}
		a.tick(time.Second)
		var roundID, auditID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
			t.Fatal(err)
		}
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 high', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
			VALUES (?, 1, 'Runner offline finding', 'internal/a.go', 9, 'high', 'Must hold.')`, auditID); err != nil {
			t.Fatal(err)
		}
		a.tick(reviewAuditRecheck + time.Second)

		// Take audit runner offline and call OpenPullRequest with Review=ShipReview.
		if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = 0`); err != nil {
			t.Fatal(err)
		}
		res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-cli-rev-norun", Title: task.Title, Body: "Updated.",
			Issue: task.Key, For: task.Key, Review: ShipReview,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res2.Held == "" || res2.Pull != nil || !strings.Contains(res2.Held, "Runner offline finding") {
			t.Fatalf("ShipReview with active round and no runner = %+v; want held listing 'Runner offline finding'", res2)
		}
	})

	t.Run("after_norunner_failover", func(t *testing.T) {
		a, _, g := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, "ag-rev-failover-1", "laptop", "antigravity", "/work/app")
		if sid == 0 {
			t.Fatal("EnsureCLISession returned 0")
		}
		ag.Session = sid

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "ShipReview after failover", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-cli-rev-failover", Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		}); err != nil || res.Held == "" {
			t.Fatalf("OpenPullRequest = %+v, err=%v", res, err)
		}
		a.s.Wait()
		if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = 0`); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(heldNoRunnerWait + 2*time.Minute))
		a.s.RunAutopilot(a.ctx)
		a.s.Wait()
		if created, _, _, _ := g.snapshot(); len(created) != 1 {
			t.Fatalf("expected 1 failover PR, got %d", len(created))
		}

		// Audit runner is still offline; following the hold's advice (`wp ship --review`)
		// must still hold instead of returning open=true and arming the unreviewed PR.
		res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-cli-rev-failover", Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Review: ShipReview, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res2.Held == "" || res2.Pull != nil {
			t.Fatalf("ShipReview after no-runner failover with runner offline = %+v; want held", res2)
		}
	})
}

// WP-2094 (Audit 2539.2): When a moved-on Pending existing-PR release is backed
// off (before_pr.ship_err set and ship_next in the future), advanceStep must NOT
// treat shipOwed's (zero, nil) return as success and stop the step ("moved"),
// which would skip the Pending round and drop reviewHold while the PR is armed.
func TestCLIReviewMovedOnPendingOpenPRBackoffDoesNotSkipRound(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-backoff-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Moved-on backoff", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-backoff", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.db.W.Exec(`UPDATE external_links SET kind = 'pull', repo = ?, number = ? WHERE issue_id = ?`, opened.Pull.Repo, opened.Pull.Number, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-backoff", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)

	var roundID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	other := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other task", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, other.Key, ""); err != nil {
		t.Fatal(err)
	}

	// Simulate an earlier failed release attempt that backed off ship_next 10m
	// beyond the upcoming tick.
	future := a.clockNow().Add(15 * time.Minute).UnixMilli()
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_err', 'disarm blocked', '$.ship_next', ?) WHERE id = ?`, future, roundID); err != nil {
		t.Fatal(err)
	}

	a.tick(4 * time.Minute)

	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundPending {
		t.Fatalf("round state during backoff = %q, want %q", state, RoundPending)
	}
	pr, err := a.s.prByID(a.ctx, a.s.db.R, prID)
	if err != nil {
		t.Fatal(err)
	}
	if pr.ArmedAt == nil {
		t.Fatalf("PR %d unexpectedly disarmed while backed off", prID)
	}
	if why, _, herr := a.s.reviewHold(a.ctx, pr); herr != nil || why == "" {
		t.Fatalf("reviewHold dropped during backoff (why=%q err=%v)", why, herr)
	}
}

// WP-2094 (Audit 2539.3): After /clear or a same-agent successor taking the
// task, the old session's open-PR review round must NOT release onto the
// successor's open run and end its run or clear its claim.
func TestCLIReviewClearOrSameAgentTakeDoesNotReleaseOpenPRRound(t *testing.T) {
	setup := func(t *testing.T, extID, branch string) (*apEnv, *Actor, *IssueDetail, int64) {
		t.Helper()
		a, _, _ := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, extID, "laptop", "antigravity", "/work/app")
		if sid == 0 {
			t.Fatal("EnsureCLISession returned 0")
		}
		ag.Session = sid

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Clear handoff", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Initial.",
			Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || opened.Pull == nil {
			t.Fatalf("initial open = %+v, err=%v", opened, err)
		}
		prID := opened.Pull.ID
		if _, err := a.s.db.W.Exec(`UPDATE external_links SET kind = 'pull', repo = ?, number = ? WHERE issue_id = ?`, opened.Pull.Repo, opened.Pull.Number, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
			t.Fatal(err)
		}
		if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: branch, Title: task.Title, Body: "Updated.",
			Issue: task.Key, For: task.Key, Review: ShipReview,
			HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		}); err != nil || res.Held == "" {
			t.Fatalf("ShipReview = %+v, err=%v", res, err)
		}
		a.tick(time.Second)
		var roundID, auditID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
			t.Fatal(err)
		}
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
			VALUES (?, 1, 'Bug', 'internal/a.go', 1, 'high', 'Broken.')`, auditID); err != nil {
			t.Fatal(err)
		}
		a.tick(reviewAuditRecheck + time.Second)
		return a, ag, task, prID
	}

	t.Run("clear_handoff", func(t *testing.T) {
		a, ag, task, _ := setup(t, "ag-clear-a", "wp-cli-clear")
		if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			SessionID: "ag-clear-a", Machine: "laptop", CLI: "antigravity", Cwd: "/work/app", Event: "SessionEnd", EndReason: "clear",
		}}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			SessionID: "ag-clear-b", Machine: "laptop", CLI: "antigravity", Cwd: "/work/app", Event: "SessionStart", Source: "clear",
		}}); err != nil {
			t.Fatal(err)
		}
		a.s.shipSettledRounds(a.ctx)
		a.s.Wait()

		var openRuns int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, task.ID).Scan(&openRuns); err != nil {
			t.Fatal(err)
		}
		if openRuns == 0 {
			t.Fatal("successor session's run after /clear was ended by old round release")
		}
		var claimedBy string
		if err := a.s.db.R.QueryRow(`SELECT coalesce(claimed_by, '') FROM issues WHERE id = ?`, task.ID).Scan(&claimedBy); err != nil {
			t.Fatal(err)
		}
		if claimedBy != "google/antigravity" {
			t.Fatalf("claimed_by after /clear = %q, want google/antigravity", claimedBy)
		}
	})

	t.Run("same_agent_take", func(t *testing.T) {
		a, ag, task, _ := setup(t, "ag-take-a", "wp-cli-take")
		if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			SessionID: "ag-take-a", Machine: "laptop", CLI: "antigravity", Cwd: "/work/app", Event: "SessionEnd",
		}}); err != nil {
			t.Fatal(err)
		}
		agB := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sidB := a.s.EnsureCLISession(a.ctx, agB, "ag-take-b", "laptop", "antigravity", "/work/app")
		if sidB == 0 {
			t.Fatal("EnsureCLISession B returned 0")
		}
		agB.Session = sidB
		if _, err := a.s.AgentTake(a.ctx, agB, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		a.s.shipSettledRounds(a.ctx)
		a.s.Wait()

		var openRuns int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, task.ID).Scan(&openRuns); err != nil {
			t.Fatal(err)
		}
		if openRuns == 0 {
			t.Fatal("same-agent successor session's run was ended by old round release")
		}
		var claimedBy string
		if err := a.s.db.R.QueryRow(`SELECT coalesce(claimed_by, '') FROM issues WHERE id = ?`, task.ID).Scan(&claimedBy); err != nil {
			t.Fatal(err)
		}
		if claimedBy != "google/antigravity" {
			t.Fatalf("claimed_by after same-agent take = %q, want google/antigravity", claimedBy)
		}
	})
}

// WP-2094 (Audit 2539.4): A RoundDone review round on an already-open PR (e.g.
// after a Stop hook turned Running -> Done with undecided findings) must still
// go through reviewAgain/checkMarks on plain wp ship instead of bypassing it.
func TestCLIReviewDoneRoundOnOpenPRStillHoldsPlainShip(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-done-hold-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Done round hold", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-done-hold", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-done-hold", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 high', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Undecided after stop', 'internal/a.go', 12, 'high', 'Still open.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	// Deliver findings via AwaitShipNews + AckShipNews, then send Stop so
	// roundAtStop transitions Running -> Done while the finding is undecided.
	news, err := a.s.AwaitShipNews(a.ctx, ag, "ag-done-hold-1", "laptop", task.Key, 50*time.Millisecond)
	if err != nil || news.Outcome != ShipNewsFindings {
		t.Fatalf("AwaitShipNews = %+v, err=%v", news, err)
	}
	if err := a.s.AckShipNews(a.ctx, ag, "ag-done-hold-1", "laptop", task.Key, news.IDs); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
		SessionID: "ag-done-hold-1", Machine: "laptop", CLI: "antigravity", Cwd: "/work/app", Event: "Stop",
		LastMessage: "Stopped before deciding.",
	}}); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundDone {
		t.Fatalf("round state after Stop = %q, want %q", state, RoundDone)
	}

	res2, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-done-hold", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Held == "" || res2.Pull != nil || !strings.Contains(res2.Held, "Undecided after stop") {
		t.Fatalf("plain ShipAuto on Done round with undecided finding = %+v; want held listing 'Undecided after stop'", res2)
	}
}

// WP-2094 (Audit 2539.5): When no-runner failover disarms an armed open PR
// before releasing the round (or on a retry after a failed carry), the notice
// to the person must say it disarmed the PR rather than "wasn't armed".
func TestCLIReviewNoRunnerFailoverReportsDisarmedWhenPRWasArmed(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-disarm-msg-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Disarm notice text", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-disarm-msg", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.db.W.Exec(`UPDATE external_links SET kind = 'pull', repo = ?, number = ? WHERE issue_id = ?`, opened.Pull.Repo, opened.Pull.Number, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-disarm-msg", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}

	a.s.Wait()
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = 0`); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(heldNoRunnerWait + 2*time.Minute))
	a.s.RunAutopilot(a.ctx)
	a.s.Wait()

	var body string
	if err := a.s.db.R.QueryRow(`SELECT body FROM notifications WHERE user_id = ? ORDER BY id DESC LIMIT 1`, a.admin.User.ID).Scan(&body); err != nil {
		t.Fatalf("read notification: %v", err)
	}
	if !strings.Contains(body, "disarmed") || strings.Contains(body, "wasn't armed") {
		t.Fatalf("notification body = %q; want 'disarmed' and not \"wasn't armed\"", body)
	}
}

// WP-2094 (Audit 2551.1): Review failover on an armed existing PR scheduled
// with --draft must still disarm auto-merge before lifting reviewHold.
func TestCLIReviewFailoverWithDraftFlagStillDisarmsArmedOpenPR(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-draft-disarm-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Draft disarm", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-draft-disarm", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.db.W.Exec(`UPDATE external_links SET kind = 'pull', repo = ?, number = ? WHERE issue_id = ?`, opened.Pull.Repo, opened.Pull.Number, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-draft-disarm", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview, Draft: true,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ShipReview with Draft=true = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 high', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Draft bug', 'internal/a.go', 1, 'high', 'Bad.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)
	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)

	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("PR %d remained armed after --draft --review failover", prID)
	}
}

// WP-2094 (Audit 2551.2): When an external PR is opened for a non-Existing
// round with a queued CLI review message, Waypoint's doFinish ship must finish
// the round cleanly without hitting the existing-PR review gate, consuming the
// queued review message via 'ship', or failing with a hold error.
func TestCLIReviewExternallyOpenedPRFinishesWithoutConsumingQueuedReview(t *testing.T) {
	a, _, ag, task, roundID, _ := cliReviewEnv(t, "ag-ext-pr-1")
	now := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, url, head_ref, base_ref, head_sha, created_at, updated_at)
		VALUES (1, 'acme/app', 77, 'External PR', 'open', 'https://git.example/acme/app/pulls/77', 'wp-cli-failover', 'main', ?, ?, ?)`,
		shippedHead, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO external_links(issue_id, kind, url, repo, number, created_at)
		VALUES (?, 'pull', 'https://git.example/acme/app/pulls/77', 'acme/app', 77, ?)`, task.ID, now); err != nil {
		t.Fatal(err)
	}

	a.tick(reviewAuditRecheck + time.Second)

	var shipErr string
	if err := a.s.db.R.QueryRow(`SELECT coalesce(json_extract(before_pr, '$.ship_err'), '') FROM work_log WHERE id = ?`, roundID).Scan(&shipErr); err != nil {
		t.Fatal(err)
	}
	if shipErr != "" {
		t.Fatalf("doFinish on externally opened PR recorded ship_err = %q, want empty", shipErr)
	}
	var msgState, via string
	if err := a.s.db.R.QueryRow(`SELECT state, coalesce(via, '') FROM session_messages WHERE session_id = ? AND step_key = ?`, ag.Session, "review:"+itoa64(roundID)).Scan(&msgState, &via); err != nil {
		t.Fatal(err)
	}
	if msgState == "delivered" && via == "ship" {
		t.Fatalf("server-side doFinish consumed queued review message via 'ship'")
	}
}

// WP-2094 (Audit 2551.3): On a reused branch with an older merged/closed PR
// whose updated_at bumps after a --review round starts on the current open PR,
// decideRound must NOT return doSettle while the current PR is still open.
func TestCLIReviewReusedBranchOldMergedPRDoesNotSettleActiveOpenPRRound(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-reuse-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Reused branch PR", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	oldAt := a.s.nowMS() - int64(time.Hour/time.Millisecond)
	if _, err := a.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, state, url, head_ref, base_ref, head_sha, created_at, updated_at)
		VALUES (1, 'acme/app', 12, 'Old merged PR', 'merged', 'https://git.example/acme/app/pulls/12', 'wp-cli-reuse', 'main', ?, ?, ?)`,
		shippedHead, oldAt, oldAt); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-reuse", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-reuse", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	var roundID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	// Bump old merged PR's updated_at past round creation.
	if _, err := a.s.db.W.Exec(`UPDATE pull_requests SET updated_at = ? WHERE number = 12`, a.s.nowMS()+1000); err != nil {
		t.Fatal(err)
	}

	in, err := a.s.roundInOf(a.ctx, roundID)
	if err != nil {
		t.Fatal(err)
	}
	if out := decideRound(in); out.Do == doSettle {
		t.Fatalf("decideRound returned doSettle (%q) while current PR is open on reused branch", out.Why)
	}
}

// WP-2094 (Audits 2551.5, 2551.6, 2551.7): On a failover-opened unarmed PR:
// - legacy Review="" returns an error when held (matching the new-PR branch),
// - Review=ShipPR ("pr") holds just like ShipAuto, and
// - Review=ShipReview with no runner online includes the g.no reason in Held.
func TestCLIReviewExistingPRLegacyEmptyShipPRAndShipReviewReason(t *testing.T) {
	a, _, g := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-intents-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Existing PR intents", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-intents", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("OpenPullRequest = %+v, err=%v", res, err)
	}
	a.s.Wait()
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = 0`); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(heldNoRunnerWait + 2*time.Minute))
	a.s.RunAutopilot(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("expected 1 failover PR, got %d", len(created))
	}

	// 2551.5: Review="" must return an error when held on an existing PR.
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-intents", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: "", HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err == nil {
		t.Fatalf("Review=\"\" on held existing PR succeeded with %+v; want error", res)
	}

	// 2551.6: Review=ShipPR ("pr") must hold just like ShipAuto.
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-intents", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipPR, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" || res.Pull != nil {
		t.Fatalf("Review=ShipPR on failover PR = %+v, err=%v; want held", res, err)
	}

	// 2551.7: Review=ShipReview while no runner is online must explain g.no.
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-intents", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipReview, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || res.Held == "" || res.Pull != nil {
		t.Fatalf("Review=ShipReview with no runner = %+v, err=%v; want held", res, err)
	}
	if !strings.Contains(res.Held, "no audit runner is online") {
		t.Fatalf("Review=ShipReview hold text = %q; want explanation containing 'no audit runner is online'", res.Held)
	}
}

// WP-2094 + WP-2119 (Sonnet review #1): When a branch moves after review on an
// armed existing PR:
// (a) holdOnly must run the existing-PR review gate (not return early before
// reviewFirstOnce), and
// (b) startOverAfterMove must disarm an armed existing PR and carry its audits
// before interrupting the round (lifting reviewHold).
func TestCLIReviewExistingPRBranchMoveDisarmsAndCarriesAndHoldOnlyRunsGate(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-move-arm-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Existing PR branch move", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-move-arm", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	prID := opened.Pull.ID
	if _, err := a.s.db.W.Exec(`UPDATE external_links SET kind = 'pull', repo = ?, number = ? WHERE issue_id = ?`, opened.Pull.Repo, opened.Pull.Number, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.MergePR(a.ctx, ag, prID, MergeInput{WhenReady: true}); err != nil {
		t.Fatal(err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-move-arm", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)
	var roundID, auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND issue_id = ? ORDER BY id DESC LIMIT 1`, task.ID).Scan(&roundID); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key = ?`, "review-round:"+itoa64(roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 high', to_sha = ?, finished_at = ? WHERE id = ?`, shippedHead, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Move bug', 'internal/a.go', 1, 'high', 'Broken.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	// (a) holdOnly on an existing PR must hit the active review gate and return Held.
	holdRes, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-move-arm", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, holdOnly: true, byWaypoint: true,
		HeadSHA: "c2c2c2c", HeadTime: shippedHeadTime + 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if holdRes.Held == "" {
		t.Fatalf("holdOnly on existing PR with active round returned empty Held (%+v); want held", holdRes)
	}

	// (b) When the branch moves to an unreviewed commit and startOverAfterMove
	// runs, it must disarm the armed existing PR and carry its audit before
	// interrupting the round.
	r, err := roundByID(a.ctx, a.s.db.R, roundID)
	if err != nil {
		t.Fatal(err)
	}
	bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
	if err := a.s.startOverAfterMove(a.ctx, r, shipRoundIn{round: roundID, userID: a.admin.User.ID}, bp, ""); err != nil {
		t.Fatal(err)
	}
	var armedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE id = ?`, prID).Scan(&armedAt); err != nil {
		t.Fatal(err)
	}
	if armedAt != nil {
		t.Fatalf("PR %d remained armed after startOverAfterMove", prID)
	}
	var carriedPR int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(pr_id, 0) FROM code_audits WHERE id = ?`, auditID).Scan(&carriedPR); err != nil {
		t.Fatal(err)
	}
	if carriedPR != prID {
		t.Fatalf("audit %d pr_id = %d after startOverAfterMove, want %d", auditID, carriedPR, prID)
	}
}

// WP-2094 (Sonnet review #2): After a failover where both primary and :sonnet
// audits finished having read nothing (0 findings, read_nothing), a later plain
// wp ship must still hold as unreviewed rather than arming the PR.
func TestCLIReviewFailoverReadNothingAuditStillHoldsPlainShip(t *testing.T) {
	a, g, ag, task, roundID, firstAuditID := cliReviewEnv(t, "ag-readnothing-1")
	now := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`DELETE FROM code_audit_findings WHERE audit_id = ?`, firstAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', summary = 'Read nothing', attempts = '[{"outcome":"nothing"}]', finished_at = ? WHERE id = ?`, now, firstAuditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_note = 'first audit read nothing' WHERE id = ?`, roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, base, owner_id, instructions, status, purpose, request_key, model, summary, attempts, created_at, finished_at)
		VALUES (?, 1, 'acme/app', 'branch', 'wp-cli-failover', 'main', ?, 'review', 'done', ?, ?, 'claude/sonnet', 'Read nothing', '[{"outcome":"nothing"}]', ?, ?)`,
		a.p.ID, a.admin.User.ID, AuditReview, "review-round:"+itoa64(roundID)+":sonnet", now, now); err != nil {
		t.Fatal(err)
	}

	a.tick(CLIReviewUndeliveredWait + 2*time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("expected 1 failover PR, got %d", len(created))
	}

	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-failover", Title: task.Title, Body: "Changes.",
		Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == "" || res.Pull != nil {
		t.Fatalf("plain wp ship after read-nothing failover = %+v; want held", res)
	}
}

// WP-2094 (Sonnet review #3): When a Pending round on an open PR is behind HEAD
// and no review can be scheduled (noSchedule != "", e.g. runners offline), wp ship
// must keep the existing Pending round held rather than scheduling a replacement.
func TestCLIReviewPendingBehindWithNoRunnerDoesNotScheduleReplacement(t *testing.T) {
	a, _, _ := firstEnv(t)
	_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "ag-pend-behind-1", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Pending behind no runner", Agent: "google/antigravity"})
	if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
		t.Fatal(err)
	}
	opened, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-pend-behind", Title: task.Title, Body: "Initial.",
		Issue: task.Key, For: task.Key, Review: ShipSkip, Reason: "initial open",
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	})
	if err != nil || opened.Pull == nil {
		t.Fatalf("initial open = %+v, err=%v", opened, err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-pend-behind", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipReview,
		HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ShipReview = %+v, err=%v", res, err)
	}
	a.tick(time.Second)

	var roundsBefore int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&roundsBefore); err != nil {
		t.Fatal(err)
	}
	// Take audit runner offline and push a newer commit.
	if _, err := a.s.db.W.Exec(`UPDATE runners SET last_seen_at = 0`); err != nil {
		t.Fatal(err)
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-cli-pend-behind", Title: task.Title, Body: "Updated.",
		Issue: task.Key, For: task.Key, Review: ShipAuto,
		HeadSHA: "c2c2c2c", HeadTime: shippedHeadTime + 60,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == "" || res.Pull != nil {
		t.Fatalf("plain ship on behind Pending round with no runner = %+v; want held", res)
	}
	var roundsAfter int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM work_log WHERE kind = 'review' AND issue_id = ?`, task.ID).Scan(&roundsAfter); err != nil {
		t.Fatal(err)
	}
	if roundsAfter != roundsBefore {
		t.Fatalf("behind Pending round with no runner scheduled replacement (%d -> %d rounds)", roundsBefore, roundsAfter)
	}
}

// WP-2094 (Audit 2568.1): releasing a round drops only its own queued news;
// another live round's check message in the same session stays queued.
func TestCancelQueuedRoundNewsKeepsOtherRoundsNews(t *testing.T) {
	a, _, ag, _, roundID, auditID := cliReviewEnv(t, "ag-cancel-scope-1")
	otherRound := roundID + 1000
	check := func(round int64) string {
		t.Helper()
		res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, status, request_key, created_at)
			SELECT project_id, forge_id, repo, target, owner_id, 'done', ?, created_at FROM code_audits WHERE id = ?`,
			fmt.Sprintf(checkAuditKey, round), auditID)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		key := fmt.Sprintf("check:%d:done", id)
		if _, err := a.s.queueMessage(a.ctx, ag.Session, "check disagreed", key, messageFrom{}, false); err != nil {
			t.Fatal(err)
		}
		return key
	}
	own, other := check(roundID), check(otherRound)

	a.s.cancelQueuedRoundNews(a.ctx, roundID)

	for key, want := range map[string]string{
		fmt.Sprintf("review:%d", roundID): "cancelled",
		own:                               "cancelled",
		other:                             "queued",
	} {
		var state string
		if err := a.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = ?`, ag.Session, key).Scan(&state); err != nil {
			t.Fatalf("message %s: %v", key, err)
		}
		if state != want {
			t.Errorf("message %s state = %q, want %q", key, state, want)
		}
	}
}
