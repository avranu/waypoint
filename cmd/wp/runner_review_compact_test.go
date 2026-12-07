package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// Transcript lines as Claude Code writes them (2.1.x).
const (
	tlUser          = `{"type":"user","isSidechain":false,"message":{"role":"user","content":"do the task"}}`
	tlReplyA1       = `{"type":"assistant","isSidechain":false,"message":{"id":"msg_a","role":"assistant","content":[{"type":"text","text":"on it"}]}}`
	tlReplyA2       = `{"type":"assistant","isSidechain":false,"message":{"id":"msg_a","role":"assistant","content":[{"type":"tool_use","name":"Bash"}]}}`
	tlReplyB        = `{"type":"assistant","isSidechain":false,"message":{"id":"msg_b","role":"assistant","content":[{"type":"text","text":"done"}]}}`
	tlSideB         = `{"type":"assistant","isSidechain":true,"message":{"id":"msg_s","role":"assistant","content":[{"type":"text","text":"subagent"}]}}`
	tlBoundary      = `{"type":"system","subtype":"compact_boundary","isSidechain":false,"compactMetadata":{"trigger":"manual","preTokens":150000}}`
	tlSummary       = `{"type":"user","isSidechain":false,"isCompactSummary":true,"message":{"role":"user","content":"This session is being continued from a previous conversation that ran out of context."}}`
	tlCommand       = `{"type":"user","isSidechain":false,"message":{"role":"user","content":"<command-name>/compact</command-name>"}}`
	tlSynthetic     = `{"type":"assistant","isSidechain":false,"isVirtual":true,"message":{"id":"repl_x","model":"<synthetic>","role":"assistant","content":[{"type":"tool_use","name":"Bash"}]}}`
	tlTask          = `{"type":"user","isSidechain":false,"message":{"role":"user","content":"<task-notification>\n<task-id>b1</task-id>"}}`
	tlReply40k      = `{"type":"assistant","isSidechain":false,"message":{"id":"msg_40k","role":"assistant","usage":{"input_tokens":1000,"cache_creation_input_tokens":5000,"cache_read_input_tokens":34000},"content":[{"type":"text","text":"done"}]}}`
	tlReply79999    = `{"type":"assistant","isSidechain":false,"message":{"id":"msg_79999","role":"assistant","usage":{"input_tokens":999,"cache_creation_input_tokens":5000,"cache_read_input_tokens":74000},"content":[{"type":"text","text":"done"}]}}`
	tlReply80k      = `{"type":"assistant","isSidechain":false,"message":{"id":"msg_80k","role":"assistant","usage":{"input_tokens":1000,"cache_creation_input_tokens":5000,"cache_read_input_tokens":74000},"content":[{"type":"text","text":"done"}]}}`
	tlReply150k     = `{"type":"assistant","isSidechain":false,"message":{"id":"msg_150k","role":"assistant","usage":{"input_tokens":2000,"cache_creation_input_tokens":8000,"cache_read_input_tokens":140000},"content":[{"type":"text","text":"done"}]}}`
	tlSide150k      = `{"type":"assistant","isSidechain":true,"message":{"id":"msg_s150","role":"assistant","usage":{"input_tokens":150000},"content":[{"type":"text","text":"subagent"}]}}`
	tlSynthetic150k = `{"type":"assistant","isSidechain":false,"isVirtual":true,"message":{"id":"repl_u","model":"<synthetic>","role":"assistant","usage":{"input_tokens":150000},"content":[{"type":"tool_use","name":"Bash"}]}}`
)

func writeCompactTranscript(t *testing.T, dir string, lines ...string) string {
	t.Helper()
	p := filepath.Join(dir, "projects", "-repo", "old-123.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadCompaction(t *testing.T) {
	for name, c := range map[string]struct {
		lines []string
		want  transcriptCompaction
	}{
		"never compacted":      {[]string{tlUser, tlReplyA1, tlReplyA2}, transcriptCompaction{replies: 1}},
		"nothing since":        {[]string{tlUser, tlReplyA1, tlBoundary, tlSummary, tlCommand}, transcriptCompaction{compacted: true}},
		"a report since":       {[]string{tlUser, tlReplyA1, tlBoundary, tlSummary, tlCommand, tlTask, tlReplyB}, transcriptCompaction{compacted: true, replies: 1}},
		"one reply, split":     {[]string{tlBoundary, tlSummary, tlUser, tlReplyA1, tlReplyA2, tlReplyB}, transcriptCompaction{compacted: true, replies: 2}},
		"subagent's only":      {[]string{tlBoundary, tlSummary, tlSideB}, transcriptCompaction{compacted: true}},
		"script run only":      {[]string{tlBoundary, tlSummary, tlSynthetic}, transcriptCompaction{compacted: true}},
		"the last counts":      {[]string{tlBoundary, tlUser, tlReplyA1, tlBoundary, tlSummary}, transcriptCompaction{compacted: true}},
		"reset after boundary": {[]string{tlUser, tlReply150k, tlBoundary, tlSummary}, transcriptCompaction{compacted: true, contextTokens: 0}},
		"last non-zero usage":  {[]string{tlUser, tlReply150k, tlReply40k, tlReplyA1}, transcriptCompaction{replies: 3, contextTokens: 40_000}},
		"ignores side/synth":   {[]string{tlUser, tlReply40k, tlSide150k, tlSynthetic150k}, transcriptCompaction{replies: 1, contextTokens: 40_000}},
	} {
		got, err := readCompaction(writeCompactTranscript(t, t.TempDir(), c.lines...))
		if err != nil || got != c.want {
			t.Errorf("%s: %+v %v, want %+v", name, got, err, c.want)
		}
	}
}

// The transcript decides; the server's word only stands without one.
func TestReviewCompaction(t *testing.T) {
	dir := t.TempDir()
	clean := writeCompactTranscript(t, filepath.Join(dir, "clean"), tlUser, tlReplyA1, tlBoundary, tlSummary)
	worked := writeCompactTranscript(t, filepath.Join(dir, "worked"), tlUser, tlReplyA1, tlBoundary, tlSummary, tlTask, tlReplyB)
	never := writeCompactTranscript(t, filepath.Join(dir, "never"), tlUser, tlReplyA1)
	for _, c := range []struct {
		path   string
		server bool
		want   bool
		why    string
	}{
		{"", true, false, "no transcript"},
		{"", false, true, "wasn't compacted"},
		{filepath.Join(dir, "missing.jsonl"), true, false, "couldn't be read"},
		{clean, true, false, "nothing since"},
		{clean, false, false, "nothing since"},
		{worked, true, true, "has worked since (1 reply)"},
		{worked, false, true, "since its last compaction (1 reply)"},
		{never, true, true, "shows no compaction"},
		{never, false, true, "never been compacted"},
	} {
		got, why := reviewCompaction(c.path, c.server, 0, 0)
		if got != c.want || !strings.Contains(why, c.why) {
			t.Errorf("%s server=%v: %v %q, want %v %q", filepath.Base(c.path), c.server, got, why, c.want, c.why)
		}
	}
}

// reviewJobEnv sets up a session old-123 for a review job and returns the
// fake pane and the session file.
func reviewJobEnv(t *testing.T, status string) (*fakeTmux, string, string) {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	_ = os.MkdirAll(filepath.Join(cfg, "sessions"), 0o700)
	file := filepath.Join(cfg, "sessions", strconv.Itoa(os.Getpid())+".json")
	b, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": "old-123", "status": status, "tmux": "w:@1.%7"})
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	f := &fakeTmux{t: t, file: file, screen: screenEmpty}
	oldTmux, oldPoll, oldSettle, oldStart := runTmux, autopilotPoll, autopilotSettle, autopilotCompactStart
	runTmux, autopilotPoll, autopilotSettle, autopilotCompactStart = f.run, 10*time.Millisecond, 10*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() {
		runTmux, autopilotPoll, autopilotSettle, autopilotCompactStart = oldTmux, oldPoll, oldSettle, oldStart
	})
	return f, file, cfg
}

// The server says compacted, but the session worked since (a background
// task reported back): the job compacts it again before the review (WP-816).
func TestAutopilotReviewCompactsAgainWhenWorkedSince(t *testing.T) {
	f, _, cfg := reviewJobEnv(t, "idle")
	writeCompactTranscript(t, cfg, tlUser, tlReplyA1, tlBoundary, tlSummary, tlCommand, tlTask, tlReplyB)
	dir := t.TempDir()
	prompt := autopilotReviewMark + "APP-1: Grok's findings."
	o := newTestProc(t, dir).execAutopilot(context.Background(), newRun(time.Minute),
		autopilotJob{CLIID: "old-123", Dir: dir, Done: "APP-1", ReviewOf: "APP-1", Review: prompt, Compacted: true})
	if r, _ := o.Result.(autopilotResult); o.State != "done" || r.Outcome != "reviewing" {
		t.Fatalf("outcome %+v", o)
	}
	if strings.Join(f.typed, " ") != "/compact Enter Enter" || f.pasted != prompt {
		t.Errorf("typed %q, pasted %q", f.typed, f.pasted)
	}
}

// The server lost track, but the transcript shows the compaction with
// nothing since: no second /compact.
func TestAutopilotReviewTrustsCleanTranscript(t *testing.T) {
	f, _, cfg := reviewJobEnv(t, "idle")
	writeCompactTranscript(t, cfg, tlUser, tlReplyA1, tlBoundary, tlSummary, tlCommand)
	dir := t.TempDir()
	prompt := autopilotReviewMark + "APP-1: Grok's findings."
	o := newTestProc(t, dir).execAutopilot(context.Background(), newRun(time.Minute),
		autopilotJob{CLIID: "old-123", Dir: dir, Done: "APP-1", ReviewOf: "APP-1", Review: prompt})
	if r, _ := o.Result.(autopilotResult); o.State != "done" || r.Outcome != "reviewing" {
		t.Fatalf("outcome %+v", o)
	}
	if strings.Join(f.typed, " ") != "Enter" || f.pasted != prompt {
		t.Errorf("typed %q, pasted %q", f.typed, f.pasted)
	}
}

// A busy registry holds a review job only while the screen shows a turn in
// progress (WP-1325); once the registry says idle, the job compacts and
// types the review at once (WP-816). The test sets a working screen, so the
// session stays held until the registry goes idle.
func TestAutopilotReviewWaitsForIdle(t *testing.T) {
	f, file, _ := reviewJobEnv(t, "busy")
	f.screen = screenWorking
	old := autopilotIdleWait
	t.Cleanup(func() { autopilotIdleWait = old })
	dir := t.TempDir()
	p := newTestProc(t, dir)
	prompt := autopilotReviewMark + "APP-1: Grok's findings."
	job := autopilotJob{CLIID: "old-123", Dir: dir, Done: "APP-1", ReviewOf: "APP-1", Review: prompt}

	autopilotIdleWait = 50 * time.Millisecond
	o := p.execAutopilot(context.Background(), newRun(time.Minute), job)
	if r, _ := o.Result.(autopilotResult); r.Outcome != "held" || r.Reason != "busy" || len(f.typed) != 0 {
		t.Fatalf("still busy: %+v, typed %q", o, f.typed)
	}

	autopilotIdleWait = 5 * time.Second
	go func() {
		time.Sleep(100 * time.Millisecond)
		b, _ := json.Marshal(map[string]any{"pid": os.Getpid(), "sessionId": "old-123", "status": "idle", "tmux": "w:@1.%7"})
		_ = os.WriteFile(file, b, 0o600)
	}()
	o = p.execAutopilot(context.Background(), newRun(time.Minute), job)
	if r, _ := o.Result.(autopilotResult); o.State != "done" || r.Outcome != "reviewing" {
		t.Fatalf("went idle: %+v", o)
	}
	if strings.Join(f.typed, " ") != "/compact Enter Enter" || f.pasted != prompt {
		t.Errorf("typed %q, pasted %q", f.typed, f.pasted)
	}
}

// WP-1306: Claude Code says "shell" for a session idle at its prompt with a
// background shell still running (a silent waiter). A review is typed there
// as into an idle one, with no wait; the session going busy after is the
// review starting.
func TestAutopilotReviewTypesIntoAShellSession(t *testing.T) {
	f, _, cfg := reviewJobEnv(t, "shell")
	writeCompactTranscript(t, cfg, tlUser, tlReplyA1, tlBoundary, tlSummary, tlCommand)
	old := autopilotIdleWait
	t.Cleanup(func() { autopilotIdleWait = old })
	autopilotIdleWait = 50 * time.Millisecond
	dir := t.TempDir()
	prompt := autopilotReviewMark + "APP-1: Grok's findings."
	o := newTestProc(t, dir).execAutopilot(context.Background(), newRun(time.Minute),
		autopilotJob{CLIID: "old-123", Dir: dir, Done: "APP-1", ReviewOf: "APP-1", Review: prompt, Compacted: true})
	if r, _ := o.Result.(autopilotResult); o.State != "done" || r.Outcome != "reviewing" || r.Warning != "" {
		t.Fatalf("outcome %+v", o)
	}
	if f.pasted != prompt {
		t.Errorf("typed %q, pasted %q", f.typed, f.pasted)
	}
}

// A task's start isn't typed into a session with a shell still running: the
// start clears or restarts it, which would end that shell.
func TestAutopilotStartHoldsAShellSession(t *testing.T) {
	f, _, _ := reviewJobEnv(t, "shell")
	dir := t.TempDir()
	o := newTestProc(t, dir).execAutopilot(context.Background(), newRun(time.Minute),
		autopilotJob{CLIID: "old-123", Dir: dir, Key: "APP-2"})
	r, _ := o.Result.(autopilotResult)
	if r.Outcome != "held" || r.Reason != "busy" || len(f.typed) != 0 {
		t.Fatalf("outcome %+v, typed %q", o, f.typed)
	}
	if !strings.Contains(r.Detail, "background shell") || strings.Contains(r.Detail, "not idle") {
		t.Errorf("detail = %q", r.Detail)
	}
}

// WP-1183: small-context sessions below compactMin (default 80k) are not
// compacted before typing the review prompt, fresh compact boundaries ignore
// stale serverContextTokens, readable transcripts take precedence over server
// size, unreadable/zero-usage transcripts fall back to serverContextTokens,
// and core/runner JSON tags stay aligned.
func TestReviewCompactionRespectsContextFloor(t *testing.T) {
	dir := t.TempDir()
	small := writeCompactTranscript(t, filepath.Join(dir, "small"), tlUser, tlReply40k)
	under := writeCompactTranscript(t, filepath.Join(dir, "under"), tlUser, tlReply79999)
	atFloor := writeCompactTranscript(t, filepath.Join(dir, "atfloor"), tlUser, tlReply80k)
	large := writeCompactTranscript(t, filepath.Join(dir, "large"), tlUser, tlReply150k)
	fresh := writeCompactTranscript(t, filepath.Join(dir, "fresh"), tlUser, tlReply150k, tlBoundary, tlSummary)
	noUsage := writeCompactTranscript(t, filepath.Join(dir, "nousage"), tlUser, tlReplyA1)
	if got, why := reviewCompaction(small, false, 80_000, 0); got || !strings.Contains(why, "40k") {
		t.Errorf("40k transcript: compact=%v why=%q, want false", got, why)
	}
	// Boundary checks at compactMin=80k and default compactMin=0 (-> 80k).
	for _, min := range []int64{80_000, 0} {
		if got, why := reviewCompaction(under, false, min, 0); got {
			t.Errorf("79999 transcript (min=%d): compact=%v why=%q, want false", min, got, why)
		}
		if got, why := reviewCompaction(atFloor, false, min, 0); !got {
			t.Errorf("80000 transcript (min=%d): compact=%v why=%q, want true", min, got, why)
		}
	}
	// Readable transcript takes precedence over a smaller serverContextTokens.
	if got, why := reviewCompaction(large, false, 80_000, 40_000); !got {
		t.Errorf("150k transcript with 40k server context: compact=%v why=%q, want true", got, why)
	}
	if got, why := reviewCompaction("", false, 80_000, 40_000); got || !strings.Contains(why, "40k") {
		t.Errorf("no transcript with 40k server context: compact=%v why=%q, want false", got, why)
	}
	if got, why := reviewCompaction(filepath.Join(dir, "missing.jsonl"), false, 80_000, 40_000); got || !strings.Contains(why, "40k") {
		t.Errorf("unreadable transcript with 40k server context: compact=%v why=%q, want false", got, why)
	}
	if got, why := reviewCompaction(noUsage, false, 80_000, 40_000); got || !strings.Contains(why, "40k") {
		t.Errorf("zero-usage transcript with 40k server context: compact=%v why=%q, want false", got, why)
	}
	// Fresh compact_boundary with 0 replies ignores stale serverContextTokens.
	for _, srv := range []int64{40_000, 150_000} {
		if got, why := reviewCompaction(fresh, false, 80_000, srv); got || !strings.Contains(why, "nothing since") {
			t.Errorf("fresh boundary with server=%d: compact=%v why=%q, want false 'nothing since'", srv, got, why)
		}
	}
	// Pin JSON tags between core.AutopilotJob and runner autopilotJob.
	raw, err := json.Marshal(core.AutopilotJob{CLIID: "c1", ReviewOf: "WP-1", Review: "r", CompactMin: 85_000, ContextTokens: 40_000})
	if err != nil {
		t.Fatal(err)
	}
	var dst autopilotJob
	if err := json.Unmarshal(raw, &dst); err != nil {
		t.Fatal(err)
	}
	if dst.CompactMin != 85_000 || dst.ContextTokens != 40_000 {
		t.Errorf("round-trip core->runner AutopilotJob: %+v", dst)
	}
}

func TestAutopilotReviewSkipsCompactForSmallContext(t *testing.T) {
	f, _, cfg := reviewJobEnv(t, "idle")
	writeCompactTranscript(t, cfg, tlUser, tlReply40k)
	dir := t.TempDir()
	prompt := autopilotReviewMark + "APP-1: Grok's findings."
	o := newTestProc(t, dir).execAutopilot(context.Background(), newRun(time.Minute),
		autopilotJob{CLIID: "old-123", Dir: dir, Done: "APP-1", ReviewOf: "APP-1", Review: prompt, CompactMin: 80_000, ContextTokens: 40_000})
	if r, _ := o.Result.(autopilotResult); o.State != "done" || r.Outcome != "reviewing" {
		t.Fatalf("outcome %+v", o)
	}
	if strings.Join(f.typed, " ") != "Enter" || f.pasted != prompt {
		t.Errorf("compacted a 40k session: typed %q, pasted %q", f.typed, f.pasted)
	}
}
