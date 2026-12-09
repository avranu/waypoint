package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestLowQuotaSkipZeroTokensAndRetroTask proves WP-1081 end-to-end: when
// OpenLLMs fails to run an adversarial review while Claude quota is nearing
// exhaustion, Waypoint skips the Claude fallback review using zero tokens,
// ships the PR anyway, creates a retrospective adversarial review task held
// until quota resets, links it to the original task & PR, and records full
// telemetry.
func TestLowQuotaSkipZeroTokensAndRetroTask(t *testing.T) {
	a, box := auditAPEnv(t)
	// Enable AutoEstimate on the project so we also verify creating the retro
	// task does not spend LLM tokens via auto-estimate or auto-title.
	if _, err := a.s.db.W.Exec(`UPDATE projects SET settings = json_set(coalesce(nullif(settings, ''), '{}'), '$.auto_estimate', json('true')) WHERE id = ?`, a.p.ID); err != nil {
		t.Fatal(err)
	}

	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Add cache eviction", Agent: "claude", Priority: "high"})
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "aaa111")

	// Set Claude five-hour quota to 87% (nearing exhaustion, below 90% pause cap),
	// resetting in 2 hours.
	fiveReset := a.clockNow().Add(2 * time.Hour).UTC().Truncate(time.Second)
	if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", 87.0, fiveReset.UnixMilli(), "box"); err != nil {
		t.Fatal(err)
	}

	// Schedule a review round.
	a.stopWith("Ready to ship.")
	st := a.step()
	roundID := st.reviewID.Int64
	if roundID == 0 {
		t.Fatalf("expected review round, step = %+v", st)
	}

	// Start the OpenLLMs audit on the first tick.
	a.tick(61 * time.Second)
	ra, au := a.roundAuditRow(roundID)
	if ra.id == 0 || au == nil {
		t.Fatalf("expected OpenLLMs audit to start, ra=%+v", ra)
	}

	// Fail the OpenLLMs audit so Waypoint would normally fall back to Claude Code.
	var aiCallsBefore int
	_ = a.s.db.R.QueryRow(`SELECT count(*) FROM ai_calls`).Scan(&aiCallsBefore)
	a.endAudit(box, "failed")
	a.tick(reviewAuditRecheck + time.Second)

	// Zero tokens: no ai_calls, no Claude reviewer spawned, no review prompt job typed.
	var aiCallsAfter int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM ai_calls`).Scan(&aiCallsAfter); err != nil {
		t.Fatalf("count ai_calls: %v", err)
	}
	if aiCallsAfter != aiCallsBefore {
		t.Fatalf("expected zero LLM ai_calls during low-quota skip, got %d", aiCallsAfter-aiCallsBefore)
	}
	if rv, err := a.s.roundReviewer(a.ctx, roundID); err != nil || rv != nil {
		t.Fatalf("expected no Claude reviewer started, got rv=%+v err=%v", rv, err)
	}
	if len(a.jobs) != 0 {
		t.Fatalf("expected no Claude session review job typed, got %+v", a.jobs)
	}

	// Round is done with the quota-skipped marker.
	r := a.round(roundID)
	if r.state != RoundDone {
		t.Fatalf("round state = %q, want %q", r.state, RoundDone)
	}
	ra, _ = a.roundAuditRow(roundID)
	if !strings.Contains(ra.note, quotaSkippedNote) {
		t.Fatalf("audit_note = %q, want %q", ra.note, quotaSkippedNote)
	}
	// decideRound treats a quota-skipped round as reviewed (no review hold).
	in, err := a.s.roundInOf(a.ctx, roundID)
	if err != nil {
		t.Fatal(err)
	}
	if !in.QuotaSkipped || !in.reviewed() {
		t.Fatalf("roundIn = %+v, want QuotaSkipped=true and reviewed()=true", in)
	}

	// Verify retrospective adversarial review task was created, related, and held until reset.
	stats, err := a.s.GetReviewQuotaStats(a.ctx, a.admin, a.p.Key, 30, true)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Skipped.Events != 1 || stats.Skipped.RetroTasksQueued != 1 || len(stats.Rows) != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	ev := stats.Rows[0]
	if ev.Strategy != QuotaStrategySkipped || ev.QuotaWindow != "five_hour" || ev.FiveHourPct == nil || *ev.FiveHourPct != 87.0 {
		t.Fatalf("event row = %+v", ev)
	}
	if ev.RetroTask == "" {
		t.Fatalf("expected retro task key in event row, got %+v", ev)
	}
	retro, err := a.s.GetIssue(a.ctx, a.admin, ev.RetroTask)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(retro.Title, "Retrospective adversarial review:") {
		t.Fatalf("retro title = %q", retro.Title)
	}
	if retro.Hold == nil || retro.Hold.Until == nil || !retro.Hold.Until.Equal(fiveReset) {
		t.Fatalf("retro hold = %+v, want until %v", retro.Hold, fiveReset)
	}
	// Agent cannot claim retro task before quota resets.
	agentActor := &Actor{User: a.admin.User, Agent: "claude"}
	if _, err := a.s.AgentTake(a.ctx, agentActor, retro.Key, "claude"); err == nil {
		t.Fatalf("expected retro task %s to be held before quota reset", retro.Key)
	}
	// Relation to original issue exists.
	var relCount int
	if err := a.s.db.R.QueryRow(`SELECT count(*) FROM issue_relations WHERE source_id = ? AND target_id = ? AND kind = 'follows'`, retro.ID, first.ID).Scan(&relCount); err != nil || relCount != 1 {
		t.Fatalf("expected follows relation from %s to %s, got %d err=%v", retro.Key, first.Key, relCount, err)
	}
	// After quota reset passes, the hold automatically lifts with zero tokens.
	a.setClock(fiveReset.Add(time.Minute))
	if _, err := a.s.AgentTake(a.ctx, agentActor, retro.Key, "claude"); err != nil {
		t.Fatalf("expected retro task %s to be claimable after reset: %v", retro.Key, err)
	}
}

// TestLowQuotaSkipPerRepoToggleOff verifies that toggling
// skip_review_on_low_quota OFF for a repository disables low-quota skipping,
// allows the Claude reviewer fallback to start, records a not_employed_repo_off
// event, and records mid-turn exhaustion if that Claude reviewer hits a usage
// limit.
func TestLowQuotaSkipPerRepoToggleOff(t *testing.T) {
	a, box := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Auth policy change", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "bbb222")

	// Verify repo default is ON, then toggle OFF via SetRepoLowQuotaReviewSkip.
	repos, err := a.s.ListProjectRepos(a.ctx, a.admin, a.p.Key)
	if err != nil || len(repos) != 1 {
		t.Fatalf("repos = %+v err=%v", repos, err)
	}
	if !repos[0].SkipReviewOnLowQuota {
		t.Fatalf("expected SkipReviewOnLowQuota default true")
	}
	if err := a.s.SetRepoLowQuotaReviewSkip(a.ctx, a.admin, a.p.Key, repos[0].ID, false); err != nil {
		t.Fatal(err)
	}
	repos, err = a.s.ListProjectRepos(a.ctx, a.admin, a.p.Key)
	if err != nil || repos[0].SkipReviewOnLowQuota {
		t.Fatalf("expected SkipReviewOnLowQuota false after toggle, got %+v err=%v", repos, err)
	}

	fiveReset := a.clockNow().Add(2 * time.Hour).UTC().Truncate(time.Second)
	if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", 88.0, fiveReset.UnixMilli(), "box"); err != nil {
		t.Fatal(err)
	}

	a.stopWith("Shipped as #7.")
	roundID := a.step().reviewID.Int64
	a.tick(61 * time.Second)
	a.endAudit(box, "failed")
	a.tick(reviewAuditRecheck + time.Second)

	// Because the repo toggle is OFF, Claude reviewer MUST have been started.
	rv, err := a.s.roundReviewer(a.ctx, roundID)
	if err != nil || rv == nil {
		t.Fatalf("expected Claude reviewer to start when repo toggle is off, rv=%+v err=%v", rv, err)
	}
	// Verify not_employed_repo_off telemetry row was recorded with no retro task.
	stats, err := a.s.GetReviewQuotaStats(a.ctx, a.admin, a.p.Key, 30, true)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Skipped.Events != 0 || stats.NotEmployed.Events != 1 || stats.NotEmployed.RetroTasksQueued != 0 {
		t.Fatalf("stats = %+v", stats)
	}

	// Now simulate the Claude reviewer exhausting quota mid-turn (AuditLimited).
	w := a.poll(a.admin, box, RunnerPoll{})
	if w.Job == nil || w.Job.Kind != JobAudit {
		t.Fatalf("expected Claude reviewer audit job, got %+v", w.Job)
	}
	if _, err := a.s.FinishRunnerJob(a.ctx, a.admin, w.Job.ID, RunnerFinish{
		State: "failed",
		Error: "claude reported an error: You've hit your limit · resets 5pm (UTC)",
	}); err != nil {
		t.Fatal(err)
	}
	a.s.Wait()
	a.tick(reviewAuditRecheck + time.Second)

	stats, err = a.s.GetReviewQuotaStats(a.ctx, a.admin, a.p.Key, 30, true)
	if err != nil {
		t.Fatal(err)
	}
	if stats.NotEmployed.ExhaustedMidTurn != 1 || stats.MidTurnExhausted.Events != 1 {
		t.Fatalf("expected mid-turn exhaustion recorded on disabled-repo event, got %+v", stats)
	}
	if len(stats.Rows) != 1 || !stats.Rows[0].ExhaustedMidTurn {
		t.Fatalf("row = %+v", stats.Rows)
	}
}

// TestLowQuotaSkipAfterAuditStartedAndQuotaCrossesCap verifies that when an
// OpenLLMs audit starts while quota is healthy and quota subsequently crosses
// the 90% five_hour pause ceiling before OpenLLMs fails, Waypoint still runs
// the zero-token skip + retro task instead of deadlocking in PauseFiveHour.
func TestLowQuotaSkipAfterAuditStartedAndQuotaCrossesCap(t *testing.T) {
	a, box := auditAPEnv(t)
	first := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Fix pagination", Agent: "claude", Priority: "urgent"})
	a.finish(first.Key)
	a.grokPR(first.ID, 7, "ccc333")

	a.stopWith("Shipped as #7.")
	roundID := a.step().reviewID.Int64
	a.tick(61 * time.Second)
	if ra, _ := a.roundAuditRow(roundID); ra.id == 0 {
		t.Fatalf("expected OpenLLMs audit to start while quota was healthy")
	}

	// Quota now jumps to 93% (over default 90% five_hour pause cap).
	fiveReset := a.clockNow().Add(3 * time.Hour).UTC().Truncate(time.Second)
	if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
		a.admin.User.ID, a.clockNow().UnixMilli(), "five_hour", 93.0, fiveReset.UnixMilli(), "box"); err != nil {
		t.Fatal(err)
	}

	// OpenLLMs fails -> should skip Claude fallback with zero tokens and queue retro task.
	a.endAudit(box, "failed")
	a.tick(reviewAuditRecheck + time.Second)

	if r := a.round(roundID); r.state != RoundDone {
		t.Fatalf("round state = %q, want %q (step=%+v)", r.state, RoundDone, a.step())
	}
	if rv, err := a.s.roundReviewer(a.ctx, roundID); err != nil || rv != nil {
		t.Fatalf("unexpected Claude reviewer %+v", rv)
	}
	stats, err := a.s.GetReviewQuotaStats(a.ctx, a.admin, a.p.Key, 30, true)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Skipped.Events != 1 || stats.Skipped.RetroTasksQueued != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

// TestReviewQuotaStatsImpactAndMidTurnExhaustion verifies all telemetry and
// impact metrics requested by WP-1081: automatic PR review comments, Claude
// tokens/cost/quota points spent fixing them, retrospective review findings &
// fix cost, and mid-turn exhaustion (including active session hitting 100% via
// RecordQuota) with pre-exhaustion vs post-reset token usage and review/comment
// efficacy once resumed.
func TestReviewQuotaStatsImpactAndMidTurnExhaustion(t *testing.T) {
	a, _ := auditAPEnv(t)
	orig := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Original feature", Agent: "claude"})
	retro := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Retrospective adversarial review: " + orig.Key, Agent: "claude"})
	retroFix := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Fix edge case from retro review", Agent: "claude"})
	a.grokPR(orig.ID, 42, "ddd444")

	var prID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM pull_requests WHERE number = 42`).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	now := a.clockNow().UTC().Truncate(time.Hour)
	a.setClock(now)
	nowMS := now.UnixMilli()

	// Seed a skipped_low_quota event linked to PR #42 and retro issue.
	if _, err := a.s.db.W.Exec(`INSERT INTO review_quota_events(
			project_id, issue_id, pr_id, retro_issue_id, user_id, repo, branch, head_sha,
			strategy, trigger_source, reason, openllms_error, quota_window, five_hour_pct, reset_at, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.p.ID, orig.ID, prID, retro.ID, a.admin.User.ID, "acme/app", "wp-42", "ddd444",
		QuotaStrategySkipped, QuotaTriggerOpenLLMsFailed, "five-hour Claude quota is at 88%", "gateway failed", "five_hour", 88.0,
		now.Add(2*time.Hour).UnixMilli(), nowMS); err != nil {
		t.Fatal(err)
	}

	// 1. Seed automatic PR bot review comments: 3 bot comments (2 fixed, 1 rejected) + 1 human comment (ignored).
	for _, c := range []struct {
		ext     string
		bot     int
		verdict string
	}{
		{"c1", 1, "fixed"},
		{"c2", 1, "verified"},
		{"c3", 1, "rejected"},
		{"h1", 0, "fixed"},
	} {
		if _, err := a.s.db.W.Exec(`INSERT INTO review_comments(pr_id, kind, ext_id, author, bot, verdict, created_at, updated_at, seen_at)
			VALUES (?,?,?,?,?,?,?,?,?)`, prID, "inline", c.ext, "bot", c.bot, c.verdict, nowMS, nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Seed a Claude babysit fix round + runner_job cost/tokens + quota_samples delta (4.5 pts).
	jobStart := now.Add(10 * time.Minute).UnixMilli()
	jobEnd := now.Add(25 * time.Minute).UnixMilli()
	jobResult := `{"session_id":"babysit-sess-1","tokens":{"input":10000,"output":2500,"cost_usd":0.42}}`
	res, err := a.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, kind, cli, state, source, input, result, timeout, started_at, finished_at, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, a.admin.User.ID, JobAgent, "claude", "done", "babysit", "{}", jobResult, 600, jobStart, jobEnd, jobStart)
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := res.LastInsertId()
	roundsJSON, _ := json.Marshal([]BabysitRound{{N: 1, SHA: "ddd444", Job: jobID}})
	if _, err := a.s.db.W.Exec(`INSERT INTO babysits(pr_id, state, round, owner_id, rounds, created_at, updated_at) VALUES (?,?,?,?,?,?,?)`,
		prID, "ready", 1, a.admin.User.ID, string(roundsJSON), jobStart, jobEnd); err != nil {
		t.Fatal(err)
	}
	fiveReset := now.Add(3 * time.Hour).UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?),(?,?,?,?,?,?)`,
		a.admin.User.ID, jobStart-60_000, "five_hour", 88.0, fiveReset, "box",
		a.admin.User.ID, jobEnd+60_000, "five_hour", 92.5, fiveReset, "box"); err != nil {
		t.Fatal(err)
	}

	// 3. Seed retrospective review findings (work_log + follow-up issue) and Claude cost.
	if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, found, fixed, rejected, created_at, updated_at)
		VALUES (?, ?, 'review', 'done', 2, 1, 1, ?, ?)`, retro.ID, a.p.ID, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	if err := a.s.AddRelation(a.ctx, a.admin, retroFix.Key, "follows", retro.Key); err != nil {
		t.Fatal(err)
	}
	doneStatus := "Done"
	if _, err := a.s.UpdateIssue(a.ctx, a.admin, retroFix.Key, IssuePatch{Status: &doneStatus}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, issue_id, project_id, state, started_at, last_seen_at)
		VALUES (?,?,?,?,?,?,?,?,?)`, a.admin.User.ID, "box", "retro-sess-1", "claude", retro.ID, a.p.ID, SessionIdle, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	// Retro review runs after quota resets; record its usage outside the 5h pre/post windows.
	retroHour := now.Add(10 * time.Hour).Truncate(time.Hour).UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, kind, input, output)
		VALUES (?,?,?,?,?,?,?,?,?)`, a.admin.User.ID, retroHour, "box", "retro-sess-1", "acme/app", "claude-sonnet-4-6", "main", 20000, 5000); err != nil {
		t.Fatal(err)
	}

	// 4. Test active Claude session hitting 100% mid-turn via RecordQuota + post-reset usage & efficacy.
	exhaustTime := now.Add(30 * time.Minute)
	resetTime := now.Add(2 * time.Hour)
	a.setClock(exhaustTime)
	if _, err := a.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, cli, issue_id, project_id, repo, branch, state, started_at, last_seen_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, a.admin.User.ID, "box", "active-sess-1", "claude", orig.ID, a.p.ID, "acme/app", "wp-42", SessionWorking, nowMS, exhaustTime.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Session:  "active-sess-1",
		Model:    "claude-sonnet-4-6",
		FiveHour: &QuotaWindow{Percent: 100.0, ResetsAt: resetTime.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}
	// Duplicate 100% status line poll must not duplicate the mid-turn exhaustion event.
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Session:  "active-sess-1",
		Model:    "claude-sonnet-4-6",
		FiveHour: &QuotaWindow{Percent: 100.0, ResetsAt: resetTime.UnixMilli()},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed pre-exhaustion & post-reset Claude usage and post-reset review/comment efficacy.
	preHour := exhaustTime.Add(-time.Hour).Truncate(time.Hour).UnixMilli()
	postHour := resetTime.Add(time.Hour).Truncate(time.Hour).UnixMilli()
	if _, err := a.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, kind, input, output) VALUES (?,?,?,?,?,?,?,?,?),(?,?,?,?,?,?,?,?,?)`,
		a.admin.User.ID, preHour, "box", "active-sess-1", "acme/app", "claude-sonnet-4-6", "main", 50000, 10000,
		a.admin.User.ID, postHour, "box", "post-sess-1", "acme/app", "claude-sonnet-4-6", "main", 80000, 15000); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO work_log(issue_id, project_id, kind, state, found, fixed, rejected, created_at, updated_at, ended_at)
		VALUES (?, ?, 'review', 'done', 4, 3, 1, ?, ?, ?)`, orig.ID, a.p.ID, postHour, postHour, postHour); err != nil {
		t.Fatal(err)
	}
	var c1ID int64
	if err := a.s.db.R.QueryRow(`SELECT id FROM review_comments WHERE ext_id = 'c1'`).Scan(&c1ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.db.W.Exec(`INSERT INTO review_comment_events(comment_id, pr_id, verdict, by_kind, created_at) VALUES (?,?,?,?,?),(?,?,?,?,?)`,
		c1ID, prID, "fixed", "babysitter", postHour,
		c1ID, prID, "rejected", "babysitter", postHour+1000); err != nil {
		t.Fatal(err)
	}

	// Advance clock past reset so post-reset window is measured.
	a.setClock(resetTime.Add(6 * time.Hour))

	stats, err := a.s.GetReviewQuotaStats(a.ctx, a.admin, a.p.Key, 30, true)
	if err != nil {
		t.Fatal(err)
	}
	// Verify skipped bucket metrics.
	if stats.Skipped.Events != 1 || stats.Skipped.WithPR != 1 {
		t.Fatalf("skipped summary = %+v", stats.Skipped)
	}
	if stats.Skipped.PRBotComments != 3 || stats.Skipped.PRBotCommentsFixed != 2 || stats.Skipped.PRBotCommentsRejected != 1 {
		t.Fatalf("PR bot comments = %+v, want 3 total (2 fixed, 1 rejected)", stats.Skipped)
	}
	if stats.Skipped.PRFixRounds != 1 || stats.Skipped.PRFixTokens != 12500 || stats.Skipped.PRFixCostUSD != 0.42 || stats.Skipped.PRFixQuotaPoints != 4.5 {
		t.Fatalf("PR fix metrics = %+v, want rounds=1 tokens=12500 cost=0.42 quota_pts=4.5", stats.Skipped)
	}
	if stats.Skipped.RetroFindings != 3 || stats.Skipped.RetroFindingsFixed != 2 || stats.Skipped.RetroFixTokens != 25000 || stats.Skipped.RetroFixCostUSD <= 0 {
		t.Fatalf("retro metrics = %+v, want findings=3 fixed=2 tokens=25000 cost>0", stats.Skipped)
	}
	// Verify mid-turn exhaustion bucket metrics (deduped to 1 event).
	if stats.MidTurnExhausted.Events != 1 || stats.MidTurnExhausted.ByTrigger[QuotaTriggerSessionTurn] != 1 {
		t.Fatalf("mid-turn exhaustion = %+v", stats.MidTurnExhausted)
	}
	if stats.MidTurnExhausted.PreExhaustionTokens != 60000 || stats.MidTurnExhausted.PostResetTokens != 95000 {
		t.Fatalf("exhaustion tokens pre=%d post=%d, want 60000 / 95000", stats.MidTurnExhausted.PreExhaustionTokens, stats.MidTurnExhausted.PostResetTokens)
	}
	if stats.MidTurnExhausted.PostResetReviewFixed != 3 || stats.MidTurnExhausted.PostResetReviewRejected != 1 {
		t.Fatalf("post-reset review efficacy = %+v", stats.MidTurnExhausted)
	}
	if stats.MidTurnExhausted.PostResetPRCommentsFixed != 1 || stats.MidTurnExhausted.PostResetPRCommentsRejected != 1 {
		t.Fatalf("post-reset PR comment efficacy = %+v", stats.MidTurnExhausted)
	}
	// Efficacy = (3 + 1) / (3 + 1 + 1 + 1) = 4/6 = 66.7%.
	if stats.MidTurnExhausted.PostResetEfficacyPct == nil || *stats.MidTurnExhausted.PostResetEfficacyPct != 66.7 {
		t.Fatalf("post_reset_efficacy_pct = %v, want 66.7", stats.MidTurnExhausted.PostResetEfficacyPct)
	}
}

// TestLowQuotaSkipShipsBeforePRAndLinksRetroTask exercises the full before_pr
// shipping flow: wp ship holds for review, OpenLLMs fails while Claude quota
// is low, Waypoint skips Claude fallback with zero tokens, opens the PR
// automatically, populates review_quota_events.pr_id, and links the PR URL
// onto the retrospective adversarial review task.
func TestLowQuotaSkipShipsBeforePRAndLinksRetroTask(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	if res, err := e.ship(e.task.Key, ShipAuto); err != nil || res.Held == "" {
		t.Fatalf("ship = %+v, %v", res, err)
	}
	fiveReset := e.clockNow().Add(2 * time.Hour).UTC().Truncate(time.Second)
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?)`,
		e.admin.User.ID, e.clockNow().UnixMilli(), "five_hour", 89.0, fiveReset.UnixMilli(), "box"); err != nil {
		t.Fatal(err)
	}
	e.stopWith("Pushed; waiting on review.")
	roundID := e.step().reviewID.Int64
	e.tick(61 * time.Second)

	var aiCallsBefore int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM ai_calls`).Scan(&aiCallsBefore)

	// OpenLLMs audit fails -> skip Claude fallback with zero tokens, open PR, queue retro review.
	e.endAudit(e.box, "failed")
	e.tick(time.Second)
	e.s.Wait()

	var aiCallsAfter int
	_ = e.s.db.R.QueryRow(`SELECT count(*) FROM ai_calls`).Scan(&aiCallsAfter)
	if aiCallsAfter != aiCallsBefore {
		t.Fatalf("expected zero LLM ai_calls, got %d", aiCallsAfter-aiCallsBefore)
	}
	if len(e.g.created) != 1 {
		t.Fatalf("opened %d pull requests, want 1", len(e.g.created))
	}
	if !strings.Contains(e.g.created[0].Body, "Retrospective adversarial review queued as") {
		t.Fatalf("PR body missing retro review note: %q", e.g.created[0].Body)
	}
	if r := e.round(roundID); r.state != RoundDone {
		t.Fatalf("round = %+v, want done", r)
	}
	if rv, err := e.s.roundReviewer(e.ctx, roundID); err != nil || rv != nil {
		t.Fatalf("unexpected Claude reviewer %+v", rv)
	}

	var prID int64
	var prURL string
	if err := e.s.db.R.QueryRow(`SELECT id, url FROM pull_requests ORDER BY id DESC LIMIT 1`).Scan(&prID, &prURL); err != nil {
		t.Fatal(err)
	}
	stats, err := e.s.GetReviewQuotaStats(e.ctx, e.admin, e.p.Key, 30, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(stats.Rows) != 1 || stats.Rows[0].PRID != prID || stats.Rows[0].RetroTask == "" {
		t.Fatalf("stats rows = %+v, want PRID=%d and RetroTask set", stats.Rows, prID)
	}
	retro, err := e.s.GetIssue(e.ctx, e.admin, stats.Rows[0].RetroTask)
	if err != nil {
		t.Fatal(err)
	}
	var linked int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM external_links WHERE issue_id = ? AND url = ?`, retro.ID, prURL).Scan(&linked); err != nil || linked != 1 {
		t.Fatalf("expected PR %s linked to retro task %s, got %d err=%v", prURL, retro.Key, linked, err)
	}
}
