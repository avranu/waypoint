package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// toolLine is an assistant transcript line with one tool call and its usage:
// 300k output tokens, $6 on Opus and $15 on Fable.
func toolLine(id, model string, at time.Time, tool string, input map[string]any) string {
	return toolLineOut(id, model, at, tool, input, 300_000)
}

func toolLineOut(id, model string, at time.Time, tool string, input map[string]any, out int64) string {
	b, _ := json.Marshal(map[string]any{
		"type": "assistant", "timestamp": at.UTC().Format(time.RFC3339Nano),
		"message": map[string]any{"id": id, "model": model,
			"usage":   map[string]any{"input_tokens": 10, "output_tokens": out, "cache_read_input_tokens": 100_000},
			"content": []any{map[string]any{"type": "tool_use", "id": "tu_" + id, "name": tool, "input": input}},
		},
	})
	return string(b) + "\n"
}

func codeLines(n int) string {
	return strings.Repeat("x := 1\n", n)
}

const compactLine = `{"type":"system","subtype":"compact_boundary","timestamp":"2026-10-24T12:00:00Z"}` + "\n"

func burnRunAs(t *testing.T, c *cli, session, main, agentID string) string {
	t.Helper()
	in := fmt.Sprintf(`{"session_id":%q,"transcript_path":%q,"hook_event_name":"PostToolUse","tool_name":"Edit","agent_id":%q}`, session, main, agentID)
	var out strings.Builder
	hookClaudeBurn(c, strings.NewReader(in), &out)
	return out.String()
}

// WP-1400: a premium main thread is told once per run what its own
// implementation run cost, after it has written runMeterLines lines; starting
// an agent that edits begins a new run, a reviewer does not.
func TestRunMeterTellsMainThreadOncePerRun(t *testing.T) {
	t.Setenv("WAYPOINT_NO_BURN", "")
	const fable = "claude-fable-5-1"
	main := filepath.Join(t.TempDir(), "proj", "s.jsonl")
	t0 := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	c := &cli{dir: t.TempDir()}
	writeBurnFile(t, main,
		toolLine("a1", fable, t0, "Read", map[string]any{"file_path": "/w/x.go"}),
		toolLine("a2", fable, t0, "Bash", map[string]any{"command": "grep -n foo x.go"}),
		toolLine("a3", fable, t0, "Write", map[string]any{"file_path": "/w/x.go", "content": codeLines(250)}),
		toolLine("a4", fable, t0, "Write", map[string]any{"file_path": "/w/NOTES.md", "content": codeLines(500)}),
		toolLine("a5", fable, t0, "Write", map[string]any{"file_path": "/tmp/s.go", "content": codeLines(500)}),
	)
	if got := burnRunAs(t, c, "m1", main, ""); strings.Contains(got, "Run meter") {
		t.Fatalf("250 lines of code (notes and scratch don't count) must not speak: %s", got)
	}
	appendBurn(t, main,
		compactLine,
		toolLine("a6", fable, t0, "Bash", map[string]any{"command": "cat > y.go <<'EOF'\n" + codeLines(160) + "EOF"}),
	)
	if got := burnRunAs(t, c, "m1", main, "sub1"); strings.Contains(got, "Run meter") {
		t.Fatalf("a subagent's tool call is not told: %s", got)
	}
	got := burnRunAs(t, c, "m1", main, "")
	for _, want := range []string{"Run meter: since this session began, it has written 410 lines of code in 2 edits, with 2 reads, 1 compaction", "on Fable at list price", "at Sonnet's prices: about $"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	for _, never := range []string{"quota", "guard", "%"} {
		if strings.Contains(strings.ToLower(got), never) {
			t.Fatalf("the meter states the run's facts only, not %q: %s", never, got)
		}
	}
	appendBurn(t, main, toolLine("a7", fable, t0, "Edit", map[string]any{"file_path": "/w/x.go", "new_string": codeLines(50)}))
	if got := burnRunAs(t, c, "m1", main, ""); strings.Contains(got, "Run meter") {
		t.Fatalf("once per run: %s", got)
	}
	// A reviewer doesn't end the run; a worker does.
	appendBurn(t, main, toolLine("a8", fable, t0, "Agent", map[string]any{"subagent_type": "adversarial-review"}))
	if got := burnRunAs(t, c, "m1", main, ""); strings.Contains(got, "Run meter") {
		t.Fatalf("still the same run: %s", got)
	}
	appendBurn(t, main,
		toolLine("a9", fable, t0, "Agent", map[string]any{"subagent_type": "sonnet-worker"}),
		toolLine("a10", fable, t0, "Write", map[string]any{"file_path": "/w/z.go", "content": codeLines(400)}),
	)
	if got := burnRunAs(t, c, "m1", main, ""); !strings.Contains(got, "since this session last started an agent that edits, it has written 400 lines of code in 1 edits") {
		t.Fatalf("a new run is told anew: %s", got)
	}
}

func TestRunMeterQuietOnCheaperModelsAndOffArm(t *testing.T) {
	t.Setenv("WAYPOINT_NO_BURN", "")
	main := filepath.Join(t.TempDir(), "proj", "s.jsonl")
	t0 := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	writeBurnFile(t, main, toolLine("b1", sonnet, t0, "Write", map[string]any{"file_path": "/w/x.go", "content": codeLines(900)}))
	if got := burnRunAs(t, &cli{dir: t.TempDir()}, "q1", main, ""); strings.Contains(got, "Run meter") {
		t.Fatalf("a Sonnet main thread is not metered: %s", got)
	}
	writeBurnFile(t, main, toolLine("b2", opus, t0, "Write", map[string]any{"file_path": "/w/x.go", "content": codeLines(900)}))
	c := &cli{dir: t.TempDir()}
	c.state.Claims = map[string]*claim{"/w": {Key: "WP-1", Session: "q2", Arms: map[string]string{expRunMeter: "off"}}}
	in := fmt.Sprintf(`{"session_id":"q2","cwd":"/w","transcript_path":%q,"hook_event_name":"PostToolUse","tool_name":"Edit"}`, main)
	var out strings.Builder
	hookClaudeBurn(c, strings.NewReader(in), &out)
	if strings.Contains(out.String(), "Run meter") {
		t.Fatalf("the off arm stays quiet: %s", out.String())
	}
	writeBurnFile(t, main, toolLineOut("b3", opus, t0, "Write", map[string]any{"file_path": "/w/x.go", "content": codeLines(900)}, 20_000))
	if got := burnRunAs(t, &cli{dir: t.TempDir()}, "q4", main, ""); strings.Contains(got, "Run meter") {
		t.Fatalf("a run that cost under $5 is not worth telling: %s", got)
	}
	writeBurnFile(t, main, toolLine("b2", opus, t0, "Write", map[string]any{"file_path": "/w/x.go", "content": codeLines(900)}))
	if got := burnRunAs(t, &cli{dir: t.TempDir()}, "q3", main, ""); !strings.Contains(got, "on Opus at list price") {
		t.Fatalf("an Opus main thread is metered: %s", got)
	}
}

func TestShellLinesWritten(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		want int
	}{
		{"cat > x.go <<'EOF'\na\nb\nc\nEOF", 3},
		{"cat >> /tmp/x.go <<'EOF'\na\nb\nEOF", 0},
		{"cat > notes.md <<'EOF'\na\nb\nEOF", 0},
		{"python3 - <<'EOF'\np='cmd/x.go'; s=open(p).read()\ns=s.replace('a','b')\nopen(p,'w').write(s)\nEOF", 1},
		{"python3 - <<'EOF'\nimport json\nprint(1)\nEOF", 0},
		{"grep -n foo x.go", 0},
	} {
		if got := shellLinesWritten(tc.cmd); got != tc.want {
			t.Errorf("%q: %d, want %d", tc.cmd, got, tc.want)
		}
	}
}

// A record Claude Code writes again (a resumed session repeats its history)
// is one tool call: its lines are counted once, as its cost is.
func TestRunMeterCountsRepeatedRecordOnce(t *testing.T) {
	t.Setenv("WAYPOINT_NO_BURN", "")
	main := filepath.Join(t.TempDir(), "proj", "s.jsonl")
	t0 := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	w := toolLine("r1", opus, t0, "Write", map[string]any{"file_path": "/w/x.go", "content": codeLines(250)})
	writeBurnFile(t, main, w, w, w)
	c := &cli{dir: t.TempDir()}
	if got := burnRunAs(t, c, "r", main, ""); strings.Contains(got, "Run meter") {
		t.Fatalf("one 250-line write repeated is not 750 lines: %s", got)
	}
	appendBurn(t, main, w, toolLine("r2", opus, t0, "Write", map[string]any{"file_path": "/w/y.go", "content": codeLines(150)}))
	if got := burnRunAs(t, c, "r", main, ""); !strings.Contains(got, "written 400 lines of code in 2 edits") {
		t.Fatalf("want the two distinct writes counted: %s", got)
	}
}
