package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

func TestAntigravityConversationOnlyShell(t *testing.T) {
	getenv := func(k string) string { return map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "conv-7"}[k] }
	if h := detectHarness(getenv); h != "antigravity" {
		t.Errorf("detectHarness = %q", h)
	}
	if id, h := harnessSessionID(getenv, "/work/x"); id != "conv-7" || h != "antigravity" {
		t.Errorf("harnessSessionID = %q, %q; want the hooks' conversation id", id, h)
	}
}

func TestAntigravityStopKeepsPromptMarkerWhenContinuing(t *testing.T) {
	a := harness.ByName("antigravity")
	cont := a.Encode(harness.Reply{Event: harness.EventStop, Decision: "continue", Reason: "queued message"})
	var r struct{ Decision, Reason string }
	if err := json.Unmarshal(cont, &r); err != nil || r.Decision != "continue" || r.Reason != "queued message" {
		t.Errorf("continuing Stop reply = %s (%v)", cont, err)
	}
	done := a.Encode(harness.Reply{Event: harness.EventStop})
	if strings.TrimSpace(string(done)) != `{"decision":"allow"}` {
		t.Errorf("empty Stop reply = %s, want {\"decision\":\"allow\"}", done)
	}
}

func TestAntigravityWorkspaceURIAndCanonicalTranscript(t *testing.T) {
	dir := t.TempDir()
	compact := filepath.Join(dir, "transcript.jsonl")
	if err := os.WriteFile(compact, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"conversationId": "c",
		"workspacePaths": []string{"file:///work/my%20repo"},
		"transcriptPath": filepath.Join(dir, "transcript_full.jsonl"),
		"hookEventName":  "SessionStart",
	})
	ev, err := harness.ByName("antigravity").Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	tp := canonicalAntigravityUsagePath(ev.TranscriptPath)
	if ev.Cwd != "/work/my repo" || tp != compact {
		t.Errorf("cwd %q, transcript %q", ev.Cwd, tp)
	}
}

func TestReadTranscriptUsageRewrittenAndUndated(t *testing.T) {
	line := `{"step_index":9,"type":"PLANNER_RESPONSE","created_at":"2026-11-28T03:00:00Z","input_tokens":10,"output_tokens":2}` + "\n"
	u, err := readTranscriptUsage(strings.NewReader(line), int64(len(line))+100, []string{"agy-step-1"}, time.Time{})
	if err != nil || u.input != 10 || u.offset != int64(len(line)) {
		t.Errorf("rewritten file: %+v, %v", u, err)
	}
	u, err = readTranscriptUsage(strings.NewReader(line), int64(len(line))+100, []string{"agy-step-9"}, time.Time{})
	if err != nil || u.input != 0 {
		t.Errorf("a counted step counted again: %+v, %v", u, err)
	}
	undated := []byte(`{"step_index":1,"type":"PLANNER_RESPONSE","input_tokens":10,"output_tokens":2}` + "\n")
	u, err = readTranscriptUsage(bytes.NewReader(undated), 0, nil, time.Now())
	if err != nil || u.input != 0 {
		t.Errorf("undated line charged to a claim: %+v, %v", u, err)
	}
	u, err = readTranscriptUsage(bytes.NewReader(undated), 0, nil, time.Time{})
	if err != nil || u.input != 10 {
		t.Errorf("undated line left out of session totals: %+v, %v", u, err)
	}
}

func TestAntigravityDiscoveryWithStaleCompactFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")
	logs := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "c1", ".system_generated", "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"transcript.jsonl", "transcript_full.jsonl"} {
		if err := os.WriteFile(filepath.Join(logs, n), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(filepath.Join(logs, "transcript.jsonl"), old, old); err != nil {
		t.Fatal(err)
	}
	got := discoverAntigravityUsageFiles(home, 24*time.Hour)
	if len(got) != 1 || filepath.Base(got[0].Path) != "transcript_full.jsonl" {
		t.Fatalf("files = %+v", got)
	}
}

func TestUsageLateMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(`{"step_index":0,"type":"USER_INPUT","created_at":"2026-11-28T03:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := usageFile{Path: path, Session: "c1", Harness: "antigravity", Main: true}
	first, err := readUsageFile(f, usageFileState{}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	f.Cwd, f.Title = "/work/repo", "Fix it"
	if !first.State.metaOutdated(f) {
		t.Fatal("metadata that turned up later isn't noticed")
	}
	next, err := readUsageFile(f, first.State, func(string) string { return "Robin/repo" }, false)
	if err != nil {
		t.Fatal(err)
	}
	if s := next.Chunk.Sessions; len(s) != 1 || s[0].Cwd != "/work/repo" || s[0].Repo != "Robin/repo" || s[0].Title != "Fix it" || len(next.Chunk.Messages) != 0 {
		t.Fatalf("chunk = %+v", next.Chunk)
	}
	if next.State.metaOutdated(f) || chunkID("m", next) == chunkID("m", first) {
		t.Error("the late metadata would be sent again, or under the first chunk's id")
	}
	f.Cwd, f.Title = "/work/other", "Fix it properly"
	if !next.State.metaOutdated(f) {
		t.Fatal("a renamed conversation or moved workspace isn't noticed")
	}
	again, err := readUsageFile(f, next.State, func(string) string { return "Robin/other" }, false)
	if err != nil {
		t.Fatal(err)
	}
	if s := again.Chunk.Sessions; len(s) != 1 || s[0].Cwd != "/work/other" || s[0].Repo != "Robin/other" || s[0].Title != "Fix it properly" {
		t.Fatalf("changed metadata chunk = %+v", again.Chunk)
	}
	if again.State.metaOutdated(f) || chunkID("m", again) == chunkID("m", next) {
		t.Error("the changed metadata would be sent again, or under the earlier chunk's id")
	}
	sub := usageFile{Path: path, Session: "c1", Harness: "antigravity", Cwd: "/work/sub"}
	if again.State.metaOutdated(sub) {
		t.Error("a subagent's workspace would send its parent's session again")
	}
}

func TestAntigravityStatusNeedsModelRows(t *testing.T) {
	for _, line := range []string{"Usage: agy models [options]", "Something went wrong", "Fetching available models...", "Not signed in", "--json  print as json", "error: not-signed-in", "not-signed-in", "Gemini API error 503", "re-run sign-in.flow", "gemini-pro-orchestrator", "not-signed-in: run agy"} {
		if agyModelRow(line) {
			t.Errorf("%q counted as a model", line)
		}
	}
	// agy 1.5.19 prints "<id>\t<name>" rows.
	for _, line := range []string{"gemini-4-neon-high\tGemini 4 Neon (High)", "gemini-4-neon-high  Gemini 4 Neon (High)", "gpt-oss-120b-medium", "● gemini-3-pro-high Gemini 3", "│ claude-sonnet-5-5 │", "* llama-4-scout-high  Llama 4", "gemini-3.8-flash-medium", "gemini-pro-orchestrator\tOrchestrator (Carbon)"} {
		if !agyModelRow(line) {
			t.Errorf("%q not counted as a model", line)
		}
	}
}

func TestAntigravityStatusOfOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	for out, want := range map[string]string{
		`printf 'gemini-4-neon-high\tGemini 4 Neon (High)\ngpt-oss-120b-medium\tGPT-OSS 120B (Medium)\n'`: "signed in",
		`printf 'error: not-signed-in\n'`:                                    "signed out",
		`printf 'Please sign in to view available models.\n'`:                "signed out",
		`printf 'Error: Please sign in to view available models.\n'; exit 1`: "signed out",
		`printf 'Something went wrong\n'`:                                    "unknown",
	} {
		path := filepath.Join(t.TempDir(), "agy")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+out+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		in, detail := antigravityStatus(t.Context(), path)
		got := "unknown"
		if in != nil {
			got = map[bool]string{true: "signed in", false: "signed out"}[*in]
		}
		if got != want {
			t.Errorf("%s: %s (%s), want %s", out, got, detail, want)
		}
	}
}

func TestHookNameDropsEnvAssignments(t *testing.T) {
	for cmd, want := range map[string]string{
		"API_TOKEN=secret123 /usr/local/bin/wp hook antigravity-event": "wp",
		`A="two words" B='x y' /opt/run.sh`:                            "run.sh",
		"TOKEN=$(echo secret) wp hook":                                 "",
		`TOKEN="open wp hook`:                                          "",
		"env TOKEN=a.secret wp":                                        "env",
		"/usr/local/bin/wp hook antigravity-event":                     "wp",
		"curl https://hooks.example.test/x?token=s3cret.v":             "curl",
		"node user:pass@host/hook.js":                                  "node",
		"https://user:pass@example.test/run.sh go":                     "",
		"python3 ~/.agents/check.py":                                   "python3 check.py",
		`'/opt/tools/wp' hook antigravity-guard`:                       "wp",
		`"C:/Program-Files/wp.exe" hook antigravity-guard`:             "wp.exe",
		`"$CLAUDE_PROJECT_DIR"/.claude/hooks/lint.sh`:                  "lint.sh",
		"${HOME}/bin/check run.py":                                     "check run.py",
		"$TOKEN":                                                       "",
		`"Bearer:abc.def" x`:                                           "",
		`sh "token=abc.def"`:                                           "sh",
	} {
		if got := hookName(cmd); got != want {
			t.Errorf("hookName(%q) = %q, want %q", cmd, got, want)
		}
	}
}

func TestSnapshotOfAntigravityLeavesOutClaude(t *testing.T) {
	sn := buildSnapshot(hookEventInput{Harness: "antigravity", HookEventName: "SessionStart", Cwd: t.TempDir()}, gitFacts{})
	var inv map[string]any
	if err := json.Unmarshal(sn.Inventory, &inv); err != nil || len(inv) != 0 || sn.Missing["inventory"] == "" || *sn.Harness != "antigravity" {
		t.Errorf("snapshot = %s, missing %v (%v)", sn.Inventory, sn.Missing, err)
	}
}

func TestAntigravityHooksJSONNull(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := os.WriteFile(path, []byte("null\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := harness.ByName("antigravity").Install(path, harness.InstallOpts{Exe: "/opt/bin/wp"})
	if err != nil || !res.Changed {
		t.Fatalf("install over null: %+v, %v", res, err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "hook run --harness antigravity") {
		t.Errorf("hooks.json = %s", b)
	}
}

func TestAntigravitySessionIDMatchesUsage(t *testing.T) {
	a := harness.ByName("antigravity")
	for _, raw := range []string{"conv.7", "conv 7/ü", "!!!", strings.Repeat("a", 110), strings.Repeat("b", 140), "c1d2e3f4-0000-4000-8000-123456789abc"} {
		getenv := func(k string) string { return map[string]string{"ANTIGRAVITY_CONVERSATION_ID": raw}[k] }
		if id, _ := harnessSessionID(getenv, "/w"); id != sanitizeTranscriptSession(raw) {
			t.Errorf("%q: hook-side %q, usage-side %q", raw, id, sanitizeTranscriptSession(raw))
		}
		payload, _ := json.Marshal(map[string]any{"conversationId": raw, "hookEventName": "Stop"})
		ev, err := a.Decode(payload)
		if err != nil || ev.SessionID != sanitizeTranscriptSession(raw) {
			t.Errorf("%q: hook event %q (%v), usage-side %q", raw, ev.SessionID, err, sanitizeTranscriptSession(raw))
		}
	}
}

func TestBurnAntigravityRewrittenStepLastWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	small := `{"step_index":1,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","created_at":"2026-11-28T03:00:00Z","input_tokens":10,"output_tokens":1}` + "\n"
	big := `{"step_index":1,"type":"PLANNER_RESPONSE","model":"gemini-4-neon-high","created_at":"2026-11-28T03:00:05Z","input_tokens":100000,"output_tokens":1000}` + "\n"
	if err := os.WriteFile(path, []byte(small), 0o600); err != nil {
		t.Fatal(err)
	}
	tree := newBurnTree()
	tree.update([]burnFile{{path: path, id: "main"}}, burnFallbackPrices)
	first := tree.totals()
	if err := os.WriteFile(path, []byte(small+big), 0o600); err != nil {
		t.Fatal(err)
	}
	tree.update([]burnFile{{path: path, id: "main"}}, burnFallbackPrices)

	whole := newBurnTree()
	if err := os.WriteFile(path, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	whole.update([]burnFile{{path: path, id: "main"}}, burnFallbackPrices)
	got, want := tree.totals(), whole.totals()
	if got.Calls != 1 || got.Cost <= first.Cost || math.Abs(got.Cost-want.Cost) > 1e-9 || got.CtxSum != want.CtxSum {
		t.Errorf("rewritten step: %+v, want %+v", got, want)
	}
	var minutes float64
	for _, c := range tree.Minutes {
		minutes += c
	}
	if math.Abs(minutes-want.Cost) > 1e-9 {
		t.Errorf("minutes add to %v, want %v", minutes, want.Cost)
	}
}

func TestAntigravityPathUnderADirectoryNamedBrain(t *testing.T) {
	const conv = "c1d2e3f4-0000-4000-8000-123456789abc"
	for _, root := range []string{"/srv/brain/brain", "/home/brain/.gemini/antigravity-cli/brain", "/brain"} {
		p := root + "/" + conv + "/.system_generated/logs/transcript_full.jsonl"
		f, ok := antigravityUsageFileOfPath(p)
		if !ok || f.Session != sanitizeTranscriptSession(conv) {
			t.Errorf("%s: %+v, %v", p, f, ok)
		}
		if brain, id, ok := antigravityConvOfPath(p); !ok || brain != filepath.FromSlash(root) || id != conv {
			t.Errorf("%s: brain %q, conversation %q", p, brain, id)
		}
		if h, ok := harnessFileOfPath(p); !ok || h.Session != sanitizeTranscriptSession("agy-"+conv) {
			t.Errorf("%s: %+v", p, h)
		}
	}
	for _, p := range []string{"/srv/brain/x/.system_generated/logs/sub/transcript.jsonl", "/srv/notbrain/" + conv + "/.system_generated/logs/transcript.jsonl"} {
		if _, _, ok := antigravityConvOfPath(p); ok {
			t.Errorf("%s taken for a transcript", p)
		}
	}
}

func TestAntigravityRewrittenStepCountsNewToolCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	step := func(calls string, out int) string {
		return `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-11-28T03:00:00Z","model":"gemini-4-neon-high","input_tokens":10,"output_tokens":` + strconv.Itoa(out) + `,"tool_calls":[` + calls + `]}` + "\n"
	}
	one := `{"name":"view_file","args":{"AbsolutePath":"\"/w/a.go\""}}`
	two := one + `,{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}}`
	f := usageFile{Path: path, Session: "c1", Harness: "antigravity", Kind: "main", Main: true}
	// A first line longer than the fingerprint, so appending keeps the file's.
	head := `{"step_index":0,"type":"USER_INPUT","created_at":"2026-11-28T03:00:00Z","content":"` + strings.Repeat("x", 300) + `"}` + "\n"
	read := func(content string, st usageFileState) *usageParsed {
		t.Helper()
		if err := os.WriteFile(path, []byte(head+content), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := readUsageFile(f, st, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := read(step(one, 1), usageFileState{})
	if first.Stats.Calls != 1 {
		t.Fatalf("first read counted %d calls", first.Stats.Calls)
	}
	next := read(step(one, 1)+step(two, 5), first.State)
	if next.Stats.Calls != 1 {
		t.Errorf("the rewrite's new call counted %d times, want once", next.Stats.Calls)
	}
	again := read(step(one, 1)+step(two, 5)+step(two, 7), next.State)
	if again.Stats.Calls != 0 {
		t.Errorf("a rewrite with no new calls counted %d", again.Stats.Calls)
	}
	// State from before the count was kept: its calls were all counted.
	old := first.State
	old.Last = append([]usageSeenMsg(nil), old.Last...)
	for i := range old.Last {
		old.Last[i].Calls = nil
	}
	if legacy := read(step(one, 1)+step(two, 5), old); legacy.Stats.Calls != 0 {
		t.Errorf("a step from older state counted %d calls again", legacy.Stats.Calls)
	}
}

func TestAgyOutputTokensByTotal(t *testing.T) {
	for _, c := range []struct {
		in, cr, out, th, total, want int64
	}{
		{10418, 0, 589, 551, 11007, 589},   // the total has thinking inside output
		{9418, 1000, 589, 551, 11007, 589}, // the same, cache reads in the total
		{9867, 0, 589, 551, 11007, 1140},   // the total counts thinking apart
		{1000, 500, 20, 30, 0, 50},         // no total: apart, as Gemini reports it
		{1000, 0, 20, 0, 1020, 20},
	} {
		if got := agyOutputTokens(c.in, c.cr, c.out, c.th, c.total); got != c.want {
			t.Errorf("%+v: %d", c, got)
		}
	}
	line := agyTranscriptLine{InputTokens: 10418, OutputTokens: 589, ThinkingTokens: 551, TotalTokens: 11007}
	if line.out() != 589 {
		t.Errorf("transcript line out = %d", line.out())
	}
}

func TestAntigravityTokenlessStepCallsCountOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	f := usageFile{Path: path, Session: "c1", Harness: "antigravity", Kind: "main", Main: true}
	head := `{"step_index":0,"type":"USER_INPUT","created_at":"2026-11-28T03:00:00Z","content":"` + strings.Repeat("x", 300) + `"}` + "\n"
	one := `{"name":"view_file","args":{"AbsolutePath":"\"/w/a.go\""}}`
	two := one + `,{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}}`
	// Mid-step: calls listed, no model or tokens yet.
	bare := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-11-28T03:00:00Z","tool_calls":[` + one + `]}` + "\n"
	done := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-11-28T03:00:01Z","model":"gemini-4-neon-high","input_tokens":10,"output_tokens":5,"tool_calls":[` + two + `]}` + "\n"
	read := func(content string, st usageFileState) *usageParsed {
		t.Helper()
		if err := os.WriteFile(path, []byte(head+content), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := readUsageFile(f, st, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := read(bare, usageFileState{})
	if first.Stats.Calls != 1 {
		t.Fatalf("first read counted %d calls", first.Stats.Calls)
	}
	next := read(bare+done, first.State)
	if next.Stats.Calls != 1 {
		t.Errorf("the step's later line counted %d calls, want only the new one", next.Stats.Calls)
	}
	var in, n int64
	for _, m := range next.Chunk.Messages {
		in += m.Input
		n += m.N
	}
	if in != 10 || n != 1 {
		t.Errorf("the step's tokens: input %d in %d messages, want 10 in 1", in, n)
	}
}

func TestAntigravityStepReadAgainWithoutTokensKeepsThem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	f := usageFile{Path: path, Session: "c1", Harness: "antigravity", Kind: "main", Main: true}
	head := `{"step_index":0,"type":"USER_INPUT","created_at":"2026-11-28T03:00:00Z","content":"` + strings.Repeat("x", 300) + `"}` + "\n"
	call := `{"name":"view_file","args":{"AbsolutePath":"\"/w/a.go\""}}`
	done := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-11-28T03:00:01Z","model":"gemini-4-neon-high","input_tokens":10,"output_tokens":5,"tool_calls":[` + call + `]}` + "\n"
	bare := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-11-28T03:00:02Z","tool_calls":[` + call + `]}` + "\n"
	content, st := head, usageFileState{}
	var in, n int64
	for _, add := range []string{done, bare, done} {
		content += add
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := readUsageFile(f, st, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range out.Chunk.Messages {
			in, n = in+m.Input, n+m.N
		}
		st = out.State
	}
	if in != 10 || n != 1 {
		t.Errorf("the step's tokens: input %d in %d messages, want 10 in 1", in, n)
	}
	calls := 1
	if (usageSeenMsg{ID: "claude-msg"}).callsOnly() || !(usageSeenMsg{ID: "s", Calls: &calls}).callsOnly() {
		t.Error("only an agy step kept for its calls is still to be counted; a tokenless message of another harness is counted")
	}
}

func TestAntigravityReadJobGuard(t *testing.T) {
	c := &cli{dir: t.TempDir()}
	cwd := t.TempDir()
	decide := func(tool string, args map[string]any) string {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"conversationId": "conv-read-1", "hookEventName": "PreToolUse", "cwd": cwd,
			"toolCall": map[string]any{"id": "call-1", "name": tool, "args": args}})
		var out bytes.Buffer
		hookAntigravityGuard(c, bytes.NewReader(payload), &out)
		var r struct{ Decision string }
		_ = json.Unmarshal(out.Bytes(), &r)
		return r.Decision
	}
	edit := map[string]any{"TargetFile": filepath.Join(cwd, "a.go")}
	if got := decide("write_to_file", edit); got == "deny" {
		t.Fatalf("an edit job's write denied: %q", got)
	}
	t.Setenv(runnerReadOnlyEnv, "1")
	for tool, args := range map[string]map[string]any{
		"write_to_file":        edit,
		"replace_file_content": edit,
		"run_command":          {"CommandLine": "ls"},
		"mcp_github_create":    {},
		"invoke_subagent":      {"TypeName": "coder"},
		"delete_file":          {"Path": "a.go"},
	} {
		if got := decide(tool, args); got != "deny" {
			t.Errorf("read job: %s %q, want deny", tool, got)
		}
	}
	// Read/search tools and structured-output submission (agy's --json-schema
	// finish tool; WP-2617) are allowed; unknown/missing/malformed calls are denied.
	for tool, args := range map[string]map[string]any{
		"view_file":         {"AbsolutePath": filepath.Join(cwd, "a.go")},
		"grep_search":       {"Query": "foo"},
		"find_by_name":      {"SearchDirectory": cwd},
		"finish":            {"summary": "Audited diff", "findings": "[]"},
		"structured_output": {"summary": "Audited diff", "findings": "[]"},
		"StructuredOutput":  {"summary": "Audited diff", "findings": "[]"},
	} {
		if got := decide(tool, args); got == "deny" {
			t.Errorf("read job: %s denied", tool)
		}
	}
	var out bytes.Buffer
	hookAntigravityGuard(c, strings.NewReader(`{"conversationId":"conv-read-1","hookEventName":"PreToolUse"}`), &out)
	if !strings.Contains(out.String(), `"deny"`) {
		t.Errorf("read job: a call with no tool not denied: %s", out.String())
	}
	out.Reset()
	hookAntigravityGuard(c, strings.NewReader("{bad json"), &out)
	if !strings.Contains(out.String(), `"deny"`) {
		t.Errorf("read job: invalid JSON not denied: %s", out.String())
	}
	// The denials only count if the installed PreToolUse hook matches every tool.
	hooksPath := filepath.Join(t.TempDir(), "hooks.json")
	if _, err := harness.ByName("antigravity").Install(hooksPath, harness.InstallOpts{Exe: "wp"}); err != nil {
		t.Fatal(err)
	}
	rawHooks, _ := os.ReadFile(hooksPath)
	var doc map[string]map[string]any
	if err := json.Unmarshal(rawHooks, &doc); err != nil {
		t.Fatal(err)
	}
	pre := doc["waypoint"]["PreToolUse"].([]any)
	if len(pre) == 0 || pre[0].(map[string]any)["matcher"] != "*" {
		t.Errorf("the installed PreToolUse matcher is %v, want *", pre)
	}
}

func TestAntigravityReadJobNeedsTheGuard(t *testing.T) {
	work := filepath.Join(t.TempDir(), "job1-work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	old := agyReadGuard
	t.Cleanup(func() { agyReadGuard = old })
	agyReadGuard = func() error { return os.ErrNotExist }
	if _, err := antigravityDriver(agentJob{CLI: "antigravity", Permission: "read"}, "hi", work); err == nil {
		t.Error("a read job ran without the guard hook")
	}
	if d, err := antigravityDriver(agentJob{CLI: "antigravity", Permission: "edit_run"}, "hi", work); err != nil || d.env[runnerReadOnlyEnv] != "" {
		t.Errorf("an edit job needs no guard: %v, env %v", err, d.env)
	}
	agyReadGuard = func() error { return nil }
	if d, err := antigravityDriver(agentJob{CLI: "antigravity", Permission: "read"}, "hi", work); err != nil || d.env[runnerReadOnlyEnv] != "1" || d.env[runnerJobEnv] != "1" {
		t.Errorf("read job: %v, env %v", err, d.env)
	}
	// The real check, before and after the hooks are installed.
	home := t.TempDir()
	t.Setenv("HOME", home)
	hooks := filepath.Join(home, ".gemini", "config", "hooks.json")
	a := harness.ByName("antigravity")
	// A file agy never reads can't stand in for the one it does.
	other := filepath.Join(t.TempDir(), "hooks.json")
	t.Setenv("WP_ANTIGRAVITY_HOOKS", other)
	if _, err := a.Install(other, harness.InstallOpts{Exe: hookExe()}); err != nil {
		t.Fatal(err)
	}
	if err := old(); err == nil {
		t.Error("the guard check passed with no hooks installed")
	}
	if _, err := a.Install(hooks, harness.InstallOpts{Exe: hookExe()}); err != nil {
		t.Fatal(err)
	}
	if err := old(); err != nil {
		t.Errorf("installed hooks: %v", err)
	}
	// Disabling the hook group ("enabled": false) must fail the read-job guard check.
	raw, err := os.ReadFile(hooks)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal hooks.json: %v", err)
	}
	group, ok := doc["waypoint"].(map[string]any)
	if !ok {
		t.Fatalf("no waypoint group in hooks.json: %s", raw)
	}
	if _, ok := group["enabled"].(bool); !ok {
		t.Fatalf("no enabled field in waypoint group: %s", raw)
	}
	group["enabled"] = false
	disabled, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hooks, disabled, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := old(); err == nil {
		t.Error("the guard check passed when waypoint hooks were disabled")
	}
}

func TestAntigravityBothSiblingsNamedCountOnce(t *testing.T) {
	logs := filepath.Join(t.TempDir(), "brain", "c1", ".system_generated", "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-11-28T03:00:00Z","model":"gemini-4-neon-high","input_tokens":10,"output_tokens":2,"tool_calls":[{"name":"view_file","args":{}}]}` + "\n"
	compact, full := filepath.Join(logs, "transcript.jsonl"), filepath.Join(logs, "transcript_full.jsonl")
	for _, p := range []string{compact, full} {
		if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// With nothing tracked yet, and with an earlier sync tracking either one.
	for _, tracked := range []string{"", compact, full} {
		c := &cli{dir: t.TempDir()}
		if tracked != "" {
			st := usageState{Files: map[string]*usageFileState{tracked: {}}}
			if err := writeJSON(filepath.Join(c.dir, usageStateFile), st); err != nil {
				t.Fatal(err)
			}
		}
		res, err := usageSync(c, usageSyncOptions{DryRun: true, OnlyFiles: true, NoArchive: true, Dir: t.TempDir(), Files: []string{full, compact}})
		if err != nil {
			t.Fatal(err)
		}
		if res.Files != 1 || res.Tokens.Input != 10 || res.ToolCalls != 1 {
			t.Errorf("tracked %q: %d files, input %d, %d calls", tracked, res.Files, res.Tokens.Input, res.ToolCalls)
		}
	}
}

func TestAntigravityMovedTranscriptCountsOnlyNewSteps(t *testing.T) {
	dir := t.TempDir()
	step := func(i int, in int64) string {
		return fmt.Sprintf(`{"step_index":%d,"type":"PLANNER_RESPONSE","created_at":"2026-11-28T03:00:%02dZ","model":"gemini-4-neon","input_tokens":%d,"output_tokens":1}`+"\n", i, i, in)
	}
	var full, compact strings.Builder
	for i := range 10 {
		full.WriteString(step(i, 10))
		in := int64(10)
		if i == 9 {
			in = 15 // rewritten with more tokens
		}
		compact.WriteString(step(i, in))
	}
	compact.WriteString(step(10, 7))
	fullPath, compactPath := filepath.Join(dir, "transcript_full.jsonl"), filepath.Join(dir, "transcript.jsonl")
	if err := os.WriteFile(fullPath, []byte(full.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(compactPath, []byte(compact.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := readUsageFile(usageFile{Path: fullPath, Session: "c1", Harness: "antigravity", Main: true}, usageFileState{}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	next, err := readUsageFile(usageFile{Path: compactPath, Session: "c1", Harness: "antigravity", Main: true}, *agyMovedState(first.State), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var n, in int64
	for _, m := range next.Chunk.Messages {
		n += m.N
		in += m.Input
	}
	if n != 1 || in != 12 {
		t.Errorf("moved file counted %d messages, %d input; want 1 new step and step 9's 5 more: %+v", n, in, next.Chunk.Messages)
	}
}

func TestHookItemOfUnshownCommand(t *testing.T) {
	if got := hookItem("Stop", "TOKEN=$(echo secret) wp hook"); got != "Stop: (command not shown)" {
		t.Errorf("hookItem = %q", got)
	}
	if got := hookItem("Stop", "/usr/local/bin/wp hook antigravity-event"); got != "Stop: wp" {
		t.Errorf("hookItem = %q", got)
	}
}
