package core

import (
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

	// Inside the grace window (5m): still waiting for the CLI session to pick up
	// findings; no PR opened yet.
	a.tick(5 * time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened before grace window elapsed: %+v", created)
	}

	// Past the grace window (15m total): failover opens the PR unarmed, carries
	// the audit to the PR review gate, notifies the person, cancels the queued
	// review message, and stops the autopilot step.
	a.tick(11 * time.Minute)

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
	if babysitState == "" {
		t.Fatalf("babysit state is empty for failover PR %d", prID)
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
	defer endWait()

	a.tick(cliReviewUndeliveredWait + 2*time.Minute)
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

	// postToSession must never enqueue a tmux JobMessage for a non-Claude session.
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
	a.tick(cliReviewUndeliveredWait + time.Minute)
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

	// Past the 15m undelivered window: round must stay Running and no PR opened
	// because re-ship delivered the check disagreement to the agent.
	a.tick(20 * time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened prematurely after re-ship delivered check disagreement: %+v", created)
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
	a.tick(cliReviewUndeliveredWait + 2*time.Minute)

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
	a.tick(cliReviewUndeliveredWait + 2*time.Minute)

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
