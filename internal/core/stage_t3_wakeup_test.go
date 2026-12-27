package core

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/stages"
)

// TestRunnerRegisterPreservesT3AndTmuxMessageFeatures proves that RegisterRunner
// keeps FeatureT3Message and FeatureTmuxMessage through RunnerRegistration.clean()
// rather than stripping them (WP-2671 / WP-2682).
func TestRunnerRegisterPreservesT3AndTmuxMessageFeatures(t *testing.T) {
	a := newAPEnv(t)
	r, err := a.s.RegisterRunner(a.ctx, a.admin, RunnerRegistration{
		Name:     "t3-box",
		Hostname: "t3-box",
		OS:       "linux",
		Arch:     "amd64",
		Version:  "v0.211.0",
		Features: []string{FeatureAutopilot, FeatureAutopilotT3, FeatureT3Message, FeatureTmuxMessage},
		CLIs:     []RunnerCLI{{Name: "claude"}, {Name: "antigravity"}},
		MaxJobs:  2,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	if !slices.Contains(r.Features, FeatureT3Message) || !slices.Contains(r.Features, FeatureTmuxMessage) {
		t.Fatalf("RegisterRunner stripped delivery features: got %v", r.Features)
	}
}

// TestStageReviewCompletionWakesEndedTurnT3ClaudeSession proves WP-2671 end-to-end:
// when a T3-launched Claude Code session (`mcp:launch:*`) submits `wp stage done --plan`
// and ends its turn (emitting SessionEnd as Claude Agent SDK does), stage review
// completion STILL resolves the T3 session, queues the revision handoff, enqueues
// a JobMessage carrying the T3ThreadID, and surfaces sanitized revision feedback in
// GetIssueStageRuns / StatusGuidance while preserving blind-stage privacy.
func TestStageReviewCompletionWakesEndedTurnT3ClaudeSession(t *testing.T) {
	a := newAPEnv(t)
	e := a.env
	attachTestRepo(t, e, a.p, "robin/app")

	// Register a real runner with audit + t3_message via RegisterRunner (no SQL bypass).
	a.runner(a.admin, "t3-host", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAutopilot, FeatureAutopilotT3, FeatureT3Message, FeatureAudit, FeatureMessageLane}
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
	})

	cfg := stages.DefaultConfig()
	cfg.Stages = []StructuredStageSpec{
		{
			ID:                  "plan",
			Name:                "Plan",
			Enabled:             true,
			FreshSession:        false,
			Blind:               true,
			NonDiffReview:       true,
			ReviewEnabled:       true,
			FirstReviewModel:    "cursor/grok-4.7-high",
			FollowupReviewModel: "claude/sonnet",
			MaxReviewRounds:     2,
			Instructions:        "Write the plan.",
			DoneCondition:       "Plan covers edge cases.",
		},
		{
			ID:            "implement",
			Name:          "Implement",
			Enabled:       true,
			Blind:         true,
			ReviewEnabled: false,
			Instructions:  "Build it.",
		},
	}
	if _, err := e.s.SaveStructuredConfig(e.ctx, e.admin, a.p.Key, "", SaveStructuredConfigIn{Config: cfg}); err != nil {
		t.Fatalf("save config: %v", err)
	}

	iss := e.issue(e.admin, IssueInput{Project: a.p.Key, Title: "Fix T3 stage wakeup", Agent: "claude"})
	t3Thread := "mcp:launch:deadbeef0123456789abcdef0123456789abcdef0123456789abcdef01234567"

	// Register Claude Code session running inside a T3 mcp:launch:* thread.
	hookRes, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:      "SessionStart",
		SessionID:  "cc-t3-sess-1",
		Machine:    "t3-host",
		CLI:        "claude",
		Cwd:        "/work/app",
		T3ThreadID: t3Thread,
		At:         a.clockNow().UnixMilli(),
	}})
	if err != nil || hookRes.Session == 0 {
		t.Fatalf("SessionStart: res=%+v err=%v", hookRes, err)
	}
	agentActor := &Actor{User: e.admin.User, Agent: "anthropic/claude-code", Session: hookRes.Session}

	if _, err := e.s.StartStructuredWorkflow(e.ctx, agentActor, a.p.Key, iss.Key, "robin/app", "feat/t3-wakeup", "/tmp/wt-t3"); err != nil {
		t.Fatalf("StartStructuredWorkflow: %v", err)
	}
	if _, err := e.s.FinishStructuredStage(e.ctx, agentActor, a.p.Key, iss.Key, StageFinishInput{
		PlanText: "## Plan\n1. Do the thing.\n",
		Summary:  "Submitted plan",
		Repo:     "robin/app",
	}); err != nil {
		t.Fatalf("FinishStructuredStage: %v", err)
	}

	auditID := activeStageAuditID(t, e, iss.ID)
	e.s.Wait()
	aud, err := e.s.auditRow(e.ctx, auditID)
	if err != nil {
		t.Fatalf("auditRow: %v", err)
	}

	// Claude Agent SDK in T3 ends its subprocess when the turn ends -> SessionEnd.
	if _, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:     "SessionEnd",
		SessionID: "cc-t3-sess-1",
		Machine:   "t3-host",
		CLI:       "claude",
		Cwd:       "/work/app",
		At:        a.clockNow().Add(time.Second).UnixMilli(),
	}}); err != nil {
		t.Fatalf("SessionEnd: %v", err)
	}

	// Complete the plan-review audit with a finding so the stage transitions to revising
	// via the real EvCodeAudit -> onStageAuditEvent -> settleStageFromAudit path.
	e.s.endAudit(e.ctx, aud, AuditDone, "cursor/grok-4.7-high", &auditAnswer{
		Summary: "Missing rollback edge case",
		Findings: []CodeAuditFinding{{
			Severity: "high",
			Path:     "plan.md",
			Line:     1,
			Title:    "No rollback path documented",
			Problem:  "Add an explicit rollback plan before proceeding.",
		}},
	})
	e.s.Wait()

	// 1. Verify a JobMessage was enqueued with the session's T3ThreadID.
	var msgJob *MessageJob
	for _, j := range a.jobs {
		if j.Kind != JobMessage {
			continue
		}
		var mj MessageJob
		if err := json.Unmarshal(j.Input, &mj); err != nil {
			t.Fatalf("unmarshal MessageJob: %v", err)
		}
		msgJob = &mj
	}
	if msgJob == nil {
		t.Fatalf("expected JobMessage for ended-turn T3 Claude session after stage revision, got jobs=%+v", a.jobs)
	}
	if msgJob.T3ThreadID != t3Thread {
		t.Errorf("MessageJob.T3ThreadID = %q, want %q", msgJob.T3ThreadID, t3Thread)
	}
	if !strings.Contains(msgJob.Body, "No rollback path documented") {
		t.Errorf("MessageJob.Body missing finding text: %q", msgJob.Body)
	}

	// 2. Verify blind agent view of GetIssueStageRuns preserves blind privacy
	//    (no AuditID, ReviewRound, Model, or Reflexion) while StatusGuidance
	//    distinguishes revising from initial work.
	runs, err := e.s.GetIssueStageRuns(e.ctx, agentActor, a.p.Key, iss.Key)
	if err != nil || len(runs) != 1 {
		t.Fatalf("GetIssueStageRuns(agent): len=%d err=%v", len(runs), err)
	}
	got := runs[0]
	if got.State != stages.StateRevising {
		t.Fatalf("stage state = %q, want revising", got.State)
	}
	if got.AuditID != nil || got.ReviewRound != 0 || got.FirstReviewModel != "" || len(got.Reflexion) != 0 {
		t.Errorf("blind stage leaked metadata: %+v", got)
	}
	if guide := stages.StatusGuidance(runs, iss.Key); strings.Contains(guide, "wp audit show") || strings.Contains(guide, "revision feedback") || !strings.Contains(guide, "wp stage done") {
		t.Errorf("blind revising guidance = %q, want generic wp stage done guidance without fabricating review feedback", guide)
	}

	// 3. Human / non-blind view keeps AuditID + Reflexion notes and StatusGuidance names `wp audit show <ID>`.
	humanRuns, err := e.s.GetIssueStageRuns(e.ctx, e.admin, a.p.Key, iss.Key)
	if err != nil || len(humanRuns) == 0 {
		t.Fatalf("GetIssueStageRuns(human): len=%d err=%v", len(humanRuns), err)
	}
	foundNote := false
	for _, ref := range humanRuns[0].Reflexion {
		for _, n := range ref.Notes {
			if strings.Contains(n, "No rollback path documented") {
				foundNote = true
			}
		}
	}
	if !foundNote {
		t.Errorf("human revising view missing Reflexion feedback: %+v", humanRuns[0].Reflexion)
	}
	if guide := stages.StatusGuidance(humanRuns, iss.Key); !strings.Contains(guide, "wp audit show") {
		t.Errorf("human revising guidance = %q, want `wp audit show`", guide)
	}
}

// TestNonClaudeT3SessionsCanRunStructuredStages proves Antigravity, Codex,
// Gemini CLI, and OpenCode sessions with a T3 thread are no longer blocked by
// canRunStageReview (while non-Claude sessions without T3 or tmux still decline).
func TestNonClaudeT3SessionsCanRunStructuredStages(t *testing.T) {
	a := newAPEnv(t)
	e := a.env
	attachTestRepo(t, e, a.p, "robin/app")
	a.runner(a.admin, "t3-host", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAutopilot, FeatureAutopilotT3, FeatureT3Message, FeatureAudit}
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
	})

	specs := stages.DefaultConfig().Stages
	for _, cliName := range []string{"antigravity", "codex", "gemini-cli", "opencode"} {
		res, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
			Event:      "SessionStart",
			SessionID:  cliName + "-t3-1",
			Machine:    "t3-host",
			CLI:        cliName,
			Cwd:        "/work/app",
			T3ThreadID: "mcp:launch:" + cliName + "123456",
			At:         a.clockNow().UnixMilli(),
		}})
		if err != nil {
			t.Fatalf("%s SessionStart: %v", cliName, err)
		}
		actor := &Actor{User: e.admin.User, Agent: "test/" + cliName, Session: res.Session}
		ok, why := e.s.canRunStageReview(e.ctx, actor, a.p.ID, "robin/app", specs)
		if !ok {
			t.Errorf("%s with T3ThreadID blocked by canRunStageReview: %s", cliName, why)
		}
	}

	// Without T3ThreadID or TmuxPane, non-Claude session still gracefully declines.
	bareRes, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "opencode-bare-1",
		Machine:   "t3-host",
		CLI:       "opencode",
		Cwd:       "/work/app",
		At:        a.clockNow().UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	bareActor := &Actor{User: e.admin.User, Agent: "opencode", Session: bareRes.Session}
	if ok, _ := e.s.canRunStageReview(e.ctx, bareActor, a.p.ID, "robin/app", specs); ok {
		t.Errorf("bare non-Claude session without T3 or tmux should not pass canRunStageReview")
	}
}

// TestMessageJobFeatureRoutingAndCLISessionREBounds covers 5680.14:
// FeatureT3Message vs FeatureTmuxMessage selection, Compact+T3 rejection,
// Claude CLIID+T3 routing, and 128/129-char + leading-dot cliSessionRE bounds.
func TestMessageJobFeatureRoutingAndCLISessionREBounds(t *testing.T) {
	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	// Non-Claude T3 job -> FeatureT3Message
	n, _, _, err := checkRunnerInput(JobMessage, mustJSON(MessageJob{CLI: "antigravity", T3ThreadID: "thr-1", Body: "hi"}))
	if err != nil || n.feature != FeatureT3Message {
		t.Errorf("non-claude T3 job = (feature=%q, err=%v), want %q", n.feature, err, FeatureT3Message)
	}
	// Non-Claude tmux job -> FeatureTmuxMessage
	n, _, _, err = checkRunnerInput(JobMessage, mustJSON(MessageJob{CLI: "antigravity", CLIID: "agy-1", TmuxPane: "%1", Cwd: "/work/app", Body: "hi"}))
	if err != nil || n.feature != FeatureTmuxMessage {
		t.Errorf("non-claude tmux job = (feature=%q, err=%v), want %q", n.feature, err, FeatureTmuxMessage)
	}
	// Claude T3-only job (empty CLIID) -> FeatureT3Message
	n, _, _, err = checkRunnerInput(JobMessage, mustJSON(MessageJob{CLI: "claude", T3ThreadID: "mcp:launch:abc", Body: "hi"}))
	if err != nil || n.feature != FeatureT3Message {
		t.Errorf("claude T3-only job = (feature=%q, err=%v), want %q", n.feature, err, FeatureT3Message)
	}
	// Compact with T3ThreadID and empty CLIID must be rejected.
	if _, _, _, err := checkRunnerInput(JobMessage, mustJSON(MessageJob{CLI: "claude", T3ThreadID: "mcp:launch:abc", Compact: true})); err == nil {
		t.Errorf("expected compact job with empty CLIID to fail")
	}
	// Claude job with both CLIID and T3ThreadID succeeds.
	if _, _, _, err := checkRunnerInput(JobMessage, mustJSON(MessageJob{CLI: "claude", CLIID: "cc-1.2", T3ThreadID: "mcp:launch:abc", Body: "hi"})); err != nil {
		t.Errorf("claude CLIID+T3 job failed: %v", err)
	}
	// cliSessionRE bounds: 128 chars allowed, 129 rejected, leading dot/dash rejected.
	valid128 := "a" + strings.Repeat("b", 127)
	invalid129 := "a" + strings.Repeat("b", 128)
	if !cliSessionRE.MatchString(valid128) {
		t.Errorf("cliSessionRE rejected 128-char ID")
	}
	if cliSessionRE.MatchString(invalid129) {
		t.Errorf("cliSessionRE accepted 129-char ID")
	}
	for _, bad := range []string{".abc", "-abc", "_abc"} {
		if cliSessionRE.MatchString(bad) {
			t.Errorf("cliSessionRE accepted leading punctuation %q", bad)
		}
	}
}

// TestStageWakeupEdgeCases covers c11397, c11398, c11399, c11406:
//   - c11398: a newer live session on the same issue wins over an ended T3 session
//   - c11397: reporter is notified when delivery to an ended T3 session stays queued
//   - c11399: non-Claude tmux session without an online tmux_message runner is declined
//   - c11406: ended Claude T3 session with an invalid cli_id still enqueues a valid MessageJob
func TestStageWakeupEdgeCases(t *testing.T) {
	a := newAPEnv(t)
	e := a.env
	attachTestRepo(t, e, a.p, "robin/app")
	iss := e.issue(e.admin, IssueInput{Project: a.p.Key, Title: "Wakeup edge cases", Agent: "claude"})

	// 1. c11398: newer live session wins over bound ended T3 session.
	endedRes, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:      "SessionStart",
		SessionID:  "cc-ended-t3",
		Machine:    "box-1",
		CLI:        "claude",
		Cwd:        "/work/app",
		T3ThreadID: "mcp:launch:oldthread1234",
		At:         a.clockNow().UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:     "SessionEnd",
		SessionID: "cc-ended-t3",
		Machine:   "box-1",
		CLI:       "claude",
		Cwd:       "/work/app",
		At:        a.clockNow().Add(time.Second).UnixMilli(),
	}}); err != nil {
		t.Fatal(err)
	}
	liveRes, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "cc-live-new",
		Machine:   "box-1",
		CLI:       "claude",
		Cwd:       "/work/app",
		At:        a.clockNow().Add(2 * time.Second).UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id IN (?, ?)`, iss.ID, endedRes.Session, liveRes.Session); err != nil {
		t.Fatal(err)
	}
	bound := endedRes.Session
	picked, err := e.s.resolveLiveStageSession(e.ctx, iss.Issue, StructuredStageRun{SessionID: &bound})
	if err != nil || picked == nil || picked.ID != liveRes.Session {
		t.Fatalf("resolveLiveStageSession picked (%v, %v), want newer live session %d", picked, err, liveRes.Session)
	}

	// 2. c11397: ended T3 session notifies reporter when postToSession cannot push (no runner).
	iss2 := e.issue(e.admin, IssueInput{Project: a.p.Key, Title: "Ended T3 stall notify", Agent: "claude"})
	t3Only, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:      "SessionStart",
		SessionID:  "cc-stall-t3",
		Machine:    "offline-box",
		CLI:        "claude",
		Cwd:        "/work/app",
		T3ThreadID: "mcp:launch:stallthread99",
		At:         a.clockNow().UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:     "SessionEnd",
		SessionID: "cc-stall-t3",
		Machine:   "offline-box",
		CLI:       "claude",
		Cwd:       "/work/app",
		At:        a.clockNow().Add(time.Second).UnixMilli(),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss2.ID, t3Only.Session); err != nil {
		t.Fatal(err)
	}
	stallSID := t3Only.Session
	e.s.deliverStageMessage(e.ctx, iss2.Issue, StructuredStageRun{SessionID: &stallSID, StageID: "plan"}, "revision needed", "stage:1:r1:revising")
	var queuedMsgCount int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = ? AND state = 'queued'`, stallSID, "stage:1:r1:revising").Scan(&queuedMsgCount); err != nil {
		t.Fatal(err)
	}
	if queuedMsgCount != 1 {
		t.Errorf("expected 1 queued session_message for ended T3 session, got %d", queuedMsgCount)
	}
	var notifCount int
	wantTitle := "Structured stage update waiting on " + iss2.Key
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND title = ?`, iss2.Reporter.ID, wantTitle).Scan(&notifCount); err != nil {
		t.Fatal(err)
	}
	if notifCount != 1 {
		t.Errorf("expected exact waiting notification %q when stage message remained queued for ended T3 session, got %d", wantTitle, notifCount)
	}

	// 3. c11399: non-Claude tmux session with no online tmux_message runner is declined by canRunStageReview.
	a.runner(a.admin, "audit-only-box", func(r *RunnerRegistration) {
		r.Features = []string{FeatureAudit}
		r.CLIs = []RunnerCLI{{Name: "cursor"}, {Name: "claude"}}
	})
	tmuxRes, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "codex-tmux-1",
		Machine:   "audit-only-box",
		CLI:       "codex",
		Cwd:       "/work/app",
		TmuxPane:  "%42",
		At:        a.clockNow().UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	tmuxActor := &Actor{User: e.admin.User, Agent: "openai/codex", Session: tmuxRes.Session}
	if ok, why := e.s.canRunStageReview(e.ctx, tmuxActor, a.p.ID, "robin/app", stages.DefaultConfig().Stages); ok {
		t.Errorf("expected canRunStageReview to decline tmux session without tmux_message runner, got ok=true")
	} else if !strings.Contains(why, FeatureTmuxMessage) {
		t.Errorf("canRunStageReview reason = %q, want mention of %s", why, FeatureTmuxMessage)
	}

	// 4. c11406: ended Claude T3 session with invalid cli_id still enqueues valid JobMessage.
	a.runner(a.admin, "t3-good-box", func(r *RunnerRegistration) {
		r.Features = []string{FeatureT3Message, FeatureAudit}
		r.CLIs = []RunnerCLI{{Name: "claude"}}
	})
	badCLIRes, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:      "SessionStart",
		SessionID:  "cc-temp-valid",
		Machine:    "t3-good-box",
		CLI:        "claude",
		Cwd:        "/work/app",
		T3ThreadID: "mcp:launch:badcliid999",
		At:         a.clockNow().UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`UPDATE agent_sessions SET cli_id = 'bad cli id!', state = ?, ended_at = ? WHERE id = ?`, SessionEnded, a.clockNow().UnixMilli(), badCLIRes.Session); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.storeMessage(e.ctx, badCLIRes.Session, "wake up", "stage:9:r1:revising", messageFrom{}, false); err != nil {
		t.Fatal(err)
	}
	jobsBefore := len(a.jobs)
	if !e.s.postToSession(e.ctx, badCLIRes.Session, true) {
		t.Fatalf("postToSession failed for ended Claude T3 session with invalid cli_id")
	}
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("expected 1 enqueued JobMessage, got %d", len(a.jobs)-jobsBefore)
	}
	var mj MessageJob
	if err := json.Unmarshal(a.jobs[jobsBefore].Input, &mj); err != nil {
		t.Fatal(err)
	}
	if mj.CLIID != "" || mj.CLI != "claude" || mj.T3ThreadID != "mcp:launch:badcliid999" {
		t.Errorf("MessageJob = %+v, want empty CLIID, CLI=claude, T3ThreadID=mcp:launch:badcliid999", mj)
	}
}

// TestStageHandoffEndedT3FreshSessionAndLapsedFallback covers PR #875 review
// findings c11530, c11533, and c11534.
func TestStageHandoffEndedT3FreshSessionAndLapsedFallback(t *testing.T) {
	a := newAPEnv(t)
	e := a.env
	a.runner(a.admin, "t3-handoff-box", func(r *RunnerRegistration) {
		r.Features = []string{FeatureT3Message, FeatureAudit}
		r.CLIs = []RunnerCLI{{Name: "claude"}}
	})

	// c11530: autopilot-owned ended-turn T3 Claude session advancing to a FreshSession
	// stage must fall back to deliverStageMessage instead of scheduling a fresh step
	// that advanceStep immediately stops because EndedAt != nil.
	iss := e.issue(e.admin, IssueInput{Project: a.p.Key, Title: "Fresh stage ended T3", Agent: "claude"})
	res, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:      "SessionStart",
		SessionID:  "cc-fresh-t3",
		Machine:    "t3-handoff-box",
		CLI:        "claude",
		Cwd:        "/work/app",
		T3ThreadID: "mcp:launch:freshthread1",
		At:         a.clockNow().UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:     "SessionEnd",
		SessionID: "cc-fresh-t3",
		Machine:   "t3-handoff-box",
		CLI:       "claude",
		Cwd:       "/work/app",
		At:        a.clockNow().Add(time.Second).UnixMilli(),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ? WHERE id = ?`, iss.ID, res.Session); err != nil {
		t.Fatal(err)
	}
	// Mark session as autopilot-owned (born from an autopilot step) so deliverStageHandoff
	// would enter scheduleFreshStageStep if x.EndedAt == nil weren't checked.
	if _, err := e.s.db.W.Exec(`INSERT INTO autopilot_steps(session_id, user_id, project_id, state, reason, detail, stop_at, due_at, next_session, next_session_at, created_at, updated_at)
		VALUES (?, ?, ?, 'done', '', '', ?, ?, ?, ?, ?, ?)`,
		res.Session, a.admin.User.ID, a.p.ID, a.clockNow().UnixMilli(), a.clockNow().UnixMilli(), res.Session, a.clockNow().UnixMilli(), a.clockNow().UnixMilli(), a.clockNow().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	// Enable autopilot on the project so deliverStageHandoff enters the FreshSession branch.
	apOn := true
	if _, err := e.s.SetAutopilot(e.ctx, a.admin, a.p.Key, AutopilotSettingInput{Enabled: &apOn}); err != nil {
		t.Fatal(err)
	}
	jobsBefore := len(a.jobs)
	sid := res.Session
	e.s.deliverStageHandoff(e.ctx, a.p, iss.Issue, StructuredStageRun{
		ID:           77,
		IssueID:      iss.ID,
		StageIndex:   1,
		StageID:      "implement",
		StageName:    "Implement",
		State:        stages.StateWorking,
		FreshSession: true,
		SessionID:    &sid,
	}, 2, false)
	if len(a.jobs) != jobsBefore+1 {
		t.Fatalf("c11530: expected deliverStageHandoff to enqueue T3 wakeup job for ended-turn T3 session, got %d jobs", len(a.jobs)-jobsBefore)
	}
	var stoppedSteps int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM autopilot_steps WHERE session_id = ? AND state = ?`, res.Session, StepStopped).Scan(&stoppedSteps); err != nil {
		t.Fatal(err)
	}
	if stoppedSteps != 0 {
		t.Errorf("c11530: expected 0 stopped autopilot_steps for ended-turn T3 session, got %d", stoppedSteps)
	}
	// c11572: prove deliverStageHandoff skipped scheduleFreshStageStep up front
	// (no "couldn't be started" fallback notification) AND prove scheduleFreshStageStep
	// itself also refuses ended sessions without inserting an autopilot_steps row.
	var failNotifs int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND body LIKE '%couldn''t be started%'`, a.admin.User.ID).Scan(&failNotifs); err != nil {
		t.Fatal(err)
	}
	if failNotifs != 0 {
		t.Errorf("c11572: deliverStageHandoff entered scheduleFreshStageStep error path for ended-turn T3 session (%d failure notifications)", failNotifs)
	}
	endedSess, err := scanSession(e.s.db.R.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, res.Session), a.clockNow().UnixMilli())
	if err != nil || endedSess.EndedAt == nil {
		t.Fatalf("expected ended session row, got %+v err=%v", endedSess, err)
	}
	if err := e.s.scheduleFreshStageStep(e.ctx, endedSess, a.p.ID, StructuredStageRun{ID: 77, IssueID: iss.ID, StageName: "Implement"}); err == nil {
		t.Errorf("c11572: scheduleFreshStageStep must fail on ended session")
	}
	var totalSteps int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM autopilot_steps WHERE session_id = ?`, res.Session).Scan(&totalSteps); err != nil {
		t.Fatal(err)
	}
	if totalSteps != 1 {
		t.Errorf("c11572: expected only the original seeded autopilot_steps row, got %d", totalSteps)
	}

	// c11534: a lapsed (>24h) or left-alone ended_at IS NULL session on the same
	// issue must NOT beat the bound wakeable ended-turn T3 session.
	staleRes, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "cc-stale-nolast",
		Machine:   "t3-handoff-box",
		CLI:       "claude",
		Cwd:       "/work/app",
		At:        a.clockNow().Add(-48 * time.Hour).UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	leftRes, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "cc-left-alone",
		Machine:   "t3-handoff-box",
		CLI:       "claude",
		Cwd:       "/work/app",
		At:        a.clockNow().UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ?, last_seen_at = ? WHERE id = ?`, iss.ID, a.clockNow().Add(-48*time.Hour).UnixMilli(), staleRes.Session); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ?, left_alone_at = ? WHERE id = ?`, iss.ID, a.clockNow().UnixMilli(), leftRes.Session); err != nil {
		t.Fatal(err)
	}
	resolved, err := e.s.resolveLiveStageSession(e.ctx, iss.Issue, StructuredStageRun{SessionID: &sid})
	if err != nil || resolved == nil || resolved.ID != res.Session {
		t.Fatalf("c11534: resolveLiveStageSession picked (%+v, %v), want bound wakeable T3 session %d", resolved, err, res.Session)
	}

	// c11570: when the ONLY session on an issue is an open (>24h quiet, ended_at IS NULL)
	// Claude terminal, stage handoffs/revisions must STILL queue a session_messages row
	// rather than dropping it (so the person receives it when they return to the terminal).
	issQuiet := e.issue(e.admin, IssueInput{Project: a.p.Key, Title: "Overnight open Claude terminal", Agent: "claude"})
	quietRes, err := e.s.SessionHook(e.ctx, a.ag, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "cc-quiet-overnight",
		Machine:   "t3-handoff-box",
		CLI:       "claude",
		Cwd:       "/work/app",
		At:        a.clockNow().Add(-30 * time.Hour).UnixMilli(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.Exec(`UPDATE agent_sessions SET issue_id = ?, last_seen_at = ? WHERE id = ?`, issQuiet.ID, a.clockNow().Add(-30*time.Hour).UnixMilli(), quietRes.Session); err != nil {
		t.Fatal(err)
	}
	qsid := quietRes.Session
	e.s.deliverStageMessage(e.ctx, issQuiet.Issue, StructuredStageRun{
		ID:        88,
		IssueID:   issQuiet.ID,
		StageID:   "plan",
		StageName: "Plan",
		State:     stages.StateRevising,
		SessionID: &qsid,
	}, "Revise plan with rollback steps", "stage:88:r1:revising")
	var queuedQuiet int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key = 'stage:88:r1:revising' AND state = 'queued'`, quietRes.Session).Scan(&queuedQuiet); err != nil {
		t.Fatal(err)
	}
	if queuedQuiet != 1 {
		t.Fatalf("c11570: expected 1 queued session_messages row for >24h quiet open session, got %d", queuedQuiet)
	}
}

// TestMessageJobTransportFeatureRequiredAtClaimTime proves c11569:
// jobFeatureCol / jobFeatureColJ enforce FeatureT3Message and FeatureTmuxMessage
// at runner claim time (not just enqueue time) so a runner sharing the same
// owner/label without the required transport cannot steal the job.
func TestMessageJobTransportFeatureRequiredAtClaimTime(t *testing.T) {
	be := newBabysitEnv(t)
	plainRunner, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:        "box-no-transport",
		Version:     "test",
		Labels:      []string{"shared"},
		AllowedDirs: []string{"/work/app"},
		CLIs:        []RunnerCLI{{Name: "claude"}, {Name: "codex"}, {Name: "antigravity"}},
		Features:    []string{FeatureMessageLane},
	})
	if err != nil {
		t.Fatal(err)
	}
	t3Runner, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:        "box-with-t3",
		Version:     "test",
		Labels:      []string{"shared"},
		AllowedDirs: []string{"/work/app"},
		CLIs:        []RunnerCLI{{Name: "claude"}, {Name: "codex"}, {Name: "antigravity"}},
		Features:    []string{FeatureMessageLane, FeatureT3Message},
	})
	if err != nil {
		t.Fatal(err)
	}
	tmuxRunner, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "box-with-tmux",
		Version:  "test",
		Labels:   []string{"shared"},
		CLIs:     []RunnerCLI{{Name: "claude"}, {Name: "codex"}},
		Features: []string{FeatureMessageLane, FeatureTmuxMessage},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. T3-backed message job (Claude T3-only or non-Claude T3) requires FeatureT3Message at claim time.
	t3Raw, _ := json.Marshal(MessageJob{CLI: "claude", T3ThreadID: "mcp:launch:claim1", Body: "wake T3"})
	t3Job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobMessage,
		OwnerID: be.admin.User.ID,
		Label:   "shared",
		Input:   t3Raw,
		Timeout: 60,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob(T3): %v", err)
	}
	zero := 0.0
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: plainRunner.ID, Wait: &zero}); err != nil || w.Job != nil {
		t.Fatalf("runner without FeatureT3Message claimed T3 job: job=%+v err=%v", w.Job, err)
	}
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: tmuxRunner.ID, Wait: &zero}); err != nil || w.Job != nil {
		t.Fatalf("tmux-only runner claimed T3 job: job=%+v err=%v", w.Job, err)
	}
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: t3Runner.ID, Wait: &zero}); err != nil || w.Job == nil || w.Job.ID != t3Job.ID {
		t.Fatalf("FeatureT3Message runner poll = (%+v, %v), want job #%d", w.Job, err, t3Job.ID)
	}

	// 2. Non-Claude standalone tmux message job requires FeatureTmuxMessage at claim time.
	tmuxRaw, _ := json.Marshal(MessageJob{CLI: "codex", CLIID: "codex-tmux-1", TmuxPane: "%12", Cwd: "/work/app", Body: "wake tmux"})
	tmuxJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobMessage,
		OwnerID: be.admin.User.ID,
		Label:   "shared",
		Input:   tmuxRaw,
		Timeout: 60,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob(tmux): %v", err)
	}
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: plainRunner.ID, Wait: &zero}); err != nil || w.Job != nil {
		t.Fatalf("runner without FeatureTmuxMessage claimed tmux job: job=%+v err=%v", w.Job, err)
	}
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: t3Runner.ID, Wait: &zero}); err != nil || w.Job != nil {
		t.Fatalf("t3-only runner claimed tmux job: job=%+v err=%v", w.Job, err)
	}
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: tmuxRunner.ID, Wait: &zero}); err != nil || w.Job == nil || w.Job.ID != tmuxJob.ID {
		t.Fatalf("FeatureTmuxMessage runner poll = (%+v, %v), want job #%d", w.Job, err, tmuxJob.ID)
	}

	// 3. Reconciled runnerFeatures and jobFeatureCol/jobFeatureColJ simultaneously
	// support Model Watch FeatureTakeover + FeatureAutopilotT3 alongside
	// FeatureT3Message and FeatureTmuxMessage (PR #885 + PR #875).
	// Register a runner that has FeatureAutopilotT3 (and message features) but
	// LACKS FeatureTakeover so this test genuinely isolates FeatureTakeover gating (c12226).
	autopilotT3OnlyRunner, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:        "box-with-autopilot-t3-no-takeover",
		Version:     "test",
		Labels:      []string{"shared"},
		AllowedDirs: []string{"/work/app"},
		CLIs:        []RunnerCLI{{Name: "claude"}, {Name: "codex"}, {Name: "antigravity"}},
		Features:    []string{FeatureMessageLane, FeatureT3Message, FeatureTmuxMessage, FeatureAutopilotT3},
	})
	if err != nil {
		t.Fatal(err)
	}
	takeoverRunner, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:        "box-with-takeover-and-msg",
		Version:     "test",
		Labels:      []string{"shared"},
		AllowedDirs: []string{"/work/app"},
		CLIs:        []RunnerCLI{{Name: "claude"}, {Name: "codex"}, {Name: "antigravity"}},
		Features:    []string{FeatureMessageLane, FeatureT3Message, FeatureTmuxMessage, FeatureAutopilotT3, FeatureTakeover},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, wantFeat := range []string{FeatureT3Message, FeatureTmuxMessage, FeatureAutopilotT3, FeatureTakeover} {
		if !slices.Contains(takeoverRunner.Features, wantFeat) {
			t.Fatalf("registered runner missing reconciled feature %q: %v", wantFeat, takeoverRunner.Features)
		}
	}
	takeoverRaw, _ := json.Marshal(SessionJob{
		Dir:        "/work/app",
		Prompt:     "Take over after downgrade",
		T3Provider: "antigravity",
		Takeover:   true,
	})
	takeoverJob, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobSession,
		OwnerID: be.admin.User.ID,
		Label:   "shared",
		Input:   takeoverRaw,
		Timeout: 120,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob(takeover): %v", err)
	}
	// Runners without FeatureTakeover (including one that already has FeatureAutopilotT3)
	// must not claim the takeover job (c12226).
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: plainRunner.ID, Wait: &zero}); err != nil || w.Job != nil {
		t.Fatalf("plain runner claimed takeover job: job=%+v err=%v", w.Job, err)
	}
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: t3Runner.ID, Wait: &zero}); err != nil || w.Job != nil {
		t.Fatalf("t3-message-only runner claimed takeover job: job=%+v err=%v", w.Job, err)
	}
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: autopilotT3OnlyRunner.ID, Wait: &zero}); err != nil || w.Job != nil {
		t.Fatalf("c12226: runner with FeatureAutopilotT3 but without FeatureTakeover claimed takeover job: job=%+v err=%v", w.Job, err)
	}
	// The reconciled runner claims the takeover job cleanly.
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: takeoverRunner.ID, Wait: &zero}); err != nil || w.Job == nil || w.Job.ID != takeoverJob.ID {
		t.Fatalf("takeover runner poll = (%+v, %v), want job #%d", w.Job, err, takeoverJob.ID)
	}
}
