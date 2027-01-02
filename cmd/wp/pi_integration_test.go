package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPiDriverStreamsJSONUsageAndReadOnlyFlags(t *testing.T) {
	d, err := piDriver(agentJob{
		CLI:        "pi",
		Model:      "openllms/code",
		Effort:     "high",
		ReadOnly:   true,
		JSONSchema: `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`,
	}, "check code", "/tmp/work")
	if err != nil {
		t.Fatalf("piDriver: %v", err)
	}
	if !slices.Contains(d.args, "--tools") || !slices.Contains(d.args, "read,grep,find,ls") {
		t.Fatalf("expected read-only tools allowlist in args: %v", d.args)
	}
	if d.env[runnerReadOnlyEnv] != "1" || d.env[runnerNoBashEnv] != "1" {
		t.Fatalf("expected read-only runner env vars, got: %+v", d.env)
	}

	sink := &logSink{}
	fencedAnswer := "```json\n{\"ok\":true}\n```"
	msgEndPayload, err := json.Marshal(map[string]any{
		"type": "message_end",
		"message": map[string]any{
			"role":       "assistant",
			"stopReason": "stop",
			"content":    []map[string]any{{"type": "text", "text": fencedAnswer}},
			"usage": map[string]any{
				"input":        1000,
				"output":       250,
				"reasoning":    100,
				"cacheRead":    400,
				"cacheWrite":   300,
				"cacheWrite1h": 100,
				"cost":         map[string]any{"total": 0.0125},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal msgEndPayload: %v", err)
	}
	lines := []string{
		`{"type":"session","version":3,"id":"sess-pi-42","cwd":"/tmp/work"}`,
		`{"type":"tool_execution_start","toolCallId":"tc1","toolName":"read","args":{"path":"/tmp/work/a.go"}}`,
		`{"type":"tool_execution_end","toolCallId":"tc1","toolName":"read","isError":false}`,
		string(msgEndPayload),
		`{"type":"agent_settled","aborted":false}`,
	}
	for _, l := range lines {
		d.line([]byte(l), sink)
	}
	if d.sessionID != "sess-pi-42" {
		t.Fatalf("sessionID = %q, want sess-pi-42", d.sessionID)
	}
	ans, structured, tok, err := d.finish(nil)
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if !strings.Contains(ans, `"ok":true`) {
		t.Fatalf("unexpected answer: %q", ans)
	}
	var parsed map[string]bool
	if err := json.Unmarshal(structured, &parsed); err != nil || !parsed["ok"] {
		t.Fatalf("unexpected structured output: %s (%v)", structured, err)
	}
	// Reasoning (100) is ALREADY included in output (250) in Pi v3; must NOT double-count!
	if tok.Input != 1000 || tok.Output != 250 || tok.CacheRead != 400 || tok.CacheWrite5m != 200 || tok.CacheWrite1h != 100 || tok.CostUSD != 0.0125 {
		t.Fatalf("unexpected token accounting: %+v", tok)
	}
}

func TestParsePiHarnessFileAndModelDiscovery(t *testing.T) {
	home := t.TempDir()
	sessDir := filepath.Join(home, ".pi", "agent", "sessions", "--tmp-repo--")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sessFile := filepath.Join(sessDir, "2027-01-02T10-00-00_abc123def.jsonl")
	jsonl := strings.Join([]string{
		`{"type":"session","version":3,"id":"abc123def","timestamp":"2027-01-02T10:00:00Z","cwd":"/tmp/repo"}`,
		`{"type":"model_change","id":"e1","parentId":null,"timestamp":"2027-01-02T10:00:01Z","provider":"openllms","modelId":"claude-sonnet-5-5"}`,
		`{"type":"thinking_level_change","id":"e2","parentId":"e1","timestamp":"2027-01-02T10:00:01Z","thinkingLevel":"high"}`,
		`{"type":"message","id":"e3","parentId":"e2","timestamp":"2027-01-02T10:00:02Z","message":{"role":"user","content":[{"type":"text","text":"Fix the parser bug"}],"timestamp":1798884002000}}`,
		`{"type":"message","id":"e4","parentId":"e3","timestamp":"2027-01-02T10:00:05Z","message":{"role":"assistant","provider":"openllms","model":"claude-sonnet-5-5","thinkingLevel":"high","stopReason":"toolUse","timestamp":1798884005000,"content":[{"type":"toolCall","id":"t1","name":"edit","arguments":{"path":"/tmp/repo/p.go","oldText":"a","newText":"b"}}],"usage":{"input":1200,"output":300,"reasoning":80,"cacheRead":500,"cacheWrite":250,"cacheWrite1h":50,"totalTokens":2250,"cost":{"total":0.02}}}}`,
		`{"type":"compaction","id":"e5","parentId":"e4","timestamp":"2027-01-02T10:01:00Z","summary":"compacted","firstKeptEntryId":"e4","tokensBefore":10000}`,
		`{"type":"message","id":"e6","parentId":"e5","timestamp":"2027-01-02T10:01:05Z","message":{"role":"assistant","provider":"openllms","model":"claude-haiku-5-5","thinkingLevel":"low","stopReason":"stop","timestamp":1798884065000,"content":[{"type":"text","text":"Fixed."}],"usage":{"input":400,"output":60,"cacheRead":100,"cacheWrite":0,"totalTokens":560,"cost":{"total":0.001}}}}`,
		`{"type":"usage","id":"e7","parentId":"e6","timestamp":"2027-01-02T10:01:06Z","kind":"subagent","provider":"openllms","model":"claude-haiku-5-5","usage":{"input":200,"output":40,"cacheRead":0,"cacheWrite":0,"totalTokens":240,"cost":{"total":0.0005}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(sessFile, []byte(jsonl), 0o600); err != nil {
		t.Fatal(err)
	}

	origHome := harnessHomeFn
	harnessHomeFn = func() (string, error) { return home, nil }
	defer func() { harnessHomeFn = origHome }()
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")

	if got := piTranscriptOfSession("abc123def"); got != sessFile {
		t.Fatalf("piTranscriptOfSession = %q, want %q", got, sessFile)
	}
	if got := harnessOfTranscriptPath(sessFile); got != "pi" {
		t.Fatalf("harnessOfTranscriptPath = %q, want pi", got)
	}
	if got := piCwdOfFile(sessFile); got != "/tmp/repo" {
		t.Fatalf("piCwdOfFile = %q, want /tmp/repo", got)
	}

	weakModel, weakEffort := piTranscriptModel(sessFile)
	if weakModel != "claude-haiku-5-5" || weakEffort != "low" {
		t.Fatalf("piTranscriptModel = (%q, %q), want (claude-haiku-5-5, low)", weakModel, weakEffort)
	}
	latestModel, latestEffort := piTranscriptLatestModel(sessFile)
	if latestModel != "claude-haiku-5-5" || latestEffort != "low" {
		t.Fatalf("piTranscriptLatestModel = (%q, %q), want (claude-haiku-5-5, low)", latestModel, latestEffort)
	}

	var calls []harnessCall
	if err := parsePiHarnessFile(usageFile{Path: sessFile, Harness: "pi", Main: true}, func(hc harnessCall) {
		calls = append(calls, hc)
	}); err != nil {
		t.Fatalf("parsePiHarnessFile: %v", err)
	}
	if len(calls) != 4 {
		t.Fatalf("expected 4 emitted calls (2 assistant + 1 compaction + 1 usage), got %d: %+v", len(calls), calls)
	}
	if calls[0].Input != 1200 || calls[0].Output != 300 || calls[0].CW5 != 200 || calls[0].CW1 != 50 || calls[0].CR != 500 || calls[0].Prompt != "Fix the parser bug" {
		t.Fatalf("unexpected first assistant call: %+v", calls[0])
	}
	if len(calls[0].Tools) != 1 || calls[0].Tools[0].Name != "Edit" {
		t.Fatalf("expected normalized Edit tool on first call, got: %+v", calls[0].Tools)
	}
	if !calls[1].Compact {
		t.Fatalf("expected compaction entry at index 1, got: %+v", calls[1])
	}
	if calls[3].Kind != "subagent" || calls[3].Input != 200 || calls[3].Output != 40 {
		t.Fatalf("unexpected subagent usage entry: %+v", calls[3])
	}
}
