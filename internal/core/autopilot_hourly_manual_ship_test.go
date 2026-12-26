package core

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

// WP-2850: Autopilot's MaxHourlyUSD runaway breaker must never stall manual
// wp ship pre-PR reviews when autopilot is off or on a person's own session,
// while still protecting autopilot-owned sessions and still honoring genuine
// 100% quota exhaustion on manual sessions.
func TestManualShipPrePRReviewNotPausedByHourlyLimit(t *testing.T) {
	seedClaudeOverHourly := func(a *apEnv) {
		a.t.Helper()
		hour := a.clockNow().UnixMilli() - a.clockNow().UnixMilli()%3_600_000
		// claude-opus-5-5 output is $20/M -> 5M tokens = $100 (> $75 default MaxHourlyUSD).
		a.exec2(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, hour, "box", "claude-heavy", "", "claude-opus-5-5", 5_000_000)
	}

	t.Run("autopilot off manual Antigravity ship runs and delivers findings past hourly limit", func(t *testing.T) {
		a, _, g := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(false),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true)},
		}); err != nil {
			t.Fatal(err)
		}
		seedClaudeOverHourly(a)

		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr-2850", "eshu", "antigravity", "/work/app")
		ag.Session = sid
		a.exec2(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = ?`, sid)

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Manual Neon ship", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-2850-neon", Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		})
		if err != nil || res.Held == "" || res.Pull != nil {
			t.Fatalf("OpenPullRequest = %+v, %v; want held pre-PR review", res, err)
		}

		// Advancing must start the review audit rather than pausing in PauseHourly.
		a.tick(time.Second)
		var auditID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&auditID); err != nil {
			var state, reason, detail string
			_ = a.s.db.R.QueryRow(`SELECT state, reason, detail FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&state, &reason, &detail)
			t.Fatalf("manual Antigravity review audit did not start (step=%s/%s: %q): %v", state, reason, detail, err)
		}

		// Finish audit with 1 finding; manual session receives findings via AwaitShipNews.
		a.exec2(`UPDATE code_audits SET status = 'done', model = 'claude/sonnet', summary = 'Found 1 bug', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID)
		a.exec2(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
			VALUES (?, 1, 'Race on close', 'internal/core/x.go', 12, 'high', 'Concurrent write.')`, auditID)

		a.tick(reviewAuditRecheck + time.Second)
		news, err := a.s.AwaitShipNews(a.ctx, ag, "antigravity-thr-2850", "eshu", task.Key, 50*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		if news.Outcome != ShipNewsFindings || !strings.Contains(news.Text, "Race on close") {
			t.Fatalf("AwaitShipNews = %+v, want findings delivered past hourly limit", news)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("PR opened before findings addressed: %+v", created)
		}
		var pausedNotices int
		_ = a.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ? AND title = 'Autopilot paused'`,
			a.admin.User.ID, NotifyAutopilot).Scan(&pausedNotices)
		if pausedNotices != 0 {
			t.Errorf("got %d 'Autopilot paused' notifications while autopilot is off, want 0", pausedNotices)
		}
	})

	t.Run("autopilot off manual Claude session review runs past hourly limit", func(t *testing.T) {
		a, box, _ := firstEnv(t)
		a.personsOwn()
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(false),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true)},
		}); err != nil {
			t.Fatal(err)
		}
		seedClaudeOverHourly(a)

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Manual Claude ship", Agent: "claude"})
		if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		res, err := a.shipStarted(task.Key, ShipAuto)
		if err != nil || res.Held == "" {
			t.Fatalf("shipStarted = %+v, %v", res, err)
		}
		roundID := a.newestRoundID()
		if ra, _ := a.roundAuditRow(roundID); ra.id == 0 {
			t.Fatalf("manual Claude review audit did not start while autopilot is off: step %+v", a.step())
		}
		a.stopWith("Waiting for review.")
		a.endAudit(box, "done", "Missing bounds check")
		a.tick(61 * time.Second)
		var in AutopilotJob
		if len(a.jobs) != 1 || json.Unmarshal(a.jobs[0].Input, &in) != nil || in.ReviewOf != task.Key {
			t.Fatalf("manual Claude review job not queued past hourly limit: jobs=%+v step=%+v", a.jobs, a.step())
		}
	})

	t.Run("autopilot on person's own session review runs and stops as yours past hourly limit", func(t *testing.T) {
		a, box, g := firstEnv(t)
		a.personsOwn()
		seedClaudeOverHourly(a)

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Own session ship", Agent: "claude"})
		if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		res, err := a.shipStarted(task.Key, ShipAuto)
		if err != nil || res.Held == "" {
			t.Fatalf("shipStarted = %+v, %v", res, err)
		}
		roundID := a.newestRoundID()
		if ra, _ := a.roundAuditRow(roundID); ra.id == 0 {
			t.Fatalf("person's own session review audit did not start: step %+v", a.step())
		}
		a.stopWith("Waiting for review.")
		// Clean 0-finding audit: PR must open and step must stop cleanly as StopYours (not PauseHourly).
		a.endAudit(box, "done")
		a.tick(61 * time.Second)
		a.s.Wait()
		if created, _, _, _ := g.snapshot(); len(created) != 1 {
			t.Fatalf("PR did not open after 0-finding review on person's own session: created=%d step=%+v", len(created), a.step())
		}
		if st := a.step(); st.state != StepStopped || (st.reason != "shipped" && st.reason != StopYours) {
			t.Fatalf("step after person's own session shipped = %+v, want stopped (shipped or yours)", st)
		}
	})

	t.Run("manual session with both hourly over limit and 100% exhausted pool still defers on exhaustion", func(t *testing.T) {
		a, _, g := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(false),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true)},
		}); err != nil {
			t.Fatal(err)
		}
		seedClaudeOverHourly(a)
		now := a.clockNow()
		// Antigravity Gemini pool is genuinely 100% exhausted for 3 days (> 30m maxReviewQuotaWait).
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 100.0, now.Add(3*24*time.Hour).UnixMilli(), "eshu")

		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr-exhausted", "eshu", "antigravity", "/work/app")
		ag.Session = sid
		a.exec2(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = ?`, sid)

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Exhausted pool ship", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-2850-exhausted", Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		}); err != nil || res.Held == "" {
			t.Fatalf("OpenPullRequest = %+v, %v", res, err)
		}

		// Audit runs off-pool; findings come back -> must defer cleanly because
		// 100% exhaustion is not hidden behind PauseHourly.
		a.tick(time.Second)
		var auditID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&auditID); err != nil {
			t.Fatalf("audit did not start under 100%% exhaustion + hourly spend: %v", err)
		}
		a.exec2(`UPDATE code_audits SET status = 'done', model = 'claude/sonnet', summary = 'Found 1 bug', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID)
		a.exec2(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
			VALUES (?, 1, 'Bug', 'a.go', 1, 'high', 'Broken.')`, auditID)

		a.tick(reviewAuditRecheck + time.Second)
		roundID := a.newestRoundID()
		bp := roundBeforePR(a.ctx, a.s.db.R, roundID)
		if bp == nil || !bp.QuotaDeferred {
			t.Fatalf("expected 100%% exhausted manual round to be quota-deferred, got bp=%+v", bp)
		}
		if created, _, _, _ := g.snapshot(); len(created) != 0 {
			t.Fatalf("unreviewed PR opened despite 100%% exhaustion: %+v", created)
		}
	})

	t.Run("autopilot off manual ship runs past active GuardHold", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(false),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true)},
		}); err != nil {
			t.Fatal(err)
		}
		now := a.clockNow()
		seedGuardHold(t, a.s, a.admin.User.ID, now, now.Add(time.Hour), "automation spent $105 in the last hour")

		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr-guard", "eshu", "antigravity", "/work/app")
		ag.Session = sid
		a.exec2(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = ?`, sid)

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Manual ship under GuardHold", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-2850-guard", Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		}); err != nil || res.Held == "" {
			t.Fatalf("OpenPullRequest = %+v, %v", res, err)
		}
		a.tick(time.Second)
		var auditID int64
		if err := a.s.db.R.QueryRow(`SELECT id FROM code_audits WHERE request_key LIKE 'review-round:%' ORDER BY id DESC LIMIT 1`).Scan(&auditID); err != nil {
			t.Fatalf("manual review audit did not start under GuardHold: %v", err)
		}
		a.exec2(`UPDATE code_audits SET status = 'done', model = 'gateway/audit', summary = 'Found 1 bug', finished_at = ? WHERE id = ?`, a.s.nowMS(), auditID)
		a.exec2(`INSERT INTO code_audit_findings(audit_id, ordinal, title, path, line, severity, problem)
			VALUES (?, 1, 'Leak', 'a.go', 9, 'high', 'Leaks.')`, auditID)
		a.tick(reviewAuditRecheck + time.Second)
		news, err := a.s.AwaitShipNews(a.ctx, ag, "antigravity-thr-guard", "eshu", task.Key, 50*time.Millisecond)
		if err != nil || news.Outcome != ShipNewsFindings {
			t.Fatalf("AwaitShipNews = %+v, %v; want findings under GuardHold with autopilot off", news, err)
		}
	})

	t.Run("taken-over autopilot session ships manually past hourly limit and local fallback is not blocked", func(t *testing.T) {
		a, box, _ := firstEnv(t)
		// Person types into the autopilot-started session BEFORE shipping manually.
		a.setClock(a.clockNow().Add(time.Second))
		a.prompt("take over this session manually")
		a.setClock(a.clockNow().Add(time.Second))
		seedClaudeOverHourly(a)

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Taken over ship", Agent: "claude"})
		if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		res, err := a.shipStarted(task.Key, ShipAuto)
		if err != nil || res.Held == "" {
			t.Fatalf("shipStarted = %+v, %v", res, err)
		}
		roundID := a.newestRoundID()
		ra, au := a.roundAuditRow(roundID)
		if ra.id == 0 || au == nil {
			t.Fatalf("taken-over session review did not start past hourly limit: step %+v", a.step())
		}
		if a.s.reviewAuditLocalFallbackBlocked(a.ctx, au) {
			t.Fatalf("reviewAuditLocalFallbackBlocked blocked manual taken-over session past hourly limit")
		}
		// Typing again AFTER shipping in the already taken-over session must NOT
		// re-enable autopilot's runaway pause (audit #6204.1).
		a.setClock(a.clockNow().Add(time.Second))
		a.prompt("follow-up prompt in my taken-over session")
		if a.s.reviewAuditLocalFallbackBlocked(a.ctx, au) {
			t.Fatalf("reviewAuditLocalFallbackBlocked re-engaged runaway pause after second human prompt in taken-over session")
		}
		a.stopWith("Waiting for review.")
		a.endAudit(box, "done", "Nil check")
		a.tick(61 * time.Second)
		if len(a.jobs) != 1 {
			t.Fatalf("taken-over session review job not queued: jobs=%+v step=%+v", a.jobs, a.step())
		}
	})

	t.Run("review_model=session manual ship detects 100% pool exhaustion even when hourly spend is over limit", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(false),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true), ReviewModel: ptrOf(ReviewModelSession)},
		}); err != nil {
			t.Fatal(err)
		}
		seedClaudeOverHourly(a)
		now := a.clockNow()
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 100.0, now.Add(3*24*time.Hour).UnixMilli(), "eshu")

		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr-sessonly", "eshu", "antigravity", "/work/app")
		ag.Session = sid
		a.exec2(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = ?`, sid)

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Session-only exhausted ship", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		x, err := scanSession(a.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, sid), a.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		why, until, _ := a.s.sessionOnlyQuotaBlock(a.ctx, &reviewGate{x: x, pid: a.p.ID, issueID: task.ID}, "acme/app")
		if why == "" || until.IsZero() {
			t.Fatalf("sessionOnlyQuotaBlock = (%q, %v), want 100%% exhaustion block not masked by PauseHourly", why, until)
		}
	})

	t.Run("wakeQuotaPausedSteps does not spuriously wake 100% exhausted manual step when hourly is over limit", func(t *testing.T) {
		a, _, _ := firstEnv(t)
		_, _ = a.s.db.W.Exec(`DELETE FROM runners WHERE name = 'box'`)
		if _, err := a.s.SetAutopilot(a.ctx, a.admin, a.p.Key, AutopilotSettingInput{
			Enabled: ptrOf(false),
			Merge:   true,
			Limits:  AutopilotLimits{Review: ptrOf(true)},
		}); err != nil {
			t.Fatal(err)
		}
		seedClaudeOverHourly(a)
		now := a.clockNow()
		resetAt := now.Add(3 * 24 * time.Hour)
		a.exec2(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			a.admin.User.ID, now.UnixMilli(), QuotaPoolAntigravityGemini, "seven_day", 100.0, resetAt.UnixMilli(), "eshu")

		ag := &Actor{User: a.admin.User, Agent: "google/antigravity"}
		sid := a.s.EnsureCLISession(a.ctx, ag, "antigravity-thr-wake", "eshu", "antigravity", "/work/app")
		ag.Session = sid
		a.exec2(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = ?`, sid)
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Wake check", Agent: "google/antigravity"})
		if _, err := a.s.AgentTake(a.ctx, ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res, err := a.s.OpenPullRequest(a.ctx, ag, OpenPRInput{
			Project: a.p.Key, Head: "wp-2850-wake", Title: task.Title, Body: "Changes.",
			Issue: task.Key, For: task.Key, Review: ShipAuto, HeadSHA: shippedHead, HeadTime: shippedHeadTime,
		}); err != nil || res.Held == "" {
			t.Fatalf("OpenPullRequest = %+v, %v", res, err)
		}
		// Park the step in PauseWeekMax until resetAt, then re-record 100% quota.
		wantDue := resetAt.Add(time.Minute).UnixMilli()
		a.exec2(`UPDATE autopilot_steps SET state = ?, reason = ?, due_at = ? WHERE session_id = ?`, StepWaiting, PauseWeekMax, wantDue, sid)
		a.s.wakeQuotaPausedSteps(a.ctx, a.admin.User.ID, QuotaPoolAntigravityGemini)
		var gotDue int64
		if err := a.s.db.R.QueryRow(`SELECT due_at FROM autopilot_steps WHERE session_id = ?`, sid).Scan(&gotDue); err != nil {
			t.Fatal(err)
		}
		if gotDue != wantDue {
			t.Fatalf("wakeQuotaPausedSteps spuriously changed due_at from %d to %d under PauseHourly + 100%% exhaustion", wantDue, gotDue)
		}
	})

	t.Run("keep takeover and withheld non-human prompts honor step ownership snapshot", func(t *testing.T) {
		// Case 1 (audit #6214.1): taking over an autopilot session via /keep
		// (warmKept, which writes no session_events prompt row) BEFORE shipping,
		// then typing again AFTER shipping, must stay exempt from PauseHourly.
		a, _, _ := firstEnv(t)
		a.setClock(a.clockNow().Add(time.Second))
		if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
			Machine: "box", SessionID: a.cli, Event: "UserPromptSubmit", Prompt: "/keep", At: a.clockNow().UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(time.Second))
		seedClaudeOverHourly(a)

		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Kept session ship", Agent: "claude"})
		if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		res, err := a.shipStarted(task.Key, ShipAuto)
		if err != nil || res.Held == "" {
			t.Fatalf("shipStarted = %+v, %v", res, err)
		}
		roundID := a.newestRoundID()
		ra, au := a.roundAuditRow(roundID)
		if ra.id == 0 || au == nil {
			t.Fatalf("kept session review did not start past hourly limit: step %+v", a.step())
		}
		// Typing another prompt AFTER shipping must not flip owned back to true.
		a.setClock(a.clockNow().Add(time.Second))
		a.prompt("follow-up in my kept session")
		if a.s.reviewAuditLocalFallbackBlocked(a.ctx, au) {
			t.Fatalf("reviewAuditLocalFallbackBlocked re-engaged runaway pause after prompt in /keep-taken session")
		}

		// Case 2 (audit #6214.1): an untouched autopilot session with a withheld
		// non-human prompt (--no-prompts) BEFORE shipping still keeps st.owned=1
		// and pauses on MaxHourlyUSD even if a human asks a question afterwards.
		a2, _, _ := firstEnv(t)
		a2.setClock(a2.clockNow().Add(time.Second))
		if _, err := a2.s.SessionHook(a2.ctx, a2.ag, []HookEvent{{
			Machine: "box", SessionID: a2.cli, Event: "UserPromptSubmit", Prompt: "", PromptWithheld: true, NonHumanPrompt: true, At: a2.clockNow().UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		a2.setClock(a2.clockNow().Add(time.Second))
		seedClaudeOverHourly(a2)
		task2 := a2.issue(a2.admin, IssueInput{Project: a2.p.Key, Title: "Untouched withheld autopilot ship", Agent: "claude"})
		if _, err := a2.s.AgentTake(a2.ctx, a2.ag, task2.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res2, err := a2.shipStarted(task2.Key, ShipAuto); err != nil || res2.Held == "" {
			t.Fatalf("shipStarted = %+v, %v", res2, err)
		}
		a2.setClock(a2.clockNow().Add(time.Second))
		a2.prompt("what did you change?")
		a2.tick(61 * time.Second)
		if ra2, _ := a2.roundAuditRow(a2.newestRoundID()); ra2.id != 0 {
			t.Fatalf("untouched autopilot session with withheld non-human prompt bypassed hourly pause: %+v", ra2)
		}

		// Case 3 (Round 2 & 3): late born.next_session binding after putStep recorded
		// owned=0 must engage autopilot's runaway pause once autopilotOwns becomes
		// true, AND a subsequent putStep on the same run must promote owned 0 -> 1 so
		// a later post-step human question keeps the runaway pause sticky.
		a3, _, _ := firstEnv(t)
		a3.personsOwn() // born.next_session not bound yet when putStep runs
		task3 := a3.issue(a3.admin, IssueInput{Project: a3.p.Key, Title: "Late bind ship", Agent: "claude"})
		if _, err := a3.s.AgentTake(a3.ctx, a3.ag, task3.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res3, err := a3.ship(task3.Key, ShipAuto); err != nil || res3.Held == "" {
			t.Fatalf("ship = %+v, %v", res3, err)
		}
		if st3 := a3.step(); !st3.owned.Valid || st3.owned.Int64 != 0 {
			t.Fatalf("expected owned=0 before late bind, got %+v", st3.owned)
		}
		a3.autopilotStarted(a3.session) // late bind of born.next_session while untouched
		seedClaudeOverHourly(a3)
		a3.tick(time.Second)
		if ra3, _ := a3.roundAuditRow(a3.newestRoundID()); ra3.id != 0 {
			t.Fatalf("late-bound untouched autopilot session bypassed hourly pause: %+v", ra3)
		}
		// Re-putting the live step on the same run after late bind must latch owned=1
		// so a subsequent human question does not drop the runaway guard.
		a3.setClock(a3.clockNow().Add(time.Second))
		if err := a3.s.write(a3.ctx, a3.ag, func(tx *tx) error {
			sess, err := a3.s.sessionByID(a3.ctx, tx, a3.ag, a3.session)
			if err != nil {
				return err
			}
			st := a3.step()
			return a3.s.putStep(a3.ctx, tx, sess, a3.p.ID, st.runID.Int64, a3.clockNow().UnixMilli(), StepDue, "", "", a3.clockNow().UnixMilli(), st.reviewID.Int64)
		}); err != nil {
			t.Fatal(err)
		}
		if st3 := a3.step(); !st3.owned.Valid || st3.owned.Int64 != 1 {
			t.Fatalf("expected owned=1 after same-run putStep post-late-bind, got %+v", st3.owned)
		}
		a3.setClock(a3.clockNow().Add(time.Second))
		a3.prompt("quick question after late bind")
		a3.tick(61 * time.Second)
		if ra3, _ := a3.roundAuditRow(a3.newestRoundID()); ra3.id != 0 {
			t.Fatalf("late-bound autopilot session bypassed hourly pause after post-step prompt: %+v", ra3)
		}
	})

	t.Run("migration 0414 backfill and legacy Go fallback classify pre-0414 live steps accurately", func(t *testing.T) {
		raw, err := os.ReadFile("../db/migrations/0414_autopilot_step_owned.sql")
		if err != nil {
			t.Fatal(err)
		}
		idx := strings.Index(string(raw), "UPDATE autopilot_steps")
		if idx < 0 {
			t.Fatal("0414 migration missing UPDATE autopilot_steps")
		}
		backfillSQL := string(raw)[idx:]

		// Case A: autopilot-owned session receives harness wakeup, withheld
		// non-human prompt, and pre-fix withheld Waypoint-typed prompt before
		// shipping, then a human asks a question AFTER step creation. Backfill
		// leaves owned=NULL so Go's autopilotOwnedAtStepCreation classifies the
		// pre-step events accurately and keeps the hourly runaway pause active.
		a, _, _ := firstEnv(t)
		a.autopilotStarted(a.session)
		a.setClock(a.clockNow().Add(time.Second))
		a.prompt("<task-notification>background task finished</task-notification>")
		a.setClock(a.clockNow().Add(time.Second))
		if _, err := a.s.SessionHook(a.ctx, a.ag, []HookEvent{{
			Machine: "box", SessionID: a.cli, Event: "UserPromptSubmit", Prompt: "", PromptWithheld: true, NonHumanPrompt: true, At: a.clockNow().UnixMilli(),
		}}); err != nil {
			t.Fatal(err)
		}
		a.setClock(a.clockNow().Add(time.Second))
		// Pre-fix withheld Waypoint-typed prompt: typed_kind='' in session_events,
		// matching consumed Waypoint-alone row in typed_prompts.
		wpPromptAt := a.clockNow().UnixMilli()
		a.exec(`INSERT INTO session_events(session_id, kind, detail, typed_kind, data, created_at) VALUES (?,?,?,?,?,?)`,
			a.session, "prompt", PromptWithheldLine, "", `{"withheld":true}`, wpPromptAt)
		a.exec(`INSERT INTO typed_prompts(session_id, user_id, hash, kind, created_at, expires_at, consumed_at, consumed_key) VALUES (?,?,?,?,?,?,?,?)`,
			a.session, a.admin.User.ID, "sum-review", TypedReview, wpPromptAt-1000, wpPromptAt+60_000, wpPromptAt, "k-withheld")
		a.setClock(a.clockNow().Add(time.Second))
		seedClaudeOverHourly(a)
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Pre-0414 non-human pre-step prompts", Agent: "claude"})
		if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res, err := a.shipStarted(task.Key, ShipAuto); err != nil || res.Held == "" {
			t.Fatalf("shipStarted = %+v, %v", res, err)
		}
		a.setClock(a.clockNow().Add(time.Second))
		a.prompt("question after step creation")
		a.exec(`UPDATE autopilot_steps SET owned = NULL WHERE session_id = ?`, a.session)
		a.exec(backfillSQL)
		if st := a.step(); st.owned.Valid {
			t.Fatalf("expected 0414 backfill to leave owned=NULL for typed_at>=created_at, got %+v", st.owned)
		}
		a.tick(61 * time.Second)
		if ra, _ := a.roundAuditRow(a.newestRoundID()); ra.id != 0 {
			t.Fatalf("pre-0414 autopilot step with non-human pre-step prompts bypassed hourly pause: %+v", ra)
		}

		// Case B: autopilot-owned session receives a Waypoint-relayed human prompt
		// (typed_kind='message', TypedCarriesPerson) BEFORE step creation, then
		// another human prompt AFTER step creation. Backfill leaves owned=NULL and
		// Go's autopilotOwnedAtStepCreation treats the pre-step 'message' prompt as
		// a human takeover, so the hourly limit does not pause the review.
		b, _, _ := firstEnv(t)
		b.autopilotStarted(b.session)
		b.setClock(b.clockNow().Add(time.Second))
		msgAt := b.clockNow().UnixMilli()
		b.exec(`INSERT INTO session_events(session_id, kind, detail, typed_kind, data, created_at) VALUES (?,?,?,?,?,?)`,
			b.session, "prompt", "please handle this directly", TypedMessage, `{}`, msgAt)
		b.exec(`UPDATE agent_sessions SET typed_at = ? WHERE id = ?`, msgAt, b.session)
		b.setClock(b.clockNow().Add(time.Second))
		seedClaudeOverHourly(b)
		taskB := b.issue(b.admin, IssueInput{Project: b.p.Key, Title: "Pre-0414 relayed human takeover", Agent: "claude"})
		if _, err := b.s.AgentTake(b.ctx, b.ag, taskB.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res, err := b.ship(taskB.Key, ShipAuto); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		b.setClock(b.clockNow().Add(time.Second))
		b.prompt("follow-up after step creation")
		b.exec(`UPDATE autopilot_steps SET owned = NULL WHERE session_id = ?`, b.session)
		b.exec(backfillSQL)
		if st := b.step(); st.owned.Valid {
			t.Fatalf("expected 0414 backfill to leave owned=NULL for typed_at>=created_at, got %+v", st.owned)
		}
		b.tick(61 * time.Second)
		if ra, _ := b.roundAuditRow(b.newestRoundID()); ra.id == 0 {
			t.Fatalf("pre-0414 step taken over via typed_kind='message' was still paused by hourly limit: %+v", b.step())
		}

		// Case C: pre-0414 live step taken over before step creation with no later
		// prompt (typed_at < created_at) is backfilled directly to owned=0.
		c, _, _ := firstEnv(t)
		c.autopilotStarted(c.session)
		c.setClock(c.clockNow().Add(time.Second))
		c.prompt("taking over before ship")
		c.setClock(c.clockNow().Add(time.Second))
		taskC := c.issue(c.admin, IssueInput{Project: c.p.Key, Title: "Pre-0414 unambiguous pre-takeover", Agent: "claude"})
		if _, err := c.s.AgentTake(c.ctx, c.ag, taskC.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res, err := c.ship(taskC.Key, ShipAuto); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		c.exec(`UPDATE autopilot_steps SET owned = NULL WHERE session_id = ?`, c.session)
		c.exec(backfillSQL)
		if st := c.step(); !st.owned.Valid || st.owned.Int64 != 0 {
			t.Fatalf("expected 0414 backfill owned=0 for typed_at<created_at, got %+v", st.owned)
		}
	})
}

// WP-2850: Flat-rate subscription harnesses (Antigravity Gemini, Antigravity 3P,
// OpenCode, Codex, Cursor, and free variants) must not inflate lastHourSpend's
// USD runaway breaker, while real Claude Code spend still triggers MaxHourlyUSD.
func TestLastHourSpendExcludesFlatRateSubscriptions(t *testing.T) {
	e := newEnv(t)
	e.seedHealthy()
	hour := e.clockNow().UnixMilli() - e.clockNow().UnixMilli()%3_600_000
	nowMS := e.clockNow().UnixMilli()

	// Seed large synthetic list-price usage from flat-rate subscription harnesses:
	// 1. Unregistered Antigravity Gemini transcripts (e.g. parallel Neon/Carbon sessions).
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "agy-neon-1", "acme/app", "gemini-4-neon-high", 10_000_000) // $150 list
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "agy-carbon-1", "acme/app", "gemini-4-carbon", 10_000_000) // $100 list
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "agy-oss-1", "acme/app", "gpt-oss-120b", 100_000_000) // $80 list

	// 2. Registered Antigravity 3P Claude session (draws from antigravity:3p, not Claude Code).
	e.exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, model, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		e.admin.User.ID, "eshu", "antigravity", "agy-3p-sess", "claude-sonnet-5-5", "agy 3p", "acme/app", hour, nowMS)
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "agy-3p-sess", "acme/app", "claude-sonnet-5-5", 10_000_000) // $150 list

	// 3. Registered OpenCode Go session running Claude, plus provider-prefixed OpenCode/free rows.
	e.exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, model, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?,?)`,
		e.admin.User.ID, "eshu", "opencode", "oc-sess", "claude-opus-5-5", "opencode", "acme/app", hour, nowMS)
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "oc-sess", "acme/app", "claude-opus-5-5", 5_000_000) // $125 list
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "oc-unreg", "acme/app", "opencode/claude-sonnet-5-5", 10_000_000)
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "nested-t3", "acme/app", "t3/antigravity/claude-sonnet-5-5", 10_000_000)
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "codex-unreg", "acme/app", "codex/claude-opus-5-5", 5_000_000)
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "cursor-unreg", "acme/app", "cursor/claude-sonnet-5-5", 10_000_000)
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "antigravity-thr-unreg", "acme/app", "claude-sonnet-5-5", 10_000_000)
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "otel", "agy-3p-sess", "acme/app", "claude-sonnet-5-5", 10_000_000)
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "eshu", "free-sess", "acme/app", "claude-opus-5-5:free", 5_000_000)
	// Future-skewed hour row must not count in the current rolling 60-minute window.
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour+3_600_000, "chiron", "future-cc", "acme/app", "claude-opus-5-5", 5_000_000)

	// 4. Genuine Claude Code spend under the $75 limit ($20: 1M output tokens @ $20/M).
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "chiron", "cc-sess-1", "acme/app", "claude-opus-5-5", 1_000_000)

	ov, err := e.s.AutopilotOverview(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(ov.Meter.HourlyUSD-20.0) > 0.01 {
		t.Fatalf("HourlyUSD = %.2f, want 20.00 (flat-rate subscription spend leaked into hourly breaker)", ov.Meter.HourlyUSD)
	}
	if ov.Meter.PausedBecause != "" {
		t.Fatalf("PausedBecause = %q, want empty while genuine Claude spend is $20", ov.Meter.PausedBecause)
	}
	res := e.routeResult(ModelSelectRequest{Role: "worker"})
	if len(res.Candidates) == 0 {
		t.Fatalf("ResolveModelSelect held all pools on flat-rate Antigravity/OpenCode spend: %+v", res)
	}

	// Control: adding $60 more genuine Claude Code spend ($80 total > $75) MUST trip PauseHourly.
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "chiron", "cc-sess-2", "acme/app", "claude-opus-5-5", 3_000_000)
	ov, err = e.s.AutopilotOverview(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(ov.Meter.HourlyUSD-80.0) > 0.01 {
		t.Fatalf("HourlyUSD after Claude runaway = %.2f, want 80.00", ov.Meter.HourlyUSD)
	}
	if pauseReason(ov.Meter.PausedBecause) != PauseHourly {
		t.Fatalf("PausedBecause = %q, want %q when genuine Claude spend reaches $80", ov.Meter.PausedBecause, PauseHourly)
	}
	res = e.routeResult(ModelSelectRequest{Role: "worker"})
	if len(res.Candidates) != 0 || res.ReasonCode != "all_pools_held" {
		t.Fatalf("ResolveModelSelect did not hold metered pools on $80 Claude runaway: %+v", res)
	}
}
