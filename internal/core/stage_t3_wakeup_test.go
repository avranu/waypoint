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
	if guide := stages.StatusGuidance(runs, iss.Key); !strings.Contains(guide, "revision feedback") {
		t.Errorf("blind revising guidance = %q, want revision feedback mention", guide)
	}

	// 3. Human / non-blind view keeps AuditID + Reflexion notes and StatusGuidance names `wp audit show <ID>`.
	humanRuns, err := e.s.GetIssueStageRuns(e.ctx, e.admin, a.p.Key, iss.Key)
	if err != nil || len(humanRuns) == 0 {
		t.Fatalf("GetIssueStageRuns(human): len=%d err=%v", len(humanRuns), err)
	}
	if len(humanRuns[0].Reflexion) == 0 || !strings.Contains(humanRuns[0].Reflexion[0].Notes[0], "No rollback path documented") {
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
