package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// TestHelpersOpenLLMsPrimaryPanelSecondReadJudgeAndVerify exercises panel
// checks, stage-2 judges, second reads, and finding verification running
// directly on opencode + OpenLLMs capability-bar routing (WP-2538).
func TestHelpersOpenLLMsPrimaryPanelSecondReadJudgeAndVerify(t *testing.T) {
	type seenReq struct {
		Model   string
		Weakest string
		Paid    string
	}
	var mu sync.Mutex
	var reqs []seenReq

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body struct {
			Model   string `json:"model"`
			Routing struct {
				Weakest string `json:"weakest"`
				Paid    string `json:"paid"`
			} `json:"routing"`
		}
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		reqs = append(reqs, seenReq{Model: body.Model, Weakest: body.Routing.Weakest, Paid: body.Routing.Paid})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OpenLLMs-Model", "kilo-vpn/meta/muse-ember-1.1:free")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	t.Setenv("OPENLLMS_BASE_URL", upstream.URL)
	t.Setenv("OPENLLMS_API_KEY", "test-openllms-key")

	// Fake opencode binary that hits the proxy baseURL from OPENCODE_CONFIG_CONTENT
	// so the test proves the real loopback proxy injects routing.weakest + paid
	// and never exposes OpenCode Zen, then returns stage-appropriate JSON.
	fakeCLI(t, "opencode", `#!/bin/sh
if [ "$1" = "run" ] && [ "$2" = "--help" ]; then
  echo "Usage: opencode run [--format json] [--standalone] [--title STR] [--print-logs] [--log-level LEVEL]"
  exit 0
fi
model=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --model) model="$2"; shift 2 ;;
    *) shift ;;
  esac
done
prompt=$(cat)
python3 - "$OPENCODE_CONFIG_CONTENT" "$model" <<'PY'
import json, sys, urllib.request
cfg = json.loads(sys.argv[1])
assert cfg.get("disabled_providers") == ["opencode"], f"zen not disabled: {cfg}"
opts = cfg["provider"]["openllms"]["options"]
model_id = sys.argv[2].split("/", 1)[1]
req = urllib.request.Request(
    opts["baseURL"].rstrip("/") + "/chat/completions",
    data=json.dumps({"model": model_id, "messages": [{"role": "user", "content": "ping"}]}).encode(),
    headers={"Authorization": "Bearer " + opts["apiKey"], "Content-Type": "application/json"},
    method="POST",
)
with urllib.request.urlopen(req, timeout=5) as resp:
    assert resp.status == 200
PY
if echo "$prompt" | grep -q '"decisions"'; then
  ans='{"decisions":[{"id":"c1","keep":true,"severity":"high","reason":"concrete misuse hazard"}]}'
elif echo "$prompt" | grep -q '"leads"'; then
  ans='{"leads":[{"title":"Missing auth check","path":"a.go","line":1,"severity":"high","problem":"Unchecked caller at line 1"}]}'
elif echo "$prompt" | grep -q '"verdicts"'; then
  ans='{"verdicts":[{"id":"f1","verdict":"confirmed","evidence":"Verified f1 in a.go:1"},{"id":"f2","verdict":"confirmed","evidence":"Verified f2 in a.go:2"}]}'
elif echo "$prompt" | grep -q '"verdict"'; then
  if echo "$prompt" | grep -q '"severity"'; then
    ans='{"verdict":"confirmed","severity":"high","evidence":"Read a.go:1","title":"Missing auth check","path":"a.go","line":1,"problem":"Unchecked caller at line 1"}'
  else
    ans='{"verdict":"confirmed","evidence":"Verified in a.go:1"}'
  fi
else
  ans='{"findings":[{"title":"Missing auth check","path":"a.go","line":1,"severity":"high","problem":"Unchecked caller at line 1","from":["correct_by_construction.1"]}],"same":[]}'
fi
printf '{"type":"text","part":{"text":%s}}\n' "$(python3 -c 'import json,sys; print(json.dumps(sys.argv[1]))' "$ans")"
printf '{"type":"step_finish","part":{"tokens":{"input":10,"output":5},"cost":0.002}}\n'
`)

	work := t.TempDir()
	writeFile(t, filepath.Join(work, "a.go"), "package a\nfunc F() {}\n")

	p := newTestProc(t)
	run := newRun(time.Minute)
	h := &auditHelpers{
		CLI:          "opencode",
		Model:        "openllms/review-verify",
		Weakest:      core.ReviewFloorBar,
		JudgeWeakest: core.ElevatedAuditBar,
		Verify:       true,
		Panel: []panelCheck{{
			Name:        "correct_by_construction",
			Ask:         "Check API hazards",
			JudgeModel:  "sonnet",
			JudgePrompt: "Judge hazards",
		}},
	}
	e := p.newHelpers(run, h, work)
	if e.skip != "" {
		t.Fatalf("newHelpers skipped: %q", e.skip)
	}
	e.startPanel(context.Background(), "## Diff\na.go", &auditRange{from: "aaa", to: "bbb"})
	result := map[string]any{
		"structured": json.RawMessage(`{"findings":[{"title":"Reviewer bug","path":"a.go","line":1,"severity":"high","problem":"Broken at line 1"}]}`),
	}
	e.join(context.Background(), result)

	mu.Lock()
	gotReqs := append([]seenReq(nil), reqs...)
	mu.Unlock()

	var sawPanel, sawJudge, sawVerify bool
	for _, r := range gotReqs {
		if r.Paid != "fallback" {
			t.Errorf("request %+v did not send paid=fallback", r)
		}
		if r.Model == "review" && r.Weakest == core.ReviewFloorBar {
			sawPanel = true
		}
		if r.Model == "review" && r.Weakest == core.ElevatedAuditBar {
			sawJudge = true
		}
		if r.Model == "review-verify" && r.Weakest == core.ReviewFloorBar {
			sawVerify = true
		}
	}
	if !sawPanel || !sawJudge || !sawVerify {
		t.Fatalf("missing expected OpenLLMs routes/bars (panel=%v judge=%v verify=%v) in %+v", sawPanel, sawJudge, sawVerify, gotReqs)
	}

	var foundPanelDone, foundVerifyDone bool
	for _, r := range e.runs {
		if r.Check == "correct_by_construction" && r.State == "done" {
			foundPanelDone = true
		}
		if r.Check == helperVerifyName && r.State == "done" {
			foundVerifyDone = true
		}
	}
	if !foundPanelDone || !foundVerifyDone {
		t.Fatalf("expected panel and verify runs to finish done; got %+v", e.runs)
	}
	for _, r := range e.runs {
		if r.Check == "correct_by_construction" {
			if r.Model != "openllms/kilo-vpn/meta/muse-ember-1.1:free" {
				t.Errorf("panel run Model = %q, want served OpenLLMs model", r.Model)
			}
			if r.JudgeModel != "openllms/kilo-vpn/meta/muse-ember-1.1:free" {
				t.Errorf("panel run JudgeModel = %q, want served OpenLLMs model (not sonnet)", r.JudgeModel)
			}
		}
		if r.Check == helperVerifyName && r.Model != "openllms/kilo-vpn/meta/muse-ember-1.1:free" {
			t.Errorf("verify run Model = %q, want served OpenLLMs model (not virtual route)", r.Model)
		}
		if r.Check == helperCombineName && r.Model != "openllms/kilo-vpn/meta/muse-ember-1.1:free" {
			t.Errorf("combine run Model = %q, want served OpenLLMs model (not virtual route)", r.Model)
		}
	}

	// Batched verify (2 findings on the same file) must also record the served OpenLLMs model.
	eBatch := p.newHelpers(newRun(time.Minute), &auditHelpers{
		CLI:     "opencode",
		Model:   "openllms/review-verify",
		Weakest: core.ReviewFloorBar,
		Verify:  true,
	}, work)
	batchRes := map[string]any{
		"structured": json.RawMessage(`{"findings":[
			{"title":"Bug one","path":"a.go","line":1,"severity":"high","problem":"Broken at line 1"},
			{"title":"Bug two","path":"a.go","line":2,"severity":"high","problem":"Broken at line 2"}
		]}`),
	}
	eBatch.verify(context.Background(), batchRes, 0)
	if len(eBatch.runs) != 1 || eBatch.runs[0].Check != helperVerifyName || eBatch.runs[0].State != "done" || eBatch.runs[0].Model != "openllms/kilo-vpn/meta/muse-ember-1.1:free" {
		t.Fatalf("batched verify runs = %+v, want done with served OpenLLMs model", eBatch.runs)
	}

	// Verify batched schemas (readBatchSchema, verifyBatchSchema) also route to openllms/review-verify.
	for _, tc := range []struct {
		name   string
		schema string
		want   string
	}{
		{"single read", readSchema, "openllms/review-verify"},
		{"batched read", readBatchSchema, "openllms/review-verify"},
		{"single verify", verifySchema, "openllms/review-verify"},
		{"batched verify", verifyBatchSchema, "openllms/review-verify"},
		{"panel check", panelLeadSchema, "openllms/review"},
	} {
		route, bar := e.openLLMsRouteAndBar("haiku", tc.schema)
		if route != tc.want || bar != core.ReviewFloorBar {
			t.Errorf("%s: openLLMsRouteAndBar = (%q, %q), want (%q, %q)", tc.name, route, bar, tc.want, core.ReviewFloorBar)
		}
	}

	// Per-bar circuit breaker: exhausting JudgeWeakest ("claude haiku") must not block ReviewFloorBar.
	e.noteOpenLLMsBarFailure(core.ElevatedAuditBar)
	e.noteOpenLLMsBarFailure(core.ElevatedAuditBar)
	if !e.openLLMsBarExhausted(core.ElevatedAuditBar) {
		t.Fatalf("expected %q bar to be exhausted after 2 failures", core.ElevatedAuditBar)
	}
	if e.openLLMsBarExhausted(core.ReviewFloorBar) {
		t.Fatalf("exhausting %q bar must not block %q floor bar", core.ElevatedAuditBar, core.ReviewFloorBar)
	}

	// Timeout error whose trace mentions "quota" file path must NOT trip isHelperUsageLimitError.
	timeoutWithQuotaPath := fmt.Errorf("%w (7m0s, or the stage's; 2 turns, 2 tool calls, last: Read internal/core/review_quota_skip.go)", errHelperTimedOut)
	if isHelperUsageLimitError(timeoutWithQuotaPath) {
		t.Errorf("timeout trace mentioning review_quota_skip.go falsely matched isHelperUsageLimitError")
	}
	if isHelperUsageLimitError(errors.New("write failed: disk quota exceeded")) {
		t.Errorf("disk quota error falsely matched isHelperUsageLimitError")
	}
}

// TestHelpersClaudeUnavailableAndMidRunQuotaFailoverToOpenLLMs verifies:
//  1. When Claude is signed out at startup and FallbackCLI=="opencode" with
//     OpenLLMs configured, helpers fail over immediately instead of skipping.
//  2. When Claude hits a usage limit mid-run, the circuit breaker trips after
//     1 failure, retries that call on OpenLLMs, and routes all remaining calls
//     straight to OpenLLMs without touching Claude again.
//  3. Without OpenLLMs fallback, the circuit breaker still stops subsequent
//     calls from hammering dead Claude.
func TestHelpersClaudeUnavailableAndMidRunQuotaFailoverToOpenLLMs(t *testing.T) {
	t.Setenv("OPENLLMS_BASE_URL", "https://openllms.example.test/v1")
	t.Setenv("OPENLLMS_API_KEY", "test-key")

	claudeHitsFile := filepath.Join(t.TempDir(), "claude-hits")
	opencodeHitsFile := filepath.Join(t.TempDir(), "opencode-hits")

	fakeCLI(t, "claude", "#!/bin/sh\necho x >> "+claudeHitsFile+"\nprintf '{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"result\":\"weekly limit reached · resets Sat 5pm (UTC)\"}\\n'\nexit 1\n")
	fakeCLI(t, "opencode", "#!/bin/sh\nif [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then\n  echo 'Usage: opencode run [--format json]'\n  exit 0\nfi\necho x >> "+opencodeHitsFile+"\nprintf '{\"type\":\"text\",\"part\":{\"text\":\"{\\\"verdict\\\":\\\"confirmed\\\",\\\"evidence\\\":\\\"checked via openllms\\\"}\"}}\\n'\n")

	// 1. Claude signed out at startup -> seamless OpenLLMs failover.
	p := newTestProc(t)
	no := false
	p.clis = []runnerCLI{{Name: "claude", SignedIn: &no}}
	h := &auditHelpers{
		CLI:           "claude",
		Model:         "haiku",
		FallbackCLI:   "opencode",
		FallbackModel: "openllms/review-verify",
		Weakest:       core.ReviewFloorBar,
		Verify:        true,
	}
	e := p.newHelpers(newRun(time.Minute), h, t.TempDir())
	if e.skip != "" {
		t.Fatalf("expected startup failover to openllms, got skip=%q", e.skip)
	}
	raw, _, err := e.haikuRun(context.Background(), "verify finding", verifySchema, 10*time.Second)
	if err != nil || !strings.Contains(string(raw), "confirmed") {
		t.Fatalf("startup failover haikuRun = %s, %v", raw, err)
	}
	if _, err := os.Stat(claudeHitsFile); !os.IsNotExist(err) {
		t.Fatalf("claude should not have been invoked when signed out at startup")
	}

	// 2. Claude signed in, hits quota mid-run -> 1 Claude call, immediate retry + subsequent calls on OpenLLMs.
	_ = os.Remove(claudeHitsFile)
	_ = os.Remove(opencodeHitsFile)
	yes := true
	p.clis = []runnerCLI{{Name: "claude", SignedIn: &yes}}
	e2 := p.newHelpers(newRun(time.Minute), h, t.TempDir())
	if e2.skip != "" {
		t.Fatalf("newHelpers skipped: %q", e2.skip)
	}
	for i := range 3 {
		raw, _, err := e2.haikuRun(context.Background(), "verify finding", verifySchema, 10*time.Second)
		if err != nil || !strings.Contains(string(raw), "confirmed") {
			t.Fatalf("call %d failed after mid-run failover: %s, %v", i, raw, err)
		}
	}
	cBytes, _ := os.ReadFile(claudeHitsFile)
	oBytes, _ := os.ReadFile(opencodeHitsFile)
	if got := strings.Count(string(cBytes), "x"); got != 1 {
		t.Fatalf("claude called %d times, want exactly 1 (circuit breaker + failover)", got)
	}
	if got := strings.Count(string(oBytes), "x"); got != 3 {
		t.Fatalf("opencode called %d times, want 3 (retry of call 0 + calls 1 & 2)", got)
	}

	// 3. Claude hits quota mid-run WITHOUT OpenLLMs fallback -> circuit breaker prevents storm.
	_ = os.Remove(claudeHitsFile)
	hNoFB := &auditHelpers{CLI: "claude", Model: "haiku", Verify: true}
	e3 := p.newHelpers(newRun(time.Minute), hNoFB, t.TempDir())
	var failCount atomic.Int32
	for range 3 {
		if _, _, err := e3.haikuRun(context.Background(), "verify finding", verifySchema, 10*time.Second); err != nil {
			failCount.Add(1)
		}
	}
	if failCount.Load() != 3 {
		t.Fatalf("expected all 3 calls to fail without OpenLLMs fallback, got %d", failCount.Load())
	}
	cBytes, _ = os.ReadFile(claudeHitsFile)
	if got := strings.Count(string(cBytes), "x"); got != 1 {
		t.Fatalf("without fallback claude was called %d times, want 1 (circuit breaker)", got)
	}
}
