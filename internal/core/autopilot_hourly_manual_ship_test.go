package core

import (
	"encoding/json"
	"math"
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
		e.admin.User.ID, hour, "eshu", "free-sess", "acme/app", "claude-opus-5-5:free", 5_000_000)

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
