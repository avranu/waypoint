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

	// jobEnv overrides a parent 1h TTL cleanly without leaving a duplicate entry.
	prevPass := runnerEnvPass[claudePromptCacheTTLEnv]
	runnerEnvPass[claudePromptCacheTTLEnv] = true
	t.Cleanup(func() { runnerEnvPass[claudePromptCacheTTLEnv] = prevPass })
	env := jobEnv([]string{claudePromptCacheTTLEnv + "=1h", "PATH=/bin"}, ro.env, false)
	var ttlHits []string
	for _, kv := range env {
		if strings.HasPrefix(kv, claudePromptCacheTTLEnv+"=") {
			ttlHits = append(ttlHits, kv)
		}
	}
	if !slices.Equal(ttlHits, []string{claudePromptCacheTTLEnv + "=5m"}) {
		t.Errorf("jobEnv TTL entries = %v, want single 5m override", ttlHits)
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

// WP-2404: pruneLeads deterministically drops self-negating non-defect remarks
// and mergeLeads collapses overlapping cross-check leads on the same file and
// nearby lines (within restatedLines) before Haiku 2nd-reads run, recording
// DetSkipped accurately.
func TestDeterministicLeadPreChecksAndOverlapDedup(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "auth.go"), []byte(strings.Repeat("line\n", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	kept, cut, why := pruneLeads(work, []rawLead{
		{Title: "Session token check", Path: "auth.go", Line: 10, Severity: "low", Problem: "Checked the token parser. No defect here."},
		{Title: "Missing nil guard on session", Path: "auth.go", Line: 20, Severity: "high", Problem: "Dereferences nil session pointer when token expires."},
	})
	if len(kept) != 1 || kept[0].Title != "Missing nil guard on session" {
		t.Fatalf("kept = %+v, want only real defect", kept)
	}
	if len(cut) != 1 || cut[0].Why != "non-defect remark" || !strings.Contains(why, "1 non-defect remark") {
		t.Fatalf("cut = %+v why = %q", cut, why)
	}

	runs := []helperRun{
		{
			Check: "goals",
			State: "done",
			Leads: []panelLead{
				{Title: "Nil session pointer dereference", Severity: "high", Path: "auth.go", Line: 20, Problem: "handleRequest dereferences nil session pointer when token expires"},
			},
		},
		{
			Check: "error_handling",
			State: "done",
			Leads: []panelLead{
				// Nearby line (23, within 5 lines) + similar claim -> collapsed before 2nd-read.
				{Title: "Unchecked nil session dereference", Severity: "medium", Path: "auth.go", Line: 23, Problem: "when token expires handleRequest dereferences nil session pointer"},
				// Line-0 (file-level) lead with similar wording -> kept separate so distinct defects are never silently lost (Audit 4640.2).
				{Title: "File-level nil session handling", Severity: "medium", Path: "auth.go", Line: 0, Problem: "when token expires handleRequest dereferences nil session pointer"},
				// Far away line (80) -> kept separate.
				{Title: "Unchecked nil session dereference", Severity: "medium", Path: "auth.go", Line: 80, Problem: "when token expires handleRequest dereferences nil session pointer"},
				// Same file/line, completely different defect -> kept separate.
				{Title: "SQL query leaks connection", Severity: "high", Path: "auth.go", Line: 21, Problem: "database rows iterator is never closed on early return"},
			},
		},
	}
	mergeLeads(runs)
	if len(runs[0].Leads) != 1 || runs[0].DetSkipped != 0 {
		t.Fatalf("goals = %+v", runs[0])
	}
	eh := runs[1]
	if len(eh.Leads) != 3 || len(eh.Cut) != 1 || eh.DetSkipped != 1 {
		t.Fatalf("error_handling = leads:%d cut:%d detSkipped:%d (%+v)", len(eh.Leads), len(eh.Cut), eh.DetSkipped, eh)
	}
	if eh.Cut[0].Why != "repeats a lead of the goals check" || eh.Cut[0].Line != 23 {
		t.Errorf("unexpected cut lead: %+v", eh.Cut[0])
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
