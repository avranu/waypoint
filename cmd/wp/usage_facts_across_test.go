package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestCLIUsageFactsAcross(t *testing.T) {
	e := newEnv(t)
	me := e.login()

	agyBody := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-25T10:00:00Z","content":"hello"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-25T10:00:01Z","model":"gemini-4-neon-high","input_tokens":400,"output_tokens":30,"tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}},{"name":"read_file","args":{"Path":"\"/home/u/.gemini/config/skills/run-tests/SKILL.md\""}}]}`,
	}, "\n") + "\n"
	if _, err := e.svc.IngestTranscript(context.Background(), me, core.TranscriptPieceIn{
		Machine: "box1", Session: "agy-cli-1", File: "antigravity/transcript_full.jsonl", Kind: "antigravity",
		FP: "fp-agy#0", From: 0, To: int64(len(agyBody)), Redacted: true, Gzip: gzipBytes([]byte(agyBody)),
	}); err != nil {
		t.Fatal(err)
	}
	e.svc.SetClock(func() time.Time { return time.Now().Add(20 * time.Minute) })
	if _, err := e.svc.DeriveSessionFacts(context.Background()); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	c := &cli{dir: e.dir, out: &out, err: &errBuf}
	if err := cmdUsageFacts(c, []string{"--across", "--skill", "run-tests", "--group-by", "harness", "--json"}); err != nil {
		t.Fatalf("cmdUsageFacts --across --json: %v (stderr=%s)", err, errBuf.String())
	}
	var got core.CrossSessionFactsResult
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal json output: %v\nraw: %s", err, out.String())
	}
	if got.Totals.Sessions != 1 || len(got.Groups) != 1 || got.Groups[0].Key != "antigravity" {
		t.Fatalf("unexpected --across result: %+v", got)
	}

	out.Reset()
	errBuf.Reset()
	if err := cmdUsageFacts(c, []string{"--across", "--group-by", "harness"}); err != nil {
		t.Fatalf("cmdUsageFacts --across text: %v", err)
	}
	if !strings.Contains(out.String(), "antigravity") || !strings.Contains(out.String(), "archive coverage:") {
		t.Fatalf("unexpected text output:\n%s", out.String())
	}
}
