package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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
	"git.jmann.me/claude/waypoint/internal/opencode"
)

func wireWeakestMatches(got any, want string) bool {
	models, ok := opencode.ParseWeakest(want)
	if !ok {
		return false
	}
	switch len(models) {
	case 0:
		return got == nil
	case 1:
		s, ok := got.(string)
		return ok && s == models[0]
	default:
		arr, ok := got.([]any)
		if !ok || len(arr) != len(models) {
			return false
		}
		for i, m := range models {
			if s, ok := arr[i].(string); !ok || s != m {
				return false
			}
		}
		return true
	}
}

// TestHelpersOpenLLMsPrimaryPanelSecondReadJudgeAndVerify exercises panel
// checks, stage-2 judges, second reads, and finding verification running
// directly on opencode + OpenLLMs capability-bar routing (WP-2538).
func TestHelpersOpenLLMsPrimaryPanelSecondReadJudgeAndVerify(t *testing.T) {
	type seenReq struct {
		Model   string
		Weakest any
		Paid    string
	}
	var mu sync.Mutex
	var reqs []seenReq

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body struct {
			Model   string `json:"model"`
			Routing struct {
				Weakest any    `json:"weakest"`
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
assert cfg.get("disabled_providers") == ["opencode", "opencode-go"], f"zen/opencode-go not disabled: {cfg}"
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
		if r.Paid != "never" {
			t.Errorf("request %+v did not send paid=never", r)
		}
		if r.Model == "review" && wireWeakestMatches(r.Weakest, core.ReviewFloorBar) {
			sawPanel = true
		}
		if r.Model == "review" && wireWeakestMatches(r.Weakest, core.ElevatedAuditBar) {
			sawJudge = true
		}
		if r.Model == "review-verify" && wireWeakestMatches(r.Weakest, core.ReviewFloorBar) {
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
	// Non-timeout errors mentioning a bare "quota" filename or per-minute quota must NOT trip the account breaker (c10689).
	if isHelperUsageLimitError(errors.New("failed to parse internal/core/review_quota_skip.go: syntax error")) {
		t.Errorf("filename containing quota falsely matched isHelperUsageLimitError")
	}
	if isHelperUsageLimitError(errors.New("temporary per-minute quota exceeded, retry shortly")) {
		t.Errorf("per-minute quota error falsely matched isHelperUsageLimitError")
	}
	if !isHelperUsageLimitError(errors.New("account quota exceeded: upgrade your plan")) {
		t.Errorf("genuine account quota exhaustion should match isHelperUsageLimitError")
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

// TestHelpersOpencodeSignedOutAndVerifyModelAttribution proves:
//  1. opencode Zen SignedIn=false does NOT block OpenLLMs helpers (c10646).
//  2. verify() never attributes Claude-executed verification calls to
//     openllms/review-verify if useOpenLLMs flips mid-run (c10648), and records
//     both models accurately when a verify stage actually splits across Claude
//     and OpenLLMs.
func TestHelpersOpencodeSignedOutAndVerifyModelAttribution(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OpenLLMs-Model", "kilo-vpn/meta/muse-ember-1.1:free")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"1","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer upstream.Close()

	t.Setenv("OPENLLMS_BASE_URL", upstream.URL)
	t.Setenv("OPENLLMS_API_KEY", "test-key")

	fakeCLI(t, "opencode", `#!/bin/sh
if [ "$1" = "run" ] && [ "$2" = "--help" ]; then
  echo 'Usage: opencode run [--format json]'
  exit 0
fi
python3 - "$OPENCODE_CONFIG_CONTENT" <<'PY'
import json, sys, urllib.request
cfg = json.loads(sys.argv[1])
opts = cfg["provider"]["openllms"]["options"]
req = urllib.request.Request(
    opts["baseURL"].rstrip("/") + "/chat/completions",
    data=json.dumps({"model": "review-verify", "messages": [{"role": "user", "content": "hi"}]}).encode(),
    headers={"Authorization": "Bearer " + opts["apiKey"], "Content-Type": "application/json"},
    method="POST",
)
with urllib.request.urlopen(req, timeout=5) as resp:
    resp.read()
PY
printf '{"type":"text","part":{"text":"{\"verdict\":\"confirmed\",\"evidence\":\"ok\"}"}}\n'
`)

	// 1. opencode reported as SignedIn=false (Zen signed out) still runs OpenLLMs helpers.
	no := false
	p := newTestProc(t)
	p.clis = []runnerCLI{{Name: "claude", SignedIn: &no}, {Name: "opencode", SignedIn: &no}}
	hDirect := &auditHelpers{CLI: "opencode", Model: "openllms/review-verify", Weakest: core.ReviewFloorBar, Verify: true}
	if e := p.newHelpers(newRun(time.Minute), hDirect, t.TempDir()); e.skip != "" || e.openLLMsBin == "" {
		t.Fatalf("direct opencode helper blocked by Zen SignedIn=false: skip=%q bin=%q", e.skip, e.openLLMsBin)
	}
	hFallback := &auditHelpers{CLI: "claude", Model: "haiku", FallbackCLI: "opencode", FallbackModel: "openllms/review-verify", Weakest: core.ReviewFloorBar, Verify: true}
	if e := p.newHelpers(newRun(time.Minute), hFallback, t.TempDir()); e.skip != "" || !e.usingLocalOpenLLMs() {
		t.Fatalf("fallback opencode helper blocked by Zen SignedIn=false: skip=%q usingLocalOpenLLMs=%v", e.skip, e.usingLocalOpenLLMs())
	}

	// 2. verify() runs on Claude; even if useOpenLLMs flips true after Claude runs,
	// r.Model must record "haiku", NOT "openllms/review-verify".
	yes := true
	fakeCLI(t, "claude", `#!/bin/sh
printf '{"type":"result","subtype":"success","is_error":false,"result":"{\"verdict\":\"confirmed\",\"evidence\":\"verified by claude\"}","structured_output":{"verdict":"confirmed","evidence":"verified by claude"},"session_id":"s1","total_cost_usd":0.001}\n'
`)
	p.clis = []runnerCLI{{Name: "claude", SignedIn: &yes}, {Name: "opencode", SignedIn: &no}}
	eClaude := p.newHelpers(newRun(time.Minute), hFallback, t.TempDir())
	if eClaude.skip != "" {
		t.Fatalf("newHelpers skipped: %q", eClaude.skip)
	}
	resDoc := map[string]any{
		"structured": map[string]any{
			"summary": "one finding",
			"findings": []any{
				map[string]any{"title": "Bug", "path": "a.go", "line": 10, "severity": "high", "problem": "p"},
			},
		},
	}
	// Flip useOpenLLMs concurrently only via a mock? Better: run real Claude verify
	// where claude succeeds, then also verify mixed Claude+OpenLLMs failover.
	eClaude.verify(context.Background(), resDoc, 0)
	if len(eClaude.runs) != 1 || eClaude.runs[0].Model != "haiku" {
		t.Fatalf("claude verify run = %+v, want Model=haiku", eClaude.runs)
	}

	// 3. Deterministic mixed-model failover inside verify(): finding returns
	// "refuted" on Claude in pass 1, then pass 2's confirmation call hits
	// Claude quota and fails over to OpenLLMs -> both models are recorded.
	claudeCountFile := filepath.Join(t.TempDir(), "claude-count")
	fakeCLI(t, "claude", "#!/bin/sh\necho x >> "+claudeCountFile+"\nN=$(wc -l < "+claudeCountFile+")\nif [ \"$N\" -eq 1 ]; then\n  printf '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"{\\\"verdict\\\":\\\"refuted\\\",\\\"evidence\\\":\\\"first check\\\"}\",\"structured_output\":{\"verdict\":\"refuted\",\"evidence\":\"first check\"},\"session_id\":\"s1\",\"total_cost_usd\":0.001}\\n'\n  exit 0\nfi\nprintf '{\"type\":\"result\",\"subtype\":\"error_during_execution\",\"is_error\":true,\"result\":\"weekly limit reached\"}\\n'\nexit 1\n")
	eMixed := p.newHelpers(newRun(time.Minute), hFallback, t.TempDir())
	resMixed := map[string]any{
		"structured": map[string]any{
			"summary": "one finding refuted then confirmed on failover",
			"findings": []any{
				map[string]any{"title": "Bug 1", "path": "a.go", "line": 10, "severity": "critical", "problem": "p1"},
			},
		},
	}
	eMixed.verify(context.Background(), resMixed, 0)
	if len(eMixed.runs) != 1 {
		t.Fatalf("mixed verify runs = %+v, want 1", eMixed.runs)
	}
	gotModel := eMixed.runs[0].Model
	if gotModel != "haiku+openllms/kilo-vpn/meta/muse-ember-1.1:free" {
		t.Fatalf("mixed verify Model = %q, want haiku+openllms/kilo-vpn/meta/muse-ember-1.1:free", gotModel)
	}
}

func TestHelperCombineNoToolsPassesOpencodeDenyAllOnOpenLLMs(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OpenLLMs-Model", "kilo-vpn/meta/muse-ember-1.1:free")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"{\"findings\":[],\"same\":[]}"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	t.Setenv("OPENLLMS_BASE_URL", upstream.URL)
	t.Setenv("OPENLLMS_API_KEY", "test-key")

	permFile := filepath.Join(t.TempDir(), "opencode-perm")
	fakeCLI(t, "opencode", "#!/bin/sh\nif [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then\n  echo 'Usage: opencode run [--format json]'\n  exit 0\nfi\nprintf '%s' \"$OPENCODE_PERMISSION\" > "+permFile+"\nprintf '{\"type\":\"text\",\"part\":{\"text\":\"{\\\"findings\\\":[],\\\"same\\\":[]}\"}}\\n'\n")

	p := newTestProc(t)
	h := &auditHelpers{CLI: "opencode", Model: "openllms/review", Weakest: core.ReviewFloorBar}
	e := p.newHelpers(newRun(time.Minute), h, t.TempDir())
	if e.skip != "" {
		t.Fatalf("newHelpers skipped: %q", e.skip)
	}
	res, err := e.callHelperNoTools(context.Background(), h.Model, "combine", combineSchema, 10*time.Second)
	if err != nil {
		t.Fatalf("callHelperNoTools: %v", err)
	}
	if len(res.out) == 0 {
		t.Fatalf("expected structured JSON answer")
	}
	gotPerm, err := os.ReadFile(permFile)
	if err != nil {
		t.Fatalf("read perm file: %v", err)
	}
	if !strings.Contains(string(gotPerm), `"*":"deny"`) {
		t.Fatalf("OPENCODE_PERMISSION = %q, want \"*\":\"deny\" for NoTools OpenLLMs helper", string(gotPerm))
	}
}

// TestNewHelpersStartupClaudeFallbackRewritesModelFromOpenLLMs proves that when
// an OpenLLMs-primary helper falls back to Claude at startup (e.g. opencode
// binary absent or OpenLLMs unavailable), newHelpers rewrites e.h.CLI to
// "claude" AND e.h.Model to the Claude fallback model ("haiku"), never leaving
// "openllms/review-verify" for `claude -p --model ...`.
func TestNewHelpersStartupClaudeFallbackRewritesModelFromOpenLLMs(t *testing.T) {
	// Put only a fake claude binary on PATH (no opencode).
	binDir := t.TempDir()
	claudeBin := filepath.Join(binDir, "claude")
	if err := os.WriteFile(claudeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv("OPENLLMS_BASE_URL", "")
	t.Setenv("OPENLLMS_API_KEY", "")

	p := newTestProc(t)
	h := &auditHelpers{
		CLI:           "opencode",
		Model:         "openllms/review-verify",
		FallbackCLI:   "claude",
		FallbackModel: "haiku",
		Weakest:       core.ReviewFloorBar,
		Panel: []panelCheck{
			{Name: "openllms_check", Ask: "a", Model: "openllms/review-verify", JudgeModel: "openllms/review"},
			{Name: "claude_check", Ask: "b", Model: "sonnet", JudgeModel: "opus"},
		},
	}
	e := p.newHelpers(newRun(time.Minute), h, t.TempDir())
	if e.skip != "" {
		t.Fatalf("newHelpers skipped unexpectedly: %q", e.skip)
	}
	if e.h.CLI != "claude" || e.h.Model != "haiku" {
		t.Fatalf("startup Claude fallback helper = CLI=%q Model=%q, want claude/haiku", e.h.CLI, e.h.Model)
	}
	// c12599: startup Claude fallback maps non-Claude panel and judge overrides
	// while preserving valid Claude overrides and leaving the caller slice untouched.
	if e.h.Panel[0].Model != "haiku" || e.h.Panel[0].JudgeModel != core.PipelineDefaultJudgmentModel {
		t.Fatalf("panel[0] after startup fallback = %+v, want Model=haiku JudgeModel=%q", e.h.Panel[0], core.PipelineDefaultJudgmentModel)
	}
	if e.h.Panel[1].Model != "sonnet" || e.h.Panel[1].JudgeModel != "opus" {
		t.Fatalf("panel[1] valid Claude overrides clobbered = %+v, want sonnet/opus", e.h.Panel[1])
	}
	// Original caller struct and slice must not be mutated.
	if h.CLI != "opencode" || h.Model != "openllms/review-verify" || h.Panel[0].Model != "openllms/review-verify" || h.Panel[0].JudgeModel != "openllms/review" {
		t.Fatalf("caller auditHelpers was mutated: %+v", h)
	}

	// Tier-4 models (fable, mythos) are treated as Sonnet-tier (never downgraded),
	// and non-Claude custom slugs map to FallbackModel instead of failing claude --model.
	for _, m := range []string{"sonnet", "opus", "fable", "mythos", "claude-sonnet-5-6"} {
		if !isSonnetTierHelperCall(m, panelLeadSchema) {
			t.Errorf("isSonnetTierHelperCall(%q) = false, want true", m)
		}
	}
	if got := e.claudeFallbackModelFor("deepseek-v4.1-flash"); got != "haiku" {
		t.Errorf("claudeFallbackModelFor(non-claude) = %q, want haiku", got)
	}
	if got := e.claudeFallbackModelFor("opus[1m]"); got != "opus[1m]" {
		t.Errorf("claudeFallbackModelFor(opus[1m]) = %q, want opus[1m]", got)
	}

	// Audit 6989.6: splitTokens must split claudeCostUSD proportionally alongside CostUSD.
	shares := splitTokens(tokenUse{Input: 300, CostUSD: 0.30, claudeCostUSD: 0.30}, 3)
	for i, sh := range shares {
		if sh.claudeCostUSD < 0.099 || sh.claudeCostUSD > 0.101 {
			t.Fatalf("splitTokens share[%d].claudeCostUSD = %v, want 0.10", i, sh.claudeCostUSD)
		}
	}

	// Audit 6989.7 & 7119.4: openLLMsRouteAndBar and helperGatewayRole must both
	// treat fable/mythos/sonnet/opus panel checks as elevated judge-tier.
	for _, m := range []string{"fable", "mythos", "sonnet", "opus"} {
		_, bar := e.openLLMsRouteAndBar(m, panelLeadSchema)
		if bar != core.ElevatedAuditBar {
			t.Errorf("openLLMsRouteAndBar(%q, panelLeadSchema) bar = %q, want %q", m, bar, core.ElevatedAuditBar)
		}
		if role := helperGatewayRole(m, panelLeadSchema); role != "judge" {
			t.Errorf("helperGatewayRole(%q, panelLeadSchema) = %q, want judge", m, role)
		}
	}
}

// Audit 6989.8, 6989.15, 6989.18, 6989.26: exercises runHelperModelUntil directly:
//  1. Sonnet/fable/mythos tier on OpenLLMs-primary helpers tries Claude first;
//  2. Transient non-limit Claude error on fable/mythos does NOT downgrade to OpenLLMs;
//  3. Transient non-limit Claude error on haiku rescues on OpenLLMs and logs the rescue;
//  4. Failed transient OpenLLMs fallback still preserves its token spend in metrics.
func TestRunHelperModelUntilRoutingAndTransientFallback(t *testing.T) {
	t.Run("sonnet_tier_tries_claude_first_on_openllms_primary", func(t *testing.T) {
		claudeCalls := 0
		binDir := t.TempDir()
		claudeLog := filepath.Join(binDir, "claude.log")
		claudeScript := "#!/bin/sh\necho called >> " + claudeLog + "\n" +
			`printf '{"type":"result","subtype":"success","is_error":false,"total_cost_usd":0.05,"structured_output":{"leads":[]}}\n'` + "\n"
		if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(claudeScript), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		p := newTestProc(t)
		h := &auditHelpers{
			CLI: "opencode", Model: "openllms/review",
			FallbackCLI: "claude", FallbackModel: "haiku",
			Weakest: core.ReviewFloorBar,
		}
		e := &helperEnv{
			run: newRun(time.Minute), h: h, work: t.TempDir(), p: p,
			bin: filepath.Join(binDir, "claude"),
		}
		e.setBackend(helperBackendLocalOpenLLMs)
		res, err := e.runHelperModelUntil(context.Background(), "fable", "prompt", panelLeadSchema, time.Now().Add(15*time.Second), 15*time.Second, true)
		if err != nil {
			t.Fatalf("runHelperModelUntil(fable) err = %v", err)
		}
		raw, _ := os.ReadFile(claudeLog)
		claudeCalls = strings.Count(string(raw), "called")
		if claudeCalls != 1 {
			t.Fatalf("expected Claude to handle fable first (calls=%d), got res=%+v", claudeCalls, res)
		}
		if res.tokens.claudeCostUSD < 0.049 {
			t.Errorf("expected claudeCostUSD=0.05, got %v", res.tokens.claudeCostUSD)
		}
	})

	t.Run("transient_claude_error_does_not_downgrade_fable_but_rescues_haiku_and_logs", func(t *testing.T) {
		var openLLMsCalls int
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			openLLMsCalls++
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-flash")
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"{\"leads\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
		}))
		defer upstream.Close()
		t.Setenv("OPENLLMS_BASE_URL", upstream.URL)
		t.Setenv("OPENLLMS_API_KEY", "test-key")

		fakeCLI(t, "claude", "#!/bin/sh\necho 'transient crash' >&2\nexit 1\n")
		fakeCLI(t, "opencode", "#!/bin/sh\nif [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then\n  echo 'Usage: opencode run [--format json]'\n  exit 0\nfi\nprintf '{\"type\":\"text\",\"part\":{\"text\":\"{\\\"leads\\\":[]}\"}}\\n'\n")

		p := newTestProc(t)
		run := newRun(time.Minute)
		h := &auditHelpers{
			CLI: "claude", Model: "haiku",
			FallbackCLI: "opencode", FallbackModel: "openllms/review",
			Weakest: core.ReviewFloorBar,
		}
		e := p.newHelpers(run, h, t.TempDir())
		if e.skip != "" {
			t.Fatalf("newHelpers skipped: %q", e.skip)
		}

		// Fable transient error must NOT silently fall back to OpenLLMs.
		if _, err := e.runHelperModelUntil(context.Background(), "fable", "prompt", panelLeadSchema, time.Now().Add(15*time.Second), 15*time.Second, true); err == nil {
			t.Fatal("fable transient Claude error unexpectedly succeeded via OpenLLMs downgrade")
		}
		if openLLMsCalls != 0 {
			t.Fatalf("fable transient error hit OpenLLMs %d time(s), want 0", openLLMsCalls)
		}

		// Haiku transient error rescues via OpenLLMs and logs the rescue without tripping claudeExhausted.
		res, err := e.runHelperModelUntil(context.Background(), "haiku", "prompt", panelLeadSchema, time.Now().Add(15*time.Second), 15*time.Second, true)
		if err != nil || len(res.out) == 0 {
			t.Fatalf("haiku transient rescue failed: res=%+v err=%v", res, err)
		}
		if e.claudeExhausted.Load() {
			t.Error("transient non-limit error must not mark claudeExhausted")
		}
		if !strings.Contains(string(run.out.raw), "transient error") {
			t.Errorf("expected rescue warning logged to run.out, got %q", string(run.out.raw))
		}
	})

	// Audit 7051.7: when OpenLLMs is primary and Claude fallback hits a usage limit,
	// runHelperModelUntil must return the original OpenLLMs error (NOT errHelperLimit)
	// so batch verify/read splits into individual OpenLLMs calls instead of aborting.
	t.Run("openllms_primary_claude_fallback_limit_does_not_return_errHelperLimit", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"bad batch output"}}`))
		}))
		defer upstream.Close()
		t.Setenv("OPENLLMS_BASE_URL", upstream.URL)
		t.Setenv("OPENLLMS_API_KEY", "test-key")

		fakeCLI(t, "claude", "#!/bin/sh\necho \"You've hit your limit\" >&2\nexit 1\n")
		fakeCLI(t, "opencode", "#!/bin/sh\nif [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then\n  echo 'Usage: opencode run [--format json]'\n  exit 0\nfi\necho 'invalid json response'\nexit 1\n")

		p := newTestProc(t)
		run := newRun(time.Minute)
		h := &auditHelpers{
			CLI: "opencode", Model: "openllms/review",
			FallbackCLI: "claude", FallbackModel: "haiku",
			Weakest: core.ReviewFloorBar,
		}
		e := p.newHelpers(run, h, t.TempDir())
		if e.skip != "" || !e.usingLocalOpenLLMs() {
			t.Fatalf("expected OpenLLMs primary, skip=%q usingLocalOpenLLMs=%v", e.skip, e.usingLocalOpenLLMs())
		}
		_, err := e.runHelperModelUntil(context.Background(), "openllms/review-verify", "batch prompt", verifyBatchSchema, time.Now().Add(15*time.Second), 15*time.Second, true)
		if err == nil {
			t.Fatal("expected error from failing OpenLLMs batch")
		}
		if errors.Is(err, errHelperLimit) {
			t.Fatalf("OpenLLMs-primary batch returned errHelperLimit (%v), which aborts batch splitting even though OpenLLMs is primary", err)
		}
		if !e.claudeExhausted.Load() {
			t.Error("expected claudeExhausted=true after Claude fallback hit usage limit")
		}
	})

	// Audit 7051.9: failed transient OpenLLMs rescue preserves fallback tokens and logs failure.
	t.Run("failed_transient_rescue_preserves_tokens_and_logs", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer upstream.Close()
		t.Setenv("OPENLLMS_BASE_URL", upstream.URL)
		t.Setenv("OPENLLMS_API_KEY", "test-key")

		fakeCLI(t, "claude", "#!/bin/sh\n"+`printf '{"type":"result","subtype":"error","is_error":true,"result":"transient crash","total_cost_usd":0.02,"usage":{"input_tokens":100,"output_tokens":10}}\n'`+"\nexit 1\n")
		fakeCLI(t, "opencode", "#!/bin/sh\nif [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then\n  echo 'Usage: opencode run [--format json]'\n  exit 0\nfi\n"+`printf '{"type":"step_finish","part":{"tokens":{"input":250,"output":25},"cost":0.01}}\n'`+"\nexit 1\n")

		p := newTestProc(t)
		run := newRun(time.Minute)
		h := &auditHelpers{
			CLI: "claude", Model: "haiku",
			FallbackCLI: "opencode", FallbackModel: "openllms/review",
			Weakest: core.ReviewFloorBar,
		}
		e := p.newHelpers(run, h, t.TempDir())
		res, err := e.runHelperModelUntil(context.Background(), "haiku", "prompt", panelLeadSchema, time.Now().Add(15*time.Second), 15*time.Second, true)
		if err == nil {
			t.Fatal("expected error when both Claude and fallback fail")
		}
		if res.tokens.Input < 350 || res.tokens.Output < 35 {
			t.Errorf("failed transient rescue dropped tokens: got %+v, want input>=350 output>=35", res.tokens)
		}
		if res.tokens.claudeCostUSD < 0.019 || res.tokens.claudeCostUSD > 0.021 {
			t.Errorf("claudeCostUSD = %v, want 0.02 (only Claude share)", res.tokens.claudeCostUSD)
		}
		if !strings.Contains(string(run.out.raw), "also failed") {
			t.Errorf("expected failed rescue log line, got %q", string(run.out.raw))
		}
	})

	// Audit 7051.11: helperRun.addMetrics nil->0->accumulate and reused-check preservation.
	t.Run("addMetrics_claude_cost_accumulation_and_reuse", func(t *testing.T) {
		var r helperRun
		if r.ClaudeCostUSD != nil {
			t.Fatalf("initial ClaudeCostUSD = %v, want nil", r.ClaudeCostUSD)
		}
		r.addMetrics(tokenUse{Input: 100, CostUSD: 0.05, claudeCostUSD: 0}, "open-1", 1)
		if r.ClaudeCostUSD == nil || *r.ClaudeCostUSD != 0 {
			t.Fatalf("after OpenLLMs call ClaudeCostUSD = %v, want pointer to 0", r.ClaudeCostUSD)
		}
		near := func(got, want float64) bool { return math.Abs(got-want) < 1e-9 }
		r.addMetrics(tokenUse{Input: 200, CostUSD: 0.12, claudeCostUSD: 0.12}, "claude-1", 1)
		if !near(r.CostUSD, 0.17) || !near(*r.ClaudeCostUSD, 0.12) {
			t.Fatalf("after Claude judge CostUSD=%v ClaudeCostUSD=%v, want 0.17 / 0.12", r.CostUSD, *r.ClaudeCostUSD)
		}
		// A reused run that already carries an earlier Claude cost must keep it
		// when the re-run aggregate is folded in (mirrors the reused[i].addMetrics path).
		prior := 0.03
		reused := helperRun{CostUSD: 0.03, ClaudeCostUSD: &prior}
		reused.addMetrics(tokenUse{CostUSD: r.CostUSD, claudeCostUSD: *r.ClaudeCostUSD}, "", r.LLMCalls)
		if reused.ClaudeCostUSD == nil || !near(*reused.ClaudeCostUSD, 0.15) || !near(reused.CostUSD, 0.20) {
			t.Fatalf("reused CostUSD=%v ClaudeCostUSD=%v, want 0.20 / 0.15", reused.CostUSD, reused.ClaudeCostUSD)
		}
	})

	// c12600 / Audit 7119.6 / Audit 7638.2: restoreLimit and noteClaudeFallbackLimit
	// record claudeExhausted without tripping limitHit when OpenLLMs is primary.
	t.Run("restoreLimit_restores_claudeExhausted_when_openllms_primary_with_claude_fallback", func(t *testing.T) {
		mk := func() *helperEnv {
			e := &helperEnv{
				h:                 &auditHelpers{CLI: core.GatewayCLI, Model: "openllms/review", FallbackCLI: "claude", FallbackModel: "haiku"},
				bin:               "/usr/bin/claude",
				gatewayProxyReady: true,
			}
			e.setBackend(helperBackendGateway)
			return e
		}
		before := mk()
		before.noteClaudeFallbackLimit(errors.New("account quota exceeded: upgrade your plan"))
		if before.limitHit.Load() {
			t.Fatal("noteClaudeFallbackLimit must not set limitHit while OpenLLMs is active")
		}
		hit, msg := before.snapshotLimit()
		if !hit {
			t.Fatal("expected snapshotLimit hit=true after noteClaudeFallbackLimit")
		}
		after := mk()
		after.restoreLimit(hit, msg)
		if !after.claudeExhausted.Load() || after.canFallbackToClaude() || after.limitHit.Load() {
			t.Fatalf("after restoreLimit: claudeExhausted=%v canFallbackToClaude=%v limitHit=%v, want true/false/false",
				after.claudeExhausted.Load(), after.canFallbackToClaude(), after.limitHit.Load())
		}
	})

	// Audit 7638.2: concurrent gateway->local OpenLLMs failover keeps
	// usingOpenLLMs() continuously true so sibling helper goroutines never
	// observe a window where !usingOpenLLMs() && claudeExhausted/limitHit.
	t.Run("concurrent_gateway_to_local_failover_has_no_non_openllms_window", func(t *testing.T) {
		var gwCalls, localCalls atomic.Int32
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gwCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(core.GatewayHelperChatResponse{
				HTTPStatus: http.StatusTooManyRequests,
				ErrorKind:  "call_limit",
				Error:      "helper call limit reached",
			})
		}))
		defer apiSrv.Close()

		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			localCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-flash")
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"{\"leads\":[]}"},"finish_reason":"stop"}]}`))
		}))
		defer upstream.Close()
		t.Setenv("OPENLLMS_BASE_URL", upstream.URL)
		t.Setenv("OPENLLMS_API_KEY", "test-key")
		fakeCLI(t, "opencode", "#!/bin/sh\nif [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then\n  echo 'Usage: opencode run [--format json]'\n  exit 0\nfi\nprintf '{\"type\":\"text\",\"part\":{\"text\":\"{\\\"leads\\\":[]}\"}}\\n'\n")

		p := &runnerProc{c: &cli{cfg: Config{Server: apiSrv.URL, Token: "tok"}, out: io.Discard, err: io.Discard}}
		e := p.newHelpers(&jobRun{id: 113, out: newLogSink(), timeout: time.Minute}, &auditHelpers{
			CLI: core.GatewayCLI, Model: "openllms/review",
			FallbackCLI: "claude", FallbackModel: "haiku",
			Weakest: core.ReviewFloorBar,
		}, t.TempDir())
		e.noteClaudeFallbackLimit(errors.New("You've hit your weekly limit"))
		if e.limitHit.Load() || !e.usingGateway() {
			t.Fatalf("precondition: limitHit=%v usingGateway=%v", e.limitHit.Load(), e.usingGateway())
		}

		const workers = 6
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		var sawNonOpenLLMs atomic.Bool
		stopWatch := make(chan struct{})
		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			for {
				select {
				case <-stopWatch:
					return
				default:
					if !e.usingOpenLLMs() {
						sawNonOpenLLMs.Store(true)
					}
				}
			}
		}()
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := e.callHelper(context.Background(), "openllms/review", "prompt", panelLeadSchema, 15*time.Second)
				errs <- err
			}()
		}
		wg.Wait()
		close(stopWatch)
		<-watchDone
		close(errs)
		for err := range errs {
			if err != nil {
				t.Errorf("concurrent helper failed during gateway->local failover: %v", err)
			}
		}
		if sawNonOpenLLMs.Load() {
			t.Error("observed !usingOpenLLMs() during gateway->local OpenLLMs transition")
		}
		if !e.usingLocalOpenLLMs() || e.limitHit.Load() {
			t.Fatalf("post-failover: usingLocalOpenLLMs=%v limitHit=%v, want true/false", e.usingLocalOpenLLMs(), e.limitHit.Load())
		}
	})

	// Audit 7638.3: when FallbackCLI=="gateway" and server gateway is
	// unavailable, budget-exhausted, or not ready on a resumed runner,
	// activateOpenLLMsFallback (via both restoreLimit and live Claude usage
	// limits) falls through to local opencode/openllms instead of tripping limitHit.
	t.Run("fallback_gateway_falls_through_to_local_openllms_on_unavailable_or_unready", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			proxyReady  bool
			unavailable bool
			budgetHit   bool
		}{
			{"gateway_unavailable", true, true, false},
			{"gateway_budget_hit", true, false, true},
			{"gateway_not_ready", false, false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := &helperEnv{
					h:                  &auditHelpers{CLI: "claude", Model: "haiku", FallbackCLI: core.GatewayCLI, FallbackModel: "openllms/review"},
					gatewayProxyReady:  tc.proxyReady,
					openLLMsBin:        "/usr/bin/opencode",
					openLLMsConfigured: true,
				}
				e.gatewayUnavailable.Store(tc.unavailable)
				e.gatewayBudgetHit.Store(tc.budgetHit)
				e.restoreLimit(true, "weekly limit")
				if !e.usingLocalOpenLLMs() || e.usingGateway() || e.limitHit.Load() || !e.claudeExhausted.Load() {
					t.Fatalf("%s restoreLimit: local=%v gateway=%v limitHit=%v claudeExhausted=%v, want true/false/false/true",
						tc.name, e.usingLocalOpenLLMs(), e.usingGateway(), e.limitHit.Load(), e.claudeExhausted.Load())
				}
			})
		}

		// Live Claude usage limit with FallbackCLI=="gateway" and gatewayUnavailable=true
		// must fail over to local opencode/openllms rather than returning errHelperLimit.
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-flash")
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"{\"leads\":[]}"},"finish_reason":"stop"}]}`))
		}))
		defer upstream.Close()
		t.Setenv("OPENLLMS_BASE_URL", upstream.URL)
		t.Setenv("OPENLLMS_API_KEY", "test-key")
		fakeCLI(t, "claude", "#!/bin/sh\necho \"You've hit your weekly limit\" >&2\nexit 1\n")
		fakeCLI(t, "opencode", "#!/bin/sh\nif [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then\n  echo 'Usage: opencode run [--format json]'\n  exit 0\nfi\nprintf '{\"type\":\"text\",\"part\":{\"text\":\"{\\\"leads\\\":[]}\"}}\\n'\n")

		p := newTestProc(t)
		e := p.newHelpers(&jobRun{id: 114, out: newLogSink(), timeout: time.Minute}, &auditHelpers{
			CLI: "claude", Model: "haiku",
			FallbackCLI: core.GatewayCLI, FallbackModel: "openllms/review",
			Weakest: core.ReviewFloorBar,
		}, t.TempDir())
		e.gatewayUnavailable.Store(true)
		res, err := e.callHelper(context.Background(), "haiku", "prompt", panelLeadSchema, 15*time.Second)
		if err != nil || len(res.out) == 0 {
			t.Fatalf("live Claude limit failover to local OpenLLMs failed: res=%+v err=%v", res, err)
		}
		if !e.usingLocalOpenLLMs() || e.limitHit.Load() || !e.claudeExhausted.Load() {
			t.Fatalf("post-live-failover: local=%v limitHit=%v claudeExhausted=%v, want true/false/true",
				e.usingLocalOpenLLMs(), e.limitHit.Load(), e.claudeExhausted.Load())
		}
	})

	// Audit 7523.2: when Claude is primary and fails over cleanly to OpenLLMs
	// on a Claude usage limit, snapshotLimit must report hit=true with the
	// recorded message so a resumed helperEnv activates OpenLLMs failover
	// immediately instead of retrying Claude (including across chained restarts).
	t.Run("claude_primary_failover_persists_across_restart_handoff", func(t *testing.T) {
		claudeHits := filepath.Join(t.TempDir(), "claude-hits")
		fakeCLI(t, "claude", "#!/bin/sh\necho x >> "+claudeHits+"\necho \"You've hit your weekly limit\" >&2\nexit 1\n")

		var gwCalls atomic.Int32
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gwCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(core.GatewayHelperChatResponse{
				HTTPStatus: http.StatusOK,
				Model:      "openllms/deepseek/deepseek-v4.1-flash",
				Content:    `{"leads":[]}`,
			})
		}))
		defer apiSrv.Close()

		mk := func(proxyReady bool) *helperEnv {
			var p *runnerProc
			if proxyReady {
				p = &runnerProc{c: &cli{cfg: Config{Server: apiSrv.URL, Token: "tok"}, out: io.Discard, err: io.Discard}}
			} else {
				p = &runnerProc{}
			}
			return p.newHelpers(&jobRun{id: 112, out: newLogSink(), timeout: time.Minute}, &auditHelpers{
				CLI: "claude", Model: "haiku",
				FallbackCLI: core.GatewayCLI, FallbackModel: "openllms/review",
				Weakest: core.ReviewFloorBar,
			}, t.TempDir())
		}

		before := mk(true)
		res1, err := before.callHelper(context.Background(), "haiku", "prompt", panelLeadSchema, 15*time.Second)
		if err != nil {
			t.Fatalf("initial callHelper failover failed: %v", err)
		}
		if !before.usingGateway() || !before.claudeExhausted.Load() || res1.model != "openllms/deepseek/deepseek-v4.1-flash" {
			t.Fatalf("before failover state: useGateway=%v claudeExhausted=%v model=%q", before.usingGateway(), before.claudeExhausted.Load(), res1.model)
		}
		hit, msg := before.snapshotLimit()
		if !hit || !strings.Contains(msg, "weekly limit") {
			t.Fatalf("snapshotLimit() after Claude->OpenLLMs failover = (%v, %q), want (true, weekly limit message)", hit, msg)
		}

		// Resumed helperEnv must immediately route via gateway proxy without touching Claude.
		resumed := mk(true)
		resumed.restoreLimit(hit, msg)
		if !resumed.claudeExhausted.Load() || !resumed.usingGateway() || resumed.limitHit.Load() {
			t.Fatalf("resumed state: claudeExhausted=%v useGateway=%v limitHit=%v", resumed.claudeExhausted.Load(), resumed.usingGateway(), resumed.limitHit.Load())
		}
		if _, err := resumed.callHelper(context.Background(), "haiku", "prompt2", panelLeadSchema, 15*time.Second); err != nil {
			t.Fatalf("resumed callHelper failed: %v", err)
		}
		hitsData, _ := os.ReadFile(claudeHits)
		if got := strings.Count(string(hitsData), "x"); got != 1 {
			t.Fatalf("claude invocation count = %d, want 1 (resumed env must not retry Claude)", got)
		}
		if gwCalls.Load() != 2 {
			t.Fatalf("gateway proxy calls = %d, want 2", gwCalls.Load())
		}

		// Chained second restart preserves both flag and message; if fallback is
		// unavailable on the next host, limitHit trips with the original message.
		hit2, msg2 := resumed.snapshotLimit()
		if !hit2 || !strings.Contains(msg2, "weekly limit") {
			t.Fatalf("chained snapshotLimit() = (%v, %q), want (true, weekly limit message)", hit2, msg2)
		}
		resumedNoGW := mk(false)
		resumedNoGW.restoreLimit(hit2, msg2)
		if !resumedNoGW.claudeExhausted.Load() || !resumedNoGW.limitHit.Load() || !strings.Contains(resumedNoGW.limitMsg, "weekly limit") {
			t.Fatalf("resumedNoGW state: claudeExhausted=%v limitHit=%v limitMsg=%q", resumedNoGW.claudeExhausted.Load(), resumedNoGW.limitHit.Load(), resumedNoGW.limitMsg)
		}
	})

	// c12601 / Audit 7119.3: tryTransientOpenLLMsFallback falls through from
	// server gateway (no_gateway/call_limit) to local opencode/openllms even
	// though FallbackCLI=="gateway" (not "opencode").
	for _, kind := range []string{"no_gateway", "call_limit"} {
		t.Run("transient_fallback_gateway_"+kind+"_rescues_via_local_openllms", func(t *testing.T) {
			var gwCalls, localCalls atomic.Int32
			apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gwCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(core.GatewayHelperChatResponse{
					HTTPStatus: http.StatusServiceUnavailable,
					ErrorKind:  kind,
					Error:      kind,
				})
			}))
			defer apiSrv.Close()

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				localCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-flash")
				_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"{\"leads\":[]}"},"finish_reason":"stop"}]}`))
			}))
			defer upstream.Close()
			t.Setenv("OPENLLMS_BASE_URL", upstream.URL)
			t.Setenv("OPENLLMS_API_KEY", "test-key")

			fakeCLI(t, "opencode", "#!/bin/sh\nif [ \"$1\" = \"run\" ] && [ \"$2\" = \"--help\" ]; then\n  echo 'Usage: opencode run [--format json]'\n  exit 0\nfi\nprintf '{\"type\":\"text\",\"part\":{\"text\":\"{\\\"leads\\\":[]}\"}}\\n'\n")
			p := &runnerProc{c: &cli{cfg: Config{Server: apiSrv.URL, Token: "tok"}, out: io.Discard, err: io.Discard}}
			e := p.newHelpers(&jobRun{id: 109, out: newLogSink(), timeout: time.Minute}, &auditHelpers{
				CLI: "claude", Model: "haiku",
				FallbackCLI: core.GatewayCLI, FallbackModel: "openllms/review",
				Weakest: core.ReviewFloorBar,
			}, t.TempDir())
			e.gatewayProxyReady = true
			e.openLLMsConfigured = true

			res, rescued := e.tryTransientOpenLLMsFallback(context.Background(), "haiku", "prompt", panelLeadSchema, 15*time.Second, true, errors.New("transient claude crash"))
			if !rescued || len(res.out) == 0 {
				t.Fatalf("%s: expected local OpenLLMs rescue, got rescued=%v res=%+v", kind, rescued, res)
			}
			if gwCalls.Load() != 1 {
				t.Errorf("%s: gateway calls = %d, want 1", kind, gwCalls.Load())
			}
		})
	}
}
