package core

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// shipWaitTestTimeout bounds each AwaitShipNewsFor call in these tests; the
// calls return as soon as news arrives, so it only has to outlast a loaded
// runner under -race.
const shipWaitTestTimeout = 30 * time.Second

// WP-2418: a CLI-polled session (e.g. Antigravity) with prompted != 0 and
// SessionWorking that is actively waiting in wp ship's AwaitShipNewsFor must
// receive completed pre-PR review findings (or a clean PR) instead of
// deadlocking in WaitPrompted, while genuinely interactive human turns (not
// waiting in AwaitShipNewsFor) stay protected by WaitPrompted.
func TestWaitPromptedAwaitShipNewsDeadlock(t *testing.T) {
	setupPending := func(t *testing.T, branch string, withTask, clean bool) (a *apEnv, g *shipForge, ag *Actor, sid int64, cliID string, task *IssueDetail, roundID, auditID int64) {
		t.Helper()
		a, _, g = firstEnv(t)
		// Keep only the remote audit runner (no local tmux FeatureAutopilot runner).
		if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
			t.Fatal(err)
		}
		g.heads[branch] = shippedHead
		cliID = "antigravity-" + branch
		ag = &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid = a.s.EnsureCLISession(a.ctx, ag, cliID, "laptop", "antigravity", "/work/app")
		if sid == 0 {
			t.Fatal("EnsureCLISession returned 0")
		}
		ag.Session = sid

		in := OpenPRInput{
			Project: a.p.Key, Head: branch, Title: "Ship " + branch, Body: "Changes.",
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

		// Queue the review audit on the first tick, then complete it.
		a.tick(time.Second)
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
			t.Fatalf("expected review audit for round %d: %v", roundID, err)
		}
		summary := "Found 1 issue"
		if clean {
			summary = "No issues found"
		}
		if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = ?, to_sha = ?, finished_at = ? WHERE id = ?`,
			summary, shippedHead, a.s.nowMS(), auditID); err != nil {
			t.Fatal(err)
		}
		if !clean {
			if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
				VALUES (?, 1, 'Deadlock on WaitPrompted', 'internal/core/autopilot_step.go', 1809, 'high', 'Mutual deadlock with AwaitShipNews.')`, auditID); err != nil {
				t.Fatal(err)
			}
		}
		return a, g, ag, sid, cliID, task, roundID, auditID
	}

	sendPrompt := func(t *testing.T, a *apEnv, ag *Actor, cliID, text string) {
		t.Helper()
		a.setClock(a.clockNow().Add(time.Second))
		if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			Event:     "UserPromptSubmit",
			SessionID: cliID,
			Machine:   "laptop",
			CLI:       "antigravity",
			Prompt:    text,
			At:        a.clockNow().UnixMilli(),
		}}); err != nil {
			t.Fatalf("SessionHook(UserPromptSubmit): %v", err)
		}
	}

	stepOf := func(t *testing.T, a *apEnv, sid int64) (state, reason, detail string) {
		t.Helper()
		if err := a.s.db.R.QueryRow(`SELECT state, reason, detail FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&state, &reason, &detail); err != nil {
			t.Fatalf("read autopilot_steps for session %d: %v", sid, err)
		}
		return state, reason, detail
	}

	sessionState := func(t *testing.T, a *apEnv, sid int64) string {
		t.Helper()
		x, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, sid), a.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		return x.State
	}
	stopAtOf := func(t *testing.T, a *apEnv, sid int64) (stopAt int64) {
		t.Helper()
		if err := a.s.db.R.QueryRow(`SELECT stop_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&stopAt); err != nil {
			t.Fatal(err)
		}
		return stopAt
	}

	stepRowOf := func(t *testing.T, a *apEnv, sid int64) *stepRow {
		t.Helper()
		st, err := scanStep(a.s.db.R.QueryRow(`SELECT `+stepCols+` FROM autopilot_steps WHERE session_id = ?`, sid))
		if err != nil {
			t.Fatalf("no autopilot step for session %d: %v", sid, err)
		}
		return st
	}

	t.Run("task round delivers findings to active AwaitShipNews despite prompt", func(t *testing.T) {
		a, _, ag, sid, cliID, task, roundID, _ := setupPending(t, "wp-2418-active", true, false)

		type waitRes struct {
			news *ShipNews
			err  error
		}
		done := make(chan waitRes, 1)
		go func() {
			news, err := a.s.AwaitShipNewsFor(a.ctx, ag, cliID, "laptop", task.Key, "", shipWaitTestTimeout)
			done <- waitRes{news, err}
		}()
		deadline := time.Now().Add(shipWaitTestTimeout)
		for !a.s.shipWaits.held(sid, shipWaitKey{task: task.ID}, a.s.now()) {
			if time.Now().After(deadline) {
				t.Fatal("AwaitShipNewsFor never registered ship wait hold")
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Prompt arrives while wp ship is actively waiting in AwaitShipNewsFor:
		// reviewWaitsForPerson must not demote the step to WaitPrompted.
		sendPrompt(t, a, ag, cliID, "checking status while wp ship waits")
		if got := sessionState(t, a, sid); got != SessionWorking {
			t.Fatalf("session state after prompt = %q, want %q", got, SessionWorking)
		}
		if _, reason, detail := stepOf(t, a, sid); reason == WaitPrompted {
			t.Fatalf("UserPromptSubmit while AwaitShipNewsFor active put step in WaitPrompted (%q)", detail)
		}

		// Advance autopilot: must deliver findings instead of looping in WaitPrompted.
		a.tick(reviewAuditRecheck + time.Second)

		select {
		case r := <-done:
			if r.err != nil {
				t.Fatalf("AwaitShipNewsFor error: %v", r.err)
			}
			if r.news == nil || r.news.Outcome != ShipNewsFindings || !strings.Contains(r.news.Text, "Deadlock on WaitPrompted") {
				t.Fatalf("AwaitShipNewsFor = %+v, want ShipNewsFindings with finding text", r.news)
			}
		case <-time.After(shipWaitTestTimeout):
			st, reason, detail := stepOf(t, a, sid)
			t.Fatalf("AwaitShipNewsFor deadlocked; step = (%q, %q, %q)", st, reason, detail)
		}

		var roundState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
			t.Fatal(err)
		}
		if roundState != RoundRunning {
			t.Fatalf("round state = %q, want %q", roundState, RoundRunning)
		}

		// A subsequent autopilot tick while the CLI session addresses findings
		// must NOT kill the RoundRunning step due to the earlier prompt.
		a.tick(reviewAuditRecheck + time.Second)
		if st, reason, detail := stepOf(t, a, sid); st != StepWaiting || reason != WaitJob {
			t.Fatalf("subsequent tick after deliverCLIReview: step = (%q, %q, %q), want (%q, %q)", st, reason, detail, StepWaiting, WaitJob)
		}
	})

	t.Run("prompted step before AwaitShipNews wakes immediately when wp ship waits", func(t *testing.T) {
		a, _, ag, sid, cliID, task, roundID, _ := setupPending(t, "wp-2418-preprompt", true, false)

		// Prompt lands BEFORE AwaitShipNewsFor opens, parking the step in WaitPrompted
		// with due_at minutes in the future (prompted + autopilotIdleHold).
		sendPrompt(t, a, ag, cliID, "fix and ship it")
		if got := sessionState(t, a, sid); got != SessionWorking {
			t.Fatalf("session state after prompt = %q, want %q", got, SessionWorking)
		}
		a.tick(reviewAuditRecheck + time.Second)
		if st, reason, detail := stepOf(t, a, sid); st != StepWaiting || reason != WaitPrompted {
			t.Fatalf("setup: expected step parked in WaitPrompted before AwaitShipNews, got (%q, %q, %q)", st, reason, detail)
		}

		// Opening AwaitShipNewsFor must wake the WaitPrompted step immediately
		// and return findings without waiting for autopilotIdleHold or RunAutopilot.
		news, err := a.s.AwaitShipNewsFor(a.ctx, ag, cliID, "laptop", task.Key, "", shipWaitTestTimeout)
		if err != nil {
			t.Fatalf("AwaitShipNewsFor error: %v", err)
		}
		if news == nil || news.Outcome != ShipNewsFindings || !strings.Contains(news.Text, "Deadlock on WaitPrompted") {
			st, reason, detail := stepOf(t, a, sid)
			t.Fatalf("AwaitShipNewsFor = %+v (step=%q/%q/%q), want ShipNewsFindings", news, st, reason, detail)
		}
		var roundState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
			t.Fatal(err)
		}
		if roundState != RoundRunning {
			t.Fatalf("round state = %q, want %q", roundState, RoundRunning)
		}
	})

	t.Run("taskless branch round wakes from WaitPrompted on AwaitShipNewsFor", func(t *testing.T) {
		const br = "wp-2418-taskless"
		a, _, ag, sid, cliID, _, _, _ := setupPending(t, br, false, false)

		sendPrompt(t, a, ag, cliID, "ship this branch")
		a.tick(reviewAuditRecheck + time.Second)
		if st, reason, _ := stepOf(t, a, sid); st != StepWaiting || reason != WaitPrompted {
			t.Fatalf("setup: expected WaitPrompted, got (%q, %q)", st, reason)
		}

		news, err := a.s.AwaitShipNewsFor(a.ctx, ag, cliID, "laptop", "", br, shipWaitTestTimeout)
		if err != nil {
			t.Fatalf("AwaitShipNewsFor(branch) error: %v", err)
		}
		if news == nil || news.Outcome != ShipNewsFindings || !strings.Contains(news.Text, "Deadlock on WaitPrompted") {
			st, reason, detail := stepOf(t, a, sid)
			t.Fatalf("AwaitShipNewsFor(branch) = %+v (step=%q/%q/%q), want ShipNewsFindings", news, st, reason, detail)
		}
	})

	t.Run("clean audit parked in WaitPrompted opens PR and returns ShipNewsPull", func(t *testing.T) {
		a, g, ag, sid, cliID, task, _, _ := setupPending(t, "wp-2418-clean", true, true)

		// A clean audit lets the sweep open the PR itself, so the step is parked
		// directly: this subtest is about the wake, not the prompt path.
		sendPrompt(t, a, ag, cliID, "looks good, ship it")
		if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ?, reason = ?, due_at = ? WHERE session_id = ?`,
			StepWaiting, WaitPrompted, a.clockNow().Add(autopilotIdleHold).UnixMilli(), sid); err != nil {
			t.Fatal(err)
		}

		news, err := a.s.AwaitShipNewsFor(a.ctx, ag, cliID, "laptop", task.Key, "", shipWaitTestTimeout)
		if err != nil {
			t.Fatalf("AwaitShipNewsFor(clean) error: %v", err)
		}
		if news == nil || news.Outcome != ShipNewsPull || news.Pull == nil {
			st, reason, detail := stepOf(t, a, sid)
			t.Fatalf("AwaitShipNewsFor(clean) = %+v (step=%q/%q/%q), want ShipNewsPull", news, st, reason, detail)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 1 {
			t.Fatalf("created PRs = %d, want 1", len(created))
		}
		if st, reason, detail := stepOf(t, a, sid); reason == WaitPrompted {
			t.Fatalf("step still parked in WaitPrompted after the PR opened: (%q, %q, %q)", st, reason, detail)
		}
	})

	t.Run("interactive human turn without AwaitShipNews still respects WaitPrompted", func(t *testing.T) {
		a, _, ag, sid, cliID, _, roundID, _ := setupPending(t, "wp-2418-interactive", true, false)

		// Human prompts the session while it is NOT waiting in AwaitShipNewsFor.
		sendPrompt(t, a, ag, cliID, "hold on, let's discuss the architecture first")
		jobsBefore := len(a.jobs)

		// Tick past reviewAuditRecheck: session is SessionWorking and NOT in
		// AwaitShipNewsFor, so autopilot must hold in WaitPrompted and not deliver.
		a.tick(reviewAuditRecheck + time.Second)
		if st, reason, detail := stepOf(t, a, sid); st != StepWaiting || reason != WaitPrompted {
			t.Fatalf("interactive turn step = (%q, %q, %q), want (%q, %q)", st, reason, detail, StepWaiting, WaitPrompted)
		}
		var roundState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
			t.Fatal(err)
		}
		if roundState != RoundPending {
			t.Fatalf("interactive turn round state = %q, want %q", roundState, RoundPending)
		}
		var queued int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ?`, sid, fmt.Sprintf("review:%d", roundID)).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if queued != 0 {
			t.Fatalf("interactive turn queued %d review messages, want 0", queued)
		}
		if len(a.jobs) != jobsBefore {
			t.Fatalf("interactive turn enqueued jobs: %+v", a.jobs[jobsBefore:])
		}
	})

	t.Run("prompt during StepDue while AwaitShipNews active does not demote to WaitPrompted", func(t *testing.T) {
		a, _, g := firstEnv(t)
		if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
			t.Fatal(err)
		}
		const branch = "wp-2418-stepdue"
		g.heads[branch] = shippedHead
		cliID := "antigravity-" + branch
		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, cliID, "laptop", "antigravity", "/work/app")
		ag.Session = sid
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "StepDue task", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Issue: task.Key, For: task.Key, Head: branch, Title: task.Title, Body: "Changes.",
			Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || res.Held == "" {
			t.Fatalf("expected held pre-PR ship, got %+v err=%v", res, err)
		}
		if st, reason, _ := stepOf(t, a, sid); st != StepDue || reason != "" {
			t.Fatalf("setup: expected StepDue before audit tick, got (%q, %q)", st, reason)
		}
		endWait := a.s.openShipWait(sid, task.ID)
		defer endWait()

		sendPrompt(t, a, ag, cliID, "status check before audit starts")
		if st, reason, detail := stepOf(t, a, sid); st != StepDue || reason == WaitPrompted {
			t.Fatalf("StepDue demoted while AwaitShipNews active: (%q, %q, %q)", st, reason, detail)
		}
	})

	t.Run("ship wait for another task or checks-only wait does not bypass WaitPrompted", func(t *testing.T) {
		a, _, ag, sid, cliID, taskA, roundID, _ := setupPending(t, "wp-2418-other", true, false)
		taskB := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other task", Agent: "google/antigravity"})

		sendPrompt(t, a, ag, cliID, "working interactively on something else")

		// Register a review wait on taskB AND a checks-only wait (pr != 0) on taskA.
		endOther := a.s.openShipWait(sid, taskB.ID)
		defer endOther()
		endChecks := a.s.openWait(sid, taskA.ID, 42)
		defer endChecks(false)

		a.tick(reviewAuditRecheck + time.Second)
		if st, reason, detail := stepOf(t, a, sid); st != StepWaiting || reason != WaitPrompted {
			t.Fatalf("unrelated/checks wait bypassed WaitPrompted: step = (%q, %q, %q), want (%q, %q)", st, reason, detail, StepWaiting, WaitPrompted)
		}
		var roundState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
			t.Fatal(err)
		}
		if roundState != RoundPending {
			t.Fatalf("unrelated/checks wait changed round state to %q, want %q", roundState, RoundPending)
		}
	})

	t.Run("prompt after the ship wait returned keeps WaitPrompted protection", func(t *testing.T) {
		a, _, ag, sid, cliID, task, roundID, _ := setupPending(t, "wp-2418-linger", true, false)

		// The wait ended (lingering for a reconnect) before the person typed:
		// the agent isn't blocked on Waypoint, so the prompt is their turn.
		a.s.openShipWait(sid, task.ID)()
		if a.s.shipWaits.reviewHeld(sid, shipWaitKey{task: task.ID}) {
			t.Fatal("a wait that returned still counts as an open review wait")
		}
		sendPrompt(t, a, ag, cliID, "let's talk about this review")
		a.tick(reviewAuditRecheck + time.Second)
		if st, reason, detail := stepOf(t, a, sid); st != StepWaiting || reason != WaitPrompted {
			t.Fatalf("step = (%q, %q, %q), want (%q, %q)", st, reason, detail, StepWaiting, WaitPrompted)
		}
		var roundState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
			t.Fatal(err)
		}
		if roundState != RoundPending {
			t.Fatalf("round state = %q, want %q", roundState, RoundPending)
		}
	})

	t.Run("delivery outside a ship wait leaves stop_at so a prompt still counts", func(t *testing.T) {
		a, _, ag, sid, cliID, _, roundID, _ := setupPending(t, "wp-2418-nowait", true, false)
		sendPrompt(t, a, ag, cliID, "person typing")
		before := stopAtOf(t, a, sid)
		st := stepRowOf(t, a, sid)
		x, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, sid), a.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		review, err := roundByID(a.ctx, a.s.db.R, roundID)
		if err != nil || review == nil {
			t.Fatalf("round %d: %v", roundID, err)
		}
		if err := a.s.deliverCLIReview(a.ctx, st, x, review, "findings", a.s.nowMS()); err != nil {
			t.Fatal(err)
		}
		if got := stopAtOf(t, a, sid); got != before {
			t.Fatalf("stop_at moved from %d to %d without a ship wait", before, got)
		}
		if p, err := a.s.promptedAfterStop(a.ctx, sid, before); err != nil || p == 0 {
			t.Fatal("the person's prompt no longer counts after delivery outside a ship wait")
		}
	})

	t.Run("the wake and a sweep advancing the same step deliver once", func(t *testing.T) {
		a, _, ag, sid, cliID, task, roundID, _ := setupPending(t, "wp-2418-double", true, false)
		sendPrompt(t, a, ag, cliID, "fix and ship it")
		a.tick(reviewAuditRecheck + time.Second)
		if st, reason, _ := stepOf(t, a, sid); st != StepWaiting || reason != WaitPrompted {
			t.Fatalf("setup: expected WaitPrompted, got (%q, %q)", st, reason)
		}
		end := a.s.openShipWait(sid, task.ID)
		defer end()
		st := stepRowOf(t, a, sid)
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = a.s.advanceStep(a.ctx, st)
			}()
		}
		wg.Wait()
		var queued int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ?`, sid, fmt.Sprintf("review:%d", roundID)).Scan(&queued); err != nil {
			t.Fatal(err)
		}
		if queued != 1 {
			t.Fatalf("review messages queued = %d, want 1", queued)
		}
	})

	t.Run("wake leaves a WaitAudit step and a step on a round that is no longer pending alone", func(t *testing.T) {
		a, _, ag, sid, cliID, task, roundID, _ := setupPending(t, "wp-2418-negwake", true, false)
		_ = ag
		_ = cliID
		due := a.clockNow().Add(autopilotIdleHold).UnixMilli()
		set := func(reason string) {
			if _, err := a.s.db.W.Exec(`UPDATE autopilot_steps SET state = ?, reason = ?, due_at = ? WHERE session_id = ?`, StepWaiting, reason, due, sid); err != nil {
				t.Fatal(err)
			}
		}
		dueOf := func() (d int64) {
			if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&d); err != nil {
				t.Fatal(err)
			}
			return d
		}
		set(WaitAudit)
		a.s.wakeShipWaitingStep(a.ctx, sid, task.ID, "")
		if got := dueOf(); got != due {
			t.Fatalf("WaitAudit step rewritten: due_at %d, want %d", got, due)
		}
		set(WaitPrompted)
		a.s.wakeShipWaitingStep(a.ctx, sid, task.ID+1000, "")
		if got := dueOf(); got != due {
			t.Fatalf("step for another task's wait rewritten: due_at %d, want %d", got, due)
		}
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET state = ? WHERE id = ?`, RoundRunning, roundID); err != nil {
			t.Fatal(err)
		}
		a.s.wakeShipWaitingStep(a.ctx, sid, task.ID, "")
		if got := dueOf(); got != due {
			t.Fatalf("step on a running round rewritten: due_at %d, want %d", got, due)
		}
	})
}
