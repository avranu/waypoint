package core

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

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

	sessionState := func(t *testing.T, a *apEnv, sid int64) string {
		t.Helper()
		x, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, sid), a.s.nowMS())
		if err != nil {
			t.Fatalf("scanSession(%d): %v", sid, err)
		}
		return x.State
	}

	stepOf := func(t *testing.T, a *apEnv, sid int64) (state, reason, detail string) {
		t.Helper()
		if err := a.s.db.R.QueryRow(`SELECT state, reason, detail FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&state, &reason, &detail); err != nil {
			t.Fatalf("read autopilot_steps for session %d: %v", sid, err)
		}
		return state, reason, detail
	}

	type waitRes struct {
		news *ShipNews
		err  error
	}

	// awaitUntilDue opens AwaitShipNewsFor in the background and returns once
	// the wait made the session's WaitPrompted step due. The wait only makes
	// it due: the step is still WaitPrompted and its round still pending,
	// until a sweep advances it.
	awaitUntilDue := func(t *testing.T, a *apEnv, ag *Actor, sid int64, cliID, taskKey, branch string, roundID int64) <-chan waitRes {
		t.Helper()
		done := make(chan waitRes, 1)
		go func() {
			news, err := a.s.AwaitShipNewsFor(a.ctx, ag, cliID, "laptop", taskKey, branch, 15*time.Second)
			done <- waitRes{news, err}
		}()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var due int64
			if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&due); err != nil {
				t.Fatal(err)
			}
			if due <= a.s.nowMS() {
				break
			}
			if time.Now().After(deadline) {
				st, reason, detail := stepOf(t, a, sid)
				t.Fatalf("opening AwaitShipNewsFor never made the WaitPrompted step due; step = (%q, %q, %q)", st, reason, detail)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if st, reason, detail := stepOf(t, a, sid); reason != WaitPrompted {
			t.Fatalf("the wait advanced the step itself: (%q, %q, %q), want it left WaitPrompted for the sweep", st, reason, detail)
		}
		var roundState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
			t.Fatal(err)
		}
		if roundState != RoundPending {
			t.Fatalf("the wait moved round %d to %q before a sweep", roundID, roundState)
		}
		return done
	}

	recv := func(t *testing.T, a *apEnv, sid int64, done <-chan waitRes) *ShipNews {
		t.Helper()
		select {
		case r := <-done:
			if r.err != nil {
				t.Fatalf("AwaitShipNewsFor error: %v", r.err)
			}
			return r.news
		case <-time.After(5 * time.Second):
			st, reason, detail := stepOf(t, a, sid)
			t.Fatalf("AwaitShipNewsFor still waiting after the sweep; step = (%q, %q, %q)", st, reason, detail)
			return nil
		}
	}

	t.Run("task round delivers findings to active AwaitShipNews despite prompt", func(t *testing.T) {
		a, _, ag, sid, cliID, task, roundID, _ := setupPending(t, "wp-2418-active", true, false)

		done := make(chan waitRes, 1)
		go func() {
			news, err := a.s.AwaitShipNewsFor(a.ctx, ag, cliID, "laptop", task.Key, "", 15*time.Second)
			done <- waitRes{news, err}
		}()
		deadline := time.Now().Add(10 * time.Second)
		for !a.s.shipWaits.held(sid, shipWaitKey{task: task.ID}, a.s.now()) {
			if time.Now().After(deadline) {
				t.Fatal("AwaitShipNewsFor never registered ship wait hold")
			}
			time.Sleep(5 * time.Millisecond)
		}

		// Prompt arrives while wp ship is actively waiting in AwaitShipNewsFor:
		// advance past autopilotIdleHold (20m) while staying under sessionIdleAfter
		// (30m) so x.State == SessionWorking is the sole WaitPrompted disjunct.
		sendPrompt(t, a, ag, cliID, "checking status while wp ship waits")
		if _, reason, detail := stepOf(t, a, sid); reason == WaitPrompted {
			t.Fatalf("UserPromptSubmit while AwaitShipNewsFor active put step in WaitPrompted (%q)", detail)
		}
		a.setClock(a.clockNow().Add(autopilotIdleHold + time.Minute))
		if got := sessionState(t, a, sid); got != SessionWorking {
			t.Fatalf("precondition: session state = %q, want %q", got, SessionWorking)
		}

		// Advance autopilot: must deliver findings instead of looping in WaitPrompted.
		a.s.RunAutopilot(a.ctx)

		select {
		case r := <-done:
			if r.err != nil {
				t.Fatalf("AwaitShipNewsFor error: %v", r.err)
			}
			if r.news == nil || r.news.Outcome != ShipNewsFindings || !strings.Contains(r.news.Text, "Deadlock on WaitPrompted") {
				t.Fatalf("AwaitShipNewsFor = %+v, want ShipNewsFindings with finding text", r.news)
			}
		case <-time.After(3 * time.Second):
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

	t.Run("prompted step before AwaitShipNews is made due and the sweep delivers", func(t *testing.T) {
		a, _, ag, sid, cliID, task, roundID, _ := setupPending(t, "wp-2418-preprompt", true, false)

		// Prompt lands BEFORE AwaitShipNewsFor opens, parking the step in WaitPrompted
		// with due_at minutes in the future (prompted + autopilotIdleHold).
		sendPrompt(t, a, ag, cliID, "fix and ship it")
		if got := sessionState(t, a, sid); got != SessionWorking {
			t.Fatalf("precondition: session state = %q, want %q", got, SessionWorking)
		}
		a.tick(reviewAuditRecheck + time.Second)
		if st, reason, detail := stepOf(t, a, sid); st != StepWaiting || reason != WaitPrompted {
			t.Fatalf("setup: expected step parked in WaitPrompted before AwaitShipNews, got (%q, %q, %q)", st, reason, detail)
		}

		// Opening AwaitShipNewsFor makes the step due now; the next sweep, with
		// no clock moved past autopilotIdleHold, delivers the findings to it.
		done := awaitUntilDue(t, a, ag, sid, cliID, task.Key, "", roundID)
		a.s.RunAutopilot(a.ctx)
		news := recv(t, a, sid, done)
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
		a, _, ag, sid, cliID, _, roundID, _ := setupPending(t, br, false, false)

		sendPrompt(t, a, ag, cliID, "ship this branch")
		a.tick(reviewAuditRecheck + time.Second)
		if st, reason, _ := stepOf(t, a, sid); st != StepWaiting || reason != WaitPrompted {
			t.Fatalf("setup: expected WaitPrompted, got (%q, %q)", st, reason)
		}

		done := awaitUntilDue(t, a, ag, sid, cliID, "", br, roundID)
		a.s.RunAutopilot(a.ctx)
		news := recv(t, a, sid, done)
		if news == nil || news.Outcome != ShipNewsFindings || !strings.Contains(news.Text, "Deadlock on WaitPrompted") {
			st, reason, detail := stepOf(t, a, sid)
			t.Fatalf("AwaitShipNewsFor(branch) = %+v (step=%q/%q/%q), want ShipNewsFindings", news, st, reason, detail)
		}
	})

	t.Run("clean audit parked in WaitPrompted opens PR and returns ShipNewsPull", func(t *testing.T) {
		a, _, g := firstEnv(t)
		if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
			t.Fatal(err)
		}
		const branch = "wp-2418-clean"
		g.heads[branch] = shippedHead
		cliID := "antigravity-" + branch
		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, cliID, "laptop", "antigravity", "/work/app")
		ag.Session = sid
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Clean task", Agent: "google/antigravity"})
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
		var roundID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
			t.Fatal(err)
		}

		// Prompt while StepDue parks the step in WaitPrompted via the real
		// UserPromptSubmit -> reviewWaitsForPerson path (future due_at).
		sendPrompt(t, a, ag, cliID, "looks good, ship it")
		if got := sessionState(t, a, sid); got != SessionWorking {
			t.Fatalf("precondition: session state = %q, want %q", got, SessionWorking)
		}
		if st, reason, detail := stepOf(t, a, sid); st != StepWaiting || reason != WaitPrompted {
			t.Fatalf("setup: expected WaitPrompted from reviewWaitsForPerson, got (%q, %q, %q)", st, reason, detail)
		}

		// Pre-record a finished clean audit for this round (simulating an audit
		// that already finished before AwaitShipNewsFor opens while parked).
		auditRes, err := a.s.db.W.Exec(`INSERT INTO code_audits(project_id, forge_id, repo, target, owner_id, status, model, summary, to_sha, request_key, created_at, finished_at)
			VALUES (?, (SELECT id FROM forges LIMIT 1), 'acme/app', 'branch', ?, 'done', 'cursor/test', 'No issues found', ?, ?, ?, ?)`,
			a.p.ID, a.admin.ID(), shippedHead, fmt.Sprintf("review-round:%d", roundID), a.s.nowMS(), a.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		auditID, _ := auditRes.LastInsertId()
		if _, err := a.s.db.W.Exec(`UPDATE work_log SET audit_id = ? WHERE id = ?`, auditID, roundID); err != nil {
			t.Fatal(err)
		}

		done := awaitUntilDue(t, a, ag, sid, cliID, task.Key, "", roundID)
		a.s.RunAutopilot(a.ctx)
		news := recv(t, a, sid, done)
		if news == nil || news.Outcome != ShipNewsPull || news.Pull == nil {
			st, reason, detail := stepOf(t, a, sid)
			t.Fatalf("AwaitShipNewsFor(clean) = %+v (step=%q/%q/%q), want ShipNewsPull", news, st, reason, detail)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 1 {
			t.Fatalf("created PRs = %d, want 1", len(created))
		}
		if st, _, detail := stepOf(t, a, sid); st != StepStopped {
			t.Fatalf("after clean ShipNewsPull, step = (%q, %q), want %q", st, detail, StepStopped)
		}
		var roundState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
			t.Fatal(err)
		}
		if roundState != RoundDone {
			t.Fatalf("after clean ShipNewsPull, round state = %q, want %q", roundState, RoundDone)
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

	t.Run("Claude session in SessionWorking with open AwaitShipNews stays WaitPrompted", func(t *testing.T) {
		a, _, g := firstEnv(t)
		const branch = "wp-2418-claude"
		g.heads[branch] = shippedHead
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Claude task", Agent: "claude"})
		if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		res, err := a.s.OpenPullRequest(a.ctx, a.ag, OpenPRInput{
			Project: a.p.Key, Issue: task.Key, For: task.Key, Head: branch, Title: task.Title, Body: "Changes.",
			Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || res.Held == "" {
			t.Fatalf("expected held pre-PR ship, got %+v err=%v", res, err)
		}
		var roundID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM work_log WHERE kind = 'review' ORDER BY id DESC LIMIT 1`).Scan(&roundID); err != nil {
			t.Fatal(err)
		}
		// Queue audit and complete with findings so advanceStep reaches the
		// WaitPrompted / SessionWorking decision with !plan.done.
		a.tick(time.Second)
		var auditID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE ? ORDER BY id DESC LIMIT 1`, fmt.Sprintf("review-round:%d%%", roundID)).Scan(&auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`UPDATE code_audits SET status = 'done', model = 'cursor/test', summary = 'Found 1 issue', to_sha = ?, finished_at = ? WHERE id = ?`,
			shippedHead, a.s.nowMS(), auditID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.s.db.W.Exec(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
			VALUES (?, 1, 'Issue', 'a.go', 1, 'high', 'Bug.')`, auditID); err != nil {
			t.Fatal(err)
		}

		// Record a >30m usage limit on Claude's pool so any bypass past WaitPrompted
		// into the SessionWorking quota-release branch would release the round and open a PR.
		now := a.clockNow()
		if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolClaude, "seven_day", 98.0, now.Add(3*24*time.Hour).UnixMilli(), "box"); err != nil {
			t.Fatal(err)
		}

		// Human prompts the Claude session -> SessionWorking + WaitPrompted with future due_at.
		a.setClock(a.clockNow().Add(time.Second))
		a.prompt("wait, let me inspect the diff first")
		a.tick(reviewAuditRecheck + time.Second)
		if got := sessionState(t, a, a.session); got != SessionWorking {
			t.Fatalf("precondition: Claude state = %q, want %q", got, SessionWorking)
		}
		var origDue int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE session_id = ?`, a.session).Scan(&origDue); err != nil {
			t.Fatal(err)
		}
		if origDue <= a.s.nowMS() {
			t.Fatalf("setup: expected future due_at for Claude WaitPrompted, got %d <= %d", origDue, a.s.nowMS())
		}

		// Open AwaitShipNewsFor for this Claude session: wakeShipWaitingStep must
		// NOT clear/pull forward Claude's future due_at.
		news, err := a.s.AwaitShipNewsFor(a.ctx, a.ag, a.cli, "box", task.Key, "", 30*time.Millisecond)
		if err != nil {
			t.Fatalf("AwaitShipNewsFor(claude): %v", err)
		}
		if news.Outcome != ShipNewsWaiting {
			t.Fatalf("AwaitShipNewsFor(claude) = %+v, want waiting", news)
		}
		a.s.bg.Wait()
		var afterWakeDue int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE session_id = ?`, a.session).Scan(&afterWakeDue); err != nil {
			t.Fatal(err)
		}
		if afterWakeDue != origDue {
			t.Fatalf("wakeShipWaitingStep rewrote Claude WaitPrompted due_at from %d to %d", origDue, afterWakeDue)
		}

		// While the ship wait is open and due_at arrives, RunAutopilot must keep
		// Claude re-parked in WaitPrompted with a FUTURE due_at (no stale past due_at)
		// and must NOT open a quota-released PR during the human's turn.
		endWait := a.s.openShipWait(a.session, task.ID)
		defer endWait()
		a.setClock(time.UnixMilli(origDue).Add(time.Second))
		if _, err := a.s.db.W.Exec(`UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, a.s.nowMS(), a.session); err != nil {
			t.Fatal(err)
		}
		a.s.RunAutopilot(a.ctx)

		st, reason, detail := stepOf(t, a, a.session)
		var newDue int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE session_id = ?`, a.session).Scan(&newDue); err != nil {
			t.Fatal(err)
		}
		if st != StepWaiting || reason != WaitPrompted || newDue <= a.s.nowMS() {
			t.Fatalf("Claude step after tick with open ship wait = (%q, %q, %q, due=%d now=%d), want StepWaiting/WaitPrompted with future due_at",
				st, reason, detail, newDue, a.s.nowMS())
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("Claude quota-release opened %d PR(s) during human turn, want 0", len(created))
		}
	})

	t.Run("a prompt after the ship wait returned keeps WaitPrompted protection", func(t *testing.T) {
		a, _, g := firstEnv(t)
		if _, err := a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`); err != nil {
			t.Fatal(err)
		}
		const branch = "wp-2418-linger"
		g.heads[branch] = shippedHead
		cliID := "antigravity-" + branch
		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, cliID, "laptop", "antigravity", "/work/app")
		ag.Session = sid
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Linger task", Agent: "google/antigravity"})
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

		// The wait returned (lingering for a reconnect) before the person typed:
		// the agent isn't blocked on Waypoint, so the prompt is their turn and
		// keeps its WaitPrompted protection, inside the linger and at its end.
		endWait := a.s.openShipWait(sid, task.ID)
		endWait()
		endedAt := a.clockNow()
		if a.s.shipWaits.reviewHeld(sid, shipWaitKey{task: task.ID}) {
			t.Fatal("a wait that returned still counts as an open review wait")
		}

		a.setClock(endedAt.Add(shipWaitLinger / 2))
		if _, err := a.s.SessionHook(a.ctx, ag, []HookEvent{{
			Event: "UserPromptSubmit", SessionID: cliID, Machine: "laptop", CLI: "antigravity",
			Prompt: "prompt during reconnect linger", At: a.clockNow().UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		if st, reason, detail := stepOf(t, a, sid); st != StepWaiting || reason != WaitPrompted {
			t.Fatalf("inside shipWaitLinger, step = (%q, %q, %q), want (%q, %q)", st, reason, detail, StepWaiting, WaitPrompted)
		}
	})

	t.Run("delivery outside a ship wait leaves stop_at so a prompt still counts", func(t *testing.T) {
		a, _, ag, sid, cliID, _, roundID, _ := setupPending(t, "wp-2418-nowait", true, false)
		sendPrompt(t, a, ag, cliID, "person typing")
		st, err := scanStep(a.s.db.R.QueryRow(`SELECT `+stepCols+` FROM autopilot_steps WHERE session_id = ?`, sid))
		if err != nil {
			t.Fatal(err)
		}
		before := st.stopAt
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
		var after int64
		if err := a.s.db.R.QueryRow(`SELECT stop_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatalf("stop_at moved from %d to %d without a ship wait", before, after)
		}
		if p, err := a.s.promptedAfterStop(a.ctx, sid, after); err != nil || p == 0 {
			t.Fatalf("the person's prompt no longer counts after delivery outside a ship wait: %d, %v", p, err)
		}
	})

	t.Run("wakeShipWaitingStep ignores WaitAudit and other-task waits", func(t *testing.T) {
		a, _, ag, sid, cliID, taskA, _, _ := setupPending(t, "wp-2418-negguard", true, false)
		taskB := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Other task B", Agent: "google/antigravity"})

		// Step is currently StepWaiting / WaitAudit with a future due_at.
		var auditDue int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&auditDue); err != nil {
			t.Fatal(err)
		}
		if st, reason, _ := stepOf(t, a, sid); st != StepWaiting || reason != WaitAudit || auditDue <= a.s.nowMS() {
			t.Fatalf("setup: expected WaitAudit with future due_at, got (%q, %q, due=%d)", st, reason, auditDue)
		}

		// Opening AwaitShipNewsFor while reason == WaitAudit must not rewrite due_at.
		news, err := a.s.AwaitShipNewsFor(a.ctx, ag, cliID, "laptop", taskA.Key, "", 30*time.Millisecond)
		if err != nil || news.Outcome != ShipNewsWaiting {
			t.Fatalf("AwaitShipNewsFor(WaitAudit) = (%+v, %v), want waiting", news, err)
		}
		a.s.bg.Wait()
		var afterAuditDue int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&afterAuditDue); err != nil {
			t.Fatal(err)
		}
		if afterAuditDue != auditDue {
			t.Fatalf("wakeShipWaitingStep rewrote WaitAudit due_at from %d to %d", auditDue, afterAuditDue)
		}

		// Now park Task A in WaitPrompted, then open AwaitShipNewsFor for Task B:
		// Task A's future due_at must remain untouched.
		sendPrompt(t, a, ag, cliID, "interactive turn on task A")
		a.tick(reviewAuditRecheck + time.Second)
		var promptedDue int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&promptedDue); err != nil {
			t.Fatal(err)
		}
		if _, reason, _ := stepOf(t, a, sid); reason != WaitPrompted || promptedDue <= a.s.nowMS() {
			t.Fatalf("setup: expected WaitPrompted with future due_at, got (%q, due=%d)", reason, promptedDue)
		}

		newsB, err := a.s.AwaitShipNewsFor(a.ctx, ag, cliID, "laptop", taskB.Key, "", 30*time.Millisecond)
		if err != nil || newsB.Outcome != ShipNewsNone {
			t.Fatalf("AwaitShipNewsFor(taskB) = (%+v, %v), want none", newsB, err)
		}
		a.s.bg.Wait()
		var afterTaskBDue int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&afterTaskBDue); err != nil {
			t.Fatal(err)
		}
		if afterTaskBDue != promptedDue {
			t.Fatalf("AwaitShipNewsFor(taskB) woke taskA's WaitPrompted step: due_at %d -> %d", promptedDue, afterTaskBDue)
		}
	})

	t.Run("two ship waits and two concurrent sweeps deliver findings once", func(t *testing.T) {
		a, _, ag, sid, cliID, task, roundID, _ := setupPending(t, "wp-2418-race", true, false)

		sendPrompt(t, a, ag, cliID, "fix and ship concurrently")
		a.tick(reviewAuditRecheck + time.Second)
		if _, reason, _ := stepOf(t, a, sid); reason != WaitPrompted {
			t.Fatalf("setup: expected WaitPrompted, got %q", reason)
		}

		first := awaitUntilDue(t, a, ag, sid, cliID, task.Key, "", roundID)
		second := make(chan waitRes, 1)
		go func() {
			news, err := a.s.AwaitShipNewsFor(a.ctx, ag, cliID, "laptop", task.Key, "", 15*time.Second)
			second <- waitRes{news, err}
		}()
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() { a.s.RunAutopilot(a.ctx) })
		}
		wg.Wait()

		for i, done := range []<-chan waitRes{first, second} {
			if news := recv(t, a, sid, done); news == nil || news.Outcome != ShipNewsFindings {
				t.Fatalf("waiter %d = %+v, want ShipNewsFindings", i, news)
			}
		}
		var msgCount int
		if err := a.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ?`, sid, fmt.Sprintf("review:%d", roundID)).Scan(&msgCount); err != nil {
			t.Fatal(err)
		}
		if msgCount != 1 {
			t.Fatalf("review:%d message count = %d, want 1", roundID, msgCount)
		}
		var roundState string
		if err := a.s.db.R.QueryRow(`SELECT state FROM work_log WHERE id = ?`, roundID).Scan(&roundState); err != nil {
			t.Fatal(err)
		}
		if roundState != RoundRunning {
			t.Fatalf("round state = %q, want %q", roundState, RoundRunning)
		}
	})
}
