package core

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

// cliPolledRunningEnv sets up a CLI-polled (Antigravity) session with a held
// pre-PR review round that has already had its audit findings delivered via
// deliverCLIReview and is now in RoundRunning with an active autopilot step.
func cliPolledRunningEnv(t *testing.T, branch string, withTask bool) (a *apEnv, g *shipForge, ag *Actor, sid int64, task *IssueDetail, roundID, auditID int64) {
	t.Helper()
	a, _, g = firstEnv(t)
	// Keep only the remote audit runner (no local tmux FeatureAutopilot runner).
	if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	g.heads[branch] = shippedHead
	ag = &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid = a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr-"+branch, "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	in := OpenPRInput{
		Project: a.p.Key, Head: branch, Title: "CLI polled " + branch, Body: "Changes.",
		Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}
	if withTask {
		task = a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Task " + branch, Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		in.Issue, in.For, in.Title = task.Key, task.Key, task.Title
	}
	res, err := a.s.OpenPullRequest(a.ctx, ag, in)
	if err != nil {
		t.Fatal(err)
	}
	if res.Held == "" || res.Pull != nil {
		t.Fatalf("expected held pre-PR ship, got %+v", res)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
		t.Fatal(err)
	}

	// Queue the review audit, finish it with 1 high finding, and deliver it so
	// the round enters RoundRunning with a queued review:<round> message.
	a.tick(time.Second)
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
		t.Fatalf("expected review audit for round %d: %v", roundID, err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 issue', to_sha = ?, finished_at = ? WHERE id = ?`,
		shippedHead, a.s.nowMS(), auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Missing lock on map write', 'internal/core/cache.go', 42, 'high', 'Concurrent map write.')`, auditID); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("round %d state = %q after deliverCLIReview, want %q", roundID, state, RoundRunning)
	}
	return a, g, ag, sid, task, roundID, auditID
}

// WP-2258 Bug 1 / WP-2378 Path 3.1: a cliPolledSession RoundRunning past
// reviewRunMax+autopilotNothingRetry (3h05m) must escalate cleanly without
// opening an unarmed fallback PR, filing a deduplicated human request, ending
// the round and run, cancelling stale review news, and stopping the autopilot
// step instead of looping in StepWaiting forever.
func TestCLIPolledRoundRunningPastDeadlineEscalatesWithoutPR(t *testing.T) {
	a, g, _, sid, task, roundID, _ := cliPolledRunningEnv(t, "wp-2258-timeout", true)

	// Still within the 3h05m window (including 1m before the boundary): must
	// keep waiting with the CLI-session detail and not open a PR yet.
	a.tick(reviewRunMax + autopilotNothingRetry - time.Minute)
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("PR opened before deadline: %+v", created)
	}
	var state, stepDetail string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundRunning {
		t.Fatalf("within deadline, round state = %q, want %q", state, RoundRunning)
	}
	if err := a.s.db.R.QueryRow(`SELECT detail FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepDetail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stepDetail, "waiting for antigravity session to address") {
		t.Errorf("pre-deadline step detail = %q, want waiting for antigravity session", stepDetail)
	}

	// Cross the reviewRunMax + autopilotNothingRetry (3h05m) boundary and tick.
	// Path 3.1 (WP-2378): escalates cleanly with NO unarmed fallback PR opened.
	a.tick(2 * time.Minute)
	a.s.Wait()

	created, _, _, _ := g.snapshot()
	if len(created) != 0 {
		t.Fatalf("after 3h05m deadline, opened %d PRs, want 0 (must escalate instead of opening unarmed fallback PR)", len(created))
	}
	var reason string
	if err := a.s.db.R.QueryRow(`SELECT state, reason FROM work_log WHERE id = ?`, roundID).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	if state != RoundFailed || !strings.Contains(reason, "no report came back") {
		t.Errorf("round = (%q, %q), want (%q, containing 'no report came back')", state, reason, RoundFailed)
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp == nil || bp.ShipStop == "" {
		t.Errorf("before_pr = %+v, want ShipStop set", bp)
	}
	var reqCount int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM requests WHERE tool_use_id = ?`, fmt.Sprintf("%s%d", prePRRequestKey, roundID)).Scan(&reqCount); err != nil || reqCount != 1 {
		t.Errorf("escalation request count = %d (%v), want 1", reqCount, err)
	}
	if ended, outcome := a.heldRun(); !ended.Valid || outcome != "released" {
		t.Errorf("held run = (ended=%v, outcome=%q), want ended released", ended, outcome)
	}
	d, err := a.s.GetIssue(a.ctx, a.admin, task.Key)
	if err != nil {
		t.Fatal(err)
	}
	if d.ClaimedBy != "" {
		t.Errorf("task still claimed by %q", d.ClaimedBy)
	}

	// Stale review:<round> session message must be cancelled and step stopped.
	var queued int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ? AND state = 'queued'`,
		sid, fmt.Sprintf("review:%d", roundID)).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 0 {
		t.Errorf("queued review:%d session messages = %d, want 0", roundID, queued)
	}
	var stepState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState); err != nil {
		t.Fatal(err)
	}
	if stepState != StepStopped {
		t.Errorf("step = %q, want %q", stepState, StepStopped)
	}
}

// WP-2258 Bug 1 (transient forge failure on reviewed ship): when the forge
// returns a transient error on a settled reviewed round, advanceStep keeps the
// step waiting for heldShipRetry and ships cleanly once the forge recovers.
func TestCLIPolledRoundRunningPastDeadlineRetriesTransientForgeError(t *testing.T) {
	a, g, _, sid, _, roundID, auditID := cliPolledRunningEnv(t, "wp-2258-retry", true)
	now := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected', note = 'Safe', decided_at = ? WHERE audit_id = ?`, now, auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.shipped_head_sha', ?, '$.shipped_head_time', ?) WHERE id = ?`,
		shippedHead, shippedHeadTime, roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, purpose, status, owner_id, request_key, session_id, created_at, finished_at, settled_at)
		VALUES (?, 1, 'acme/app', 'branch', 'wp-2258-retry', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.p.ID, shippedHead, AuditCheck, AuditDone, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), sid, now, now, now); err != nil {
		t.Fatal(err)
	}
	g.createErr = &forgeAPIError{status: 503, body: "upstream unavailable"}

	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()
	var stepState, stepReason string
	if err := a.s.db.R.QueryRow(`SELECT state, reason FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState, &stepReason); err != nil {
		t.Fatal(err)
	}
	if stepState != StepWaiting || stepReason != WaitJob {
		t.Fatalf("on first transient forge error, step = (%q, %q), want (%q, %q)", stepState, stepReason, StepWaiting, WaitJob)
	}

	// Forge recovers; next retry opens the reviewed PR and stops the step.
	g.createErr = nil
	a.tick(5 * time.Minute)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("after forge recovery, opened %d PRs, want 1", len(created))
	}
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundDone {
		t.Errorf("round state = %q, want %q", state, RoundDone)
	}
	if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState); err != nil {
		t.Fatal(err)
	}
	if stepState != StepStopped {
		t.Errorf("step state = %q, want %q", stepState, StepStopped)
	}
}

// WP-2258 Bug 1 (transient forge failure past heldShipRetry): if the forge stays
// down past heldShipRetry (30m) on a settled reviewed round, advanceStep stops
// the step and shipSettledRounds continues retrying and respecting negative exclusions.
func TestCLIPolledRoundRunningPastDeadlineHandsOffToShipSettledRounds(t *testing.T) {
	a, g, _, sid, _, roundID, auditID := cliPolledRunningEnv(t, "wp-2258-handoff", true)
	now0 := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected', note = 'Safe', decided_at = ? WHERE audit_id = ?`, now0, auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', ended_at = ?, before_pr = json_set(before_pr, '$.shipped_head_sha', ?, '$.shipped_head_time', ?) WHERE id = ?`,
		now0, shippedHead, shippedHeadTime, roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, purpose, status, owner_id, request_key, session_id, created_at, finished_at, settled_at)
		VALUES (?, 1, 'acme/app', 'branch', 'wp-2258-handoff', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.p.ID, shippedHead, AuditCheck, AuditDone, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), sid, now0, now0, now0); err != nil {
		t.Fatal(err)
	}
	g.createErr = &forgeAPIError{status: 503, body: "upstream unavailable"}

	// First failure sets ShipFirst and keeps step waiting.
	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()
	// Bump work_log.updated_at mid-outage to prove the 30m heldShipRetry window
	// stays anchored at ShipFirst rather than resetting on updated_at writes.
	a.setClock(a.clockNow().Add(20 * time.Minute))
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET updated_at = ? WHERE id = ?`, a.s.nowMS(), roundID); err != nil {
		t.Fatal(err)
	}
	// Advance past ShipFirst + heldShipRetry (31m total, only 11m since updated_at)
	// while forge is still down -> step must stop ("unshipped") and hand off.
	a.setClock(a.clockNow().Add(11 * time.Minute))
	a.s.RunAutopilot(a.ctx)
	a.s.Wait()
	var stepState, stepReason string
	if err := a.s.db.R.QueryRow(`SELECT state, reason FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState, &stepReason); err != nil {
		t.Fatal(err)
	}
	if stepState != StepStopped || stepReason != "unshipped" {
		t.Fatalf("after heldShipRetry of forge 503s, step = (%q, %q), want (%q, %q)", stepState, stepReason, StepStopped, "unshipped")
	}

	// Negative exclusion (Audit #3598.3): before ShipNext is due, shipSettledRounds
	// must NOT select the row into its LIMIT 50 window.
	g.createErr = nil
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("shipSettledRounds shipped a not-yet-due row before ShipNext: %+v", created)
	}

	// Negative exclusions once ShipNext is due: ship_stop, Cancelled by, roundReplaced,
	// and askAgain RoundInterrupted (< reviewInterruptsMax) must NOT be selected.
	a.setClock(a.clockNow().Add(heldShipRetry + time.Minute))
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_stop', 'halted') WHERE id = ?`, roundID); err != nil {
		t.Fatal(err)
	}
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("shipSettledRounds shipped a round with ship_stop set: %+v", created)
	}
	for _, excluded := range []struct {
		name, state, reason string
	}{
		{"cancelled", RoundSkipped, roundCancelledBy + "robin"},
		{"replaced", RoundInterrupted, roundReplaced},
		{"askAgain_interrupted", RoundInterrupted, "session cleared"},
	} {
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = ?, before_pr = json_remove(before_pr, '$.ship_stop') WHERE id = ?`,
			excluded.state, excluded.reason, roundID); err != nil {
			t.Fatal(err)
		}
		a.s.shipSettledRounds(a.ctx)
		a.s.Wait()
		if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp != nil && bp.ShipStop != "" {
			t.Fatalf("shipSettledRounds escalated excluded %s round: %+v", excluded.name, bp)
		}
	}

	// Audit #3652.5: replaced/restarted siblings don't count toward reviewInterruptsMax,
	// and count = reviewInterruptsMax - 1 (2) must STILL not be selected.
	now := a.s.nowMS()
	for _, ignoredReason := range []string{roundReplaced, roundRestarted} {
		if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, user_id, agent, reason, created_at, updated_at)
			SELECT issue_id, project_id, 'review', 'interrupted', session_id, user_id, agent, ?, ?, ? FROM work_log WHERE id = ?`,
			ignoredReason, now-60_000, now-60_000, roundID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, user_id, agent, reason, created_at, updated_at)
		SELECT issue_id, project_id, 'review', 'interrupted', session_id, user_id, agent, 'session cleared', ?, ? FROM work_log WHERE id = ?`,
		now-60_000, now-60_000, roundID); err != nil {
		t.Fatal(err)
	}
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp != nil && bp.ShipStop != "" {
		t.Fatalf("at 2 real + 2 replaced/restarted interrupts, shipSettledRounds escalated early: %+v", bp)
	}

	// Audit #3652.3: 55 newer open-run failed rows whose ship_first is past
	// shipGiveUp (24h) but whose ship_next is in the future must NOT fill the
	// LIMIT 50 window and starve this due open-run round.
	oldShipFirst := now - (shipGiveUp + time.Hour).Milliseconds()
	futureShipNext := now + time.Hour.Milliseconds()
	for i := range 55 {
		bpJSON := fmt.Sprintf(`{"project":%q,"head":"wp-2258-open-filler-%d","title":"OpenFiller","ship_first":%d,"ship_next":%d}`, a.p.Key, i, oldShipFirst, futureShipNext)
		if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, run_id, kind, state, session_id, user_id, agent, reason, before_pr, created_at, updated_at)
			SELECT issue_id, project_id, run_id, 'review', 'failed', session_id, user_id, agent, 'no report came back', ?, ?, ? FROM work_log WHERE id = ?`,
			bpJSON, now-30_000, now-30_000, roundID); err != nil {
			t.Fatal(err)
		}
	}

	// Positive threshold test (Audit #3598.5 & #3652.5, WP-2378): reaching reviewInterruptsMax
	// (3) non-replaced interrupts makes the open-run interrupted row selectable and
	// escalates cleanly (0 PRs opened, ShipStop set) even behind 55 newer not-yet-due rows.
	if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, session_id, user_id, agent, reason, created_at, updated_at)
		SELECT issue_id, project_id, 'review', 'interrupted', session_id, user_id, agent, 'session cleared', ?, ? FROM work_log WHERE id = ?`,
		now-60_000, now-60_000, roundID); err != nil {
		t.Fatal(err)
	}
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("at reviewInterruptsMax interrupts, opened %+v, want 0 (must escalate instead of unarmed PR)", created)
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp == nil || bp.ShipStop == "" {
		t.Errorf("before_pr = %+v, want ShipStop set after escalation", bp)
	}
}

// WP-2258 (Audit #3598.6 & #3652.5, WP-2378): taskless (issue_id IS NULL, run_id IS NULL)
// held round hands off cleanly to shipSettledRounds' taskless open-session clause,
// respecting the taskless reviewInterruptsMax count and replaced/restarted exclusions.
func TestCLIPolledTasklessRoundRunningHandsOffToShipSettledRounds(t *testing.T) {
	a, g, _, sid, _, roundID, auditID := cliPolledRunningEnv(t, "wp-2258-tl-handoff", false)
	now0 := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected', note = 'Safe', decided_at = ? WHERE audit_id = ?`, now0, auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', ended_at = ?, before_pr = json_set(before_pr, '$.shipped_head_sha', ?, '$.shipped_head_time', ?) WHERE id = ?`,
		now0, shippedHead, shippedHeadTime, roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, purpose, status, owner_id, request_key, session_id, created_at, finished_at, settled_at)
		VALUES (?, 1, 'acme/app', 'branch', 'wp-2258-tl-handoff', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.p.ID, shippedHead, AuditCheck, AuditDone, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), sid, now0, now0, now0); err != nil {
		t.Fatal(err)
	}
	g.createErr = &forgeAPIError{status: 503, body: "upstream unavailable"}

	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()
	a.setClock(a.clockNow().Add(heldShipRetry + time.Minute))
	a.s.RunAutopilot(a.ctx)
	a.s.Wait()
	var stepState string
	if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState); err != nil {
		t.Fatal(err)
	}
	if stepState != StepStopped {
		t.Fatalf("taskless handoff step state = %q, want %q", stepState, StepStopped)
	}

	g.createErr = nil
	a.setClock(a.clockNow().Add(heldShipRetry + time.Minute))
	now := a.s.nowMS()
	// Exercise taskless RoundInterrupted count: 2 real + 2 replaced/restarted
	// interrupts must NOT select the round; the 3rd real interrupt MUST select and escalate it.
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, reason = 'session cleared' WHERE id = ?`, RoundInterrupted, roundID); err != nil {
		t.Fatal(err)
	}
	for _, siblingReason := range []string{roundReplaced, roundRestarted, "session cleared"} {
		if _, err := a.s.db.W.Exec(`INSERT INTO work_log(project_id, kind, state, session_id, user_id, agent, reason, before_pr, created_at, updated_at)
			SELECT project_id, 'review', 'interrupted', session_id, user_id, agent, ?, json_set(before_pr, '$.ship_first', 0), ?, ? FROM work_log WHERE id = ?`,
			siblingReason, now-60_000, now-60_000, roundID); err != nil {
			t.Fatal(err)
		}
	}
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp != nil && bp.ShipStop != "" {
		t.Fatalf("taskless round at 2 real + 2 replaced/restarted interrupts escalated early: %+v", bp)
	}

	if _, err := a.s.db.W.Exec(`INSERT INTO work_log(project_id, kind, state, session_id, user_id, agent, reason, before_pr, created_at, updated_at)
		SELECT project_id, 'review', 'interrupted', session_id, user_id, agent, 'session cleared', json_set(before_pr, '$.ship_first', 0), ?, ? FROM work_log WHERE id = ?`,
		now-60_000, now-60_000, roundID); err != nil {
		t.Fatal(err)
	}
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("taskless shipSettledRounds opened %+v, want 0 (must escalate instead of unarmed PR)", created)
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp == nil || bp.ShipStop == "" {
		t.Errorf("taskless before_pr = %+v, want ShipStop set after escalation", bp)
	}
}

// WP-2258 Bug 1: every non-wait decideRound outcome for a cliPolledSession in
// RoundRunning (doShip, doShipCarried, doSettle, doFinish, doEnd) must be
// handled by advanceStep instead of looping in StepWaiting.
func TestCLIPolledRoundRunningNonWaitOutcomes(t *testing.T) {
	t.Run("doShip", func(t *testing.T) {
		a, g, _, sid, _, roundID, auditID := cliPolledRunningEnv(t, "wp-2258-doship", true)
		now := a.s.nowMS()
		// Reject the finding and record an agreeing mark-check audit matching shippedHead
		// so reviewAgain has nothing left to verify in a second round and opens/arms the PR.
		if _, err := a.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'rejected', note = 'Protected by caller mutex', decided_at = ? WHERE audit_id = ?`, now, auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.shipped_head_sha', ?, '$.shipped_head_time', ?) WHERE id = ?`,
			shippedHead, shippedHeadTime, roundID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, purpose, status, owner_id, request_key, session_id, created_at, finished_at, settled_at)
			VALUES (?, 1, 'acme/app', 'branch', 'wp-2258-doship', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			a.p.ID, shippedHead, AuditCheck, AuditDone, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), sid, now, now, now); err != nil {
			t.Fatal(err)
		}

		// Run only RunAutopilot (advanceStep) without shipSettledRounds to prove
		// advanceStep itself handles doShip instead of looping in StepWaiting.
		a.setClock(a.clockNow().Add(reviewAuditRecheck + time.Second))
		a.s.RunAutopilot(a.ctx)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 1 {
			t.Fatalf("doShip: opened %d PRs, want 1", len(created))
		}
		var state string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != RoundDone {
			t.Errorf("doShip: round state = %q, want %q", state, RoundDone)
		}
		var armedAt sql.NullInt64
		if err := a.s.db.R.QueryRow(`SELECT armed_at FROM pull_requests WHERE head_ref = 'wp-2258-doship' ORDER BY id DESC LIMIT 1`).Scan(&armedAt); err != nil {
			t.Fatal(err)
		}
		if !armedAt.Valid {
			t.Errorf("doShip: expected reviewed PR to be armed")
		}
		var stepState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState); err != nil {
			t.Fatal(err)
		}
		if stepState != StepStopped {
			t.Errorf("doShip: step state = %q, want %q", stepState, StepStopped)
		}
	})

	t.Run("doShipCarried", func(t *testing.T) {
		a, g, _, sid, _, roundID, auditID := cliPolledRunningEnv(t, "wp-2258-carried", true)
		now := a.s.nowMS()
		// Lower finding to low and reject it with a failed mark-check audit (checkDidnt):
		// below the reviewAgain second-round floor, so doShipCarried opens the PR directly
		// with the unchecked-marks note and carries the audit to the PR.
		if _, err := a.s.db.W.Exec(`UPDATE code_audit_findings SET severity = 'low', state = 'rejected', note = 'False positive', decided_at = ? WHERE audit_id = ?`, now, auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.shipped_head_sha', ?, '$.shipped_head_time', ?) WHERE id = ?`,
			shippedHead, shippedHeadTime, roundID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, purpose, status, error, owner_id, request_key, session_id, created_at, finished_at, settled_at)
			VALUES (?, 1, 'acme/app', 'branch', 'wp-2258-carried', ?, ?, ?, 'runner timed out', ?, ?, ?, ?, ?, ?)`,
			a.p.ID, shippedHead, AuditCheck, AuditFailed, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), sid, now, now, now); err != nil {
			t.Fatal(err)
		}

		// Run only RunAutopilot (advanceStep) without shipSettledRounds.
		a.setClock(a.clockNow().Add(reviewAuditRecheck + time.Second))
		a.s.RunAutopilot(a.ctx)
		a.s.Wait()

		created, _, _, _ := g.snapshot()
		if len(created) != 1 {
			t.Fatalf("doShipCarried: opened %d PRs, want 1", len(created))
		}
		if !strings.Contains(created[0].Body, "didn't check") {
			t.Errorf("doShipCarried: PR body missing unchecked-marks note: %q", created[0].Body)
		}
		var fNote string
		if err := a.s.db.R.QueryRow(`SELECT note FROM code_audit_findings WHERE audit_id = ?`, auditID).Scan(&fNote); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(fNote, uncheckedNote) {
			t.Errorf("doShipCarried: unchecked low rejection note = %q, want prefix %q", fNote, uncheckedNote)
		}
		var state, stepState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState); err != nil {
			t.Fatal(err)
		}
		if state != RoundDone || stepState != StepStopped {
			t.Errorf("doShipCarried: round=%q step=%q, want done/stopped", state, stepState)
		}
	})

	t.Run("doSettle_task", func(t *testing.T) {
		a, g, _, sid, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-settle", true)
		now := a.s.nowMS()
		// A PR on the branch existed when the round started and was merged while reviewing.
		if _, err := a.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, state, head_ref, base_ref, head_sha, created_at, updated_at, merged_at)
			VALUES (1, 'acme/app', 77, 'https://forge/acme/app/pulls/77', 'Already merged', 'merged', 'wp-2258-settle', 'main', ?, ?, ?, ?)`,
			shippedHead, now-600_000, now, now); err != nil {
			t.Fatal(err)
		}

		a.tick(reviewAuditRecheck + time.Second)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("doSettle: opened %d PRs, want 0", len(created))
		}
		var state, stepState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState); err != nil {
			t.Fatal(err)
		}
		if state != RoundSkipped || stepState != StepStopped {
			t.Errorf("doSettle: round=%q step=%q, want skipped/stopped", state, stepState)
		}
		if ended, _ := a.heldRun(); !ended.Valid {
			t.Errorf("doSettle: held run was not ended")
		}
		var queued int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ? AND state = 'queued'`,
			sid, fmt.Sprintf("review:%d", roundID)).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if queued != 0 {
			t.Errorf("doSettle: queued review:%d messages = %d, want 0", roundID, queued)
		}
	})

	t.Run("doSettle_taskless", func(t *testing.T) {
		a, g, _, sid, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-settle-tl", false)
		now := a.s.nowMS()
		// Seed a prior ship_first marker to verify settleRound clears it without writing ship_stop.
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_first', ?) WHERE id = ?`, now-60_000, roundID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, state, head_ref, base_ref, head_sha, created_at, updated_at, closed_at)
			VALUES (1, 'acme/app', 78, 'https://forge/acme/app/pulls/78', 'Closed by person', 'closed', 'wp-2258-settle-tl', 'main', ?, ?, ?, ?)`,
			shippedHead, now-600_000, now, now); err != nil {
			t.Fatal(err)
		}

		a.tick(reviewAuditRecheck + time.Second)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("doSettle(taskless): opened %d PRs, want 0", len(created))
		}
		var state, stepState, stepReason string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if err := a.s.db.R.QueryRow(`SELECT state, reason FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState, &stepReason); err != nil {
			t.Fatal(err)
		}
		if state != RoundSkipped || stepState != StepStopped || stepReason == "unshipped" {
			t.Errorf("doSettle(taskless): round=%q step=(%q,%q), want skipped/(stopped, !=unshipped)", state, stepState, stepReason)
		}
		bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
		if bp == nil {
			t.Fatal("doSettle(taskless): before_pr is nil")
		}
		if bp.ShipStop != "" {
			t.Errorf("doSettle(taskless): before_pr.ShipStop = %q, want empty (must not pollute Halted)", bp.ShipStop)
		}
		if bp.ShipFirst != 0 {
			t.Errorf("doSettle(taskless): before_pr.ShipFirst = %d, want 0 (cleared on settle)", bp.ShipFirst)
		}
	})

	t.Run("taskless_shipStop_still_reports_unshipped", func(t *testing.T) {
		a, _, _, sid, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-shipstop-tl", false)
		// Drive through RunAutopilot (public path): a taskless round with ship_stop
		// and no open/closed PR must still stop as "unshipped".
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', before_pr = json_set(before_pr, '$.ship_stop', 'forge refused') WHERE id = ?`, roundID); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(reviewAuditRecheck + time.Second))
		a.s.RunAutopilot(a.ctx)
		a.s.Wait()
		var stepState, stepReason string
		if err := a.s.db.R.QueryRow(`SELECT state, reason FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState, &stepReason); err != nil {
			t.Fatal(err)
		}
		if stepState != StepStopped || stepReason != "unshipped" {
			t.Errorf("taskless ship_stop round via RunAutopilot: step = (%q, %q), want (%q, %q)", stepState, stepReason, StepStopped, "unshipped")
		}
	})

	t.Run("doWait_with_check_detail", func(t *testing.T) {
		a, _, _, sid, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-waitchk", true)
		now := a.s.nowMS()
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, purpose, status, owner_id, request_key, session_id, created_at)
			VALUES (?, 1, 'acme/app', 'branch', 'wp-2258-waitchk', ?, ?, ?, ?, ?, ?, ?)`,
			a.p.ID, shippedHead, AuditCheck, AuditRunning, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), sid, now); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(reviewAuditRecheck + time.Second))
		a.s.RunAutopilot(a.ctx)
		a.s.Wait()
		var stepState, stepDetail string
		if err := a.s.db.R.QueryRow(`SELECT state, detail FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState, &stepDetail); err != nil {
			t.Fatal(err)
		}
		if stepState != StepWaiting || !strings.Contains(stepDetail, "waiting on the check of the marks") {
			t.Errorf("doWait with checkRunning: step = (%q, %q), want waiting on the check of the marks", stepState, stepDetail)
		}
	})

	t.Run("doEnd_with_shipFirst_runs_shipEnds", func(t *testing.T) {
		a, _, _, sid, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-endfirst", true)
		now := a.s.nowMS()
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_first', ?, '$.ship_tries', 2, '$.ship_err', '503 down') WHERE id = ?`, now-60_000, roundID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'released' WHERE ended_at IS NULL`, now); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(reviewAuditRecheck + time.Second))
		a.s.RunAutopilot(a.ctx)
		a.s.Wait()
		bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
		if bp == nil || bp.ShipStop == "" {
			t.Fatalf("doEnd with ship_first: expected shipEnds to record ship_stop, got bp=%+v", bp)
		}
		var stepState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState); err != nil {
			t.Fatal(err)
		}
		if stepState != StepStopped {
			t.Errorf("doEnd with ship_first: step state = %q, want %q", stepState, StepStopped)
		}
	})

	// Audit #3633.1 / #3598.9: a post-PR (!in.Unshipped) cliPolled RoundRunning
	// round whose agent run has ended returns doNothing via decideEnded;
	// advanceStep must keep it StepWaiting ("waiting for <cli> session to
	// finish ... adversarial review") until the session finishes or the
	// reviewRunMax + autopilotNothingRetry deadline triggers doEnd.
	t.Run("doNothing_post_PR_waits_for_session_to_finish", func(t *testing.T) {
		a, _, _, sid, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-post-pr-donothing", true)
		now := a.s.nowMS()
		// Clear before_pr (!in.Unshipped) and end the agent run while keeping
		// the CLI session alive so decideRound hits decideEnded -> doNothing.
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = '' WHERE id = ?`, roundID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'done' WHERE ended_at IS NULL`, now); err != nil {
			t.Fatal(err)
		}
		a.tick(reviewAuditRecheck + time.Second)
		var stepState, stepDetail, roundState string
		if err := a.s.db.R.QueryRow(`SELECT state, detail FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState, &stepDetail); err != nil {
			t.Fatal(err)
		}
		if stepState != StepWaiting || !strings.Contains(stepDetail, "waiting for antigravity session to finish") {
			t.Fatalf("post-PR cliPolled doNothing: step = (%q, %q), want (%q, containing 'waiting for antigravity session to finish')", stepState, stepDetail, StepWaiting)
		}
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
			t.Fatal(err)
		}
		if roundState != RoundRunning {
			t.Fatalf("post-PR cliPolled doNothing: round state = %q, want %q", roundState, RoundRunning)
		}
		// Crossing reviewRunMax + autopilotNothingRetry hits endOf -> doEnd.
		a.tick(reviewRunMax + autopilotNothingRetry + time.Minute)
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
			t.Fatal(err)
		}
		if roundState != RoundFailed {
			t.Errorf("post-PR cliPolled past deadline: round state = %q, want %q", roundState, RoundFailed)
		}
		if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState); err != nil {
			t.Fatal(err)
		}
		if stepState != StepStopped {
			t.Errorf("post-PR cliPolled past deadline: step state = %q, want %q", stepState, StepStopped)
		}
	})

	t.Run("doFinish", func(t *testing.T) {
		a, g, _, sid, task, roundID, auditID := cliPolledRunningEnv(t, "wp-2258-finish", true)
		now := a.s.nowMS()
		// Finding decided and PR is already open & linked to the task on the branch.
		if _, err := a.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', note = 'Fixed', decided_at = ? WHERE audit_id = ?`, now, auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, url, title, state, head_ref, base_ref, head_sha, agent, created_at, updated_at)
			VALUES (1, 'acme/app', 88, 'https://forge/acme/app/pulls/88', 'Already open', 'open', 'wp-2258-finish', 'main', ?, 'google/antigravity', ?, ?)`,
			shippedHead, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO external_links(issue_id, kind, repo, number, url, title, created_at)
			VALUES (?, 'pull', 'acme/app', 88, 'https://forge/acme/app/pulls/88', 'Already open', ?)`, task.ID, now); err != nil {
			t.Fatal(err)
		}
		g.listed = []*ForgePR{{Number: 88, URL: "https://forge/acme/app/pulls/88", Title: "Already open", State: "open", HeadRef: "wp-2258-finish", BaseRef: "main", HeadSHA: shippedHead}}

		a.tick(reviewAuditRecheck + time.Second)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("doFinish: created duplicate PRs: %+v", created)
		}
		var state, stepState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState); err != nil {
			t.Fatal(err)
		}
		if state != RoundDone || stepState != StepStopped {
			t.Errorf("doFinish: round=%q step=%q, want done/stopped", state, stepState)
		}
		if ended, _ := a.heldRun(); !ended.Valid {
			t.Errorf("doFinish: held run was not ended")
		}
	})

	t.Run("doEnd", func(t *testing.T) {
		a, g, _, sid, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-doend", true)
		now := a.s.nowMS()
		// Close the open run while the session is still alive and the round is running.
		if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'released' WHERE ended_at IS NULL`, now); err != nil {
			t.Fatal(err)
		}

		a.tick(reviewAuditRecheck + time.Second)
		a.s.Wait()

		var state, stepState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if err := a.s.db.R.QueryRow(`SELECT state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState); err != nil {
			t.Fatal(err)
		}
		if state != RoundInterrupted || stepState != StepStopped {
			t.Errorf("doEnd: round=%q step=%q, want interrupted/stopped", state, stepState)
		}
		// Path 3.1 (WP-2378): interrupted review on ended run dispatches pre-PR
		// fixer or escalates cleanly without opening an unarmed fallback PR.
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("doEnd: opened %d unarmed PRs after run ended, want 0", len(created))
		}
		var queued int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ? AND state = 'queued'`,
			sid, fmt.Sprintf("review:%d", roundID)).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if queued != 0 {
			t.Errorf("doEnd: queued review:%d messages = %d, want 0", roundID, queued)
		}
	})
}

// WP-2258 Bug 2: when one session has multiple pending held review rounds
// (e.g. taskless run=0 rounds), reviveHeldRounds must NOT clobber an active
// autopilot_steps row carrying one round with another round, and once the
// active round finishes, the next pending round must be picked up cleanly.
func TestReviveHeldRoundsNoThrashingAcrossMultipleRounds(t *testing.T) {
	a, _, g := firstEnv(t)
	if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	g.heads["wp-2258-branch-a"] = shippedHead
	g.heads["wp-2258-branch-b"] = shippedHead
	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-multi-round", "laptop", "antigravity", "/work/app")
	if sid == 0 {
		t.Fatal("EnsureCLISession returned 0")
	}
	ag.Session = sid

	// Ship two distinct taskless branches from the same session so both rounds
	// are pending in work_log (round2 is now on autopilot_steps, round1 has no step).
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-2258-branch-a", Title: "Branch A", Body: "A.",
		Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ship branch A = %+v, %v", res, err)
	}
	var round1 int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&round1); err != nil {
		t.Fatal(err)
	}

	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-2258-branch-b", Title: "Branch B", Body: "B.",
		Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ship branch B = %+v, %v", res, err)
	}
	var round2 int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&round2); err != nil {
		t.Fatal(err)
	}
	if round1 == round2 {
		t.Fatalf("expected distinct rounds, got %d", round1)
	}

	// Advance past heldStopLost (3m) and start round2's audit so round2's step
	// is active in StepWaiting (WaitAudit).
	a.tick(time.Second)
	var stepBefore stepRow
	if err := a.s.db.R.QueryRow(`SELECT review_id, state, created_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepBefore.reviewID, &stepBefore.state, &stepBefore.createdAt); err != nil {
		t.Fatal(err)
	}
	if stepBefore.reviewID.Int64 != round2 || stepBefore.state != StepWaiting {
		t.Fatalf("expected active waiting step on round2=%d, got review=%d state=%q", round2, stepBefore.reviewID.Int64, stepBefore.state)
	}

	// Simulate several 60s sweepRounds ticks past heldStopLost: reviveHeldRounds
	// must NOT clobber round2's active step with round1.
	a.setClock(a.clockNow().Add(heldStopLost + time.Minute))
	for i := range 3 {
		a.s.sweepRounds(a.ctx)
		var curReview sql.NullInt64
		var curState string
		var curCreated int64
		if err := a.s.db.R.QueryRow(`SELECT review_id, state, created_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&curReview, &curState, &curCreated); err != nil {
			t.Fatal(err)
		}
		if curReview.Int64 != round2 || curState != StepWaiting || curCreated != stepBefore.createdAt {
			t.Fatalf("sweep %d clobbered active step on round2=%d: got review=%d state=%q created=%d (want %d)",
				i+1, round2, curReview.Int64, curState, curCreated, stepBefore.createdAt)
		}
		a.setClock(a.clockNow().Add(time.Minute))
	}

	// Complete round2's audit with 0 findings so round2 ships and its step stops.
	var audit2 int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", round2)).Scan(&audit2); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Clean', to_sha = ?, finished_at = ? WHERE id = ?`,
		shippedHead, a.s.nowMS(), audit2); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 1 || created[0].Head != "wp-2258-branch-b" {
		t.Fatalf("after round2 clean audit, created = %+v, want 1 PR for branch B", created)
	}
	// Once round2 ships and frees the session's step, reviveHeldRounds picks up
	// round1 cleanly onto autopilot_steps without releasing it unreviewed.
	var pickedReview sql.NullInt64
	var stepState string
	if err := a.s.db.R.QueryRow(`SELECT review_id, state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&pickedReview, &stepState); err != nil {
		t.Fatal(err)
	}
	if pickedReview.Int64 != round1 || stepState != StepDue {
		t.Fatalf("after round2 shipped, step = (review=%d, state=%q), want (review=%d, %q)", pickedReview.Int64, stepState, round1, StepDue)
	}

	// Round1 now runs its audit cleanly and ships branch A too.
	a.tick(time.Second)
	var audit1 int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", round1)).Scan(&audit1); err != nil {
		t.Fatalf("expected audit for revived round1=%d: %v", round1, err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Clean', to_sha = ?, finished_at = ? WHERE id = ?`,
		shippedHead, a.s.nowMS(), audit1); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 2 {
		t.Fatalf("after round1 clean audit, created = %+v, want 2 PRs (branch B and branch A)", created)
	}
}

// WP-2258 Bug 2 (simultaneous orphans): when a session has no active step and
// two orphaned pending held rounds, a single reviveHeldRounds call must pick
// up only the oldest round (FIFO) without immediately clobbering it with the
// second round in the same pass.
func TestReviveHeldRoundsPicksOnePerSessionPerPass(t *testing.T) {
	a, _, _ := firstEnv(t)
	if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-orphans", "laptop", "antigravity", "/work/app")
	ag.Session = sid

	for _, br := range []string{"wp-2258-orphan-1", "wp-2258-orphan-2"} {
		if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: br, Title: br, Body: "Body.",
			Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		}); err != nil || res.Held == "" {
			t.Fatalf("ship %s = %+v, %v", br, res, err)
		}
	}
	var round1 int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id ASC LIMIT 1`).Scan(&round1); err != nil {
		t.Fatal(err)
	}
	// Remove the step so both rounds are orphaned.
	if _, err := a.s.db.W.Exec(`DELETE FROM autopilot_steps WHERE session_id = ?`, sid); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(heldStopLost + time.Minute))
	a.s.reviveHeldRounds(a.ctx)

	var pickedReview sql.NullInt64
	var stepState string
	if err := a.s.db.R.QueryRow(`SELECT review_id, state FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&pickedReview, &stepState); err != nil {
		t.Fatal(err)
	}
	if pickedReview.Int64 != round1 || stepState != StepDue {
		t.Fatalf("reviveHeldRounds picked review=%d state=%q, want oldest round=%d %q", pickedReview.Int64, stepState, round1, StepDue)
	}
}

// WP-2258 (Audit #3552.1, #3598.2, #3598.11, #3598.16) & WP-2378: when Waypoint
// halts/escalates an unsettled held round (shipRound with why != ""), it opens
// no unarmed PR, cancels any queued review-compact job, and stops a StepStarting
// step for that round immediately, while never stopping a StepStarting step
// carrying a different round on the same session.
func TestHeldReleaseStopsStartingStepAfterOpen(t *testing.T) {
	t.Run("stops_starting_and_cancels_compact_even_on_503", func(t *testing.T) {
		a, g, _, sid, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-starting-503", true)
		now := a.s.nowMS()
		if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ?, job_id = 42 WHERE session_id = ?`, StepStarting, sid); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO runner_jobs(kind, owner_id, label, input, timeout, state, source, source_id, created_at)
			VALUES (?, ?, 'box', '{}', 300, 'queued', ?, ?, ?)`,
			JobMessage, a.admin.User.ID, reviewCompactSource, roundID, now); err != nil {
			t.Fatal(err)
		}
		g.createErr = &forgeAPIError{status: 503, body: "down"}
		if err := a.s.shipRound(a.ctx, shipRoundIn{round: roundID, why: "no report came back"}); err != nil {
			t.Fatalf("unexpected error escalating unsettled round: %v", err)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d unarmed PRs, want 0", len(created))
		}
		var stepState, stepReason, compactState string
		if err := a.s.db.R.QueryRow(`SELECT state, reason FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState, &stepReason); err != nil {
			t.Fatal(err)
		}
		if stepState != StepStopped || stepReason != "stopped" {
			t.Errorf("on unsettled escalation, StepStarting step = (%q, %q), want (%q, %q)", stepState, stepReason, StepStopped, "stopped")
		}
		if err := a.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE source = ? AND source_id = ?`, reviewCompactSource, roundID).Scan(&compactState); err != nil {
			t.Fatal(err)
		}
		if compactState != "cancelled" {
			t.Errorf("queued review-compact job state = %q, want 'cancelled'", compactState)
		}
	})

	t.Run("leaves_other_rounds_starting_step_alone", func(t *testing.T) {
		a, g, ag, sid, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-starting-other", true)
		g.heads["wp-2258-starting-second"] = shippedHead
		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-2258-starting-second", Title: "Second", Body: "Body.",
			Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || res.Held == "" {
			t.Fatalf("second ship = %+v, %v", res, err)
		}
		var otherRound int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND id != ? ORDER BY id DESC LIMIT 1`, roundID).Scan(&otherRound); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ?, review_id = ?, job_id = 99 WHERE session_id = ?`, StepStarting, otherRound, sid); err != nil {
			t.Fatal(err)
		}
		if err := a.s.shipRound(a.ctx, shipRoundIn{round: roundID, why: "no report came back"}); err != nil {
			t.Fatal(err)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d unarmed PRs, want 0", len(created))
		}
		var stepState string
		var gotReview sql.NullInt64
		if err := a.s.db.R.QueryRow(`SELECT state, review_id FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState, &gotReview); err != nil {
			t.Fatal(err)
		}
		if stepState != StepStarting || gotReview.Int64 != otherRound {
			t.Errorf("unrelated round's StepStarting step was modified: state=%q review=%d, want starting/%d", stepState, gotReview.Int64, otherRound)
		}
	})

	// Audit #3622.2 / #3598.11: when the round is already RoundFailed,
	// stopShipWith still cancels the queued review-compact job and stops the
	// StepStarting step without opening an unarmed PR.
	t.Run("shipRecord_cancels_compact_when_skipRound_not_called", func(t *testing.T) {
		a, g, _, sid, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-shiprecord-compact", true)
		now := a.s.nowMS()
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, ended_at = ?, reason = 'prior failure' WHERE id = ?`, RoundFailed, now, roundID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ?, job_id = 42 WHERE session_id = ?`, StepStarting, sid); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO runner_jobs(kind, owner_id, label, input, timeout, state, source, source_id, created_at)
			VALUES (?, ?, 'box', '{}', 300, 'queued', ?, ?, ?)`,
			JobMessage, a.admin.User.ID, reviewCompactSource, roundID, now); err != nil {
			t.Fatal(err)
		}
		if err := a.s.shipRound(a.ctx, shipRoundIn{round: roundID, why: "no report came back"}); err != nil {
			t.Fatal(err)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("opened %d unarmed PRs, want 0", len(created))
		}
		var stepState, stepReason, compactState string
		if err := a.s.db.R.QueryRow(`SELECT state, reason FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState, &stepReason); err != nil {
			t.Fatal(err)
		}
		if stepState != StepStopped || stepReason != "stopped" {
			t.Errorf("step = (%q, %q), want (%q, %q)", stepState, stepReason, StepStopped, "stopped")
		}
		if err := a.s.db.R.QueryRow(`SELECT state FROM runner_jobs WHERE source = ? AND source_id = ?`, reviewCompactSource, roundID).Scan(&compactState); err != nil {
			t.Fatal(err)
		}
		if compactState != "cancelled" {
			t.Errorf("queued review-compact job state = %q, want 'cancelled' via stopShipWith", compactState)
		}
	})
}

// WP-2258 (Audit #3552.2 & #3552.17): reviveHeldRounds must NOT clobber a
// live next-task step (review_id IS NULL, e.g. from Start or /wp next) or a
// StepStarting step on the same session.
func TestReviveHeldRoundsPreservesNextTaskAndStartingSteps(t *testing.T) {
	for _, stState := range []string{StepDue, StepWaiting, StepStarting} {
		t.Run(stState, func(t *testing.T) {
			a, _, _ := firstEnv(t)
			if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
				t.Fatal(err)
			}
			ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
			sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-next-"+stState, "laptop", "antigravity", "/work/app")
			ag.Session = sid

			if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
				Project: a.p.Key, Head: "wp-2258-preserve-" + stState, Title: "Preserve", Body: "Body.",
				Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
			}); err != nil || res.Held == "" {
				t.Fatalf("ship = %+v, %v", res, err)
			}
			// Replace the step with a live next-task step (review_id IS NULL).
			if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET review_id = NULL, state = ?, detail = 'you typed /wp next' WHERE session_id = ?`, stState, sid); err != nil {
				t.Fatal(err)
			}
			a.setClock(a.clockNow().Add(heldStopLost + time.Minute))
			a.s.reviveHeldRounds(a.ctx)

			var gotReview sql.NullInt64
			var gotState, gotDetail string
			if err := a.s.db.R.QueryRow(`SELECT review_id, state, detail FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&gotReview, &gotState, &gotDetail); err != nil {
				t.Fatal(err)
			}
			if gotReview.Valid || gotState != stState || gotDetail != "you typed /wp next" {
				t.Fatalf("reviveHeldRounds clobbered %s next-task step: got review=%v state=%q detail=%q", stState, gotReview, gotState, gotDetail)
			}
		})
	}
}

// WP-2258 (Audit #3552.10): non-CLI (Claude) idle sessions in RoundRunning with
// an agreeing mark check advance via advanceStep instead of looping StepWaiting.
func TestNonCLIIdleRoundRunningAdvancesOnAgreeingCheck(t *testing.T) {
	a, _, g, first := shippedWithBox(t)
	g.heads["wp-1-first"] = shippedHead
	roundID := a.heldRound()
	a.stopWith("Waiting for review.")
	a.tick(61 * time.Second)

	var auditID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	now := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = '1 finding', to_sha = ?, finished_at = ? WHERE id = ?`,
		shippedHead, now, auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, note, decided_at)
		VALUES (?, 1, 'Race', 'a.go', 1, 'high', 'p', 'rejected', 'safe', ?)`, auditID, now); err != nil {
		t.Fatal(err)
	}
	// Mark round running, session idle, and check agreed.
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'running', started_at = ?, before_pr = json_set(before_pr, '$.shipped_head_sha', ?, '$.shipped_head_time', ?) WHERE id = ?`,
		now, shippedHead, shippedHeadTime, roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionIdle, a.session); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, purpose, status, owner_id, request_key, session_id, created_at, finished_at, settled_at)
		VALUES (?, 1, 'acme/app', 'branch', 'wp-1-first', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.p.ID, shippedHead, AuditCheck, AuditDone, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), a.session, now, now, now); err != nil {
		t.Fatal(err)
	}

	a.setClock(a.clockNow().Add(reviewAuditRecheck + time.Second))
	a.s.RunAutopilot(a.ctx)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 1 {
		t.Fatalf("non-CLI idle RoundRunning with agreeing check opened %d PRs, want 1 (task %s)", len(created), first.Key)
	}
	var state string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != RoundDone {
		t.Errorf("round state = %q, want %q", state, RoundDone)
	}
}

// WP-2258 (Audit #3612.1 / #3598.8): when a task-bound cliPolled held round's
// agent run has ended and the forge keeps returning 503 past heldShipRetry,
// heldUnshipped returns "" (run already ended) so advanceStep stops the step
// with StopYours ("Waypoint keeps retrying in the background") and hands off
// cleanly to shipSettledRounds once the forge recovers.
func TestCLIPolledEndedRunForgeOutageStopsWithBackgroundRetry(t *testing.T) {
	a, g, _, sid, _, roundID, auditID := cliPolledRunningEnv(t, "wp-2258-ended-outage", true)
	now := a.s.nowMS()
	// Mark findings cleanly decided with agreeing mark check and RoundDone so
	// decideEnded returns doShip (exercising ended-run forge outage retry + handoff).
	if _, err := a.s.db.W.Exec(`UPDATE code_audit_findings SET severity = 'low', state = 'rejected', note = 'Safe', decided_at = ? WHERE audit_id = ?`, now, auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'done', ended_at = ?, before_pr = json_set(before_pr, '$.shipped_head_sha', ?, '$.shipped_head_time', ?) WHERE id = ?`,
		now, shippedHead, shippedHeadTime, roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, purpose, status, owner_id, request_key, session_id, created_at, finished_at, settled_at)
		VALUES (?, 1, 'acme/app', 'branch', 'wp-2258-ended-outage', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.p.ID, shippedHead, AuditCheck, AuditDone, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), sid, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'done' WHERE id = (SELECT run_id FROM work_log WHERE id = ?)`, now, roundID); err != nil {
		t.Fatal(err)
	}
	g.createErr = &forgeAPIError{status: 503, body: "upstream outage"}

	// First tick: decideEnded returns doShip -> shipOwed tries to open and hits 503 (sets ShipFirst).
	a.tick(reviewAuditRecheck + time.Second)
	bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
	if bp == nil || bp.ShipFirst == 0 {
		t.Fatalf("after first 503, before_pr = %+v, want ShipFirst > 0", bp)
	}

	// Cross heldShipRetry: advanceStep gives up retrying inline and stops with
	// StopYours + background-retry detail because the run already ended.
	a.tick(heldShipRetry + time.Minute)
	var stepState, stepReason, stepDetail string
	if err := a.s.db.R.QueryRow(`SELECT state, reason, detail FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stepState, &stepReason, &stepDetail); err != nil {
		t.Fatal(err)
	}
	if stepState != StepStopped || stepReason != StopYours || !strings.Contains(stepDetail, "Waypoint keeps retrying in the background") {
		t.Fatalf("step = (%q, %q, %q), want (%q, %q, containing background retry)", stepState, stepReason, stepDetail, StepStopped, StopYours)
	}

	// Audit #3622.1 / #3598.3: fill the table with 55 newer ended-session rounds
	// that are either halted (ship_stop != '') or not yet due (ship_next > now).
	// None may consume LIMIT 50 slots and starve this older due ended-run round.
	g.createErr = nil
	bp = roundBeforePR(a.ctx, a.s.db.R, roundID)
	dueAt := time.UnixMilli(bp.ShipNext).Add(time.Second)
	futureNext := dueAt.Add(time.Hour).UnixMilli()
	endedSess := a.s.EnsureCLISession(a.ctx, &Actor{User: a.admin.User, Agent: "google/antigravity"}, "antigravity-ended-filler", "laptop", "antigravity", "/work/app")
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET ended_at = ? WHERE id = ?`, dueAt.UnixMilli()-1000, endedSess); err != nil {
		t.Fatal(err)
	}
	for i := range 55 {
		bpJSON := fmt.Sprintf(`{"project":%q,"head":"wp-2258-filler-%d","title":"Filler","ship_first":%d,"ship_next":%d}`, a.p.Key, i, dueAt.UnixMilli()-5000, futureNext)
		if i%2 == 0 {
			bpJSON = fmt.Sprintf(`{"project":%q,"head":"wp-2258-filler-%d","title":"Filler","ship_first":%d,"ship_stop":"gave up"}`, a.p.Key, i, dueAt.UnixMilli()-5000)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO work_log(kind, session_id, state, reason, before_pr, created_at, updated_at, ended_at)
			VALUES ('review', ?, 'failed', 'no report came back', ?, ?, ?, ?)`,
			endedSess, bpJSON, dueAt.UnixMilli()-6000, dueAt.UnixMilli()-1000, dueAt.UnixMilli()-1000); err != nil {
			t.Fatal(err)
		}
	}

	// Forge recovers: shipSettledRounds skips all 55 newer halted/not-yet-due
	// rounds and opens the older due ended-run PR cleanly.
	a.setClock(dueAt)
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 1 || created[0].Head != "wp-2258-ended-outage" {
		t.Fatalf("after recovery, shipSettledRounds opened %+v, want 1 PR for wp-2258-ended-outage", created)
	}
}

// WP-2258 (Audit #3612.2 / #3598.10): non-CLI (Claude) idle sessions in
// RoundRunning handle doWait ("waiting on Waypoint"), doRelease (falls through
// to shipOwed and opens unarmed), and doEnd (runs endRunningStepRound including
// shipEnds and stale review-news cancellation).
func TestNonCLIIdleRoundRunningReleaseEndAndWait(t *testing.T) {
	setupClaudeRunning := func(t *testing.T) (*apEnv, *shipForge, int64, int64) {
		t.Helper()
		a, _, g, _ := shippedWithBox(t)
		g.heads["wp-1-first"] = shippedHead
		roundID := a.heldRound()
		a.stopWith("Waiting for review.")
		a.tick(61 * time.Second)

		var auditID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
			t.Fatal(err)
		}
		now := a.s.nowMS()
		if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = '1 finding', to_sha = ?, finished_at = ? WHERE id = ?`,
			shippedHead, now, auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem, state, note, decided_at)
			VALUES (?, 1, 'Race', 'a.go', 1, 'high', 'p', 'rejected', 'safe', ?)`, auditID, now); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = 'running', started_at = ?, updated_at = ?, before_pr = json_set(before_pr, '$.shipped_head_sha', ?, '$.shipped_head_time', ?) WHERE id = ?`,
			now, now, shippedHead, shippedHeadTime, roundID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionIdle, a.session); err != nil {
			t.Fatal(err)
		}
		return a, g, roundID, auditID
	}

	t.Run("doWait_sets_waiting_on_Waypoint_detail", func(t *testing.T) {
		a, g, roundID, _ := setupClaudeRunning(t)
		now := a.s.nowMS()
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, purpose, status, owner_id, request_key, session_id, created_at)
			VALUES (?, 1, 'acme/app', 'branch', 'wp-1-first', ?, ?, ?, ?, ?, ?, ?)`,
			a.p.ID, shippedHead, AuditCheck, AuditRunning, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), a.session, now); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(reviewAuditRecheck + time.Second))
		a.s.RunAutopilot(a.ctx)
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("expected wait while check is running, opened %d PRs", len(created))
		}
		var stepState, detail string
		if err := a.s.db.R.QueryRow(`SELECT state, detail FROM autopilot_steps WHERE session_id = ?`, a.session).Scan(&stepState, &detail); err != nil {
			t.Fatal(err)
		}
		if stepState != StepWaiting || !strings.Contains(detail, "waiting on Waypoint:") {
			t.Errorf("step = (%q, %q), want (%q, containing 'waiting on Waypoint:')", stepState, detail, StepWaiting)
		}
	})

	t.Run("doRelease_falls_through_and_opens_unarmed", func(t *testing.T) {
		a, g, roundID, _ := setupClaudeRunning(t)
		now := a.s.nowMS()
		// Disagreed mark check older than heldScreenWait -> Path 3.1 (WP-2378) routes
		// through doFix / escalation and NEVER opens an unarmed fallback PR.
		old := now - (heldScreenWait + time.Minute).Milliseconds()
		res, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, ref, to_sha, purpose, status, owner_id, request_key, session_id, created_at, finished_at)
			VALUES (?, 1, 'acme/app', 'branch', 'wp-1-first', ?, ?, ?, ?, ?, ?, ?, ?)`,
			a.p.ID, shippedHead, AuditCheck, AuditDone, a.admin.User.ID, fmt.Sprintf(checkAuditKey, roundID), a.session, old, old)
		if err != nil {
			t.Fatal(err)
		}
		checkID, _ := res.LastInsertId()
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
			VALUES (?, 1, 'Disagree', 'a.go', 1, 'high', 'rejection wrong')`, checkID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET updated_at = ? WHERE id = ?`, old, roundID); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(reviewAuditRecheck + time.Second))
		a.s.RunAutopilot(a.ctx)
		a.s.Wait()
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("non-CLI idle disagreed check opened %d unarmed PRs, want 0", len(created))
		}
		bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
		if bp == nil || (bp.FixJobID == 0 && bp.ShipStop == "") {
			t.Fatalf("non-CLI idle disagreed check stranded silently: before_pr = %+v, want FixJobID or ShipStop set", bp)
		}
	})

	t.Run("doEnd_runs_endRunningStepRound_and_shipEnds", func(t *testing.T) {
		a, g, roundID, _ := setupClaudeRunning(t)
		now := a.s.nowMS()
		// Seed a prior failed ship attempt (ship_first) and a queued review:<round>
		// session message; with no check audit, decideIdle returns doEnd.
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET before_pr = json_set(before_pr, '$.ship_first', ?, '$.ship_err', '503 outage') WHERE id = ?`,
			now-int64(time.Minute/time.Millisecond), roundID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO session_messages(session_id, step_key, body, state, created_at) VALUES (?, ?, 'stale findings', 'queued', ?)`,
			a.session, fmt.Sprintf("review:%d", roundID), now); err != nil {
			t.Fatal(err)
		}
		// shipEnds writes before_pr.ship_stop, so shipOwed leaves the round closed.
		a.setClock(a.clockNow().Add(reviewAuditRecheck + time.Second))
		a.s.RunAutopilot(a.ctx)
		a.s.Wait()

		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("after shipEnds on doEnd, opened %d PRs, want 0", len(created))
		}
		var state string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != RoundDone {
			t.Errorf("round state = %q, want %q (ended by shipEnds)", state, RoundDone)
		}
		if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp == nil || bp.ShipStop == "" {
			t.Errorf("before_pr = %+v, want ShipStop set by endRunningStepRound's shipEnds", bp)
		}
		var queued int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ? AND state = 'queued'`,
			a.session, fmt.Sprintf("review:%d", roundID)).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if queued != 0 {
			t.Errorf("queued review:%d session messages = %d, want 0", roundID, queued)
		}
	})

	t.Run("doEnd_without_shipFirst_marks_failed_and_cancels_news", func(t *testing.T) {
		a, _, roundID, _ := setupClaudeRunning(t)
		now := a.s.nowMS()
		if _, err := a.s.db.W.Exec(`INSERT INTO session_messages(session_id, step_key, body, state, created_at) VALUES (?, ?, 'stale findings', 'queued', ?)`,
			a.session, fmt.Sprintf("review:%d", roundID), now); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(reviewAuditRecheck + time.Second))
		a.s.RunAutopilot(a.ctx)
		a.s.Wait()

		var state, reason string
		if err := a.s.db.R.QueryRow(`SELECT state, reason FROM work_log WHERE id = ?`, roundID).Scan(&state, &reason); err != nil {
			t.Fatal(err)
		}
		if state != RoundFailed || !strings.Contains(reason, "session went idle") {
			t.Errorf("round = (%q, %q), want (%q, containing 'session went idle')", state, reason, RoundFailed)
		}
		var queued int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ? AND state = 'queued'`,
			a.session, fmt.Sprintf("review:%d", roundID)).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if queued != 0 {
			t.Errorf("queued review:%d session messages = %d, want 0", roundID, queued)
		}
	})
}

// WP-2258 (Audit #3652.1): a pending held round queued behind a live step on
// the same session must NOT be released unreviewed by shipSettledRounds once
// heldScreenWait (2h) passes; once the active step finishes, reviveHeldRounds
// picks up the queued round and advanceStep starts its adversarial audit.
func TestQueuedPendingRoundNotReleasedUnreviewedBehindBusyStep(t *testing.T) {
	a, _, g := firstEnv(t)
	if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	g.heads["wp-2258-queued-a"] = shippedHead
	g.heads["wp-2258-queued-b"] = shippedHead

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-queued-2h", "laptop", "antigravity", "/work/app")
	ag.Session = sid

	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-2258-queued-a", Title: "Queued A", Body: "Body A.",
		Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ship A = %+v, %v", res, err)
	}
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-2258-queued-b", Title: "Running B", Body: "Body B.",
		Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ship B = %+v, %v", res, err)
	}
	var roundA, roundB int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id ASC LIMIT 1`).Scan(&roundA); err != nil {
		t.Fatal(err)
	}
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundB); err != nil {
		t.Fatal(err)
	}

	// Advance round B into RoundRunning (audit found 1 finding, delivered to CLI).
	a.tick(time.Second)
	var auditB int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundB)).Scan(&auditB); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = '1 finding', to_sha = ?, finished_at = ? WHERE id = ?`,
		shippedHead, a.s.nowMS(), auditB); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
		VALUES (?, 1, 'Bug', 'a.go', 1, 'high', 'p')`, auditB); err != nil {
		t.Fatal(err)
	}
	a.tick(reviewAuditRecheck + time.Second)

	// Advance past heldScreenWait (2h) while round B is still running (under 3h05m).
	// Neither reviveHeldRounds nor shipSettledRounds may touch queued round A.
	a.setClock(a.clockNow().Add(heldScreenWait + 15*time.Minute))
	a.s.reviveHeldRounds(a.ctx)
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()

	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("queued round A was released unreviewed while round B was running: %+v", created)
	}
	var stateA string
	if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundA).Scan(&stateA); err != nil {
		t.Fatal(err)
	}
	if stateA != RoundPending {
		t.Fatalf("round A state = %q after 2h15m behind running round B, want %q", stateA, RoundPending)
	}

	// Now let round B cross 3h05m and ship, freeing the session step; round A
	// must then be revived and get its adversarial audit started.
	a.tick(time.Hour)
	a.s.Wait()
	a.setClock(a.clockNow().Add(heldStopLost + time.Minute))
	a.s.reviveHeldRounds(a.ctx)
	var picked sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT review_id FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&picked); err != nil {
		t.Fatal(err)
	}
	if picked.Int64 != roundA {
		t.Fatalf("after round B finished, step review_id = %d, want queued round A (%d)", picked.Int64, roundA)
	}
	a.tick(time.Second)
	var auditA int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM code_audits WHERE request_key LIKE ?`, fmt.Sprintf("review-round:%d%%", roundA)).Scan(&auditA); err != nil {
		t.Fatal(err)
	}
	if auditA == 0 {
		t.Fatalf("queued round A audits = 0, want >= 1 (reviewed after round B finished)")
	}
}

// WP-2258 (Audit #3652.2): a taskless round stopped by Waypoint (state='done',
// before_pr.ship_stop set by stopShipWith) in an open session must NOT be
// re-shipped by shipSettledRounds or advanceRound.
func TestStoppedTasklessRoundNotReshippedInOpenSession(t *testing.T) {
	a, g, _, sid, _, roundID, auditID := cliPolledRunningEnv(t, "wp-2258-stopped-tl", false)
	now := a.s.nowMS()
	if _, err := a.s.db.W.Exec(`UPDATE code_audit_findings SET state = 'fixed', note = 'done', decided_at = ? WHERE audit_id = ?`, now, auditID); err != nil {
		t.Fatal(err)
	}
	// Simulate stopShipWith: state='done', ship_stop set, step stopped, session still open.
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, read_state = ?, ended_at = ?, before_pr = json_set(before_pr, '$.ship_stop', 'Waypoint gave up') WHERE id = ?`,
		RoundDone, readDone, now, roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ? WHERE session_id = ?`, StepStopped, sid); err != nil {
		t.Fatal(err)
	}

	a.s.shipSettledRounds(a.ctx)
	if _, err := a.s.advanceRound(a.ctx, roundID); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("stopped taskless round was re-shipped in open session: %+v", created)
	}
}

// WP-2258 (Audit #3652.6): an ended-run round whose ship_first has aged past
// shipGiveUp (24h) is selected by shipSettledRounds even while ship_next is
// still in the future, letting decideEnded -> doEnd -> shipEnds record ship_stop
// immediately without waiting up to 6h for ship_next.
func TestEndedRunShipGiveUpSelectedBeforeFutureShipNext(t *testing.T) {
	a, g, _, _, _, roundID, _ := cliPolledRunningEnv(t, "wp-2258-giveup-future-next", true)
	now := a.s.nowMS()
	oldFirst := now - (shipGiveUp + time.Minute).Milliseconds()
	futureNext := now + (2 * time.Hour).Milliseconds()
	if _, err := a.s.db.W.Exec(`UPDATE agent_runs SET ended_at = ?, outcome = 'done' WHERE id = (SELECT run_id FROM work_log WHERE id = ?)`, now-60_000, roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, ended_at = ?, reason = 'no report came back',
		before_pr = json_set(before_pr, '$.ship_first', ?, '$.ship_next', ?, '$.ship_err', '503 still down') WHERE id = ?`,
		RoundFailed, now-60_000, oldFirst, futureNext, roundID); err != nil {
		t.Fatal(err)
	}

	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 0 {
		t.Fatalf("past-giveUp ended-run round opened %+v instead of stopping", created)
	}
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp == nil || bp.ShipStop == "" {
		t.Fatalf("before_pr = %+v, want ShipStop recorded via shipGiveUp arm before future ShipNext", bp)
	}
}

// Audit #3740.1: open-run Done rounds whose ship is backing off (ship_next in
// the future) are selected by shipSettledRounds' running/done arm and then
// skipped by shipDue; 55 newer ones must not fill the LIMIT 50 window ahead of
// an older round whose next try is due.
func TestShipSettledRoundsDueRoundNotCrowdedByBackingOffDoneRounds(t *testing.T) {
	a, g, _, sid, _, roundID, auditID := cliPolledRunningEnv(t, "wp-2258-crowded", true)
	// Make roundID a cleanly reviewed RoundDone round (0 findings) so
	// shipSettledRounds invokes shipReviewed and records retry backoff on 503.
	if _, err := a.s.db.W.Exec(`DELETE FROM code_audit_findings WHERE audit_id = ?`, auditID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ?, read_state = ?, ended_at = ?, updated_at = ? WHERE id = ?`,
		RoundDone, readDone, a.s.nowMS(), a.s.nowMS(), roundID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ?, reason = 'done' WHERE session_id = ?`, StepStopped, sid); err != nil {
		t.Fatal(err)
	}
	g.createErr = &forgeAPIError{status: 503, body: "upstream unavailable"}
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	g.createErr = nil
	a.setClock(a.clockNow().Add(heldShipRetry + time.Minute))
	if bp := roundBeforePR(a.ctx, a.s.db.R, roundID); bp == nil || bp.ShipFirst == 0 || bp.ShipNext > a.s.nowMS() {
		t.Fatalf("before_pr = %+v, want a failed ship whose next try is due", bp)
	}

	now := a.s.nowMS()
	for i := range 55 {
		bpJSON := fmt.Sprintf(`{"project":%q,"head":"wp-2258-done-filler-%d","title":"DoneFiller","ship_first":%d,"ship_next":%d}`,
			a.p.Key, i, now, now+time.Hour.Milliseconds())
		if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, run_id, kind, state, session_id, user_id, agent, before_pr, created_at, updated_at)
			SELECT issue_id, project_id, run_id, 'review', 'done', session_id, user_id, agent, ?, ?, ? FROM work_log WHERE id = ?`,
			bpJSON, now-30_000, now-30_000, roundID); err != nil {
			t.Fatal(err)
		}
	}
	a.s.shipSettledRounds(a.ctx)
	a.s.Wait()
	if created, _, _, _ := g.snapshot(); len(created) != 1 || created[0].Head != "wp-2258-crowded" {
		t.Fatalf("behind 55 backing-off done rounds, shipSettledRounds opened %+v, want 1 PR for wp-2258-crowded", created)
	}
}

// Audit #3740.2: pending held rounds on Claude sessions at work in a turn are
// skipped by reviveHeldRounds; 55 older ones must not fill its oldest-first
// LIMIT 50 window ahead of a newer round on an idle CLI session.
func TestReviveHeldRoundsNotStarvedByWorkingClaudeSessions(t *testing.T) {
	a, _, _ := firstEnv(t)
	if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
		t.Fatal(err)
	}
	created := a.s.nowMS()
	for i := range 55 {
		res, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, state, started_at, last_seen_at)
			VALUES (?, 'laptop', ?, 'claude', ?, ?, ?)`, a.admin.User.ID, fmt.Sprintf("claude-busy-%d", i), SessionWorking, created, created)
		if err != nil {
			t.Fatal(err)
		}
		busy, _ := res.LastInsertId()
		bpJSON := fmt.Sprintf(`{"project":%q,"head":"wp-2258-busy-%d","title":"Busy"}`, a.p.Key, i)
		if _, err := a.s.db.W.Exec(`INSERT INTO work_log(project_id, kind, state, session_id, user_id, agent, before_pr, created_at, updated_at)
			VALUES (?, 'review', 'pending', ?, ?, 'anthropic/claude', ?, ?, ?)`, a.p.ID, busy, a.admin.User.ID, bpJSON, created, created); err != nil {
			t.Fatal(err)
		}
	}

	ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-starved", "laptop", "antigravity", "/work/app")
	ag.Session = sid
	if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
		Project: a.p.Key, Head: "wp-2258-starved", Title: "Starved", Body: "Body.",
		Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
	}); err != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	var round int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' AND session_id = ?`, sid).Scan(&round); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`DELETE FROM autopilot_steps WHERE session_id = ?`, sid); err != nil {
		t.Fatal(err)
	}
	a.setClock(a.clockNow().Add(heldStopLost + time.Minute))
	// The Claude sessions are still at work in their turns.
	if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET last_seen_at = ? WHERE cli = 'claude' AND cli_id LIKE 'claude-busy-%'`, a.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	a.s.reviveHeldRounds(a.ctx)

	var picked sql.NullInt64
	if err := a.s.db.R.QueryRow(`SELECT review_id FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&picked); err != nil {
		t.Fatalf("no step revived for round %d behind 55 working Claude sessions' rounds: %v", round, err)
	}
	if picked.Int64 != round {
		t.Fatalf("revived step carries review %d, want %d", picked.Int64, round)
	}
	var claudeSteps int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM autopilot_steps st JOIN agent_sessions x ON x.id = st.session_id WHERE x.cli_id LIKE 'claude-busy-%'`).Scan(&claudeSteps); err != nil {
		t.Fatal(err)
	}
	if claudeSteps != 0 {
		t.Fatalf("reviveHeldRounds gave %d working Claude sessions a step, want 0", claudeSteps)
	}
}
