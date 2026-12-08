package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
)

func writeAgyTranscript(t *testing.T, appData, convID string, models ...string) string {
	t.Helper()
	dir := filepath.Join(appData, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString(`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"check audit"}` + "\n")
	for i, m := range models {
		line, _ := json.Marshal(map[string]any{
			"step_index":    i + 1,
			"source":        "MODEL",
			"type":          "PLANNER_RESPONSE",
			"status":        "DONE",
			"model":         m,
			"input_tokens":  1000,
			"output_tokens": 100,
		})
		b.Write(line)
		b.WriteByte('\n')
	}
	p := filepath.Join(dir, "transcript.jsonl")
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestAntigravityCLIAuditRejectionReportsModelAndEnforcesRank is the end-to-end
// behavioral regression test for WP-2228: an Antigravity / T3 Code session
// whose hooks reported its model is ranked against the finding's finder model,
// and the model wp reads from the local transcript (X-Waypoint-Model) can only
// lower that rank. A session only the CLI headers registered has no model
// Waypoint trusts, however strong the header's claim (WP-2036, WP:R-569).
func TestAntigravityCLIAuditRejectionReportsModelAndEnforcesRank(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	ctx := context.Background()
	e.svc.Forges = &openForge{}
	kind, base, token := "forgejo", "https://git.example.com", "tok"
	f, err := e.svc.CreateForge(ctx, core.SystemActor(), core.ForgeInput{Kind: &kind, BaseURL: &base, Token: &token})
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("Waypoint")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddProjectRepo(ctx, me, p.Key, f.ID, "robin/waypoint", false); err != nil {
		t.Fatal(err)
	}
	box, err := e.svc.RegisterRunner(ctx, me, core.RunnerRegistration{Name: "box", AllowedDirs: []string{t.TempDir()},
		CLIs: []core.RunnerCLI{{Name: "cursor"}}, Features: []string{core.FeatureAudit}})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()

	dir := gitRepo(t, "git@git.example.com:robin/waypoint.git")
	sh(t, dir, "checkout", "-q", "-b", "cache-fix")
	sh(t, dir, "commit", "-q", "--allow-empty", "-m", "first")

	_ = e.wp("audit", "-m", "Look at the cache.")
	e.svc.Wait()
	zero := 0.0
	w, err := e.svc.RunnerPoll(ctx, me, core.RunnerPoll{Runner: box.ID, Wait: &zero})
	if err != nil || w.Job == nil {
		t.Fatalf("poll: %v %+v", err, w)
	}
	res, _ := json.Marshal(map[string]any{"answer": "(structured)", "structured": map[string]any{"summary": "Problems.", "findings": []any{
		map[string]any{"title": "Finding 1", "path": "cache.go", "line": 41, "severity": "high", "problem": "p1"},
		map[string]any{"title": "Finding 2", "path": "cache.go", "line": 50, "severity": "high", "problem": "p2"},
		map[string]any{"title": "Finding 3", "path": "cache.go", "line": 60, "severity": "high", "problem": "p3"},
	}}})
	if _, err := e.svc.FinishRunnerJob(ctx, me, w.Job.ID, core.RunnerFinish{State: "done", Result: res}); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	e.svc.Wait()

	appData := t.TempDir()
	t.Setenv("WAYPOINT_MACHINE", "devbox")
	t.Setenv("ANTIGRAVITY_AGENT", "1")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appData)
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")

	hookStart := func(conv, model string) {
		t.Helper()
		if _, err := e.svc.SessionHook(ctx, me, []core.HookEvent{{Event: "SessionStart", SessionID: conv, Machine: "devbox", CLI: "antigravity", Model: model}}); err != nil {
			t.Fatal(err)
		}
	}

	// 0. A session no hook started can't claim a model through the header,
	// even with a transcript naming a strong one.
	headerConv := "00000000-0000-4000-8000-000000000000"
	writeAgyTranscript(t, appData, headerConv, "gemini-4-neon-high")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", headerConv)
	out, code := e.run("audit", "mark", "1.1", "rejected", "-m", "false positive", "--evidence", "cache.go:41 drops old keys")
	if code == 0 || !strings.Contains(out, "doesn't know which model") {
		t.Fatalf("header-only session should be refused (%d):\n%s", code, out)
	}

	// 1. Strong Antigravity session (gemini-4-neon-high) rejects cursor/grok-4.7-high finding.
	neonConv := "11111111-1111-4111-8111-111111111111"
	writeAgyTranscript(t, appData, neonConv, "gemini-4-neon-high")
	hookStart(neonConv, "gemini-4-neon-high")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", neonConv)

	out, code = e.run("audit", "mark", "1.1", "rejected", "-m", "false positive", "--evidence", "cache.go:41 drops old keys")
	if code != 0 || !strings.Contains(out, "Marked 1.1 rejected") {
		t.Fatalf("gemini-4-neon-high reject failed (%d):\n%s", code, out)
	}
	sess, err := e.svc.CurrentAgentSession(ctx, me, neonConv, "devbox")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Model != "gemini-4-neon-high" {
		t.Errorf("agent_sessions.model = %q, want gemini-4-neon-high", sess.Model)
	}
	audit, err := e.svc.GetAudit(ctx, me, 1)
	if err != nil {
		t.Fatal(err)
	}
	if f := audit.Findings[0]; f.DecidedModel != "gemini-4-neon-high" || f.DecidedEffort != "high" {
		t.Errorf("decided = (%q, %q), want (gemini-4-neon-high, high)", f.DecidedModel, f.DecidedEffort)
	}

	// 2. Weak Antigravity session (gemini-3.8-flash-medium) is refused against cursor/grok-4.7-high.
	flashConv := "22222222-2222-4222-8222-222222222222"
	writeAgyTranscript(t, appData, flashConv, "gemini-3.8-flash-medium")
	hookStart(flashConv, "gemini-3.8-flash-medium")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", flashConv)

	out, code = e.run("audit", "mark", "1.2", "rejected", "-m", "false positive", "--evidence", "cache.go:50")
	if code == 0 || !strings.Contains(out, "gemini-flash 3.8 (medium) can't reject") {
		t.Fatalf("gemini-3.8-flash-medium should be refused (%d):\n%s", code, out)
	}

	// 3. Mixed transcript (started on flash, switched to neon) reports the weaker
	// model, which lowers the hook's neon so switching can't bypass R-569.
	mixedConv := "33333333-3333-4333-8333-333333333333"
	writeAgyTranscript(t, appData, mixedConv, "gemini-3.8-flash-medium", "gemini-4-neon-high")
	hookStart(mixedConv, "gemini-4-neon-high")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", mixedConv)

	out, code = e.run("audit", "mark", "1.3", "rejected", "-m", "false positive", "--evidence", "cache.go:60")
	if code == 0 || !strings.Contains(out, "gemini-flash 3.8 (medium) can't reject") {
		t.Fatalf("mixed flash->neon session should be held to flash (%d):\n%s", code, out)
	}
}

func TestAntigravityHooksRecordModelFromPreInvocationAndTranscript(t *testing.T) {
	e := newEnv(t)
	me := e.runnerUser("robin")
	ctx := context.Background()
	t.Setenv("WAYPOINT_MACHINE", "devbox")
	t.Setenv("WAYPOINT_NO_HOOK_REFRESH", "1")
	appData := t.TempDir()
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", appData)
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")

	newC := func() *cli {
		c, err := newCLI(io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	cwd := t.TempDir()

	// Case A: SessionStart has modelName="auto", PreInvocation carries concrete modelName.
	convA := "44444444-4444-4444-8444-444444444444"
	runHarnessHook(t, newC(), "antigravity", harness.KindEvent, map[string]any{
		"conversationId": convA,
		"cwd":            cwd,
		"modelName":      "auto",
		"hookEventName":  "SessionStart",
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindPreInvocation, map[string]any{
		"conversationId":  convA,
		"cwd":             cwd,
		"modelName":       "gemini-4-neon-high",
		"hookEventName":   "PreInvocation",
		"lastUserInput":   "inspect audit 1",
		"invocationNum":   1,
		"initialNumSteps": 1,
	}, false)

	sessA, err := e.svc.CurrentAgentSession(ctx, me, convA, "devbox")
	if err != nil {
		t.Fatal(err)
	}
	if sessA.Model != "gemini-4-neon-high" {
		t.Fatalf("Case A agent_sessions.model = %q, want gemini-4-neon-high", sessA.Model)
	}
	obsA, err := e.svc.SessionObserved(ctx, me, sessA.ID)
	if err != nil {
		t.Fatal(err)
	}
	sawEff := false
	for _, o := range obsA {
		if o.Kind == "effort" && o.Value == "high" {
			sawEff = true
		}
	}
	if !sawEff {
		t.Fatalf("Case A session_observed missing effort=high: %+v", obsA)
	}

	// Case B: SessionStart and PreInvocation both have "auto"; Stop falls back to transcript.jsonl.
	convB := "55555555-5555-4555-8555-555555555555"
	tp := writeAgyTranscript(t, appData, convB, "gemini-4-carbon-medium")
	runHarnessHook(t, newC(), "antigravity", harness.KindEvent, map[string]any{
		"conversationId": convB,
		"cwd":            cwd,
		"modelName":      "auto",
		"hookEventName":  "SessionStart",
	}, false)
	runHarnessHook(t, newC(), "antigravity", harness.KindStop, map[string]any{
		"conversationId": convB,
		"cwd":            cwd,
		"modelName":      "auto",
		"transcriptPath": tp,
		"hookEventName":  "Stop",
	}, false)

	sessB, err := e.svc.CurrentAgentSession(ctx, me, convB, "devbox")
	if err != nil {
		t.Fatal(err)
	}
	if sessB.Model != "gemini-4-carbon-medium" {
		t.Fatalf("Case B agent_sessions.model = %q, want gemini-4-carbon-medium", sessB.Model)
	}
}

func TestCodexTranscriptModelAndEffortExtraction(t *testing.T) {
	home := t.TempDir()
	codexDir := filepath.Join(home, ".codex", "sessions", "2026", "12", "08")
	if err := os.MkdirAll(codexDir, 0o750); err != nil {
		t.Fatal(err)
	}
	threadID := "019ab123-4567-7890-abcd-ef0123456789"
	path := filepath.Join(codexDir, "rollout-2026-12-08-"+threadID+".jsonl")
	content := `{"type":"session_meta","payload":{"id":"` + threadID + `"}}` + "\n" +
		`{"type":"turn_context","payload":{"model":"gpt-5.2-codex","effort":"high"}}` + "\n" +
		`{"type":"turn_context","payload":{"model":"gpt-5.2-codex","effort":"low"}}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	oldHome := harnessHomeFn
	harnessHomeFn = func() (string, error) { return home, nil }
	t.Cleanup(func() { harnessHomeFn = oldHome })
	t.Setenv("CODEX_HOME", "")

	m, eff := harnessSessionModel("codex", threadID, "")
	if m != "gpt-5.2-codex" || eff != "low" {
		t.Fatalf("codex harnessSessionModel = (%q, %q), want (gpt-5.2-codex, low)", m, eff)
	}
}
