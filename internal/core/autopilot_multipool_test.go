package core

import (
	"encoding/json"
	"testing"
	"time"
)

func TestMultiPoolQuotaIsolationAndCombinedPacing(t *testing.T) {
	a := newAPEnv(t)
	now := a.clockNow()
	weekReset := now.Add(4 * 24 * time.Hour).UnixMilli()
	fiveReset := now.Add(2 * time.Hour).UnixMilli()

	// Record Claude Code quota (default pool: "claude"): 25% weekly, 30% 5h.
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Session:  "cc-1",
		SevenDay: &QuotaWindow{Percent: 25, ResetsAt: weekReset},
		FiveHour: &QuotaWindow{Percent: 30, ResetsAt: fiveReset},
	}); err != nil {
		t.Fatalf("record claude quota: %v", err)
	}
	// Record Antigravity Gemini quota: 45% weekly, 60% 5h (distinct pool).
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "agy-usage",
		SevenDay: &QuotaWindow{Percent: 45, ResetsAt: weekReset},
		FiveHour: &QuotaWindow{Percent: 60, ResetsAt: fiveReset},
	}); err != nil {
		t.Fatalf("record gemini quota: %v", err)
	}

	// Quota Guard / legacy quotaLines stays strictly isolated to Claude Code.
	claudeLines, err := quotaLines(a.ctx, a.s.db.R, a.admin.User.ID, "seven_day", now.Add(-quotaWeek).UnixMilli(), now.Add(time.Minute).UnixMilli())
	if err != nil || len(claudeLines) != 1 || claudeLines[0].Last().Pct != 25 {
		t.Fatalf("claude quotaLines = %+v (err=%v), want 1 line at 25%% (isolated from Antigravity)", claudeLines, err)
	}
	geminiLines, err := quotaLinesForPool(a.ctx, a.s.db.R, a.admin.User.ID, QuotaPoolAntigravityGemini, "seven_day", now.Add(-quotaWeek).UnixMilli(), now.Add(time.Minute).UnixMilli())
	if err != nil || len(geminiLines) != 1 || geminiLines[0].Last().Pct != 45 {
		t.Fatalf("gemini quotaLines = %+v (err=%v), want 1 line at 45%%", geminiLines, err)
	}

	// Default autopilot model is Gemini 4 Neon via T3 -> active pool is antigravity:gemini.
	ov, err := a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatalf("AutopilotOverview: %v", err)
	}
	if valueOf(ov.Effective.Model) != DefaultAutopilotModel {
		t.Fatalf("effective model = %q, want %q", valueOf(ov.Effective.Model), DefaultAutopilotModel)
	}
	if ov.Meter.ActivePool != QuotaPoolAntigravityGemini {
		t.Fatalf("active pool = %q, want %q", ov.Meter.ActivePool, QuotaPoolAntigravityGemini)
	}
	if ov.Meter.CombinedPoolCount != 2 || ov.Meter.CombinedWeekPercent == nil || *ov.Meter.CombinedWeekPercent != 35 {
		t.Fatalf("combined = (count=%d, pct=%v), want count=2 pct=35 (avg of 25 and 45)", ov.Meter.CombinedPoolCount, ov.Meter.CombinedWeekPercent)
	}
	if len(ov.Meter.Pools) < 2 {
		t.Fatalf("pools = %d, want >= 2", len(ov.Meter.Pools))
	}

	// Push Claude Code 5h over the 90% ceiling: default Gemini Neon autopilot must NOT pause.
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Session:  "cc-2",
		FiveHour: &QuotaWindow{Percent: 95, ResetsAt: fiveReset},
	}); err != nil {
		t.Fatal(err)
	}
	ov, err = a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.PausedBecause != "" {
		t.Fatalf("Gemini Neon autopilot paused on Claude Code 5h limit: %q", ov.Meter.PausedBecause)
	}

	// Push Antigravity Gemini 5h over 90%: default Gemini Neon autopilot MUST pause.
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     QuotaPoolAntigravityGemini,
		Session:  "agy-usage-2",
		FiveHour: &QuotaWindow{Percent: 94, ResetsAt: fiveReset},
	}); err != nil {
		t.Fatal(err)
	}
	ov, err = a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.PausedBecause == "" || pauseReason(ov.Meter.PausedBecause) != PauseFiveHour {
		t.Fatalf("Gemini Neon paused_because = %q, want five_hour pause", ov.Meter.PausedBecause)
	}

	// Switch model to Claude Code: now active pool is "claude" (which is also at 95% 5h -> paused).
	// When Claude's 5h window rolls over to a fresh reset at 50% while Gemini's 5h stays at 94%,
	// Claude autopilot unpauses even though Gemini is still over its limit.
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, "", AutopilotSettingInput{
		Limits: AutopilotLimits{Model: ptrOf("claude")},
		Merge:  true,
	}); err != nil {
		t.Fatalf("SetAutopilot model=claude: %v", err)
	}
	a.setClock(a.clockNow().Add(5 * time.Minute))
	nextFiveReset := a.clockNow().Add(5 * time.Hour).UnixMilli()
	if err := a.s.RecordQuota(a.ctx, a.admin, UsageQuotaInput{
		Machine:  "box",
		Pool:     QuotaPoolClaude,
		Session:  "cc-3",
		FiveHour: &QuotaWindow{Percent: 50, ResetsAt: nextFiveReset},
	}); err != nil {
		t.Fatal(err)
	}
	ov, err = a.s.AutopilotOverview(a.ctx, a.admin)
	if err != nil {
		t.Fatal(err)
	}
	if ov.Meter.ActivePool != QuotaPoolClaude {
		t.Fatalf("active pool after switch = %q, want claude", ov.Meter.ActivePool)
	}
	if ov.Meter.PausedBecause != "" {
		t.Fatalf("Claude autopilot paused when Claude 5h is 50%%: %q", ov.Meter.PausedBecause)
	}

	// Usage overview returns quota windows for both pools.
	usage, err := a.s.UsageOverview(a.ctx, a.admin, UsageQuery{Days: 7})
	if err != nil {
		t.Fatalf("UsageOverview: %v", err)
	}
	if usage.Quota == nil {
		t.Fatal("usage.Quota is nil")
	}
	poolsSeen := map[string]bool{}
	for _, w := range usage.Quota.Windows {
		poolsSeen[w.Pool] = true
	}
	if !poolsSeen[QuotaPoolClaude] || !poolsSeen[QuotaPoolAntigravityGemini] {
		t.Fatalf("usage quota pools = %v, want both claude and antigravity:gemini", poolsSeen)
	}
}

func TestAutopilotModelOptionsAndT3Sweep(t *testing.T) {
	a := newAPEnv(t)
	a.personsOwn()

	// Register a runner with T3 + Antigravity (no tmux needed for T3!), and establish
	// that this user works on APP in /work/app on machine "box".
	a.runner(a.admin, "box", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAutopilot, FeatureAutopilotT3}
		r.CLIs = []RunnerCLI{{Name: "antigravity"}}
	})
	prior := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Prior task in checkout", Agent: "claude"})
	if _, err := a.s.AgentTake(a.ctx, a.ag, prior.Key, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.s.AgentDone(a.ctx, a.ag, prior.Key, AgentDoneInput{Comment: "done"}); err != nil {
		t.Fatal(err)
	}

	opts, err := a.s.AutopilotModelOptions(a.ctx, a.admin)
	if err != nil {
		t.Fatalf("AutopilotModelOptions: %v", err)
	}
	if opts.DefaultModel != DefaultAutopilotModel {
		t.Fatalf("DefaultModel = %q, want %q", opts.DefaultModel, DefaultAutopilotModel)
	}
	var neonFound, neonAvail bool
	for _, m := range opts.T3 {
		if m.Value == DefaultAutopilotModel {
			neonFound, neonAvail = true, m.Available
		}
	}
	if !neonFound || !neonAvail {
		t.Fatalf("T3 Gemini Neon option = (found=%v, avail=%v), want (true, true)", neonFound, neonAvail)
	}
	for _, m := range opts.Tmux {
		if m.Available {
			t.Errorf("tmux option %s should be unavailable without FeatureAutopilotStart/claude", m.Value)
		}
	}

	// Reject invalid model selection.
	if _, err := a.s.SetAutopilot(a.ctx, a.admin, "", AutopilotSettingInput{
		Limits: AutopilotLimits{Model: ptrOf("bogus/model")},
		Merge:  true,
	}); err == nil {
		t.Fatal("expected invalid model error")
	}

	// Create a ready task and sweep: default model (t3/antigravity/gemini-4-neon)
	// should claim it as google/antigravity and enqueue a T3 autopilot_start job.
	next := a.issue(a.admin, IssueInput{Project: a.p.Key, Title: "Build T3 feature", Agent: "any"})
	a.s.sweepAutopilot(a.ctx)

	var startJob *RunnerJobInput
	for i := range a.jobs {
		if a.jobs[i].Kind == JobAutopilotStart {
			startJob = &a.jobs[i]
			break
		}
	}
	if startJob == nil {
		t.Fatalf("expected JobAutopilotStart to be enqueued; steps=%+v", a.ownStep())
	}
	var in AutopilotJob
	if err := json.Unmarshal(startJob.Input, &in); err != nil {
		t.Fatal(err)
	}
	if in.Key != next.Key || in.Model != DefaultAutopilotModel || in.Agent != "google/antigravity" {
		t.Fatalf("job input = %+v, want key=%s model=%s agent=google/antigravity", in, next.Key, DefaultAutopilotModel)
	}

	// Runner pre-records the kickoff prompt with empty cli_id (T3 thread hasn't started yet),
	// then marks the job started, and then the new T3 worktree session fires PreInvocation.
	st := a.ownStep()
	prompt := "Waypoint autopilot kickoff for " + next.Key
	if err := a.s.AutopilotTyped(a.ctx, a.admin, st.id, st.jobID.Int64, "", prompt); err != nil {
		t.Fatalf("AutopilotTyped unbound: %v", err)
	}
	a.ownDone(1, st, AutopilotJobResult{Outcome: "started", Via: "t3", Detail: "Gemini 4 Neon · thread thr_123"})

	// Simulate prestarted open agent_run with NULL session_id (as wp next --assigned with WAYPOINT_PRESTART=1 creates).
	if _, err := a.s.db.W.Exec(`INSERT INTO agent_runs(issue_id, agent, user_id, started_at, session_id) VALUES (?, 'google/antigravity', ?, ?, NULL)`,
		next.ID, a.admin.User.ID, a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// New Antigravity T3 session starts in worktree and submits the kickoff prompt.
	agyActor := &Actor{User: a.admin.User, Agent: "google/antigravity"}
	res, err := a.s.SessionHook(a.ctx, agyActor, []HookEvent{
		{Machine: "box", SessionID: "agy-conv-1", CLI: "antigravity", Model: "gemini-4-neon", Event: "SessionStart", Source: "startup", Cwd: "/home/claude/.t3/worktrees/app/t3-1", Worktree: true, At: a.clockNow().UnixMilli()},
		{Machine: "box", SessionID: "agy-conv-1", CLI: "antigravity", Model: "gemini-4-neon", Event: "UserPromptSubmit", Prompt: prompt, Cwd: "/home/claude/.t3/worktrees/app/t3-1", Worktree: true, At: a.clockNow().UnixMilli() + 1000},
	})
	if err != nil {
		t.Fatalf("SessionHook: %v", err)
	}
	// Because the kickoff matched unbound TypedKickoff, typed_at must stay NULL.
	var typedAt *int64
	if err := a.s.db.R.QueryRow(`SELECT typed_at FROM agent_sessions WHERE id = ?`, res.Session).Scan(&typedAt); err != nil {
		t.Fatal(err)
	}
	if typedAt != nil {
		t.Fatalf("T3 kickoff marked session as typed_at=%d, want NULL (autopilot-owned)", *typedAt)
	}
	// bindOwnSessions links the step, open agent_run, and session.issue_id.
	if err := a.s.bindOwnSessions(a.ctx, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli()+2000); err != nil {
		t.Fatalf("bindOwnSessions: %v", err)
	}
	var boundSession, runSession, sessIssue int64
	if err := a.s.db.R.QueryRow(`SELECT coalesce(next_session, 0) FROM autopilot_steps WHERE id = ?`, st.id).Scan(&boundSession); err != nil || boundSession != res.Session {
		t.Fatalf("step next_session = %d (err=%v), want %d", boundSession, err, res.Session)
	}
	if err := a.s.db.R.QueryRow(`SELECT coalesce(session_id, 0) FROM agent_runs WHERE issue_id = ? AND ended_at IS NULL`, next.ID).Scan(&runSession); err != nil || runSession != res.Session {
		t.Fatalf("agent_runs.session_id = %d (err=%v), want %d", runSession, err, res.Session)
	}
	if err := a.s.db.R.QueryRow(`SELECT coalesce(issue_id, 0) FROM agent_sessions WHERE id = ?`, res.Session).Scan(&sessIssue); err != nil || sessIssue != next.ID {
		t.Fatalf("agent_sessions.issue_id = %d (err=%v), want %d", sessIssue, err, next.ID)
	}
}

// A session's pool follows its CLI; CLIs no quota is kept for pace against
// none, as their start does, rather than Claude Code's meter.
func TestSessionQuotaPool(t *testing.T) {
	for _, c := range []struct {
		cli, model, want string
	}{
		{"", "", QuotaPoolClaude},
		{"claude", "opus", QuotaPoolClaude},
		{"antigravity", "gemini-4-neon", QuotaPoolAntigravityGemini},
		{"antigravity", "claude-sonnet-5", QuotaPoolAntigravity3P},
		{"codex", "gpt-5", ""},
		{"opencode", "", ""},
		{"cursor", "", ""},
	} {
		if got := sessionQuotaPool(&AgentSession{CLI: c.cli, Model: c.model}); got != c.want {
			t.Errorf("sessionQuotaPool(%q, %q) = %q, want %q", c.cli, c.model, got, c.want)
		}
	}
	if got := sessionQuotaPool(nil); got != QuotaPoolClaude {
		t.Errorf("sessionQuotaPool(nil) = %q, want the Claude pool", got)
	}
}
