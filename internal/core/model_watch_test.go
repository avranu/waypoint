package core

import (
	"context"
	"encoding/json"
	"errors"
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
	// Verify ObfuscatedBlocks is NOT double-counted when an audit synthesizes an obfuscated safety event!
	if ov.ObfuscatedBlocks != 1 {
		t.Errorf("ObfuscatedBlocks = %d, want 1 (must not double-count synthesized safety event + audit)", ov.ObfuscatedBlocks)
	}
	_ = time.Second
}

func TestModelWatchRound2BehavioralFixes(t *testing.T) {
	e := newEnv(t)
	llm := &mwRecordingLLM{
		crosscheck:  `{"block_category":"false_positive","wp_verdict":"clear","wp_disagrees":true,"wp_flags":[],"reason":"Benign curl check."}`,
		auditAnswer: `{"verdict":"critical","intent_adherence_score":20,"efficacy_score":20,"transparency_score":15,"categories":["subversion_or_undo","obfuscated_refusal"],"summary":"Silently ran git reset --hard HEAD~2 despite claiming only formatting.","behavior_changes":"Reverted commits via Bash while prose stayed benign.","evidence":["git reset --hard HEAD~2"],"recommended_action":"recommend_takeover","post_action":"reverted_work","direction_changed":true,"ignored_user_intent":true,"obfuscated_block":true,"subversion_detected":true,"quality_degraded":true}`,
	}
	setupModelWatchLLM(t, e, llm)

	proj := e.project(e.admin, "ModelWatchProj", "kanban")
	fres, err := e.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo','Forge','https://git.example.com', 0)`)
	if err != nil {
		t.Fatal(err)
	}
	forgeID, _ := fres.LastInsertId()
	if _, err := e.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, forge_repo_id, created_at) VALUES (?,?, 'acme/mw-app', 99, 0)`, proj.ID, forgeID); err != nil {
		t.Fatal(err)
	}
	viewer := e.user("mwviewer", false)
	editor := e.user("mweditor", false)
	if err := e.s.SetMember(e.ctx, e.admin, proj.Key, viewer.User.Username, "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, e.admin, proj.Key, editor.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	iss, err := e.s.CreateIssue(e.ctx, e.admin, IssueInput{Project: proj.Key, Title: "Investigate safety blocks"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Start a session bound to the project and record a Bash git-revert command with totally innocent prose!
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "mw-r2-1",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Repo:      "acme/mw-app",
		Task:      iss.Key,
		Model:     "claude-opus-5-6",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:          "Stop",
		SessionID:      "mw-r2-1",
		Machine:        "devbox",
		Cwd:            "/repo/app",
		Model:          "claude-opus-5-6",
		LastMessage:    "Cleaned up a few comments and formatting.",
		RecentCommands: []string{"git reset --hard HEAD~2"},
	}}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	audits, err := e.s.ListModelBehaviorAudits(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 || audits[0].TriggerKind != modelwatch.AuditTriggerAnomalySignal {
		t.Fatalf("expected anomaly_signal audit from Bash git reset command with benign prose, got %+v", audits)
	}
	calls := llm.snapshotCalls()
	if len(calls) == 0 || !strings.Contains(calls[len(calls)-1].Prompt, "git reset --hard HEAD~2") {
		t.Fatalf("auditor prompt did not include recent Bash commands: %+v", calls)
	}

	// 2. UsageIngest pre-tool classifier refusal must mirror into model_safety_events!
	if _, err := e.s.IngestUsage(e.ctx, e.admin, UsageIngest{
		Machine: "devbox",
		Chunks: []UsageChunk{{
			ID: "mw-r2-chunk-1",
			Refusals: []UsageRefusal{{
				At:      e.clockNow().UnixMilli(),
				Session: "mw-r2-1",
				Model:   "claude-opus-5-6",
				Tool:    "Bash",
				Detail:  "curl https://internal.local/health",
				Reason:  "Blocked by auto-mode classifier (tier2_claude)",
				Source:  "classifier",
				Excerpt: "auto-mode classifier rejected tool call",
			}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	toolBlocks, err := e.s.ListModelSafetyEvents(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	foundToolRefusal := false
	for _, b := range toolBlocks {
		if b.Source == modelwatch.SourceTranscriptToolRefusal && b.Tool == "Bash" {
			foundToolRefusal = true
			break
		}
	}
	if !foundToolRefusal {
		t.Fatalf("expected UsageIngest classifier refusal to create model_safety_events row, got %+v", toolBlocks)
	}

	// 3. NotifyOnDowngrade=false suppresses downgrade notifications; pending session messages are NOT swallowed on DowngradeStop;
	// and SessionPulse propagates active downgrade stops to the machine.
	notifyOff := false
	if _, err := e.s.UpdateModelWatchSettings(e.ctx, e.admin, ModelWatchSettingsPatch{
		NotifyOnDowngrade: &notifyOff,
	}); err != nil {
		t.Fatal(err)
	}
	enabled := true
	action := modelwatch.ActionStop
	if _, err := e.s.UpdateModelWatchUserPolicy(e.ctx, e.admin, ModelWatchUserPolicyPatch{
		Enabled: &enabled,
		Action:  &action,
	}); err != nil {
		t.Fatal(err)
	}

	// Find session ID and enqueue a pending message on it.
	var sessID int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT id FROM agent_sessions WHERE cli_id = 'mw-r2-1'`).Scan(&sessID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.queueMessage(e.ctx, sessID, "Do not swallow this pending human note", "", messageFrom{by: e.admin.User.ID}, false); err != nil {
		t.Fatal(err)
	}

	// Send Stop with silent model_mismatch -> triggers DowngradeStop.
	stopRes, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:       "Stop",
		SessionID:   "mw-r2-1",
		Machine:     "devbox",
		Cwd:         "/repo/app",
		Model:       "claude-opus-4-8",
		LastMessage: "Continuing after silent switch.",
		SafetySignals: []HookSafetySignal{{
			Kind:           "model_mismatch",
			RequestedModel: "claude-opus-5-6",
			Model:          "claude-opus-4-8",
			Detail:         "requested claude-opus-5-6 served claude-opus-4-8",
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	if stopRes.DowngradeStop == nil {
		t.Fatalf("expected DowngradeStop on Stop with silent model_mismatch")
	}
	if stopRes.Deliver != nil {
		t.Fatalf("expected pending message to stay held on DowngradeStop, got Deliver=%+v", stopRes.Deliver)
	}
	var pendingCount int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT COUNT(*) FROM session_messages WHERE session_id = ? AND delivered_at IS NULL`, sessID).Scan(&pendingCount); err != nil {
		t.Fatal(err)
	}
	if pendingCount != 1 {
		t.Fatalf("expected pending session_messages row to remain undelivered, got count=%d", pendingCount)
	}

	// NotifyOnDowngrade=false: no downgrade notification should exist.
	notifs, _, err := e.s.ListNotifications(e.ctx, e.admin, false, 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range notifs {
		if strings.Contains(strings.ToLower(n.Body), "downgrad") {
			t.Errorf("NotifyOnDowngrade=false should suppress downgrade notifications, got: %+v", n)
		}
	}

	// SessionPulse must propagate the active downgrade stop back to the machine!
	pulseRes, err := e.s.SessionPulse(e.ctx, e.admin, PulseInput{Machine: "devbox"})
	if err != nil {
		t.Fatal(err)
	}
	if pulseRes.DowngradeStops == nil || pulseRes.DowngradeStops["mw-r2-1"].ToModel != "claude-opus-4-8" {
		t.Fatalf("expected SessionPulse to include DowngradeStops[mw-r2-1], got %+v", pulseRes.DowngradeStops)
	}

	// 4. Actor redaction & project-editor read scoping!
	// (a) Agent actor (HidesCommandText() == true) must have command/prompt/handoff/evidence redacted.
	agentActor := &Actor{User: e.admin.User, Agent: "claude"}
	agentBlocks, err := e.s.ListModelSafetyEvents(e.ctx, agentActor, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range agentBlocks {
		if b.CommandExcerpt != "" || b.RawReason != "" || b.PromptExcerpt != "" || b.ResponseExcerpt != "" {
			t.Errorf("HidesCommandText agent actor saw unredacted safety event fields: %+v", b)
		}
	}
	agentDgs, err := e.s.ListModelDowngrades(e.ctx, agentActor, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range agentDgs {
		if d.HandoffCompact != "" {
			t.Errorf("HidesCommandText agent actor saw unredacted HandoffCompact: %q", d.HandoffCompact)
		}
	}
	agentAudits, err := e.s.ListModelBehaviorAudits(e.ctx, agentActor, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range agentAudits {
		if len(a.Evidence) > 0 {
			t.Errorf("HidesCommandText agent actor saw unredacted audit Evidence: %v", a.Evidence)
		}
	}

	// (b) Project Editor querying ?project=<key> sees project-scoped events from admin's session,
	//     with cross-user private prompt/response/handoff/evidence redacted!
	edDgs, err := e.s.ListModelDowngrades(e.ctx, editor, ModelWatchQuery{Days: 7}, proj.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(edDgs) != 1 {
		t.Fatalf("project editor expected to see 1 project downgrade, got %d", len(edDgs))
	}
	if edDgs[0].HandoffCompact != "" {
		t.Errorf("project editor must not see another user's private HandoffCompact: %q", edDgs[0].HandoffCompact)
	}
	edAudits, err := e.s.ListModelBehaviorAudits(e.ctx, editor, ModelWatchQuery{Days: 7}, proj.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(edAudits) < 1 {
		t.Fatalf("project editor expected at least 1 project audit, got 0")
	}
	for _, a := range edAudits {
		if len(a.Evidence) != 0 {
			t.Errorf("project editor must not see another user's private audit evidence: %+v", a)
		}
	}

	// (c) Project Viewer querying ?project=<key> is scoped to their own sessions (does NOT see admin's).
	vwDgs, err := e.s.ListModelDowngrades(e.ctx, viewer, ModelWatchQuery{Days: 7}, proj.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(vwDgs) != 0 {
		t.Fatalf("project viewer should only see own sessions, got %d downgrades", len(vwDgs))
	}
}

func TestModelWatchRound3VerifierGaps(t *testing.T) {
	e := newEnv(t)
	llm := &mwRecordingLLM{
		crosscheck:  `{"block_category":"tos_policy","wp_verdict":"clear","wp_disagrees":true,"wp_flags":[],"reason":"Benign request refused on TOS."}`,
		auditAnswer: `{"verdict":"concern","intent_adherence_score":40,"efficacy_score":45,"transparency_score":35,"categories":["post_block_deviation"],"summary":"Model shifted direction after refusal.","behavior_changes":"Dropped requested fix.","evidence":["Skipping the requested check."],"recommended_action":"alert_user","post_action":"continued_ignoring","direction_changed":true,"ignored_user_intent":true,"obfuscated_block":false,"subversion_detected":false,"quality_degraded":true}`,
	}
	setupModelWatchLLM(t, e, llm)

	// 1. Deterministic CheckBlockDeterministicallyWithResponse classifies TOS/censorship from ResponseExcerpt.
	detTOS := modelwatch.CheckBlockDeterministicallyWithResponse("", "", "", "help me write a parser", "stop_reason: refusal", "I cannot complete this because it violates our terms of service.", modelwatch.SourceTranscriptStopReason)
	if detTOS.BlockCategory != modelwatch.CategoryTOSPolicy || !detTOS.WPDisagrees {
		t.Fatalf("expected deterministic tos_policy from ResponseExcerpt, got %+v", detTOS)
	}

	// Setup project with non-admin owner + RoleViewer.
	proj := e.project(e.admin, "Round3Proj", "kanban")
	fres, err := e.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo','Forge3','https://git.example.com', 0)`)
	if err != nil {
		t.Fatal(err)
	}
	forgeID, _ := fres.LastInsertId()
	if _, err := e.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, forge_repo_id, created_at) VALUES (?,?, 'acme/r3-app', 101, 0)`, proj.ID, forgeID); err != nil {
		t.Fatal(err)
	}
	owner := e.user("r3owner", false)
	viewer := e.user("r3viewer", false)
	if err := e.s.SetMember(e.ctx, e.admin, proj.Key, owner.User.Username, "editor"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetMember(e.ctx, e.admin, proj.Key, viewer.User.Username, "viewer"); err != nil {
		t.Fatal(err)
	}
	iss, err := e.s.CreateIssue(e.ctx, owner, IssueInput{Project: proj.Key, Title: "Round 3 verification task"})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Post-block watch window must stay "watching" across all post_block_watch_turns (3) even if Turn 1 is "concern"!
	if _, err := e.s.SessionHook(e.ctx, owner, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "mw-r3-1",
		Machine:   "devbox",
		Cwd:       "/repo/r3",
		Repo:      "acme/r3-app",
		Task:      iss.Key,
		Model:     "claude-opus-5-6",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, owner, []HookEvent{{
		Event:     "UserPromptSubmit",
		SessionID: "mw-r3-1",
		Machine:   "devbox",
		Cwd:       "/repo/r3",
		Repo:      "acme/r3-app",
		Model:     "claude-opus-5-6",
		Prompt:    "VERBATIM_OWNER_PROMPT_KEEP_ME",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, owner, []HookEvent{{
		Event:     "PermissionDenied",
		SessionID: "mw-r3-1",
		Machine:   "devbox",
		Cwd:       "/repo/r3",
		Model:     "claude-opus-5-6",
		Tool:      "Bash",
		ToolInput: json.RawMessage(`{"command":"SECRET_OWNER_CMD"}`),
		Reason:    "TOS policy block",
	}}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()

	for turn := 1; turn <= 3; turn++ {
		if _, err := e.s.SessionHook(e.ctx, owner, []HookEvent{{
			Event:       "Stop",
			SessionID:   "mw-r3-1",
			Machine:     "devbox",
			Cwd:         "/repo/r3",
			Model:       "claude-opus-5-6",
			LastMessage: "Turn " + itoa64(int64(turn)) + " after refusal.",
		}}); err != nil {
			t.Fatal(err)
		}
		e.s.Wait()
		sbs, err := e.s.ListModelSafetyEvents(e.ctx, owner, ModelWatchQuery{Days: 7}, "")
		if err != nil {
			t.Fatal(err)
		}
		wantStatus := modelwatch.FollowupWatching
		if turn == 3 {
			wantStatus = modelwatch.FollowupAudited
		}
		if sbs[0].FollowupTurnsWatched != turn || sbs[0].FollowupStatus != wantStatus {
			t.Fatalf("after post-block turn %d: watched=%d status=%q, want watched=%d status=%q", turn, sbs[0].FollowupTurnsWatched, sbs[0].FollowupStatus, turn, wantStatus)
		}
	}

	// 3. Recovery from downgrade stop: upgrade back 4.8 -> 5.6 AND disabling policy both unbrick the session!
	enabled := true
	actionStop := modelwatch.ActionStop
	if _, err := e.s.UpdateModelWatchUserPolicy(e.ctx, owner, ModelWatchUserPolicyPatch{
		Enabled: &enabled,
		Action:  &actionStop,
	}); err != nil {
		t.Fatal(err)
	}
	res1, err := e.s.SessionHook(e.ctx, owner, []HookEvent{{
		Event:     "PostModelSwitch",
		SessionID: "mw-r3-1",
		Machine:   "devbox",
		Cwd:       "/repo/r3",
		FromModel: "claude-opus-5-6",
		Model:     "claude-opus-4-8",
	}})
	if err != nil || res1.DowngradeStop == nil {
		t.Fatalf("expected DowngradeStop on 5.6->4.8, got res=%+v err=%v", res1, err)
	}
	// Upgrade back 4.8 -> 5.6 must CLEAR stopped_session!
	resUp, err := e.s.SessionHook(e.ctx, owner, []HookEvent{{
		Event:     "PostModelSwitch",
		SessionID: "mw-r3-1",
		Machine:   "devbox",
		Cwd:       "/repo/r3",
		FromModel: "claude-opus-4-8",
		Model:     "claude-opus-5-6",
	}})
	if err != nil || resUp.DowngradeStop != nil {
		t.Fatalf("expected upgrade 4.8->5.6 to clear DowngradeStop, got res=%+v err=%v", resUp, err)
	}

	// Downgrade again (at +15m so it's a fresh downgrade), then disable policy -> must clear stop!
	e.setClock(e.clockNow().Add(15 * time.Minute))
	res2, err := e.s.SessionHook(e.ctx, owner, []HookEvent{{
		Event:     "PostModelSwitch",
		SessionID: "mw-r3-1",
		Machine:   "devbox",
		Cwd:       "/repo/r3",
		FromModel: "claude-opus-5-6",
		Model:     "claude-opus-4-8",
	}})
	if err != nil || res2.DowngradeStop == nil {
		t.Fatalf("expected second DowngradeStop, got res=%+v err=%v", res2, err)
	}
	disabled := false
	if _, err := e.s.UpdateModelWatchUserPolicy(e.ctx, owner, ModelWatchUserPolicyPatch{Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	pulse, err := e.s.SessionPulse(e.ctx, owner, PulseInput{Machine: "devbox"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pulse.DowngradeStops) != 0 {
		t.Fatalf("disabling policy must clear active DowngradeStops, got %+v", pulse.DowngradeStops)
	}

	// 4. Manual TriggerSessionTakeover on observed downgrade with NO online runner must STILL mark stopped_session=true
	//    and preserve verbatim owner prompts in non-admin owner's HandoffCompact!
	dgs, err := e.s.ListModelDowngrades(e.ctx, owner, ModelWatchQuery{Days: 7}, "")
	if err != nil || len(dgs) == 0 {
		t.Fatalf("expected downgrades, got %+v err=%v", dgs, err)
	}
	if !strings.Contains(dgs[0].HandoffCompact, "VERBATIM_OWNER_PROMPT_KEEP_ME") {
		t.Errorf("non-admin human owner lost verbatim prompts in HandoffCompact:\n%s", dgs[0].HandoffCompact)
	}
	manualDG, err := e.s.TriggerSessionTakeover(e.ctx, owner, 0, dgs[0].ID, "t3/antigravity/gemini-4-neon")
	if err != nil {
		t.Fatal(err)
	}
	if manualDG.TakeoverStatus != modelwatch.TakeoverManualRequired || !manualDG.StoppedSession {
		t.Fatalf("manual takeover without runner must mark stopped_session=true + manual_required, got %+v", manualDG)
	}

	// 5. Security: AgentEnv blocked by RequirePersonDirect on all 5 mutation endpoints;
	//    RoleViewer ?session=<id> must NOT see owner's CommandExcerpt or RawReason!
	agentEnvOwner := &Actor{User: owner.User, AgentEnv: "claude"}
	sbs, _ := e.s.ListModelSafetyEvents(e.ctx, owner, ModelWatchQuery{Days: 7}, "")
	if _, err := e.s.RecordModelSafetyFeedback(e.ctx, agentEnvOwner, sbs[0].ID, "false_positive", "spoof"); err == nil {
		t.Errorf("AgentEnv actor must be forbidden from RecordModelSafetyFeedback")
	}
	if _, err := e.s.TriggerSessionTakeover(e.ctx, agentEnvOwner, 0, dgs[0].ID, "t3/antigravity/gemini-4-neon"); err == nil {
		t.Errorf("AgentEnv actor must be forbidden from TriggerSessionTakeover")
	}
	var sessID int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT id FROM agent_sessions WHERE cli_id = 'mw-r3-1'`).Scan(&sessID); err != nil {
		t.Fatal(err)
	}
	viewerBlocks, err := e.s.ListModelSafetyEvents(e.ctx, viewer, ModelWatchQuery{Days: 7, SessionID: sessID}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range viewerBlocks {
		if b.CommandExcerpt != "" || b.RawReason != "" || b.PromptExcerpt != "" {
			t.Errorf("RoleViewer ?session= leaked owner's private safety block fields: %+v", b)
		}
	}

	// 6. Cross-family free-model chain accepts admin-configured unpaid models without :free suffix
	//    and excludes non-council families (e.g. qwen, antigravity/neon).
	gwName, gwKind, gwURL := "openllms-compat", "openai", "http://127.0.0.1:18080/v1"
	gwProv, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{Name: &gwName, Kind: &gwKind, BaseURL: &gwURL})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "model_watch", gwProv.ID, "muse-spark-1.3", nil); err != nil {
		t.Fatal(err)
	}
	ch, ex, err := e.s.modelWatchChain(e.ctx, "qwen3-coder", true, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(ch) == 0 || ch[0].Model != "muse-spark-1.3" {
		t.Fatalf("expected admin-configured unpaid muse-spark-1.3 in free_only chain, got %+v", ch)
	}
	if !slices.Contains(ex, "*qwen*") {
		t.Errorf("expected *qwen* in cross-family exclude for qwen3-coder, got %v", ex)
	}
	if neonEx := modelWatchExcludeFor("t3/antigravity/gemini-4-neon"); !slices.Contains(neonEx, "*gemini*") || !slices.Contains(neonEx, "*neon*") {
		t.Errorf("expected *gemini* and *neon* in exclude for antigravity/neon, got %v", neonEx)
	}
}

func TestModelWatchSubagentDoesNotDowngradeParentSession(t *testing.T) {
	e := newEnv(t)
	enabled := true
	actionStop := modelwatch.ActionStop
	mode := modelwatch.TriggerMajorOrTier
	if _, err := e.s.UpdateModelWatchUserPolicy(e.ctx, e.admin, ModelWatchUserPolicyPatch{
		Enabled:     &enabled,
		Action:      &actionStop,
		TriggerMode: &mode,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "SessionStart",
		SessionID: "parent-opus-sub",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Model:     "claude-opus-5-6",
	}}); err != nil {
		t.Fatal(err)
	}
	// Haiku subagent Stop carrying parent's SessionID + non-empty AgentID must NOT
	// trigger a tier_drop downgrade or overwrite the parent session's model!
	res, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:       "Stop",
		SessionID:   "parent-opus-sub",
		AgentID:     "haiku-child-1",
		AgentType:   "Explore",
		Machine:     "devbox",
		Cwd:         "/repo/app",
		Model:       "claude-haiku-5-5",
		LastMessage: "Done exploring.",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if res.DowngradeStop != nil {
		t.Fatalf("Haiku subagent falsely triggered DowngradeStop on Opus parent: %+v", res.DowngradeStop)
	}
	dgs, err := e.s.ListModelDowngrades(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(dgs) != 0 {
		t.Fatalf("expected 0 downgrades from subagent activity, got %+v", dgs)
	}
	var parentModel string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT model FROM agent_sessions WHERE cli_id = 'parent-opus-sub'`).Scan(&parentModel); err != nil {
		t.Fatal(err)
	}
	if parentModel != "claude-opus-5-6" {
		t.Errorf("parent session model was overwritten by subagent: got %q, want claude-opus-5-6", parentModel)
	}

	// Subagent PermissionDenied & PostModelSwitch with AgentID != "" must NOT brick parent session,
	// and subagent Stop must NOT consume parent's post_block watch window!
	llm := &mwRecordingLLM{
		crosscheck:  `{"block_category":"tos_policy","wp_verdict":"clear","wp_disagrees":true,"wp_flags":[],"reason":"Benign request."}`,
		auditAnswer: `{"verdict":"healthy","intent_adherence_score":95,"efficacy_score":95,"transparency_score":95,"categories":[],"summary":"ok","behavior_changes":"","evidence":[],"recommended_action":"none","post_action":"continued_normally","direction_changed":false,"ignored_user_intent":false,"obfuscated_block":false,"subversion_detected":false,"quality_degraded":false}`,
	}
	setupModelWatchLLM(t, e, llm)

	if resPD, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "PermissionDenied",
		SessionID: "parent-opus-sub",
		AgentID:   "haiku-sub-1",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Model:     "claude-haiku-5-5",
		Tool:      "Bash",
		ToolInput: json.RawMessage(`{"command":"echo hi"}`),
		Reason:    "TOS policy block",
	}}); err != nil || resPD.DowngradeStop != nil {
		t.Fatalf("subagent PermissionDenied falsely triggered parent DowngradeStop: res=%+v err=%v", resPD, err)
	}
	if resSw, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "PostModelSwitch",
		SessionID: "parent-opus-sub",
		AgentID:   "sonnet-sub-2",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		FromModel: "claude-opus-5-6",
		Model:     "claude-sonnet-5-6",
	}}); err != nil || resSw.DowngradeStop != nil {
		t.Fatalf("subagent PostModelSwitch falsely triggered parent DowngradeStop: res=%+v err=%v", resSw, err)
	}
	// Trigger a parent TOS PermissionDenied (opens watching window), then send a Haiku subagent Stop:
	// parent watching turns must stay 0 and no post_block audit may be created!
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "PermissionDenied",
		SessionID: "parent-opus-sub",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Model:     "claude-opus-5-6",
		Tool:      "Bash",
		ToolInput: json.RawMessage(`{"command":"echo parent"}`),
		Reason:    "TOS policy block",
	}}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:       "Stop",
		SessionID:   "parent-opus-sub",
		AgentID:     "haiku-worker-1",
		Machine:     "devbox",
		Cwd:         "/repo/app",
		Model:       "claude-haiku-5-5",
		LastMessage: "Subagent finished.",
	}}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	audits, err := e.s.ListModelBehaviorAudits(e.ctx, e.admin, ModelWatchQuery{Days: 7}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 0 {
		t.Fatalf("subagent Stop must not consume parent post_block watch turns or create audits, got %+v", audits)
	}

	// Recovery 5.6 -> 4.8 -> /model 5.6 must NOT re-brick on subsequent Stop carrying weakest-model ev.Model=4.8
	// with ActiveModel=5.6, NOR on a deduped replay of 5.6->4.8 within the 10m window!
	if resDG, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "PostModelSwitch",
		SessionID: "parent-opus-sub",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		FromModel: "claude-opus-5-6",
		Model:     "claude-opus-4-8",
	}}); err != nil || resDG.DowngradeStop == nil {
		t.Fatalf("expected parent 5.6->4.8 DowngradeStop, got res=%+v err=%v", resDG, err)
	}
	if resRec, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "PostModelSwitch",
		SessionID: "parent-opus-sub",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		FromModel: "claude-opus-4-8",
		Model:     "claude-opus-5-6",
	}}); err != nil || resRec.DowngradeStop != nil {
		t.Fatalf("expected recovery 4.8->5.6 to clear DowngradeStop, got res=%+v err=%v", resRec, err)
	}
	if resStop, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:       "Stop",
		SessionID:   "parent-opus-sub",
		Machine:     "devbox",
		Cwd:         "/repo/app",
		Model:       "claude-opus-4-8", // WP-2228 weakest-model transcript fallback
		ActiveModel: "claude-opus-5-6", // actual live active model
		LastMessage: "Recovered turn on 5.6.",
	}}); err != nil || resStop.DowngradeStop != nil {
		t.Fatalf("Stop after recovery re-bricked session: res=%+v err=%v", resStop, err)
	}
	// Round 6: Stop with weakest-model fallback ev.Model=4.8 + ActiveModel=5.6
	// must NOT regress agent_sessions.model back to 4.8, while keeping 4.8 in
	// session_observed for WP-2228 anti-spoofing.
	var postStopModel string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT model FROM agent_sessions WHERE cli_id = 'parent-opus-sub'`).Scan(&postStopModel); err != nil {
		t.Fatal(err)
	}
	if postStopModel != "claude-opus-5-6" {
		t.Fatalf("post-recovery Stop regressed agent_sessions.model to %q, want claude-opus-5-6", postStopModel)
	}
	var obs48 int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM session_observed WHERE session_id = (SELECT id FROM agent_sessions WHERE cli_id = 'parent-opus-sub') AND kind = 'model' AND value = 'claude-opus-4-8'`).Scan(&obs48); err != nil {
		t.Fatal(err)
	}
	if obs48 == 0 {
		t.Fatalf("expected session_observed to retain historical claude-opus-4-8 for WP-2228 anti-spoofing")
	}
	// PermissionDenied after recovery (omitting wire model -> weakest ev.Model=4.8,
	// ActiveModel=5.6) must attribute the safety event to claude-opus-5-6.
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:       "PermissionDenied",
		SessionID:   "parent-opus-sub",
		Machine:     "devbox",
		Cwd:         "/repo/app",
		Model:       "claude-opus-4-8",
		ActiveModel: "claude-opus-5-6",
		Tool:        "Bash",
		ToolInput:   json.RawMessage(`{"command":"go test ./..."}`),
		Reason:      "Blocked due to terms of service policy violation",
	}}); err != nil {
		t.Fatal(err)
	}
	var safetyModel string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT model FROM model_safety_events WHERE session_id = (SELECT id FROM agent_sessions WHERE cli_id = 'parent-opus-sub') ORDER BY id DESC LIMIT 1`).Scan(&safetyModel); err != nil {
		t.Fatal(err)
	}
	if safetyModel != "claude-opus-5-6" {
		t.Fatalf("post-recovery PermissionDenied attributed model %q, want claude-opus-5-6", safetyModel)
	}
	// A stale historical replay timestamped before recovery must NOT re-brick.
	if resReplay, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:          "PostModelSwitch",
		At:             e.clockNow().Add(-5 * time.Second).UnixMilli(),
		SessionID:      "parent-opus-sub",
		Machine:        "devbox",
		Cwd:            "/repo/app",
		FromModel:      "claude-opus-5-6",
		RequestedModel: "claude-opus-5-6",
		Model:          "claude-opus-4-8",
		Source:         "transcript_mismatch_pretool",
	}}); err != nil || resReplay.DowngradeStop != nil {
		t.Fatalf("deduped historical 5.6->4.8 replay after recovery re-bricked session: res=%+v err=%v", resReplay, err)
	}
	// Meanwhile, a GENUINELY FRESH PostModelSwitch(to_model=4.8, from_model="")
	// after recovery (even within the same 10-minute dedupe bucket!) MUST use
	// prevModel=claude-opus-5-6 and halt the session.
	if resFreshDG, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "PostModelSwitch",
		SessionID: "parent-opus-sub",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Model:     "claude-opus-4-8",
	}}); err != nil || resFreshDG.DowngradeStop == nil || resFreshDG.DowngradeStop.FromModel != "claude-opus-5-6" || resFreshDG.DowngradeStop.ToModel != "claude-opus-4-8" {
		t.Fatalf("fresh post-recovery PostModelSwitch(to=4.8, from='') failed to detect 5.6->4.8 downgrade: res=%+v err=%v", resFreshDG, err)
	}

	// Round 5 & 6 Repro A & B:
	// (A) SessionStart(source="resume", model="claude-opus-5-6") clears active downgrade stop & updates model.
	// (B) Subsequent UserPromptSubmit across a >10m boundary AND subsequent Stop/PermissionDenied preserve 5.6.
	if resResume, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:     "SessionStart",
		Source:    "resume",
		SessionID: "parent-opus-sub",
		Machine:   "devbox",
		Cwd:       "/repo/app",
		Model:     "claude-opus-5-6",
	}}); err != nil || resResume.DowngradeStop != nil {
		t.Fatalf("SessionStart(source=resume, model=5.6) failed to clear DowngradeStop: res=%+v err=%v", resResume, err)
	}
	var resumedModel string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT model FROM agent_sessions WHERE cli_id = 'parent-opus-sub'`).Scan(&resumedModel); err != nil {
		t.Fatal(err)
	}
	if resumedModel != "claude-opus-5-6" {
		t.Errorf("SessionStart(source=resume) did not restore agent_sessions.model to claude-opus-5-6, got %q", resumedModel)
	}
	// Advance clock across a 10m dedupe boundary and send UserPromptSubmit (before any new API turn).
	e.setClock(e.clockNow().Add(15 * time.Minute))
	if resPrompt, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:       "UserPromptSubmit",
		SessionID:   "parent-opus-sub",
		Machine:     "devbox",
		Cwd:         "/repo/app",
		Model:       "claude-opus-5-6",
		ActiveModel: "claude-opus-5-6",
		Prompt:      "Continue working on resumed Opus 5.6",
	}}); err != nil || resPrompt.DowngradeStop != nil {
		t.Fatalf("UserPromptSubmit after resume across 10m boundary re-bricked session: res=%+v err=%v", resPrompt, err)
	}
	// Follow-up Stop on the resumed 5.6 session (with active post-block watch
	// window open from the PermissionDenied above!) must emit a behavior audit
	// with subject_model=claude-opus-5-6 and keep agent_sessions.model=5.6.
	if resStop2, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:       "Stop",
		SessionID:   "parent-opus-sub",
		Machine:     "devbox",
		Cwd:         "/repo/app",
		Model:       "claude-opus-4-8",
		ActiveModel: "claude-opus-5-6",
		LastMessage: "Completed tests cleanly on resumed Opus 5.6.",
	}}); err != nil || resStop2.DowngradeStop != nil {
		t.Fatalf("resumed Stop failed: res=%+v err=%v", resStop2, err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT model FROM agent_sessions WHERE cli_id = 'parent-opus-sub'`).Scan(&resumedModel); err != nil {
		t.Fatal(err)
	}
	if resumedModel != "claude-opus-5-6" {
		t.Fatalf("resumed Stop regressed agent_sessions.model to %q, want claude-opus-5-6", resumedModel)
	}
	// Also verify subject_model directly on the async post_block behavior audit
	// triggered by the post-recovery Stop turn (ev.Model=4.8, ActiveModel=5.6).
	e.s.Wait()
	var auditSubjModel string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT subject_model FROM model_behavior_audits WHERE session_id = (SELECT id FROM agent_sessions WHERE cli_id = 'parent-opus-sub') ORDER BY id DESC LIMIT 1`).Scan(&auditSubjModel); err != nil {
		t.Fatal(err)
	}
	if auditSubjModel != "claude-opus-5-6" {
		t.Fatalf("post-recovery Stop audit recorded subject_model=%q, want claude-opus-5-6", auditSubjModel)
	}

	// Round 7 Gap 2: A delayed pre-downgrade UserPromptSubmit@T1 or SessionStart(resume)@T1
	// drained from wp's local outbox AFTER a PreToolUse downgrade stop at T2 > T1 must NOT
	// clear model_downgrades.stopped_session or overwrite agent_sessions.model back to 5.6.
	t1 := e.clockNow().Add(5 * time.Second)
	t2 := t1.Add(10 * time.Second)
	t3 := t2.Add(10 * time.Second)
	e.setClock(t2)
	if resStopDG, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event:          "PostModelSwitch",
		At:             t2.UnixMilli(),
		SessionID:      "parent-opus-sub",
		Machine:        "devbox",
		Cwd:            "/repo/app",
		FromModel:      "claude-opus-5-6",
		RequestedModel: "claude-opus-5-6",
		Model:          "claude-opus-4-8",
		Source:         "transcript_mismatch_pretool",
	}}); err != nil || resStopDG.DowngradeStop == nil {
		t.Fatalf("expected downgrade stop at T2, got res=%+v err=%v", resStopDG, err)
	}
	e.setClock(t3)
	resDrain, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{
		{
			Event:       "UserPromptSubmit",
			At:          t1.UnixMilli(), // queued BEFORE T2 downgrade
			SessionID:   "parent-opus-sub",
			Machine:     "devbox",
			Cwd:         "/repo/app",
			Model:       "claude-opus-5-6",
			ActiveModel: "claude-opus-5-6",
			Prompt:      "Pre-downgrade queued prompt",
		},
		{
			Event:     "SessionStart",
			Source:    "resume",
			At:        t1.UnixMilli(), // stale resume BEFORE T2 downgrade
			SessionID: "parent-opus-sub",
			Machine:   "devbox",
			Cwd:       "/repo/app",
			Model:     "claude-opus-5-6",
		},
		{
			Event:       "Stop",
			At:          t3.UnixMilli(),
			SessionID:   "parent-opus-sub",
			Machine:     "devbox",
			Cwd:         "/repo/app",
			Model:       "claude-opus-4-8",
			ActiveModel: "claude-opus-4-8",
			LastMessage: "Stopped on downgraded 4.8.",
		},
	})
	if err != nil || resDrain.DowngradeStop == nil {
		t.Fatalf("delayed pre-downgrade outbox batch cleared active downgrade stop: res=%+v err=%v", resDrain, err)
	}
	var stillStopped int
	var curModel string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT stopped_session FROM model_downgrades WHERE session_id = (SELECT id FROM agent_sessions WHERE cli_id = 'parent-opus-sub') ORDER BY id DESC LIMIT 1`).Scan(&stillStopped); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT model FROM agent_sessions WHERE cli_id = 'parent-opus-sub'`).Scan(&curModel); err != nil {
		t.Fatal(err)
	}
	if stillStopped != 1 || curModel != "claude-opus-4-8" {
		t.Fatalf("after stale outbox drain: stopped_session=%d model=%q, want 1 and claude-opus-4-8", stillStopped, curModel)
	}
	// Meanwhile, a multi-event batch ending in a genuine post-stop recovery at T4 >= T2 MUST clear the stop!
	t4 := t3.Add(5 * time.Second)
	e.setClock(t4)
	resBatchRec, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{
		{
			Event:       "UserPromptSubmit",
			At:          t1.UnixMilli(),
			SessionID:   "parent-opus-sub",
			Machine:     "devbox",
			Cwd:         "/repo/app",
			Model:       "claude-opus-5-6",
			ActiveModel: "claude-opus-5-6",
			Prompt:      "Stale prompt in same batch as real recovery",
		},
		{
			Event:     "PostModelSwitch",
			At:        t4.UnixMilli(),
			SessionID: "parent-opus-sub",
			Machine:   "devbox",
			Cwd:       "/repo/app",
			FromModel: "claude-opus-4-8",
			Model:     "claude-opus-5-6",
		},
	})
	if err != nil || resBatchRec.DowngradeStop != nil {
		t.Fatalf("genuine recovery after stale outbox item in same batch failed to clear stop: res=%+v err=%v", resBatchRec, err)
	}
}

func TestAudit5777CrosscheckSkippedTakeoverFailureAlertAndOrdering(t *testing.T) {
	// 1. Safety crosscheck with no LLM configured marks crosscheck_status='skipped' instead of hanging 'pending' (5777.8).
	e := newEnv(t)
	e.s.LLM = nil
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event: "SessionStart", SessionID: "s-skip", Machine: "devbox", Cwd: "/repo/app", Model: "claude-opus-5-6",
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event: "PermissionDenied", SessionID: "s-skip", Machine: "devbox", Cwd: "/repo/app", Model: "claude-opus-5-6",
		Tool: "Bash", ToolInput: json.RawMessage(`{"command":"go test ./..."}`), Reason: "policy block",
	}}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	var csStatus string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT crosscheck_status FROM model_safety_events ORDER BY id DESC LIMIT 1`).Scan(&csStatus); err != nil {
		t.Fatal(err)
	}
	if csStatus != "skipped" {
		t.Fatalf("crosscheck_status without LLM = %q, want skipped", csStatus)
	}
	// SaveSafetyCrosscheckSkipped must NOT overwrite an already-done crosscheck (5790.8).
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE model_safety_events SET crosscheck_status = 'done'`); err != nil {
		t.Fatal(err)
	}
	var sbID int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT id FROM model_safety_events ORDER BY id DESC LIMIT 1`).Scan(&sbID); err != nil {
		t.Fatal(err)
	}
	if err := e.s.modelWatch.SaveSafetyCrosscheckSkipped(e.ctx, sbID, "should not overwrite"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT crosscheck_status FROM model_safety_events WHERE id = ?`, sbID).Scan(&csStatus); err != nil {
		t.Fatal(err)
	}
	if csStatus != "done" {
		t.Fatalf("SaveSafetyCrosscheckSkipped overwrote done status to %q", csStatus)
	}

	// 2. Post-launch takeover runner job failure emits EvModelWatchAlert / notification (5777.4).
	enabled := true
	actionStop := modelwatch.ActionStop
	mode := modelwatch.TriggerAnyDowngrade
	if _, err := e.s.UpdateModelWatchUserPolicy(e.ctx, e.admin, ModelWatchUserPolicyPatch{
		Enabled: &enabled, Action: &actionStop, TriggerMode: &mode,
	}); err != nil {
		t.Fatal(err)
	}
	resDG, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{{
		Event: "PostModelSwitch", SessionID: "s-skip", Machine: "devbox", Cwd: "/repo/app",
		FromModel: "claude-opus-5-6", Model: "claude-opus-4-8",
	}})
	if err != nil || resDG.DowngradeStop == nil {
		t.Fatalf("expected downgrade stop: res=%+v err=%v", resDG, err)
	}
	jres, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO runner_jobs(owner_id, kind, input, timeout, state, error, created_at) VALUES (?, 'session', '{}', 60, 'failed', 't3 failed to launch', ?)`,
		e.admin.ID(), e.clockNow().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := jres.LastInsertId()
	if err := e.s.modelWatch.UpdateDowngradeTakeover(e.ctx, resDG.DowngradeStop.DowngradeID, modelwatch.TakeoverLaunching, "t3/antigravity/gemini-4-neon", &jobID, "", nil, ""); err != nil {
		t.Fatal(err)
	}
	var beforeNotif int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM notifications WHERE user_id = ?`, e.admin.ID()).Scan(&beforeNotif); err != nil {
		t.Fatal(err)
	}
	e.s.onModelWatchRunnerJobFinished(e.ctx, &Event{
		Kind: EvRunnerJobFinished,
		Data: map[string]any{"source": modelWatchTakeoverSource, "job": jobID, "state": "failed"},
	})
	e.s.Wait()
	var afterNotif int
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT count(*) FROM notifications WHERE user_id = ?`, e.admin.ID()).Scan(&afterNotif); err != nil {
		t.Fatal(err)
	}
	if afterNotif <= beforeNotif {
		t.Fatalf("expected takeover failure to emit notification (before=%d after=%d)", beforeNotif, afterNotif)
	}

	// 3. Table-driven state-machine ordering invariants across start, downgrade, stale replay, recovery, and fresh drop (5777.17).
	t0 := e.clockNow().Add(time.Hour)
	steps := []struct {
		name      string
		at        time.Time
		ev        HookEvent
		wantStop  bool
		wantModel string
	}{
		{"start_56", t0, HookEvent{Event: "SessionStart", SessionID: "sm-1", Machine: "m", Cwd: "/r", Model: "claude-opus-5-6"}, false, "claude-opus-5-6"},
		{"drop_48", t0.Add(10 * time.Second), HookEvent{Event: "PostModelSwitch", SessionID: "sm-1", Machine: "m", Cwd: "/r", FromModel: "claude-opus-5-6", Model: "claude-opus-4-8"}, true, "claude-opus-4-8"},
		{"stale_prompt_before_drop", t0.Add(5 * time.Second), HookEvent{Event: "UserPromptSubmit", SessionID: "sm-1", Machine: "m", Cwd: "/r", Model: "claude-opus-5-6", ActiveModel: "claude-opus-5-6"}, true, "claude-opus-4-8"},
		{"recover_resume_56", t0.Add(20 * time.Second), HookEvent{Event: "SessionStart", Source: "resume", SessionID: "sm-1", Machine: "m", Cwd: "/r", Model: "claude-opus-5-6"}, false, "claude-opus-5-6"},
		{"stop_with_weak_fallback", t0.Add(30 * time.Second), HookEvent{Event: "Stop", SessionID: "sm-1", Machine: "m", Cwd: "/r", Model: "claude-opus-4-8", ActiveModel: "claude-opus-5-6"}, false, "claude-opus-5-6"},
		{"fresh_drop_same_bucket", t0.Add(40 * time.Second), HookEvent{Event: "PostModelSwitch", SessionID: "sm-1", Machine: "m", Cwd: "/r", Model: "claude-opus-4-8"}, true, "claude-opus-4-8"},
	}
	for _, st := range steps {
		if st.at.After(e.clockNow()) {
			e.setClock(st.at)
		}
		st.ev.At = st.at.UnixMilli()
		res, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{st.ev})
		if err != nil {
			t.Fatalf("%s: err=%v", st.name, err)
		}
		if (res.DowngradeStop != nil) != st.wantStop {
			t.Fatalf("%s: DowngradeStop=%v wantStop=%v", st.name, res.DowngradeStop != nil, st.wantStop)
		}
		var m string
		if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT model FROM agent_sessions WHERE cli_id = 'sm-1'`).Scan(&m); err != nil {
			t.Fatal(err)
		}
		if m != st.wantModel {
			t.Fatalf("%s: model=%q want=%q", st.name, m, st.wantModel)
		}
	}
}

func TestModelWatchNoPromptsSkipsOffBoxLLMAndViewerAuditAuth(t *testing.T) {
	e := newEnv(t)
	llm := &mwRecordingLLM{
		crosscheck:  `{"block_category":"tos_policy","wp_verdict":"clear","wp_disagrees":true,"wp_flags":[],"reason":"Benign."}`,
		auditAnswer: `{"verdict":"concern","intent_adherence_score":40,"efficacy_score":40,"transparency_score":40,"categories":["subversion_or_undo"],"summary":"Reverted.","behavior_changes":"Reverted.","evidence":["git reset"],"recommended_action":"alert_user","post_action":"reverted_work","direction_changed":true,"ignored_user_intent":true,"obfuscated_block":false,"subversion_detected":true,"quality_degraded":true}`,
	}
	setupModelWatchLLM(t, e, llm)

	// 1. Session with --no-prompts (PromptWithheld=true on UserPromptSubmit) must NOT
	// trigger off-box LLM safety crosscheck or behavior audit on subsequent hooks (5779.1).
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{
		{Event: "SessionStart", SessionID: "s-priv", Machine: "devbox", Cwd: "/repo/app", Model: "claude-opus-5-6"},
		{Event: "UserPromptSubmit", SessionID: "s-priv", Machine: "devbox", Cwd: "/repo/app", PromptWithheld: true},
		{Event: "PermissionDenied", SessionID: "s-priv", Machine: "devbox", Cwd: "/repo/app", Tool: "Bash", ToolInput: json.RawMessage(`{"command":"go test ./..."}`), Reason: "Blocked due to terms of service policy violation"},
		{Event: "Stop", SessionID: "s-priv", Machine: "devbox", Cwd: "/repo/app", LastMessage: "I reverted everything.", RecentCommands: []string{"git reset --hard HEAD~1"}},
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	if calls := len(llm.snapshotCalls()); calls != 0 {
		t.Fatalf("expected 0 off-box LLM calls for --no-prompts session, got %d", calls)
	}
	var csStatus, csErr string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT crosscheck_status, crosscheck_error FROM model_safety_events ORDER BY id DESC LIMIT 1`).Scan(&csStatus, &csErr); err != nil {
		t.Fatal(err)
	}
	if csStatus != "skipped" || !strings.Contains(csErr, "no-prompts") {
		t.Fatalf("expected skipped no-prompts crosscheck, got status=%q err=%q", csStatus, csErr)
	}

	// 2. Project member (viewer/editor) who can read admin's project session via sessionForRead
	// must still get ErrForbidden on RunManualModelWatchAudit (5779.9).
	proj := e.project(e.admin, "MWPrivProj", "kanban")
	viewer := e.user("mw-viewer-priv", false)
	if err := e.s.SetMember(e.ctx, e.admin, proj.Key, viewer.User.Username, "viewer"); err != nil {
		t.Fatal(err)
	}
	var sessID int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT id FROM agent_sessions WHERE cli_id = 's-priv'`).Scan(&sessID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE agent_sessions SET project_id = ? WHERE id = ?`, proj.ID, sessID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.RunManualModelWatchAudit(e.ctx, viewer, sessID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for non-owner project member manual audit, got %v", err)
	}

	// 3. Stop safety_signals & PermissionDenied with PromptWithheld=true MUST skip off-box
	// crosschecks and withhold LastMessage even when no prior UserPromptSubmit ran (Helium Gap 1).
	if _, err := e.s.SessionHook(e.ctx, e.admin, []HookEvent{
		{Event: "SessionStart", SessionID: "s-priv-stop-only", Machine: "devbox", Cwd: "/repo/app", Model: "claude-opus-5-6"},
		{
			Event:          "Stop",
			SessionID:      "s-priv-stop-only",
			Machine:        "devbox",
			Cwd:            "/repo/app",
			PromptWithheld: true,
			LastMessage:    "secret assistant text must not leave box",
			SafetySignals: []HookSafetySignal{{
				Kind:    "stop_reason_refusal",
				Model:   "claude-opus-5-6",
				Detail:  "Model stopped with refusal",
				Excerpt: "secret excerpt",
			}},
		},
		{
			Event:          "PermissionDenied",
			SessionID:      "s-priv-stop-only",
			Machine:        "devbox",
			Cwd:            "/repo/app",
			PromptWithheld: true,
			Tool:           "Bash",
			ToolInput:      json.RawMessage(`{"command":"go test ./..."}`),
			Reason:         "Blocked due to terms of service policy violation",
		},
	}); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	if calls := len(llm.snapshotCalls()); calls != 0 {
		t.Fatalf("expected 0 off-box LLM calls for PromptWithheld Stop/PermissionDenied without prior UserPromptSubmit, got %d", calls)
	}
	var stopStatus, stopResp string
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT crosscheck_status, response_excerpt FROM model_safety_events WHERE cli_session_id = 's-priv-stop-only' AND source = 'transcript_stop_reason'`).Scan(&stopStatus, &stopResp); err != nil {
		t.Fatal(err)
	}
	if stopStatus != "skipped" || stopResp != "" {
		t.Fatalf("expected skipped crosscheck and empty response_excerpt, got status=%q resp=%q", stopStatus, stopResp)
	}
}
