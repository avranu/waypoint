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
		prevDue2 := a2.step().dueAt
		a2.setClock(a2.clockNow().Add(time.Second))
		a2.prompt("what did you change?")
		// Advance past the 5-minute PauseHourly recheck so RunAutopilot actually re-evaluates the step.
		// reviewWorkFirst runs before WaitPrompted; if the prompt had wrongly exempted the session,
		// reviewWorkFirst would start the audit (WaitAudit, ra2.id != 0) instead of falling through to WaitPrompted.
		a2.tick(6 * time.Minute)
		if st2 := a2.step(); st2.state != StepWaiting || st2.reason != WaitPrompted || st2.dueAt <= prevDue2 {
			t.Fatalf("expected Case 2 step to be re-evaluated past PauseHourly without starting an audit (prevDue=%d), got %+v", prevDue2, st2)
		}
		if ra2, _ := a2.roundAuditRow(a2.newestRoundID()); ra2.id != 0 {
			t.Fatalf("untouched autopilot session with withheld non-human prompt bypassed hourly pause: %+v", ra2)
		}

		// Case 3 (Round 2 & 3, audit #6565.2): late born.next_session binding after
		// putStep recorded owned=0 must latch owned=1 without requiring an artificial
		// second putStep, so a post-bind human follow-up prompt keeps the runaway
		// guard engaged.
		// Case 3a: real bindOwnSessions late bind (no tick between bind and prompt).
		a3a, _, _ := firstEnv(t)
		a3a.personsOwn()
		a3a.exec(`UPDATE agent_sessions SET worktree = 1 WHERE id = ?`, a3a.session)
		task3a := a3a.issue(a3a.admin, IssueInput{Project: a3a.p.Key, Title: "Late bindOwnSessions ship", Agent: "claude"})
		if _, err := a3a.s.AgentTake(a3a.ctx, a3a.ag, task3a.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res3a, err := a3a.ship(task3a.Key, ShipAuto); err != nil || res3a.Held == "" {
			t.Fatalf("ship = %+v, %v", res3a, err)
		}
		if st3a := a3a.step(); !st3a.owned.Valid || st3a.owned.Int64 != 0 {
			t.Fatalf("expected owned=0 before bindOwnSessions, got %+v", st3a.owned)
		}
		bornAt := a3a.clockNow().UnixMilli()
		a3a.exec(`INSERT INTO autopilot_steps(user_id, project_id, session_id, stop_at, state, due_at, next_issue, created_at, updated_at)
			VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?)`, a3a.admin.User.ID, a3a.p.ID, bornAt, StepStarted, bornAt, task3a.ID, bornAt, bornAt)
		if err := a3a.s.bindOwnSessions(a3a.ctx, a3a.admin.User.ID, a3a.p.ID, bornAt); err != nil {
			t.Fatal(err)
		}
		if st3a := a3a.step(); !st3a.owned.Valid || st3a.owned.Int64 != 1 {
			t.Fatalf("expected bindOwnSessions to latch owned=1 on live step, got %+v", st3a.owned)
		}
		prevDue3a := a3a.step().dueAt
		seedClaudeOverHourly(a3a)
		a3a.setClock(a3a.clockNow().Add(time.Second))
		a3a.prompt("quick question immediately after bindOwnSessions")
		a3a.tick(61 * time.Second)
		if st3a := a3a.step(); st3a.state != StepWaiting || st3a.reason != WaitPrompted || st3a.dueAt <= prevDue3a {
			t.Fatalf("expected bindOwnSessions step to be re-evaluated without starting an audit (prevDue=%d), got %+v", prevDue3a, st3a)
		}
		if ra3a, _ := a3a.roundAuditRow(a3a.newestRoundID()); ra3a.id != 0 {
			t.Fatalf("bindOwnSessions late-bound step bypassed hourly pause after post-bind prompt: %+v", ra3a)
		}

		// Case 3b: external late bind (autopilotStarted) ticked once before a human
		// follow-up prompt must also latch owned=1 without any second putStep.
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
		st3 := a3.step()
		if !st3.owned.Valid || st3.owned.Int64 != 1 {
			t.Fatalf("expected advanceStep to latch owned=1 after late bind, got %+v", st3.owned)
		}
		prevDue3 := st3.dueAt
		a3.setClock(a3.clockNow().Add(time.Second))
		a3.prompt("quick question after late bind")
		// Advance past the 5-minute PauseHourly recheck so RunAutopilot actually re-evaluates the step.
		// reviewWorkFirst runs before WaitPrompted; if the prompt had wrongly exempted the session,
		// reviewWorkFirst would start the audit (WaitAudit, ra3.id != 0) instead of falling through to WaitPrompted.
		a3.tick(6 * time.Minute)
		if st3After := a3.step(); st3After.state != StepWaiting || st3After.reason != WaitPrompted || st3After.dueAt <= prevDue3 {
			t.Fatalf("expected Case 3b step to be re-evaluated past PauseHourly without starting an audit (prevDue=%d), got %+v", prevDue3, st3After)
		}
		if ra3, _ := a3.roundAuditRow(a3.newestRoundID()); ra3.id != 0 {
			t.Fatalf("late-bound autopilot session bypassed hourly pause after post-step prompt: %+v", ra3)
		}

		// Case 3d (audit #6688.2): SessionWorking early return in advanceStep must
		// still latch owned=1 immediately, before returning on x.State == SessionWorking.
		a3d, _, _ := firstEnv(t)
		a3d.personsOwn()
		task3d := a3d.issue(a3d.admin, IssueInput{Project: a3d.p.Key, Title: "Late bind while working", Agent: "claude"})
		if _, err := a3d.s.AgentTake(a3d.ctx, a3d.ag, task3d.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res3d, err := a3d.ship(task3d.Key, ShipAuto); err != nil || res3d.Held == "" {
			t.Fatalf("ship = %+v, %v", res3d, err)
		}
		a3d.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionWorking, a3d.session)
		a3d.autopilotStarted(a3d.session)
		seedClaudeOverHourly(a3d)
		a3d.tick(time.Second)
		if st3d := a3d.step(); !st3d.owned.Valid || st3d.owned.Int64 != 1 {
			t.Fatalf("expected advanceStep to latch owned=1 before SessionWorking early return, got %+v", st3d.owned)
		}
		prevDue3d := a3d.step().dueAt
		a3d.setClock(a3d.clockNow().Add(time.Second))
		a3d.prompt("follow-up while working after late bind")
		a3d.exec(`UPDATE agent_sessions SET state = ? WHERE id = ?`, SessionIdle, a3d.session)
		a3d.tick(61 * time.Second)
		if st3d := a3d.step(); st3d.state != StepWaiting || st3d.reason != WaitPrompted || st3d.dueAt <= prevDue3d {
			t.Fatalf("expected Case 3d step to be re-evaluated without starting an audit (prevDue=%d), got %+v", prevDue3d, st3d)
		}
		if ra3d, _ := a3d.roundAuditRow(a3d.newestRoundID()); ra3d.id != 0 {
			t.Fatalf("SessionWorking late-bound step bypassed hourly pause after follow-up prompt: %+v", ra3d)
		}

		// Case 3e (audit #6688.2): reviewWorkFirst waits=true early return in
		// advanceStep must also latch owned=1 before returning.
		a3e, _, _ := firstEnv(t)
		a3e.personsOwn()
		task3e := a3e.issue(a3e.admin, IssueInput{Project: a3e.p.Key, Title: "Late bind before hourly over", Agent: "claude"})
		if _, err := a3e.s.AgentTake(a3e.ctx, a3e.ag, task3e.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res3e, err := a3e.ship(task3e.Key, ShipAuto); err != nil || res3e.Held == "" {
			t.Fatalf("ship = %+v, %v", res3e, err)
		}
		a3e.autopilotStarted(a3e.session)
		// Tick before hourly spend exceeds limit so reviewWorkFirst starts the
		// audit and returns waits=true.
		a3e.tick(time.Second)
		if st3e := a3e.step(); !st3e.owned.Valid || st3e.owned.Int64 != 1 {
			t.Fatalf("expected advanceStep to latch owned=1 before reviewWorkFirst waits early return, got %+v", st3e.owned)
		}

		// Case 3f (audit #6688.2): even with zero ticks between an external late
		// bind and a human follow-up prompt, warmPromptStarted must latch owned=1
		// atomically before advancing typed_at.
		a3f, _, _ := firstEnv(t)
		a3f.personsOwn()
		task3f := a3f.issue(a3f.admin, IssueInput{Project: a3f.p.Key, Title: "Zero-tick late bind prompt", Agent: "claude"})
		if _, err := a3f.s.AgentTake(a3f.ctx, a3f.ag, task3f.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res3f, err := a3f.ship(task3f.Key, ShipAuto); err != nil || res3f.Held == "" {
			t.Fatalf("ship = %+v, %v", res3f, err)
		}
		a3f.autopilotStarted(a3f.session)
		a3f.setClock(a3f.clockNow().Add(time.Second))
		a3f.prompt("follow-up before any advanceStep tick")
		if st3f := a3f.step(); !st3f.owned.Valid || st3f.owned.Int64 != 1 {
			t.Fatalf("expected warmPromptStarted to latch owned=1 before updating typed_at, got %+v", st3f.owned)
		}
		prevDue3f := a3f.step().dueAt
		seedClaudeOverHourly(a3f)
		a3f.tick(61 * time.Second)
		if st3f := a3f.step(); st3f.state != StepWaiting || st3f.reason != WaitPrompted || st3f.dueAt <= prevDue3f {
			t.Fatalf("expected Case 3f step to be re-evaluated without starting an audit (prevDue=%d), got %+v", prevDue3f, st3f)
		}
		if ra3f, _ := a3f.roundAuditRow(a3f.newestRoundID()); ra3f.id != 0 {
			t.Fatalf("zero-tick late-bound step bypassed hourly pause after prompt: %+v", ra3f)
		}

		// Case 3c: negative control — if a human already took over the session
		// before bindOwnSessions runs (typed_at >= born.updated_at), bindOwnSessions
		// must NOT latch owned=1 so the taken-over session stays exempt.
		a3c, _, _ := firstEnv(t)
		a3c.personsOwn()
		a3c.exec(`UPDATE agent_sessions SET worktree = 1 WHERE id = ?`, a3c.session)
		bornAtC := a3c.clockNow().UnixMilli()
		task3c := a3c.issue(a3c.admin, IssueInput{Project: a3c.p.Key, Title: "Taken over before late bind", Agent: "claude"})
		a3c.exec(`INSERT INTO autopilot_steps(user_id, project_id, session_id, stop_at, state, due_at, next_issue, created_at, updated_at)
			VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?)`, a3c.admin.User.ID, a3c.p.ID, bornAtC, StepStarted, bornAtC, task3c.ID, bornAtC, bornAtC)
		a3c.setClock(a3c.clockNow().Add(time.Second))
		a3c.prompt("person takes over before ship and bind")
		a3c.setClock(a3c.clockNow().Add(time.Second))
		if _, err := a3c.s.AgentTake(a3c.ctx, a3c.ag, task3c.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res3c, err := a3c.ship(task3c.Key, ShipAuto); err != nil || res3c.Held == "" {
			t.Fatalf("ship = %+v, %v", res3c, err)
		}
		if err := a3c.s.bindOwnSessions(a3c.ctx, a3c.admin.User.ID, a3c.p.ID, a3c.clockNow().UnixMilli()); err != nil {
			t.Fatal(err)
		}
		if st3c := a3c.step(); !st3c.owned.Valid || st3c.owned.Int64 != 0 {
			t.Fatalf("taken-over session before bindOwnSessions should keep owned=0, got %+v", st3c.owned)
		}
		seedClaudeOverHourly(a3c)
		a3c.tick(61 * time.Second)
		if ra3c, _ := a3c.roundAuditRow(a3c.newestRoundID()); ra3c.id == 0 {
			t.Fatalf("taken-over session before bindOwnSessions was falsely paused by hourly limit: %+v", a3c.step())
		}
	})

	t.Run("migration 0414 backfill sets owned=1 on untouched autopilot steps and owned=0 on taken-over or manual steps", func(t *testing.T) {
		raw, err := os.ReadFile("../db/migrations/0422_autopilot_step_owned.sql")
		if err != nil {
			t.Fatal(err)
		}
		idx := strings.Index(string(raw), "UPDATE autopilot_steps")
		if idx < 0 {
			t.Fatal("0414 migration missing UPDATE autopilot_steps")
		}
		backfillSQL := string(raw)[idx:]

		// Case A: untouched pre-0414 autopilot step is backfilled to owned=1 and
		// stays paused by MaxHourlyUSD even if a human asks a question after deploy.
		a, _, _ := firstEnv(t)
		a.autopilotStarted(a.session)
		seedClaudeOverHourly(a)
		task := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Pre-0414 untouched autopilot step", Agent: "claude"})
		if _, err := a.s.AgentTake(a.ctx, a.ag, task.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res, err := a.shipStarted(task.Key, ShipAuto); err != nil || res.Held == "" {
			t.Fatalf("shipStarted = %+v, %v", res, err)
		}
		a.exec(`UPDATE autopilot_steps SET owned = NULL WHERE session_id = ?`, a.session)
		a.exec(backfillSQL)
		st := a.step()
		if !st.owned.Valid || st.owned.Int64 != 1 {
			t.Fatalf("expected 0414 backfill owned=1 for untouched autopilot step, got %+v", st.owned)
		}
		prevDue := st.dueAt
		a.setClock(a.clockNow().Add(time.Second))
		a.prompt("question after migration")
		// Advance past the 5-minute PauseHourly recheck so RunAutopilot actually re-evaluates the step.
		// reviewWorkFirst runs before WaitPrompted; if the prompt had wrongly exempted the session,
		// reviewWorkFirst would start the audit (WaitAudit, ra.id != 0) instead of falling through to WaitPrompted.
		a.tick(6 * time.Minute)
		if stAfter := a.step(); stAfter.state != StepWaiting || stAfter.reason != WaitPrompted || stAfter.dueAt <= prevDue {
			t.Fatalf("expected Migration Case A step to be re-evaluated past PauseHourly without starting an audit (prevDue=%d), got %+v", prevDue, stAfter)
		}
		if ra, _ := a.roundAuditRow(a.newestRoundID()); ra.id != 0 {
			t.Fatalf("backfilled untouched autopilot step bypassed hourly pause after post-migration prompt: %+v", ra)
		}

		// Case B: pre-0414 step whose session was taken over (via /keep or prompt)
		// is backfilled to owned=0 and not paused by MaxHourlyUSD.
		b, _, _ := firstEnv(t)
		b.autopilotStarted(b.session)
		b.setClock(b.clockNow().Add(time.Second))
		b.prompt("taking over before ship")
		b.setClock(b.clockNow().Add(time.Second))
		seedClaudeOverHourly(b)
		taskB := b.issue(b.admin, IssueInput{Project: b.p.Key, Title: "Pre-0414 taken-over step", Agent: "claude"})
		if _, err := b.s.AgentTake(b.ctx, b.ag, taskB.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res, err := b.ship(taskB.Key, ShipAuto); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		b.exec(`UPDATE autopilot_steps SET owned = NULL WHERE session_id = ?`, b.session)
		b.exec(backfillSQL)
		if st := b.step(); !st.owned.Valid || st.owned.Int64 != 0 {
			t.Fatalf("expected 0414 backfill owned=0 for taken-over step, got %+v", st.owned)
		}
		b.tick(time.Second)
		if ra, _ := b.roundAuditRow(b.newestRoundID()); ra.id == 0 {
			t.Fatalf("backfilled taken-over step was still paused by hourly limit: %+v", b.step())
		}

		// Case C: manual session live step (no born.next_session) is backfilled to owned=0.
		c, _, _ := firstEnv(t)
		c.personsOwn()
		taskC := c.issue(c.admin, IssueInput{Project: c.p.Key, Title: "Pre-0414 manual step", Agent: "claude"})
		if _, err := c.s.AgentTake(c.ctx, c.ag, taskC.Key, ""); err != nil {
			t.Fatal(err)
		}
		if res, err := c.ship(taskC.Key, ShipAuto); err != nil || res.Held == "" {
			t.Fatalf("ship = %+v, %v", res, err)
		}
		c.exec(`UPDATE autopilot_steps SET owned = NULL WHERE session_id = ?`, c.session)
		c.exec(backfillSQL)
		if st := c.step(); !st.owned.Valid || st.owned.Int64 != 0 {
			t.Fatalf("expected 0414 backfill owned=0 for manual step, got %+v", st.owned)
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
		e.admin.User.ID, hour+3_600_000, "runner1", "future-cc", "acme/app", "claude-opus-5-5", 5_000_000)

	// 3b. Unregistered Antigravity 3P Claude runner job, CLI-header T3 ACP session,
	// and legacy row backfilled via usage_sessions.harness (audit #6565.1): bare
	// conversation UUID + bare claude-sonnet-5-5 must not leak into lastHourSpend.
	if _, err := e.s.IngestUsage(e.ctx, e.admin, UsageIngest{
		Machine: "runner1",
		Chunks: []UsageChunk{{
			ID: "agy-3p-unregistered-runner",
			Messages: []UsageMessageRow{{
				Hour:    hour,
				Session: "3559a774-f7ee-4dee-b20b-2f96dd457065",
				Repo:    "acme/app",
				Model:   "claude-sonnet-5-5",
				Harness: "antigravity",
				N:       1,
				Output:  10_000_000, // $150 list
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	// CLI-header T3 Antigravity session (cli_id="antigravity-thr-1", t3_thread_id="thr-1")
	// whose transcript uploads a bare ACP conversation UUID tagged harness="antigravity".
	e.exec(`INSERT INTO agent_sessions(user_id, machine, cli, cli_id, t3_thread_id, model, title, repo, started_at, last_seen_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		e.admin.User.ID, "runner1", "antigravity", "antigravity-thr-1", "thr-1", "claude-sonnet-5-5", "t3 agy 3p", "acme/app", hour, nowMS)
	if _, err := e.s.IngestUsage(e.ctx, e.admin, UsageIngest{
		Machine: "runner1",
		Chunks: []UsageChunk{{
			ID: "agy-3p-t3-cli-header",
			Messages: []UsageMessageRow{{
				Hour:    hour,
				Session: "7a41b2c0-1111-4222-8333-999988887777",
				Repo:    "acme/app",
				Model:   "claude-sonnet-5-5",
				Harness: "antigravity",
				N:       1,
				Output:  10_000_000, // $150 list
			}},
			Sessions: []UsageSessionRow{{
				Session: "7a41b2c0-1111-4222-8333-999988887777",
				Repo:    "acme/app",
				Harness: "antigravity",
				First:   hour,
				Last:    nowMS,
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	// Pre-existing usage_hours row (harness='') later tagged via usage_sessions.harness='antigravity'
	// (e.g. MetaOnly backfill chunk from upgraded wp).
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "runner1", "9f001122-aaaa-4bbb-8ccc-ddeeff001122", "acme/app", "claude-sonnet-5-5", 10_000_000)
	if _, err := e.s.IngestUsage(e.ctx, e.admin, UsageIngest{
		Machine: "runner1",
		Chunks: []UsageChunk{{
			ID: "agy-3p-meta-backfill",
			Sessions: []UsageSessionRow{{
				Session: "9f001122-aaaa-4bbb-8ccc-ddeeff001122",
				Repo:    "acme/app",
				Harness: "antigravity",
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Genuine Claude Code spend under the $75 limit ($20: 1M output tokens @ $20/M).
	e.exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, hour, "runner1", "cc-sess-1", "acme/app", "claude-opus-5-5", 1_000_000)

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
		e.admin.User.ID, hour, "runner1", "cc-sess-2", "acme/app", "claude-opus-5-5", 3_000_000)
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

// WP-2850: Retrying a duplicate usage chunk after upgrading from an older CLI
// (that uploaded the byte range without Harness and failed to persist offsets)
// must deduplicate tokens/compactions while still backfilling harness metadata
// so unregistered flat-rate Antigravity Claude sessions stop counting toward
// Claude's hourly USD breaker.
func TestUsageIngestDuplicateChunkBackfillsHarness(t *testing.T) {
	e := newEnv(t)
	e.seedHealthy()
	now := e.clockNow()
	hour := now.UnixMilli() - now.UnixMilli()%3_600_000
	sessID := "550e8400-e29b-41d4-a716-446655440000"

	// 1. Older CLI uploads chunk without Harness (e.g. offset save fails afterward).
	oldRes, err := e.s.IngestUsage(e.ctx, e.admin, UsageIngest{
		Machine: "eshu",
		Chunks: []UsageChunk{{
			ID: "chunk-agy-bare-uuid-0-1024",
			Messages: []UsageMessageRow{{
				Hour:    hour,
				Session: sessID,
				Repo:    "acme/app",
				Model:   "claude-opus-5-5",
				Kind:    "main",
				N:       2,
				Input:   1_000,
				Output:  5_000_000, // $100 list
			}},
			Sessions: []UsageSessionRow{{
				Session:     sessID,
				Cwd:         "/work/app",
				Repo:        "acme/app",
				Title:       "Bare UUID Antigravity",
				First:       hour,
				Last:        now.UnixMilli(),
				Compactions: 1,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if oldRes.Accepted != 1 || oldRes.Duplicate != 0 {
		t.Fatalf("initial ingest = %+v, want accepted=1 duplicate=0", oldRes)
	}
	spendBefore, err := e.s.lastHourSpend(e.ctx, e.admin.User.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(spendBefore-100.0) > 0.01 {
		t.Fatalf("lastHourSpend before harness backfill = %.2f, want 100.00", spendBefore)
	}

	// 2. Upgraded CLI retries the exact same chunk ID with Harness="antigravity".
	retryRes, err := e.s.IngestUsage(e.ctx, e.admin, UsageIngest{
		Machine: "eshu",
		Chunks: []UsageChunk{{
			ID: "chunk-agy-bare-uuid-0-1024",
			Messages: []UsageMessageRow{{
				Hour:    hour,
				Session: sessID,
				Repo:    "acme/app",
				Model:   "claude-opus-5-5",
				Kind:    "main",
				Harness: "antigravity",
				N:       2,
				Input:   1_000,
				Output:  5_000_000,
			}},
			Sessions: []UsageSessionRow{{
				Session:     sessID,
				Cwd:         "/work/app",
				Repo:        "acme/app",
				Title:       "Bare UUID Antigravity",
				Harness:     "antigravity",
				First:       hour,
				Last:        now.UnixMilli(),
				Compactions: 1,
			}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if retryRes.Accepted != 0 || retryRes.Duplicate != 1 {
		t.Fatalf("duplicate retry ingest = %+v, want accepted=0 duplicate=1", retryRes)
	}

	// Tokens, message count, and compactions must NOT be double-counted, while
	// both usage_hours.harness and usage_sessions.harness are backfilled.
	var msgs, outTok int64
	var hoursHarness string
	if err := e.s.db.R.QueryRow(`SELECT messages, output, harness FROM usage_hours WHERE user_id = ? AND session = ?`,
		e.admin.User.ID, sessID).Scan(&msgs, &outTok, &hoursHarness); err != nil {
		t.Fatal(err)
	}
	if msgs != 2 || outTok != 5_000_000 || hoursHarness != "antigravity" {
		t.Fatalf("usage_hours = (messages=%d output=%d harness=%q), want (2, 5000000, antigravity)", msgs, outTok, hoursHarness)
	}
	var compactions int64
	var sessHarness string
	if err := e.s.db.R.QueryRow(`SELECT compactions, harness FROM usage_sessions WHERE user_id = ? AND session = ?`,
		e.admin.User.ID, sessID).Scan(&compactions, &sessHarness); err != nil {
		t.Fatal(err)
	}
	if compactions != 1 || sessHarness != "antigravity" {
		t.Fatalf("usage_sessions = (compactions=%d harness=%q), want (1, antigravity)", compactions, sessHarness)
	}
	spendAfter, err := e.s.lastHourSpend(e.ctx, e.admin.User.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if spendAfter != 0 {
		t.Fatalf("lastHourSpend after duplicate-chunk harness backfill = %.2f, want 0", spendAfter)
	}
}
