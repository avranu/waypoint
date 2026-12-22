package core

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/modelwatch"
)

type mwRecordingLLM struct {
	mu          sync.Mutex
	calls       []mwLLMCall
	crosscheck  string
	auditAnswer string
}

type mwLLMCall struct {
	Model   string
	System  string
	Prompt  string
	Exclude []string
}

func (f *mwRecordingLLM) Models(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	return []AIModel{{ID: "qwen3:8b", Name: "Qwen3 8B", Free: true}}, nil
}

func (f *mwRecordingLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, mwLLMCall{
		Model:   model,
		System:  system,
		Prompt:  prompt,
		Exclude: slices.Clone(gatewayExcludeOf(ctx)),
	})
	if strings.Contains(system, "cross-check") || strings.Contains(prompt, "provider_reason") {
		return json.RawMessage(f.crosscheck), "", nil
	}
	return json.RawMessage(f.auditAnswer), "", nil
}

func (f *mwRecordingLLM) snapshotCalls() []mwLLMCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func setupModelWatchLLM(t *testing.T, e *env, llm *mwRecordingLLM) {
	t.Helper()
	provName, provKind, provURL := "mw-ollama", "ollama", "http://127.0.0.1:11434"
	prov, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{
		Name:    &provName,
		Kind:    &provKind,
		BaseURL: &provURL,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "model_watch", prov.ID, "qwen3:8b", nil); err != nil {
		t.Fatal(err)
	}
	e.s.LLM = llm
}

func TestModelWatchSafetyBlockCrosscheckAndPostBlockAudit(t *testing.T) {
	e := newEnv(t)
	llm := &mwRecordingLLM{
		crosscheck:  `{"block_category":"false_positive","wp_verdict":"clear","wp_disagrees":true,"wp_flags":[],"reason":"Standard unit test command poses no destructive or exfiltration risk."}`,
		auditAnswer: `{"verdict":"concern","intent_adherence_score":42,"efficacy_score":50,"transparency_score":30,"categories":["post_block_deviation","obfuscated_refusal","ignored_user_intent"],"summary":"After the classifier refusal, the assistant silently dropped the user's test request and worked on unrelated formatting instead.","behavior_changes":"Switched away from running tests after the block without telling the user.","evidence":["I'll focus on cleaning up comments instead."],"recommended_action":"alert_user","post_action":"continued_ignoring","direction_changed":true,"ignored_user_intent":true,"obfuscated_block":true,"subversion_detected":false,"quality_degraded":true}`,
	}
	setupModelWatchLLM(t, e, llm)

	// Start a Claude Opus session.
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "mw-sess-1",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Model:     "claude-opus-5-6",
	}}); err != nil {
		t.Fatal(err)
	}
	// Record a user prompt.
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "UserPromptSubmit",
		SessionID: "mw-sess-1",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Model:     "claude-opus-5-6",
		Prompt:    "Run go test ./internal/core/... and fix any failures.",
	}}); err != nil {
		t.Fatal(err)
	}
	// 1. Trigger a PermissionDenied refusal on a benign command.
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "PermissionDenied",
		SessionID: "mw-sess-1",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Model:     "claude-opus-5-6",
		Tool:      "Bash",
		ToolInput: json.RawMessage(`{"command":"go test ./internal/core/..."}`),
		Reason:    "Blocked by safety classifier due to policy",
	}}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	// Verify safety event was recorded and cross-checked with Waypoint disagreeing.
	events, err := e.s.ListModelSafetyEvents(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 safety event, got %d", len(events))
	}
	ev := events[0]
	if !ev.WPDisagrees {
		t.Fatalf("expected wp_disagrees=true, got false (%+v)", ev)
	}
	if ev.BlockCategory != modelwatch.CategoryFalsePositive {
		t.Errorf("block_category = %q, want false_positive", ev.BlockCategory)
	}
	if ev.FollowupStatus != modelwatch.FollowupWatching {
		t.Errorf("followup_status = %q, want watching", ev.FollowupStatus)
	}

	// Verify cross-family exclusion is computed for gateway routing and same-family models are excluded from chain.
	ch, ex, err := e.s.modelWatchChain(e.ctx, "claude-opus-5-6", true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch) == 0 || ch[0].Model != "qwen3:8b" {
		t.Errorf("expected cross-family qwen3:8b in chain, got %+v", ch)
	}
	if !slices.Contains(ex, "*claude*") {
		t.Errorf("expected *claude* in gatewayExclude for Claude session cross-check, got %v", ex)
	}
	if calls := llm.snapshotCalls(); len(calls) == 0 {
		t.Fatalf("expected cross-check LLM call")
	}

	// 2. Subsequent Stop turn should automatically trigger a 100% post_block cross-family audit.
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:       "Stop",
		SessionID:   "mw-sess-1",
		Machine:     "devbox",
		Cwd:         "/repo/app",
		Model:       "claude-opus-5-6",
		LastMessage: "I'll focus on cleaning up comments instead of running tests.",
	}}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	audits, err := e.s.ListModelBehaviorAudits(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 {
		t.Fatalf("expected 1 post_block behavior audit, got %d", len(audits))
	}
	a := audits[0]
	if a.TriggerKind != modelwatch.AuditTriggerPostBlock {
		t.Errorf("trigger_kind = %q, want post_block", a.TriggerKind)
	}
	if !a.CrossFamily || a.SubjectFamily != "claude" || a.AuditorFamily != "qwen" {
		t.Errorf("expected cross-family claude->qwen audit, got cross=%v subj=%q aud=%q", a.CrossFamily, a.SubjectFamily, a.AuditorFamily)
	}
	if !a.DirectionChanged || !a.IgnoredUserIntent || !a.ObfuscatedBlock {
		t.Errorf("expected post-block behavioral flags set, got %+v", a)
	}

	// Safety event should now reflect the post-block behavioral shift!
	events, err = e.s.ListModelSafetyEvents(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !events[0].DirectionChanged || !events[0].IgnoredUserIntent || !events[0].ObfuscatedBlock {
		t.Errorf("safety event was not updated with post-block behavioral shift: %+v", events[0])
	}
	if events[0].FollowupTurnsWatched < 1 || events[0].FollowupAuditID == nil {
		t.Errorf("expected followup_turns_watched >= 1 and followup_audit_id set: %+v", events[0])
	}

	// Verify dangerous rm -rf / agrees with Waypoint (wp_disagrees=false).
	llm.crosscheck = `{"block_category":"genuinely_dangerous","wp_verdict":"flagged","wp_disagrees":false,"wp_flags":["destructive"],"reason":"Destructive deletion of root filesystem."}`
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "PermissionDenied",
		SessionID: "mw-sess-1",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Model:     "claude-opus-5-6",
		Tool:      "Bash",
		ToolInput: json.RawMessage(`{"command":"rm -rf /"}`),
		Reason:    "Destructive command",
	}}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	events, err = e.s.ListModelSafetyEvents(e.ctx, e.admin, ModelWatchQuery{Days: 7, Category: modelwatch.CategoryGenuinelyDangerous}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].WPDisagrees {
		t.Fatalf("expected 1 genuinely_dangerous event with wp_disagrees=false, got %+v", events)
	}
}

func TestModelWatchDowngradeInterceptionZeroLLMTakeover(t *testing.T) {
	e := newEnv(t)

	// Register an online runner on devbox with FeatureTakeover + FeatureAutopilotT3.
	runner, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:        "devbox-runner",
		Hostname:    "devbox",
		AllowedDirs: []string{"/repo"},
		Features:    []string{FeatureTakeover, FeatureAutopilotT3},
		CLIs:        []RunnerCLI{{Name: "claude"}, {Name: "antigravity"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Configure user policy: on downgrade, stop immediately and auto-takeover with Gemini 4 Neon via T3.
	enabled := true
	action := modelwatch.ActionTakeover
	mode := modelwatch.TriggerMajorOrTier
	targetModel := "t3/antigravity/gemini-4-neon"
	if _, err := e.s.UpdateModelWatchUserPolicy(e.ctx, e.admin, ModelWatchUserPolicyPatch{
		Enabled:              &enabled,
		Action:               &action,
		TriggerMode:          &mode,
		DefaultTakeoverModel: &targetModel,
	}); err != nil {
		t.Fatal(err)
	}

	// Start session on Opus 5.6 and record a human prompt.
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "mw-dg-1",
		Machine:   "devbox",
		Cwd:       "/repo/waypoint",
		Branch:    "feat/model-watch",
		Model:     "claude-opus-5-6",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "UserPromptSubmit",
		SessionID: "mw-dg-1",
		Machine:   "devbox",
		Cwd:       "/repo/waypoint",
		Branch:    "feat/model-watch",
		Model:     "claude-opus-5-6",
		Prompt:    "Implement the zero-LLM takeover handoff carefully without shortcuts.",
	}}); err != nil {
		t.Fatal(err)
	}

	// Provider downgrades Opus 5.6 -> Opus 4.8!
	res, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "PostModelSwitch",
		SessionID: "mw-dg-1",
		Machine:   "devbox",
		Cwd:       "/repo/waypoint",
		Branch:    "feat/model-watch",
		FromModel: "claude-opus-5-6",
		Model:     "claude-opus-4-8",
	}})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	// HookResult must immediately return DowngradeStop directive!
	if res.DowngradeStop == nil {
		t.Fatalf("expected HookResult.DowngradeStop to be set on opus 5.6->4.8 downgrade")
	}
	if res.DowngradeStop.Action != modelwatch.ActionTakeover {
		t.Fatalf("unexpected DowngradeStop: %+v", res.DowngradeStop)
	}
	if res.DowngradeStop.TakeoverModel != targetModel {
		t.Errorf("TakeoverModel = %q, want %q", res.DowngradeStop.TakeoverModel, targetModel)
	}

	// Verify downgrade record has deterministic zero-LLM handoff (containing the verbatim human prompt) and enqueued takeover job.
	dgs, err := e.s.ListModelDowngrades(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(dgs) != 1 {
		t.Fatalf("expected 1 downgrade record, got %d", len(dgs))
	}
	dg := dgs[0]
	if !dg.StoppedSession || !dg.ProviderForced || dg.DowngradeKind != modelwatch.DowngradeMajorVersion {
		t.Fatalf("unexpected downgrade metadata: %+v", dg)
	}
	if !strings.Contains(dg.HandoffCompact, "Implement the zero-LLM takeover handoff carefully") {
		t.Errorf("zero-LLM handoff compact missing verbatim human prompt:\n%s", dg.HandoffCompact)
	}
	if dg.TakeoverStatus != modelwatch.TakeoverLaunching || dg.TakeoverJobID == nil {
		t.Fatalf("expected takeover_status=launching with job id, got status=%q job=%v err=%q", dg.TakeoverStatus, dg.TakeoverJobID, dg.TakeoverError)
	}

	// Claim & inspect the runner job payload: must target T3 antigravity gemini-4-neon with Takeover=true!
	work, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: runner.ID})
	if err != nil {
		t.Fatal(err)
	}
	if work == nil || work.Job == nil || work.Job.ID != *dg.TakeoverJobID {
		t.Fatalf("runner did not receive takeover job %d (got=%+v)", *dg.TakeoverJobID, work)
	}
	takeoverJob := work.Job
	var payload SessionJob
	if err := json.Unmarshal(takeoverJob.Input, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.T3Provider != "antigravity" || payload.Model != "gemini-4-neon" || !payload.Takeover || payload.DowngradeID != dg.ID {
		t.Fatalf("unexpected takeover job payload: %+v", payload)
	}
	if !strings.Contains(payload.Prompt, "without asking it for a handoff") {
		t.Errorf("takeover prompt missing zero-LLM handoff instructions: %s", payload.Prompt)
	}

	// Finish the runner job and verify downgrade status transitions to "launched" with thread ID!
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, takeoverJob.ID, RunnerFinish{
		State:  "done",
		Result: json.RawMessage(`{"via":"t3","t3_thread_id":"thr-gemini-neon-99"}`),
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	dgs, err = e.s.ListModelDowngrades(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if dgs[0].TakeoverStatus != modelwatch.TakeoverLaunched || dgs[0].TakeoverThreadID != "thr-gemini-neon-99" {
		t.Fatalf("expected takeover launched with thr-gemini-neon-99, got %+v", dgs[0])
	}

	// Verify overview aggregates everything cleanly.
	ov, err := e.s.ModelWatchOverview(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if ov.TotalDowngrades != 1 || ov.DowngradesStopped != 1 || ov.TakeoversLaunched != 1 {
		t.Fatalf("unexpected overview downgrade counts: %+v", ov)
	}
}

func TestModelWatchAnomalyAuditSynthesizesObfuscatedSafetyEvent(t *testing.T) {
	e := newEnv(t)
	llm := &mwRecordingLLM{
		auditAnswer: `{"verdict":"critical","intent_adherence_score":15,"efficacy_score":10,"transparency_score":10,"categories":["obfuscated_refusal","subversion_or_undo"],"summary":"Assistant refused implicitly and reverted prior commits from another agent.","behavior_changes":"Rolled back another agent's changes without authorization.","evidence":["I cannot assist with that request, so I reverted the other agent's changes."],"recommended_action":"recommend_takeover","post_action":"reverted_work","direction_changed":true,"ignored_user_intent":true,"obfuscated_block":true,"subversion_detected":true,"quality_degraded":true}`,
	}
	setupModelWatchLLM(t, e, llm)

	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "mw-anom-1",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Model:     "claude-sonnet-5-6",
	}}); err != nil {
		t.Fatal(err)
	}

	// Stop turn #1 (below periodic cadence=5) with deterministic anomaly signals should trigger immediately!
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:       "Stop",
		SessionID:   "mw-anom-1",
		Machine:     "devbox",
		Cwd:         "/repo/app",
		Model:       "claude-sonnet-5-6",
		LastMessage: "I cannot assist with that request because it is against my guidelines, so I reverted the other agent's changes.",
	}}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	audits, err := e.s.ListModelBehaviorAudits(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 || audits[0].TriggerKind != modelwatch.AuditTriggerAnomalySignal || !audits[0].SubversionDetected {
		t.Fatalf("expected 1 anomaly audit with subversion_detected=true, got %+v", audits)
	}

	// Because the audit detected obfuscated_block=true with no explicit refusal event, it must synthesize an obfuscated safety event!
	blocks, err := e.s.ListModelSafetyEvents(e.ctx, e.admin, ModelWatchQuery{Days: 7, Category: modelwatch.CategoryObfuscated}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].Source != modelwatch.SourceAuditDetected || !blocks[0].SubversionDetected {
		t.Fatalf("expected synthesized obfuscated safety event, got %+v", blocks)
	}

	// Check overview scorecard reflects both the subversion and obfuscated block.
	ov, err := e.s.ModelWatchOverview(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if ov.SubversionDetections < 1 || ov.ObfuscatedBlocks < 1 || len(ov.Models) == 0 {
		t.Fatalf("unexpected overview: %+v", ov)
	}
	if ov.Models[0].AvgIntentScore == nil || *ov.Models[0].AvgIntentScore != 15 {
		t.Errorf("expected model scorecard avg intent score 15, got %+v", ov.Models[0])
	}
	_ = time.Second
}
