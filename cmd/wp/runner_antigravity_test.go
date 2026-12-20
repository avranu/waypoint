package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

// An answer pasted several times with prose between (WP-2566) still gives
// the structured answer: its last object.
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
	resp := "{\"findings\":[],\"summary\":\"first\"} ```json { \"summary\": \"second\", \"findings\": [] } ``` Blocked: finish is denied. ```json { \"summary\": \"last\", \"findings\": [] } ```"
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
	// A later object without what the schema requires is passed over; with no
	// whole answer, nothing is called structured and the server reads the text.
	for resp, want := range map[string]string{
		"{\"findings\":[],\"summary\":\"whole\"} then {\"summary\":\"piece\"}": "whole",
		"{\"findings\":[]} then {\"summary\":\"piece\"}":                       "",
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
