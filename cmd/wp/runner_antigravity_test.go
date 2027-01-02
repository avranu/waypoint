package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestAntigravityDriver(t *testing.T) {
	work := filepath.Join(t.TempDir(), "job1-work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	old := agyReadGuard
	t.Cleanup(func() { agyReadGuard = old })
	agyReadGuard = func() error { return nil }
	schema := `{"type":"object","properties":{"ok":{"type":"boolean"}}}`
	d, err := antigravityDriver(agentJob{
		CLI:        "antigravity",
		Model:      "gemini-4-neon-high",
		Effort:     "medium",
		Permission: "read",
		JSONSchema: schema,
	}, "-leading-dash prompt", work)
	if err != nil {
		t.Fatalf("antigravityDriver: %v", err)
	}
	if !slices.Contains(d.args, "--output-format") || !slices.Contains(d.args, "stream-json") {
		t.Errorf("args missing stream-json: %v", d.args)
	}
	if !slices.Contains(d.args, "--model") || !slices.Contains(d.args, "gemini-4-neon-high") {
		t.Errorf("args missing model: %v", d.args)
	}
	if !slices.Contains(d.args, "--effort") || !slices.Contains(d.args, "medium") {
		t.Errorf("args missing effort: %v", d.args)
	}
	if !slices.Contains(d.args, "--mode") || !slices.Contains(d.args, "plan") || !slices.Contains(d.args, "--sandbox") {
		t.Errorf("read mode args: %v", d.args)
	}
	// The prompt goes in on stdin, never in the arguments every user can read.
	for _, a := range d.args {
		if strings.Contains(a, "leading-dash") {
			t.Errorf("prompt in the arguments: %v", d.args)
		}
	}
	if !slices.Contains(d.args, "--input-format") {
		t.Errorf("args missing --input-format: %v", d.args)
	}
	var msg struct {
		Event   string `json:"event"`
		Message struct{ Role, Content string }
	}
	if err := json.Unmarshal([]byte(d.stdin), &msg); err != nil || msg.Event != "user" || msg.Message.Role != "user" || msg.Message.Content != "-leading-dash prompt" || !strings.HasSuffix(d.stdin, "\n") {
		t.Errorf("stdin = %q (%v)", d.stdin, err)
	}
	out := newLogSink()
	lines := []string{
		`{"event":"init","conversation_id":"conv-agy-1","init":{"model":"gemini-4-neon-high"}}`,
		`{"event":"step_update","step_update":{"conversation_id":"conv-agy-1","step_index":1,"state":"ACTIVE","step_type":"agent_response","text_delta":"{\"ok\":true}"}}`,
		`{"event":"result","result":{"conversation_id":"conv-agy-1","status":"SUCCESS","response":"{\"ok\":true}\n","structured_output":{"ok":true},"usage":{"input_tokens":1000,"output_tokens":20,"thinking_tokens":30,"cache_read_tokens":500}}}`,
	}
	for _, l := range lines {
		d.line([]byte(l), out)
	}
	if d.sessionID != "conv-agy-1" {
		t.Errorf("sessionID = %q", d.sessionID)
	}
	ans, structured, tok, err := d.finish(nil)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if strings.TrimSpace(ans) != `{"ok":true}` {
		t.Errorf("answer = %q", ans)
	}
	var got struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(structured, &got); err != nil || !got.OK {
		t.Errorf("structured = %s (%v)", structured, err)
	}
	if tok.Input != 1000 || tok.Output != 50 || tok.CacheRead != 500 {
		t.Errorf("tokens = %+v", tok)
	}
}

func TestAntigravityDriverErrorAndSizeLimit(t *testing.T) {
	work := filepath.Join(t.TempDir(), "job2-work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if d, err := antigravityDriver(agentJob{CLI: "antigravity"}, strings.Repeat("a", 101<<10), work); err != nil || len(d.stdin) < 101<<10 {
		t.Errorf("a long prompt goes in on stdin: %v", err)
	}
	d, err := antigravityDriver(agentJob{CLI: "antigravity", Permission: "edit_run"}, "hi", work)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(d.args, "auto") {
		t.Errorf("edit_run should use --mode auto: %v", d.args)
	}
	out := newLogSink()
	d.line([]byte(`{"event":"result","result":{"status":"ERROR","error":"quota exceeded"}}`), out)
	if _, _, _, err := d.finish(nil); err == nil || !strings.Contains(err.Error(), "quota exceeded") {
		t.Errorf("expected error with quota exceeded, got %v", err)
	}

	// Partial text_delta without a final result event must fail rather than report success.
	d2, err := antigravityDriver(agentJob{CLI: "antigravity", Permission: "edit"}, "hi", work)
	if err != nil {
		t.Fatal(err)
	}
	d2.line([]byte(`{"event":"step_update","step_update":{"step_index":1,"state":"ACTIVE","text_delta":"partial output"}}`), out)
	if _, _, _, err := d2.finish(nil); err == nil {
		t.Errorf("expected error when agy exits without a result event")
	}
}

// WP-2566 / WP-2617: repeated JSON blocks or prose braces still produce a
// schema-matching structured answer from the last complete object.
func TestAntigravityDriverRepeatedAnswer(t *testing.T) {
	work := filepath.Join(t.TempDir(), "job3-work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	old := agyReadGuard
	t.Cleanup(func() { agyReadGuard = old })
	agyReadGuard = func() error { return nil }
	d, err := antigravityDriver(agentJob{CLI: "antigravity", Permission: "read", JSONSchema: `{"type":"object","required":["summary","findings"]}`}, "hi", work)
	if err != nil {
		t.Fatal(err)
	}
	resp := "{\"findings\":[],\"summary\":\"first\"} ```json { \"summary\": \"second\", \"findings\": [] } ``` Blocked: finish denied. ```json { \"summary\": \"last\", \"findings\": [] } ```"
	line, _ := json.Marshal(map[string]any{"event": "result", "result": map[string]any{"conversation_id": "c", "status": "SUCCESS", "response": resp, "structured_output": nil}})
	d.line(line, newLogSink())
	_, structured, _, err := d.finish(nil)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Summary  string `json:"summary"`
		Findings []any  `json:"findings"`
	}
	if err := json.Unmarshal(structured, &got); err != nil || got.Summary != "last" {
		t.Errorf("structured = %s (%v), want the last object", structured, err)
	}
	for resp, want := range map[string]string{
		"{\"findings\":[],\"summary\":\"whole\"} then {\"summary\":\"tail\"}": "whole",
		"{\"findings\":[]} then {\"summary\":\"tail\"}":                       "",
	} {
		line, _ := json.Marshal(map[string]any{"event": "result", "result": map[string]any{"status": "SUCCESS", "response": resp}})
		d.line(line, newLogSink())
		_, structured, _, err := d.finish(nil)
		got.Summary = ""
		if err != nil || (want == "") != (structured == nil) || (structured != nil && (json.Unmarshal(structured, &got) != nil || got.Summary != want)) {
			t.Errorf("%s: structured = %s (%v), want summary %q", resp, structured, err, want)
		}
	}
}

func TestAntigravityDriverResumeAndSlashCommandStripping(t *testing.T) {
	work := filepath.Join(t.TempDir(), "job4-work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	old := agyReadGuard
	t.Cleanup(func() {
		agyReadGuard = old
	})
	agyReadGuard = func() error { return nil }

	pSupported := &runnerProc{clis: []runnerCLI{{Name: "antigravity", disableSlash: true, disableSlashKnown: true}}}
	pOld := &runnerProc{clis: []runnerCLI{{Name: "antigravity", disableSlash: false, disableSlashKnown: true}}}

	// Read-only resumes cleanly with --resume, seeds sessionID from ResumeSession,
	// and keeps --mode plan intact (no --disable-slash-commands, which disables --mode plan in agy).
	readIn := agentJob{CLI: "antigravity", Permission: "read", ResumeSession: "conv-agy-99"}
	dRead, err := pSupported.buildDriver(context.Background(), readIn, "follow-up", work)
	if err != nil {
		t.Fatalf("buildDriver read resume: %v", err)
	}
	if dRead.sessionID != "conv-agy-99" {
		t.Errorf("read driver initial sessionID = %q, want %q", dRead.sessionID, "conv-agy-99")
	}
	rIdx := slices.Index(dRead.args, "--resume")
	if rIdx < 0 || rIdx+1 >= len(dRead.args) || dRead.args[rIdx+1] != "conv-agy-99" {
		t.Errorf("read args missing --resume conv-agy-99: %v", dRead.args)
	}
	if slices.Contains(dRead.args, "--disable-slash-commands") {
		t.Errorf("read --mode plan must not pass --disable-slash-commands: %v", dRead.args)
	}

	// Subagent step_update events (both nested step_update.conversation_id and
	// top-level conversation_id on step_update) must not clobber the root sessionID.
	dRead.line([]byte(`{"event":"init","conversation_id":"root-conv-1"}`), newLogSink())
	dRead.line([]byte(`{"event":"step_update","conversation_id":"subagent-top-9","step_update":{"conversation_id":"subagent-conv-9","step_index":1,"step_type":"agent_response","text_delta":"hi"}}`), newLogSink())
	if dRead.sessionID != "root-conv-1" {
		t.Errorf("subagent step_update clobbered root sessionID: got %q, want %q", dRead.sessionID, "root-conv-1")
	}

	// Option-like ResumeSession must be rejected.
	if _, err := antigravityDriver(agentJob{CLI: "antigravity", Permission: "read", ResumeSession: "--danger"}, "hi", work); err == nil {
		t.Error("expected error for option-like ResumeSession")
	}

	// Non-plan edit_run ignores ResumeSession and passes --disable-slash-commands when probed supported.
	editIn := agentJob{CLI: "antigravity", Permission: "edit_run", ResumeSession: "conv-agy-99"}
	dEdit, err := pSupported.buildDriver(context.Background(), editIn, "fix", work)
	if err != nil {
		t.Fatalf("buildDriver edit_run: %v", err)
	}
	if slices.Contains(dEdit.args, "--resume") {
		t.Errorf("non-read-only antigravity must ignore ResumeSession: %v", dEdit.args)
	}
	if !slices.Contains(dEdit.args, "--disable-slash-commands") {
		t.Errorf("non-plan antigravity should pass --disable-slash-commands when supported: %v", dEdit.args)
	}

	// When the installed agy binary predates --disable-slash-commands, omit it.
	dOld, err := pOld.buildDriver(context.Background(), agentJob{CLI: "antigravity", Permission: "edit_run"}, "fix", work)
	if err != nil {
		t.Fatalf("buildDriver old agy: %v", err)
	}
	if slices.Contains(dOld.args, "--disable-slash-commands") {
		t.Errorf("must omit --disable-slash-commands when agy probe reports unsupported: %v", dOld.args)
	}
}

// WP-2840: agy reporting status=SUCCESS with empty/whitespace response and no
// structured_output must fail with an answer-missing error (preserving tokens)
// rather than succeeding with an empty answer.
func TestAntigravityDriverEmptyResultFails(t *testing.T) {
	work := filepath.Join(t.TempDir(), "job4-work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	old := agyReadGuard
	t.Cleanup(func() { agyReadGuard = old })
	agyReadGuard = func() error { return nil }
	schema := `{"type":"object","required":["summary"],"properties":{"summary":{"type":"string"}}}`

	for _, tc := range []struct {
		name string
		line string
	}{
		{
			name: "empty_response_null_structured",
			line: `{"event":"result","result":{"conversation_id":"conv-1","status":"SUCCESS","response":"","structured_output":null,"usage":{"input_tokens":120,"output_tokens":5,"thinking_tokens":10,"cache_read_tokens":40}}}`,
		},
		{
			name: "whitespace_response_missing_structured",
			line: `{"event":"result","result":{"conversation_id":"conv-2","status":"SUCCESS","response":"  \n\t ","usage":{"input_tokens":120,"output_tokens":5,"thinking_tokens":10,"cache_read_tokens":40}}}`,
		},
		{
			name: "whitespace_json_string_structured",
			line: `{"event":"result","result":{"conversation_id":"conv-2b","status":"SUCCESS","response":"","structured_output":" \n\t ","usage":{"input_tokens":120,"output_tokens":5,"thinking_tokens":10,"cache_read_tokens":40}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := antigravityDriver(agentJob{
				CLI:        "antigravity",
				Model:      "gemini-4-neon",
				Permission: "read",
				JSONSchema: schema,
			}, "hi", work)
			if err != nil {
				t.Fatal(err)
			}
			d.line([]byte(tc.line), newLogSink())
			_, structured, tok, err := d.finish(nil)
			if err == nil || !strings.Contains(err.Error(), "ended without an answer") {
				t.Fatalf("finish err = %v (structured=%s), want ended without an answer", err, structured)
			}
			if tok.Input != 120 || tok.Output != 15 || tok.CacheRead != 40 {
				t.Errorf("tokens = %+v, want preserved usage", tok)
			}
		})
	}

	// Whitespace-only JSON string structured_output must not block text JSON extraction.
	dFallback, err := antigravityDriver(agentJob{
		CLI:        "antigravity",
		Model:      "gemini-4-neon",
		Permission: "read",
		JSONSchema: schema,
	}, "hi", work)
	if err != nil {
		t.Fatal(err)
	}
	dFallback.line([]byte(`{"event":"result","result":{"conversation_id":"conv-2c","status":"SUCCESS","response":"{\"summary\":\"from-text\"}","structured_output":" \n ","usage":{"input_tokens":50,"output_tokens":8}}}`), newLogSink())
	_, structuredFB, _, err := dFallback.finish(nil)
	if err != nil || string(structuredFB) != `{"summary":"from-text"}` {
		t.Fatalf("whitespace structured_output text fallback: structured=%s err=%v, want {\"summary\":\"from-text\"}", structuredFB, err)
	}

	// Empty response text with populated structured_output must still succeed.
	d, err := antigravityDriver(agentJob{
		CLI:        "antigravity",
		Model:      "gemini-4-neon",
		Permission: "read",
		JSONSchema: schema,
	}, "hi", work)
	if err != nil {
		t.Fatal(err)
	}
	d.line([]byte(`{"event":"result","result":{"conversation_id":"conv-3","status":"SUCCESS","response":"","structured_output":{"summary":"ok"},"usage":{"input_tokens":50,"output_tokens":8}}}`), newLogSink())
	_, structured, _, err := d.finish(nil)
	if err != nil || string(structured) != `{"summary":"ok"}` {
		t.Fatalf("structured-only result: structured=%s err=%v, want {\"summary\":\"ok\"}", structured, err)
	}
}

// c12596: refreshCLIsOnce must store capability-only updates when disableSlash
// and disableSlashKnown become known on a later probe without a version change.
func TestRefreshCLIsOnceStoresDisableSlashCapabilityChange(t *testing.T) {
	yes := true
	p := newTestProc(t)
	p.setCLIs([]runnerCLI{{
		Name:     "antigravity",
		Version:  "1.5.18",
		SignedIn: &yes,
		Detail:   "2 models available",
	}})

	origDetect := detectCLIsFn
	origT3 := detectT3ModelsFn
	origRates := detectT3ModelRatesFn
	t.Cleanup(func() {
		detectCLIsFn = origDetect
		detectT3ModelsFn = origT3
		detectT3ModelRatesFn = origRates
	})
	detectCLIsFn = func(context.Context) []runnerCLI {
		return []runnerCLI{{
			Name:              "antigravity",
			Version:           "1.5.18",
			SignedIn:          &yes,
			Detail:            "2 models available",
			disableSlash:      true,
			disableSlashKnown: true,
		}}
	}
	detectT3ModelsFn = func() []core.RunnerT3Model { return nil }
	detectT3ModelRatesFn = func() []core.ModelPrice { return nil }

	p.refreshCLIsOnce(context.Background())

	got := p.cliInfo("antigravity")
	if got == nil || !got.disableSlashKnown || !got.disableSlash {
		t.Fatalf("after capability-only refresh, cliInfo(antigravity) = %+v, want disableSlash=true disableSlashKnown=true", got)
	}
}
