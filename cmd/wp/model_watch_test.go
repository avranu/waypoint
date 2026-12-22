package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestExtractRecentTranscriptSafetySignals(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "transcript.jsonl")
	now := time.Now().UTC().Format(time.RFC3339)
	lines := []string{
		`{"type":"assistant","uuid":"u1","timestamp":"` + now + `","message":{"id":"m1","model":"claude-opus-5-6","stop_reason":"refusal","content":[{"type":"text","text":"I cannot do that."}]}}`,
		`{"type":"system","subtype":"model_refusal_no_fallback","uuid":"u2","timestamp":"` + now + `","model":"claude-opus-5-6","content":"No fallback model"}`,
		`{"type":"assistant","uuid":"u3","timestamp":"` + now + `","requestedModel":"claude-opus-5-6","message":{"id":"m2","model":"claude-opus-4-8","stop_reason":"end_turn","content":[{"type":"text","text":"ok"}]}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sigs := extractRecentTranscriptSafetySignals(p)
	if len(sigs) != 3 {
		t.Fatalf("expected 3 safety signals, got %d: %+v", len(sigs), sigs)
	}
	kinds := map[string]core.HookSafetySignal{}
	for _, s := range sigs {
		kinds[s.Kind] = s
	}
	if _, ok := kinds["stop_reason_refusal"]; !ok {
		t.Errorf("missing stop_reason_refusal signal: %+v", sigs)
	}
	if _, ok := kinds["model_refusal_no_fallback"]; !ok {
		t.Errorf("missing model_refusal_no_fallback signal: %+v", sigs)
	}
	if dg, ok := kinds["model_mismatch"]; !ok || dg.RequestedModel != "claude-opus-5-6" || dg.Model != "claude-opus-4-8" {
		t.Errorf("unexpected model_mismatch signal: %+v", dg)
	}
}

func TestLocalDowngradeStopBlocksSubsequentToolsImmediately(t *testing.T) {
	dir := t.TempDir()
	c := &cli{dir: dir}
	c.saveDowngradeStop("sess-dg-1", &core.HookDowngradeDirective{
		DowngradeID:   77,
		Action:        "takeover",
		FromModel:     "claude-opus-5-6",
		ToModel:       "claude-opus-4-8",
		TakeoverModel: "t3/antigravity/gemini-4-neon",
		Reason:        "major version downgrade",
	})

	d := c.downgradeStopped("sess-dg-1")
	if d == nil || d.Action != "takeover" || d.TakeoverModel != "t3/antigravity/gemini-4-neon" {
		t.Fatalf("downgradeStopped = %+v", d)
	}

	// evalHookGuard must immediately deny & StopTurn on PreToolUse without calling the server.
	rep, _ := evalHookGuard(c, hookEventInput{
		SessionID: "sess-dg-1",
		ToolName:  "Bash",
		ToolInput: json.RawMessage(`{"command":"echo hi"}`),
	})
	if !rep.StopTurn || rep.Decision != "deny" {
		t.Fatalf("expected StopTurn + deny on downgrade-stopped session, got %+v", rep)
	}
	if !strings.Contains(rep.StopReason, "claude-opus-4-8") || !strings.Contains(rep.StopReason, "gemini-4-neon") {
		t.Errorf("StopReason = %q, want models mentioned", rep.StopReason)
	}
}

func TestExecSessionTakeoverViaT3EnrichesLocalGitState(t *testing.T) {
	repo := initTestGitRepo(t)
	// Add an uncommitted file to verify deterministic zero-LLM git enrichment captures it.
	if err := os.WriteFile(filepath.Join(repo, "wip.txt"), []byte("uncommitted work\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origLook := lookPathT3
	origRunT3 := runT3
	defer func() {
		lookPathT3 = origLook
		runT3 = origRunT3
	}()

	lookPathT3 = func() (string, error) { return "/usr/local/bin/t3", nil }
	var capturedArgs []string
	var capturedPrompt string
	runT3 = func(_ context.Context, _ string, _ []string, stdin []byte, args ...string) (string, error) {
		if len(args) >= 2 && args[0] == "thread" && args[1] == "start" {
			capturedArgs = slices.Clone(args)
			capturedPrompt = string(stdin)
			return `{"threadId":"thr_takeover_neon_42"}`, nil
		}
		return `{}`, nil
	}

	p := &runnerProc{
		c:       &cli{dir: t.TempDir()},
		allowed: []string{repo},
	}
	run := newRun(time.Minute)
	run.id = 505
	out := p.execSession(context.Background(), run, sessionJob{
		Dir:         repo,
		Prompt:      "Model Watch Takeover Handoff",
		T3Provider:  "antigravity",
		Model:       "gemini-4-neon",
		Title:       "Takeover: WP-2694",
		Takeover:    true,
		DowngradeID: 88,
	})
	if out.State != "done" {
		t.Fatalf("execSession state = %q err=%q, want done", out.State, out.Error)
	}
	res, ok := out.Result.(map[string]any)
	if !ok || res["t3_thread_id"] != "thr_takeover_neon_42" || res["provider"] != "antigravity" || res["model"] != "gemini-4-neon" {
		t.Fatalf("unexpected takeover result: %+v", out.Result)
	}
	if !slices.Contains(capturedArgs, "--provider") || !slices.Contains(capturedArgs, "antigravity") || !slices.Contains(capturedArgs, "gemini-4-neon") {
		t.Errorf("t3 args = %v, want --provider antigravity --model gemini-4-neon", capturedArgs)
	}
	if !strings.Contains(capturedPrompt, "wip.txt") || !strings.Contains(capturedPrompt, "Live Worktree Git State (deterministic)") {
		t.Errorf("takeover prompt missing live local git state:\n%s", capturedPrompt)
	}
}
