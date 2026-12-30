package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// WP-2404: short-lived read-only Claude -p jobs (reviews, audits, Haiku
// helpers) set CLAUDE_CODE_PROMPT_CACHE_TTL=5m and
// CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL=5m (overriding any parent 1h setting)
// while edit/edit_run coding sessions keep the default TTL. When detectCLIs
// probes --exclude-dynamic-system-prompt-sections, read-only jobs and helpers
// pass the flag for cross-worktree system-prompt cache reuse.
func TestClaudeDriverShortCacheTTLAndExcludeDynamic(t *testing.T) {
	work := t.TempDir()

	// Read-only job sets 5m cache TTL env vars.
	ro, err := claudeDriver(agentJob{CLI: "claude", Model: "sonnet", ReadOnly: true, Permission: "read"}, "review", work)
	if err != nil {
		t.Fatal(err)
	}
	if ro.env[claudePromptCacheTTLEnv] != claudeShortCacheTTL {
		t.Errorf("read-only %s = %q, want %q", claudePromptCacheTTLEnv, ro.env[claudePromptCacheTTLEnv], claudeShortCacheTTL)
	}
	if ro.env[claudeSubagentPromptCacheTTLEnv] != claudeShortCacheTTL {
		t.Errorf("read-only %s = %q, want %q", claudeSubagentPromptCacheTTLEnv, ro.env[claudeSubagentPromptCacheTTLEnv], claudeShortCacheTTL)
	}

	// Edit / edit_run jobs keep default TTL (may pause >5m on test slots).
	for _, perm := range []string{"edit", "edit_run"} {
		ed, err := claudeDriver(agentJob{CLI: "claude", Model: "sonnet", Permission: perm}, "code", work)
		if err != nil {
			t.Fatal(err)
		}
		if v := ed.env[claudePromptCacheTTLEnv]; v != "" {
			t.Errorf("%s set %s=%q, want unset", perm, claudePromptCacheTTLEnv, v)
		}
	}

	// The job's 5m wins over a 1h the runner was started with.
	prevPass := runnerEnvPass[claudePromptCacheTTLEnv]
	runnerEnvPass[claudePromptCacheTTLEnv] = true
	t.Cleanup(func() { runnerEnvPass[claudePromptCacheTTLEnv] = prevPass })
	cmd := procCommand(context.Background(), "env")
	cmd.Env = jobEnv([]string{claudePromptCacheTTLEnv + "=1h", "PATH=/bin"}, ro.env, false)
	var ttlHits []string
	for _, kv := range cmd.Environ() {
		if strings.HasPrefix(kv, claudePromptCacheTTLEnv+"=") {
			ttlHits = append(ttlHits, kv)
		}
	}
	if !slices.Equal(ttlHits, []string{claudePromptCacheTTLEnv + "=5m"}) {
		t.Errorf("a job's TTL entries = %v, want the job's 5m only", ttlHits)
	}

	// detectCLIs probes --exclude-dynamic-system-prompt-sections and buildDriver /
	// haikuRunModelMetrics pass it on read-only runs while preserving model.
	rec := fakeCLI(t, "claude", `#!/bin/sh
case "$*" in
  *--version*) echo "2.1.346 (Claude Code)"; exit 0 ;;
  *"auth status"*) echo '{"loggedIn":true}'; exit 0 ;;
  *--help*) echo "  --exclude-dynamic-system-prompt-sections"; exit 0 ;;
esac
printf '%s\n' "$@" > "$FAKE_OUT/args"
printf 'ttl=%s sub=%s\n' "$CLAUDE_CODE_PROMPT_CACHE_TTL" "$CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL" > "$FAKE_OUT/env"
cat > /dev/null
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-haiku-1","result":"","structured_output":{"verdict":"confirmed","evidence":"ok"},"usage":{"input_tokens":50,"output_tokens":12,"cache_read_input_tokens":4000,"cache_creation_input_tokens":800,"cache_creation":{"ephemeral_5m_input_tokens":800,"ephemeral_1h_input_tokens":0}},"total_cost_usd":0.0012}'
`)
	clis := detectCLIs(context.Background())
	p := newTestProc(t)
	p.clis = clis
	if !p.claudeExcludeDynamic() {
		t.Fatalf("detectCLIs did not detect --exclude-dynamic-system-prompt-sections: %+v", clis)
	}

	drv, err := p.buildDriver(context.Background(), agentJob{CLI: "claude", Model: "sonnet", ReadOnly: true, Permission: "read"}, "claude", work)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(drv.args, "--exclude-dynamic-system-prompt-sections") {
		t.Errorf("read-only buildDriver missing --exclude-dynamic-system-prompt-sections: %v", drv.args)
	}
	if i := slices.Index(drv.args, "--model"); i < 0 || drv.args[i+1] != "sonnet" {
		t.Errorf("model changed unexpectedly: %v", drv.args)
	}

	// Verify haikuRunModelMetrics captures 5m/1h cache breakdown, session ID,
	// passes --exclude-dynamic-system-prompt-sections, and keeps haiku model.
	e := p.newHelpers(newRun(time.Minute), &auditHelpers{CLI: "claude", Model: "haiku"}, work)
	res, err := e.haikuRunModelMetrics(context.Background(), "haiku", "check it", verifySchema, time.Minute)
	if err != nil {
		t.Fatalf("haikuRunModelMetrics: %v", err)
	}
	if res.sessionID != "sess-haiku-1" {
		t.Errorf("sessionID = %q, want sess-haiku-1", res.sessionID)
	}
	if res.tokens.Input != 850 || res.tokens.Output != 12 || res.tokens.CacheRead != 4000 || res.tokens.CacheWrite != 800 || res.tokens.CacheWrite5m != 800 || res.tokens.CacheWrite1h != 0 || math.Abs(res.tokens.CostUSD-0.0012) > 1e-9 {
		t.Errorf("tokens = %+v", res.tokens)
	}
	gotArgs, _ := os.ReadFile(filepath.Join(rec, "args"))
	if !strings.Contains(string(gotArgs), "--exclude-dynamic-system-prompt-sections") || !strings.Contains(string(gotArgs), "haiku") {
		t.Errorf("haiku args = %q", string(gotArgs))
	}
	gotEnv, _ := os.ReadFile(filepath.Join(rec, "env"))
	if strings.TrimSpace(string(gotEnv)) != "ttl=5m sub=5m" {
		t.Errorf("haiku env = %q, want ttl=5m sub=5m", string(gotEnv))
	}
}

// WP-2404: claudeTokenUse parses ephemeral_5m/1h cache creation tokens from
// usage.cache_creation and falls back to modelUsage when usage.cache_creation
// is omitted.
func TestClaudeTokenUseCacheBreakdown(t *testing.T) {
	var ev claudeEvent
	raw := `{"type":"result","total_cost_usd":0.025,"usage":{"input_tokens":100,"output_tokens":40,"cache_read_input_tokens":5000,"cache_creation_input_tokens":1200},"modelUsage":{"claude-sonnet-5-5":{"cacheCreationEphemeral5mInputTokens":900,"cacheCreationEphemeral1hInputTokens":300}}}`
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	got := claudeTokenUse(&ev)
	if got.Input != 1300 || got.Output != 40 || got.CacheRead != 5000 || got.CacheWrite != 1200 || got.CacheWrite5m != 900 || got.CacheWrite1h != 300 || got.CostUSD != 0.025 {
		t.Errorf("claudeTokenUse = %+v", got)
	}
}

// WP-2404: before any second read, mergeLeads cuts only a lead that repeats an
// earlier check's path, line and title, and counts it in DetSkipped. One that
// is only worded alike, or near it, is read: two defects can share most of
// their words (audits 4639.2, 4641.3).
func TestMergeLeadsCutsOnlyExactRepeats(t *testing.T) {
	runs := []helperRun{
		{Check: "goals", State: "done", Leads: []panelLead{
			{Title: "Nil session pointer dereference", Severity: "high", Path: "auth.go", Line: 20, Problem: "handleRequest dereferences nil session pointer when token expires"},
		}},
		{Check: "error_handling", State: "done", Leads: []panelLead{
			{Title: "nil session pointer dereference", Severity: "medium", Path: "auth.go", Line: 20, Problem: "the same, in other words"},
			{Title: "Unchecked nil session dereference", Severity: "medium", Path: "auth.go", Line: 23, Problem: "when token expires handleRequest dereferences nil session pointer"},
			{Title: "Nil session pointer dereference", Severity: "medium", Path: "auth.go", Line: 0, Problem: "when token expires handleRequest dereferences nil session pointer"},
		}},
	}
	mergeLeads(runs)
	if len(runs[0].Leads) != 1 || runs[0].DetSkipped != 0 {
		t.Fatalf("goals = %+v", runs[0])
	}
	eh := runs[1]
	if len(eh.Leads) != 2 || len(eh.Cut) != 1 || eh.DetSkipped != 1 {
		t.Fatalf("error_handling = %+v", eh)
	}
	if eh.Cut[0].Why != "repeats a lead of the goals check" || eh.Cut[0].Line != 20 {
		t.Errorf("cut = %+v", eh.Cut[0])
	}
}

// WP-2404: secondReads batches leads grouped by file (up to helperReadBatchMax)
// into fewer Haiku calls instead of spawning one cold process per lead, shares
// a byte-identical static prompt prefix across batches, conserves cost/tokens
// exactly, and falls back losslessly to single-lead reads for omitted IDs.
func TestSecondReadsBatchByFileAndFallbackOnOmission(t *testing.T) {
	work := t.TempDir()
	for _, f := range []string{"a.go", "b.go"} {
		if err := os.WriteFile(filepath.Join(work, f), []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	var batchCalls, singleCalls atomic.Int64
	var batchPrompts []string
	var omitOnce atomic.Bool

	e := testHelperEnv(t, &auditHelpers{CLI: "claude", Model: "haiku"}, func(_ context.Context, prompt, schema string, _ time.Duration) (json.RawMessage, float64, error) {
		if strings.Contains(schema, `"verdicts"`) {
			batchCalls.Add(1)
			mu.Lock()
			batchPrompts = append(batchPrompts, prompt)
			mu.Unlock()
			var vs []map[string]any
			for _, ent := range parsePromptBatchEntries(prompt) {
				// Simulate omission of goals.3 once to verify lossless single-lead fallback.
				if ent[0] == "goals.3" && omitOnce.CompareAndSwap(false, true) {
					continue
				}
				vs = append(vs, map[string]any{
					"id": ent[0], "verdict": "confirmed", "evidence": "read " + ent[0],
					"severity": "medium", "title": "RT " + ent[0], "path": "a.go", "line": 1, "problem": "RP " + ent[0],
				})
			}
			b, _ := json.Marshal(map[string]any{"verdicts": vs})
			return b, 0.006, nil
		}
		singleCalls.Add(1)
		return json.RawMessage(`{"verdict":"confirmed","evidence":"fallback read","severity":"high","title":"Fallback","path":"a.go","line":1,"problem":"Fallback problem"}`), 0.002, nil
	})
	e.work = work

	// 8 leads: 6 on a.go (1 batch) + 2 on b.go (1 batch) => 2 batch calls instead of 8!
	var aLeads []panelLead
	for i := 1; i <= 6; i++ {
		aLeads = append(aLeads, panelLead{ID: fmt.Sprintf("goals.%d", i), Title: fmt.Sprintf("Bug %d", i), Severity: "high", Path: "a.go", Line: i, Problem: "p"})
	}
	bLeads := []panelLead{
		{ID: "tests.1", Title: "Missing test 1", Severity: "medium", Path: "b.go", Line: 1, Problem: "p"},
		{ID: "tests.2", Title: "Missing test 2", Severity: "low", Path: "b.go", Line: 2, Problem: "p"},
	}
	runs := []helperRun{
		{Check: "goals", State: "done", Leads: aLeads},
		{Check: "tests", State: "done", Leads: bLeads},
	}
	e.secondReads(context.Background(), runs)

	if batchCalls.Load() != 2 || singleCalls.Load() != 1 {
		t.Fatalf("calls: batch=%d single=%d, want 2 batches + 1 omission fallback (instead of 8 separate calls)", batchCalls.Load(), singleCalls.Load())
	}
	if len(runs[0].Leads) != 6 || len(runs[1].Leads) != 2 {
		t.Fatalf("confirmed leads: goals=%d tests=%d, want 6 and 2", len(runs[0].Leads), len(runs[1].Leads))
	}
	// Verify omitted goals.3 recovered cleanly via single-lead fallback.
	if runs[0].Leads[2].ReadTitle != "Fallback" || runs[0].Leads[2].Evidence != "fallback read" {
		t.Errorf("omitted lead goals.3 = %+v, want fallback recovery", runs[0].Leads[2])
	}
	// Verify exact total cost conservation: 2*0.006 + 0.002 = 0.014, total LLMCalls = 3.
	totalCost := runs[0].CostUSD + runs[1].CostUSD
	totalCalls := runs[0].LLMCalls + runs[1].LLMCalls
	if math.Abs(totalCost-0.014) > 1e-9 || totalCalls != 3 {
		t.Errorf("totals: cost=%v calls=%d, want 0.014 and 3", totalCost, totalCalls)
	}
	// Verify both batches share the exact byte-identical static prefix up to <problems>.
	if len(batchPrompts) != 2 {
		t.Fatalf("batchPrompts len = %d", len(batchPrompts))
	}
	p0, _, ok0 := strings.Cut(batchPrompts[0], "<problems>")
	p1, _, ok1 := strings.Cut(batchPrompts[1], "<problems>")
	if !ok0 || !ok1 || p0 != p1 || p0 == "" {
		t.Errorf("batch prompts do not share an identical static prefix")
	}
}

// WP-2488: single-turn NoTools jobs (such as audit combine and
// tool-less thread replies) pass --tools "" and DISABLE_PROMPT_CACHING=1
// without --allowedTools, CLAUDE_CODE_PROMPT_CACHE_TTL, or
// --exclude-dynamic-system-prompt-sections, while tool-using read-only jobs
// keep Read,Grep,Glob + 5m cache TTL.
func TestClaudeNoToolsDisablesToolsAndPromptCaching(t *testing.T) {
	work := t.TempDir()

	nt, err := claudeDriver(agentJob{CLI: "claude", Model: "sonnet", ReadOnly: true, Permission: "read", NoTools: true}, "reply", work)
	if err != nil {
		t.Fatal(err)
	}
	if nt.env[claudeDisablePromptCachingEnv] != "1" {
		t.Errorf("NoTools %s = %q, want 1", claudeDisablePromptCachingEnv, nt.env[claudeDisablePromptCachingEnv])
	}
	if nt.env[runnerReadJobEnv] != "1" {
		t.Errorf("NoTools %s = %q, want 1", runnerReadJobEnv, nt.env[runnerReadJobEnv])
	}
	if nt.env[claudeDisableAutoMemoryEnv] != "1" {
		t.Errorf("NoTools %s = %q, want 1", claudeDisableAutoMemoryEnv, nt.env[claudeDisableAutoMemoryEnv])
	}
	if !slices.Contains(nt.args, "--disable-slash-commands") {
		t.Errorf("NoTools args missing --disable-slash-commands: %v", nt.args)
	}
	if v := nt.env[claudePromptCacheTTLEnv]; v != "" {
		t.Errorf("NoTools %s = %q, want unset", claudePromptCacheTTLEnv, v)
	}
	if v := nt.env[claudeSubagentPromptCacheTTLEnv]; v != "" {
		t.Errorf("NoTools %s = %q, want unset", claudeSubagentPromptCacheTTLEnv, v)
	}
	if i := slices.Index(nt.args, "--tools"); i < 0 || i+1 >= len(nt.args) || nt.args[i+1] != "" {
		t.Errorf("NoTools args missing empty --tools: %v", nt.args)
	}
	if i := slices.Index(nt.args, "--permission-mode"); i < 0 || i+1 >= len(nt.args) || nt.args[i+1] != "dontAsk" {
		t.Errorf("NoTools args missing --permission-mode dontAsk: %v", nt.args)
	}
	if slices.Contains(nt.args, "--allowedTools") {
		t.Errorf("NoTools args should not set --allowedTools: %v", nt.args)
	}

	// NoTools without explicit ReadOnly still resolves to read-only perm and never acceptEdits.
	ntBare, err := claudeDriver(agentJob{CLI: "claude", NoTools: true}, "reply", work)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(ntBare.args, "acceptEdits") || ntBare.env[claudeDisablePromptCachingEnv] != "1" {
		t.Errorf("bare NoTools driver = args %v env %v", ntBare.args, ntBare.env)
	}

	// Verify buildDriver omits --exclude-dynamic-system-prompt-sections on NoTools
	// jobs and helperEnv.combine invokes claude with --tools "" and
	// DISABLE_PROMPT_CACHING=1 while keeping tool-using helpers on 5m cache.
	rec := fakeCLI(t, "claude", `#!/bin/sh
case "$*" in
  *--version*) echo "2.1.347 (Claude Code)"; exit 0 ;;
  *"auth status"*) echo '{"loggedIn":true}'; exit 0 ;;
  *--help*) echo "  --exclude-dynamic-system-prompt-sections"; exit 0 ;;
esac
printf '%s\n' "$@" > "$FAKE_OUT/args"
printf 'disable=%s ttl=%s sub=%s\n' "$DISABLE_PROMPT_CACHING" "$CLAUDE_CODE_PROMPT_CACHE_TTL" "$CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL" > "$FAKE_OUT/env"
cat > /dev/null
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"session_id":"sess-combine-1","result":"","structured_output":{"findings":[{"title":"Leak","path":"a.go","line":10,"severity":"high","problem":"leaks fd","from":["goals.1"]}],"same":[]},"usage":{"input_tokens":14780,"output_tokens":120,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0}},"total_cost_usd":0.0028}'
`)
	clis := detectCLIs(context.Background())
	p := newTestProc(t)
	p.clis = clis
	if !p.claudeExcludeDynamic() {
		t.Fatalf("detectCLIs did not detect --exclude-dynamic-system-prompt-sections: %+v", clis)
	}

	drv, err := p.buildDriver(context.Background(), agentJob{CLI: "claude", Model: "sonnet", ReadOnly: true, Permission: "read", NoTools: true}, "claude", work)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(drv.args, "--exclude-dynamic-system-prompt-sections") {
		t.Errorf("NoTools buildDriver should omit --exclude-dynamic-system-prompt-sections: %v", drv.args)
	}

	e := p.newHelpers(newRun(time.Minute), &auditHelpers{CLI: "claude", Model: "haiku"}, work)
	added, cut := e.combine(context.Background(), nil, []panelLead{
		{ID: "goals.1", Title: "Leak", Severity: "high", Path: "a.go", Line: 10, Problem: "leaks fd", Confirmed: true, Evidence: "opened"},
	})
	if len(added) != 1 || len(cut) != 0 {
		t.Fatalf("combine returned added=%d cut=%v", len(added), cut)
	}
	gotArgsBytes, err := os.ReadFile(filepath.Join(rec, "args"))
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := strings.Split(strings.TrimSuffix(string(gotArgsBytes), "\n"), "\n")
	if i := slices.Index(gotArgs, "--tools"); i < 0 || i+1 >= len(gotArgs) || gotArgs[i+1] != "" {
		t.Errorf("combine args missing empty --tools: %q", gotArgs)
	}
	if slices.Contains(gotArgs, "--allowedTools") {
		t.Errorf("combine args should not set --allowedTools: %q", gotArgs)
	}
	if slices.Contains(gotArgs, "--exclude-dynamic-system-prompt-sections") {
		t.Errorf("combine args should not set --exclude-dynamic-system-prompt-sections: %q", gotArgs)
	}
	gotEnv, err := os.ReadFile(filepath.Join(rec, "env"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(gotEnv)) != "disable=1 ttl= sub=" {
		t.Errorf("combine env = %q, want disable=1 ttl= sub=", string(gotEnv))
	}

	// Non-Claude CLIs: opencode denies all tools via OPENCODE_PERMISSION on
	// NoTools jobs while keeping checkout reads open on normal read jobs and
	// preserving OPENCODE_CONFIG_CONTENT (WP-2473 / WP-2488).
	ocProc := &runnerProc{ocFormatKnown: true, ocFormat: true}
	ocNT, err := ocProc.opencodeDriver(context.Background(), agentJob{CLI: "opencode", ReadOnly: true, Permission: "read", NoTools: true}, "reply", "/bin/opencode", work)
	if err != nil {
		t.Fatalf("opencode NoTools driver error: %v", err)
	}
	if !strings.Contains(ocNT.env["OPENCODE_PERMISSION"], `"*":"deny"`) {
		t.Errorf("opencode NoTools OPENCODE_PERMISSION = %q, want * deny", ocNT.env["OPENCODE_PERMISSION"])
	}
	if ocNT.env["OPENCODE_CONFIG_CONTENT"] == "" {
		t.Errorf("opencode NoTools missing OPENCODE_CONFIG_CONTENT: %v", ocNT.env)
	}
	ocRead, err := ocProc.opencodeDriver(context.Background(), agentJob{CLI: "opencode", ReadOnly: true, Permission: "read"}, "review", "/bin/opencode", work)
	if err != nil {
		t.Fatalf("opencode normal read driver error: %v", err)
	}
	var ocReadPerms map[string]string
	if err := json.Unmarshal([]byte(ocRead.env["OPENCODE_PERMISSION"]), &ocReadPerms); err != nil {
		t.Fatalf("parse opencode normal read OPENCODE_PERMISSION %q: %v", ocRead.env["OPENCODE_PERMISSION"], err)
	}
	if ocReadPerms["*"] != "deny" || ocReadPerms["read"] != "allow" || ocReadPerms["grep"] != "allow" || ocReadPerms["glob"] != "allow" || ocReadPerms["list"] != "allow" {
		t.Errorf("opencode normal read OPENCODE_PERMISSION = %v, want default-deny with read/grep/glob/list allowlist", ocReadPerms)
	}
	if ocReadPerms["edit"] != "deny" || ocReadPerms["bash"] != "deny" || ocReadPerms["webfetch"] != "deny" || ocReadPerms["external_directory"] != "deny" {
		t.Errorf("opencode normal read OPENCODE_PERMISSION = %v, must deny edit/bash/webfetch/external_directory", ocReadPerms)
	}
	if ocRead.keepKeys {
		t.Errorf("opencode normal read set keepKeys=true")
	}
	if ocRead.env["OPENCODE_CONFIG_CONTENT"] == "" {
		t.Errorf("opencode normal read missing OPENCODE_CONFIG_CONTENT: %v", ocRead.env)
	}
}

// WP-2487: headless Claude runner coding jobs (edit / edit_run, including
// babysit and assessor rounds) raise autoCompactWindow to 500k via a single
// --settings JSON so they don't inherit a user's personal 200k cap and
// prematurely compact 1h-cached sessions at ~130k-166k, while Haiku 5.5 (both
// direct Haiku jobs and Haiku subagents via modelSettings) stays capped at
// 100k (~80k effective) below its 100k 5x pricing cliff, and legacy 3.x/4.x
// models are not raised past 200k.
func TestClaudeDriverAutoCompactWindowSettings(t *testing.T) {
	work := t.TempDir()

	extractSettings := func(t *testing.T, args []string) map[string]any {
		t.Helper()
		var raw string
		count := 0
		for i := 0; i < len(args); i++ {
			if args[i] == "--settings" {
				count++
				if i+1 < len(args) {
					raw = args[i+1]
				}
			} else if strings.HasPrefix(args[i], "--settings=") {
				count++
				raw = strings.TrimPrefix(args[i], "--settings=")
			}
		}
		if count != 1 {
			t.Fatalf("expected exactly 1 --settings flag, got %d in %v", count, args)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatalf("invalid --settings JSON %q: %v", raw, err)
		}
		return cfg
	}

	var wantDeny struct {
		Permissions struct {
			Deny []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(unattendedSettings), &wantDeny); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		job       agentJob
		wantTop   int // 0 means omitted
		wantShort bool
	}{
		{"edit_run sonnet", agentJob{CLI: "claude", Model: "sonnet", Permission: "edit_run"}, claudeCodingCompactWindow, false},
		{"edit_run sonnet-5-5", agentJob{CLI: "claude", Model: "claude-sonnet-5-5", Permission: "edit_run"}, claudeCodingCompactWindow, false},
		{"edit_run opus-5-5", agentJob{CLI: "claude", Model: "claude-opus-5-5", Permission: "edit_run"}, claudeCodingCompactWindow, false},
		{"edit_run opus[1m]", agentJob{CLI: "claude", Model: "opus[1m]", Permission: "edit_run"}, claudeCodingCompactWindow, false},
		{"edit_run fable-5-2", agentJob{CLI: "claude", Model: "claude-fable-5-2", Permission: "edit_run"}, claudeCodingCompactWindow, false},
		{"edit_run default model", agentJob{CLI: "claude", Permission: "edit_run"}, claudeCodingCompactWindow, false},
		{"edit sonnet", agentJob{CLI: "claude", Model: "sonnet", Permission: "edit"}, claudeCodingCompactWindow, false},
		{"edit_run haiku alias", agentJob{CLI: "claude", Model: "haiku", Permission: "edit_run"}, claudeHaikuCompactWindow, false},
		{"edit_run haiku-5-5", agentJob{CLI: "claude", Model: "claude-haiku-5-5", Permission: "edit_run"}, claudeHaikuCompactWindow, false},
		{"edit_run haiku dated", agentJob{CLI: "claude", Model: "claude-haiku-5-5-20261001", Permission: "edit_run"}, claudeHaikuCompactWindow, false},
		{"edit_run haiku uppercase padded", agentJob{CLI: "claude", Model: " Claude-Haiku-5-5 ", Permission: "edit_run"}, claudeHaikuCompactWindow, false},
		{"read haiku", agentJob{CLI: "claude", Model: "haiku", ReadOnly: true, Permission: "read"}, claudeHaikuCompactWindow, true},
		{"read sonnet", agentJob{CLI: "claude", Model: "sonnet", ReadOnly: true, Permission: "read"}, 0, true},
		{"read-only flag only sonnet", agentJob{CLI: "claude", Model: "sonnet", ReadOnly: true}, 0, true},
		{"edit_run legacy bare sonnet-4", agentJob{CLI: "claude", Model: "claude-sonnet-4", Permission: "edit_run"}, 0, false},
		{"edit_run legacy sonnet-4-5", agentJob{CLI: "claude", Model: "claude-sonnet-4-5", Permission: "edit_run"}, 0, false},
		{"edit_run legacy opus-4-6[1m]", agentJob{CLI: "claude", Model: "claude-opus-4-6[1m]", Permission: "edit_run"}, 0, false},
		{"edit_run legacy uppercase padded", agentJob{CLI: "claude", Model: " CLAUDE-OPUS-4-6[1M] ", Permission: "edit_run"}, 0, false},
		{"edit_run legacy claude-3-7", agentJob{CLI: "claude", Model: "claude-3-7-sonnet-20250219", Permission: "edit_run"}, 0, false},
		{"edit_run legacy vertex sonnet-4", agentJob{CLI: "claude", Model: "claude-sonnet-4@20250514", Permission: "edit_run"}, 0, false},
		{"edit_run legacy bedrock sonnet-4-5", agentJob{CLI: "claude", Model: "anthropic.claude-sonnet-4-5-20250929-v1:0", Permission: "edit_run"}, 0, false},
		{"edit_run legacy bedrock region sonnet-4", agentJob{CLI: "claude", Model: "us.anthropic.claude-sonnet-4-20250514-v1:0", Permission: "edit_run"}, 0, false},
		{"edit_run legacy openrouter opus-4-1", agentJob{CLI: "claude", Model: "openrouter/anthropic/claude-opus-4-1", Permission: "edit_run"}, 0, false},
		{"edit_run bedrock sonnet-5-5", agentJob{CLI: "claude", Model: "us.anthropic.claude-sonnet-5-5-v1:0", Permission: "edit_run"}, claudeCodingCompactWindow, false},
		{"edit_run vertex sonnet-5-5", agentJob{CLI: "claude", Model: "claude-sonnet-5-5@20261001", Permission: "edit_run"}, claudeCodingCompactWindow, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drv, err := claudeDriver(tc.job, "do work", work)
			if err != nil {
				t.Fatalf("claudeDriver: %v", err)
			}
			// Never pass --autocompact, which would override per-model Haiku
			// settings for subagents and fail on older Claude CLIs.
			for _, a := range drv.args {
				if a == "--autocompact" || strings.HasPrefix(a, "--autocompact=") {
					t.Errorf("unexpected --autocompact flag in %v", drv.args)
				}
			}
			// Cache TTL contract preserved: read uses 5m, edit/edit_run keeps default (1h).
			gotTTL := drv.env[claudePromptCacheTTLEnv]
			if tc.wantShort && gotTTL != claudeShortCacheTTL {
				t.Errorf("%s = %q, want %q", claudePromptCacheTTLEnv, gotTTL, claudeShortCacheTTL)
			}
			if !tc.wantShort && gotTTL != "" {
				t.Errorf("%s = %q, want unset (keep 1h default)", claudePromptCacheTTLEnv, gotTTL)
			}

			cfg := extractSettings(t, drv.args)

			// Preserve all unattendedSettings tool deny rules.
			perms, _ := cfg["permissions"].(map[string]any)
			rawDeny, _ := perms["deny"].([]any)
			var gotDeny []string
			for _, v := range rawDeny {
				if s, ok := v.(string); ok {
					gotDeny = append(gotDeny, s)
				}
			}
			if !slices.Equal(gotDeny, wantDeny.Permissions.Deny) {
				t.Errorf("permissions.deny = %v, want %v", gotDeny, wantDeny.Permissions.Deny)
			}

			// Always cap claude-haiku-5-5 at 100k in modelSettings so Haiku
			// subagents spawned inside Sonnet/Opus/Fable runs stay below 100k.
			ms, _ := cfg["modelSettings"].(map[string]any)
			haikuCfg, _ := ms["claude-haiku-5-5"].(map[string]any)
			if got, ok := haikuCfg["autoCompactWindow"].(float64); !ok || int(got) != claudeHaikuCompactWindow {
				t.Errorf("modelSettings.claude-haiku-5-5.autoCompactWindow = %v, want %d", haikuCfg["autoCompactWindow"], claudeHaikuCompactWindow)
			}

			// Verify top-level autoCompactWindow.
			rawTop, hasTop := cfg["autoCompactWindow"]
			if tc.wantTop == 0 {
				if hasTop {
					t.Errorf("autoCompactWindow = %v, want omitted", rawTop)
				}
			} else {
				if got, ok := rawTop.(float64); !ok || int(got) != tc.wantTop {
					t.Errorf("autoCompactWindow = %v, want %d", rawTop, tc.wantTop)
				}
			}
		})
	}

	// Interactive/autopilot launch args must keep the unmodified unattendedSettings
	// without injecting runner autoCompactWindow overrides.
	interactiveArgs := withUnattendedSettings([]string{"--bg"})
	if got := strings.Join(interactiveArgs, " "); got != "--bg --settings "+unattendedSettings || strings.Contains(got, "autoCompactWindow") {
		t.Errorf("withUnattendedSettings = %q, want unmodified unattendedSettings", got)
	}
}
