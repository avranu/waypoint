package core

import (
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestSafetyRoutingConfig(t *testing.T) {
	if got := gatewayModels("task_safety"); !slices.Equal(got, []string{"extract/safety"}) {
		t.Fatalf("gatewayModels(task_safety) = %v, want [extract/safety]", got)
	}
	if safetyFloorBar != reviewFloorBar {
		t.Fatalf("safetyFloorBar = %q, want %q", safetyFloorBar, reviewFloorBar)
	}

	r := safetyRouting("issue")
	if r.prefix != "wp-safety-issue" || r.paid != "never" || r.priority != "" || r.weakest != safetyFloorBar {
		t.Fatalf("safetyRouting(issue) = %+v", r)
	}
	if empty := safetyRouting(""); empty.prefix != "wp-safety" {
		t.Fatalf("safetyRouting('') prefix = %q, want wp-safety", empty.prefix)
	}

	sr := safetySurplusRouting("drill")
	if sr.prefix != "wp-safety-drill" || sr.paid != "never" || sr.priority != prioritySurplus || sr.weakest != safetyFloorBar {
		t.Fatalf("safetySurplusRouting(drill) = %+v", sr)
	}

	t.Setenv("WP_SAFETY_EXCLUDE", "ollama-slow/*, zhipu/glm-4.6v-flash  cohere/command-a-translate")
	wantEx := []string{"ollama-slow/*", "zhipu/glm-4.6v-flash", "cohere/command-a-translate"}
	if got := gatewaySafetyExclude(); !slices.Equal(got, wantEx) {
		t.Fatalf("gatewaySafetyExclude() = %v, want %v", got, wantEx)
	}
}

func TestSafetyRoutingRunSafetyAI(t *testing.T) {
	e := newEnv(t)
	var out struct {
		OK bool `json:"ok"`
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
		"required":             []string{"ok"},
		"additionalProperties": false,
	}

	// 1. Unconfigured task_safety returns errNoModel.
	if _, _, err := e.s.runSafetyAI(e.ctx, "issue", "sys", "prompt", schema, &out); !errors.Is(err, errNoModel) {
		t.Fatalf("unconfigured err = %v, want errNoModel", err)
	}

	g := &fakeGateway{
		answer: `{"ok": true}`,
		served: "deepseek/deepseek-v4.1-flash",
	}
	gw := httptest.NewServer(g)
	defer gw.Close()
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}

	// 2. Standard runSafetyAI attaches extract/safety, wp-safety-<kind>-... X-Request-ID,
	// paid=never, weakest=reviewFloorBar, and returns (model, requestID, nil).
	t.Setenv("WP_SAFETY_EXCLUDE", "")
	model, reqID, err := e.s.runSafetyAI(e.ctx, "issue", "sys", "prompt", schema, &out)
	if err != nil {
		t.Fatalf("runSafetyAI failed: %v", err)
	}
	if !out.OK {
		t.Fatalf("decoded out = %+v, want OK=true", out)
	}
	if model != "LLM gateway · deepseek/deepseek-v4.1-flash" {
		t.Errorf("model = %q", model)
	}
	if !strings.HasPrefix(reqID, "wp-safety-issue-") {
		t.Errorf("requestID = %q, want prefix wp-safety-issue-", reqID)
	}
	g.mu.Lock()
	body := g.bodies[len(g.bodies)-1]
	headerID := g.ids[len(g.ids)-1]
	g.mu.Unlock()
	if headerID != reqID {
		t.Errorf("header X-Request-ID = %q, returned %q", headerID, reqID)
	}
	if body["model"] != gatewaySafetyPurpose || body["fallbacks"] != nil {
		t.Errorf("model=%v fallbacks=%v, want %q with no fallbacks", body["model"], body["fallbacks"], gatewaySafetyPurpose)
	}
	rt, _ := body["routing"].(map[string]any)
	if rt["paid"] != "never" || rt["weakest"] != reviewFloorBar || rt["priority"] != nil {
		t.Errorf("routing = %v, want paid=never weakest=%s no priority", rt, reviewFloorBar)
	}
	if body["exclude"] != nil {
		t.Errorf("exclude = %v, want nil when WP_SAFETY_EXCLUDE is unset", body["exclude"])
	}

	// 3. WP_SAFETY_EXCLUDE merges with caller-supplied excludes without mutating caller slices
	// and without widening exact excludes.
	t.Setenv("WP_SAFETY_EXCLUDE", "ollama-slow/*, zhipu/glm-4.6v-flash")
	callerSlice := make([]string, 1, 8)
	callerSlice[0] = "opencode/exact-model"
	ctxWithExact := withGatewayExcludeExact(e.ctx, callerSlice)
	beforeCaller := slices.Clone(gatewayExcludeOf(ctxWithExact))
	_, reqID, err = e.s.runSafetyAI(ctxWithExact, "xcheck", "sys", "prompt", schema, &out)
	if err != nil {
		t.Fatalf("runSafetyAI with excludes failed: %v", err)
	}
	if !strings.HasPrefix(reqID, "wp-safety-xcheck-") {
		t.Errorf("requestID = %q, want prefix wp-safety-xcheck-", reqID)
	}
	if !slices.Equal(gatewayExcludeOf(ctxWithExact), beforeCaller) {
		t.Errorf("caller exclude slice mutated: got %v, want %v", gatewayExcludeOf(ctxWithExact), beforeCaller)
	}
	g.mu.Lock()
	body = g.bodies[len(g.bodies)-1]
	g.mu.Unlock()
	var gotEx []string
	if rawEx, ok := body["exclude"].([]any); ok {
		for _, v := range rawEx {
			if s, ok := v.(string); ok {
				gotEx = append(gotEx, s)
			}
		}
	}
	wantEx := []string{"opencode/exact-model", "ollama-slow/*", "zhipu/glm-4.6v-flash", "*/glm-4.6v-flash"}
	if !slices.Equal(gotEx, wantEx) {
		t.Errorf("merged exclude = %v, want %v", gotEx, wantEx)
	}

	// 4. Caller-supplied safetySurplusRouting is preserved (not overwritten by safetyRouting).
	t.Setenv("WP_SAFETY_EXCLUDE", "")
	surplusCtx := withGatewayRouting(e.ctx, safetySurplusRouting("drill"))
	_, reqID, err = e.s.runSafetyAI(surplusCtx, "issue", "sys", "prompt", schema, &out)
	if err != nil {
		t.Fatalf("runSafetyAI surplus failed: %v", err)
	}
	if !strings.HasPrefix(reqID, "wp-safety-drill-") {
		t.Errorf("surplus requestID = %q, want prefix wp-safety-drill-", reqID)
	}
	g.mu.Lock()
	body = g.bodies[len(g.bodies)-1]
	g.mu.Unlock()
	rt, _ = body["routing"].(map[string]any)
	if rt["priority"] != prioritySurplus || rt["paid"] != "never" || rt["weakest"] != reviewFloorBar {
		t.Errorf("surplus routing = %v", rt)
	}

	// 5. Enforces safetyFloorBar on no_model_at_bar (never silently drops weakest and retries).
	g.mu.Lock()
	beforeReqs := len(g.bodies)
	g.noBar = 1
	g.mu.Unlock()
	if _, _, err := e.s.runSafetyAI(e.ctx, "req", "sys", "prompt", schema, &out); err == nil {
		t.Fatal("expected error on no_model_at_bar, got nil")
	}
	g.mu.Lock()
	afterReqs := len(g.bodies)
	lastBody := g.bodies[len(g.bodies)-1]
	g.mu.Unlock()
	if afterReqs != beforeReqs+1 {
		t.Errorf("no_model_at_bar made %d requests, want 1 (must not retry without bar)", afterReqs-beforeReqs)
	}
	rt, _ = lastBody["routing"].(map[string]any)
	if rt["weakest"] != reviewFloorBar {
		t.Errorf("last request weakest = %v, want %s", rt["weakest"], reviewFloorBar)
	}
}

func TestSafetyRoutingModelFamily(t *testing.T) {
	cases := map[string]string{
		"LLM gateway · deepseek/deepseek-v4.1-flash":  "deepseek",
		"Claude Proxy · deepseek/deepseek-v4.1-flash": "deepseek",
		"LLM gateway · anthropic/claude-haiku-5-5":    "claude",
		"openai/gpt-5-mini":                           "gpt",
		"openai/o3-mini":                              "gpt",
		"google/gemini-3-flash":                       "gemini",
		"xai/grok-4.7-medium":                         "grok",
		"mistralai/codestral-2501":                    "mistral",
		"opencode/muse-spark-1.3-contributor-free":    "muse",
		"opencode/mimo-v2.6-flash-free":               "mimo",
		"openrouter/qwen/qwen3-235b-a22b":             "qwen",
		"moonshotai/kimi-k2":                          "kimi",
		"zhipu/glm-4.6v-flash":                        "glm",
		"minimax/minimax-m2":                          "minimax",
		"nvidia/nemotron-3-ultra-free":                "nemotron",
		"meta-llama/llama-3.3-70b-instruct":           "llama",
		"aisingapore/gemma-sea-lion-v5":               "sealion",
		"google/gemma-3-27b":                          "gemma",
		"cohere/command-a-translate":                  "cohere",
		"microsoft/phi-4":                             "phi",
		"ibm/granite-3.3-8b":                          "granite",
		"stepfun/step-2-16k":                          "step",
		"bytedance/doubao-1.5-pro":                    "doubao",
		"tencent/hunyuan-turbo":                       "hunyuan",
		"01-ai/yi-large":                              "yi",
		"free":                                        "",
		"extract/safety":                              "",
		"LLM gateway · extract/safety":                "",
		"":                                            "",
	}
	for in, want := range cases {
		if got := safetyModelFamily(in); got != want {
			t.Errorf("safetyModelFamily(%q) = %q, want %q", in, got, want)
		}
	}
}
