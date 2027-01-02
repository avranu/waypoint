package core

import (
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestSafetyRoutingConfig(t *testing.T) {
	if got := gatewayModels("task_safety"); !slices.Equal(got, []string{"extract/safety", "free"}) {
		t.Fatalf("gatewayModels(task_safety) = %v, want [extract/safety free]", got)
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
	if body["model"] != gatewaySafetyPurpose {
		t.Errorf("model=%v, want %q", body["model"], gatewaySafetyPurpose)
	}
	var gotFB []string
	if rawFB, ok := body["fallbacks"].([]any); ok {
		for _, v := range rawFB {
			if s, ok := v.(string); ok {
				gotFB = append(gotFB, s)
			}
		}
	}
	if !slices.Equal(gotFB, []string{gatewayFreeRoute}) {
		t.Errorf("fallbacks=%v, want [%s]", gotFB, gatewayFreeRoute)
	}
	rt, _ := body["routing"].(map[string]any)
	if rt["paid"] != "never" || !weakestMatches(rt["weakest"], reviewFloorBar) || rt["priority"] != nil {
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
	if rt["priority"] != prioritySurplus || rt["paid"] != "never" || !weakestMatches(rt["weakest"], reviewFloorBar) {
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
	if !weakestMatches(rt["weakest"], reviewFloorBar) {
		t.Errorf("last request weakest = %v, want %s", rt["weakest"], reviewFloorBar)
	}
}

func TestSafetyRoutingModelFamilyAndExcludes(t *testing.T) {
	famCases := map[string][]string{
		"LLM gateway · deepseek/deepseek-v4.1-flash":               {"deepseek"},
		"Claude Proxy · deepseek/deepseek-v4.1-flash":              {"deepseek"},
		"LLM gateway · anthropic/claude-haiku-5-5":                 {"claude"},
		"openai/gpt-5-mini":                                        {"gpt"},
		"openai/o3-mini":                                           {"gpt"},
		"google/gemini-3-flash":                                    {"gemini"},
		"xai/grok-4.7-medium":                                      {"grok"},
		"mistralai/codestral-2501":                                 {"mistral"},
		"opencode/muse-spark-1.3-contributor-free":                 {"muse"},
		"opencode/mimo-v2.6-flash-free":                            {"mimo"},
		"nvidia/inkling-2-mini":                                    {"inkling"},
		"runcomputer/inkling-2-mini":                               {"inkling"},
		"upstage/solar-mini-4-5:free":                              {"solar"},
		"kilo/recursive/flint-v1.1:free":                           {"flint"},
		"nvidia/qwen/qwen4-35b-a3b":                                {"qwen"},
		"ollama-eshu/huihui_ai/Qwen4-abliterated:35b-a3b-UD-IQ3_S": {"qwen"},
		"nvidia/z-ai/glm-5.3-flash":                                {"glm"},
		"nvidia/minimaxai/minimax-m3.1-flash":                      {"minimax"},
		"unorouter/qwen3.8-flash-next:free":                        {"qwen"},
		"openrouter/qwen/qwen3-235b-a22b":                          {"qwen"},
		"moonshotai/kimi-k2":                                       {"kimi"},
		"zhipu/glm-4.6v-flash":                                     {"glm"},
		"minimax/minimax-m2":                                       {"minimax"},
		"nvidia/nemotron-3-ultra-free":                             {"nemotron"},
		"meta-llama/llama-3.3-70b-instruct":                        {"llama"},
		"aisingapore/gemma-sea-lion-v5":                            {"sealion", "gemma"},
		"aisingapore/qwen-sea-lion-v4":                             {"qwen", "sealion"},
		"google/gemma-3-27b":                                       {"gemma"},
		"cohere/command-a-translate":                               {"cohere"},
		"vendor/commander-x":                                       nil,
		"microsoft/phi-4":                                          {"phi"},
		"cognitivecomputations/dolphin-3":                          nil,
		"ibm/granite-3.3-8b":                                       {"granite"},
		"stepfun/step-2-16k":                                       {"step"},
		"bytedance/doubao-1.5-pro":                                 {"doubao"},
		"tencent/hunyuan-turbo":                                    {"hunyuan"},
		"01-ai/yi-large":                                           {"yi"},
		"tinyllama/tinyllama-1.1b":                                 {"llama"},
		"ollama-eshu/gpt-oss:120b":                                 {"gpt"},
		"ollama-eshu/olmo-3":                                       nil,
		"ollama-eshu/deepseek-r1:32b":                              {"deepseek"},
		"ollama-eshu/kimi-k2":                                      {"kimi"},
		"ollama-eshu/llama3.3:70b":                                 {"llama"},
		"free":                                                     nil,
		"extract/safety":                                           nil,
		"LLM gateway · extract/safety":                             nil,
		"":                                                         nil,
	}
	for in, want := range famCases {
		if got := safetyModelFamilies(in); !slices.Equal(got, want) {
			t.Errorf("safetyModelFamilies(%q) = %v, want %v", in, got, want)
		}
	}

	// Explicit family globs cover alternate spellings and avoid overly broad short globs.
	mustContain := map[string][]string{
		"aisingapore/gemma-sea-lion-v5": {"*sea-lion*", "*sealion*", "*gemma*", "aisingapore/gemma-sea-lion-v5"},
		"aisingapore/qwen-sea-lion-v4":  {"*qwen*", "*sea-lion*", "*sealion*"},
		"openai/o3-mini":                {"*gpt*", "*/o3*", "openai/o3-mini"},
		"mistralai/codestral-2501":      {"*mistral*", "*codestral*"},
		"cohere/command-a-translate":    {"*cohere*", "*command-*", "*/command*"},
		"01-ai/yi-large":                {"*yi-*", "*/yi-*"},
		"microsoft/phi-4":               {"*phi-*", "*/phi-*"},
		"stepfun/step-2-16k":            {"*step-*", "*stepfun*"},
		"ollama-eshu/llama3.3:70b":      {"*/llama*", "llama*", "*-llama*", "*codellama*", "ollama-eshu/llama3.3:70b"},
	}
	for model, wants := range mustContain {
		got, ok := safetyCrossFamilyExcludes(model)
		if !ok {
			t.Fatalf("safetyCrossFamilyExcludes(%q) returned ok=false", model)
		}
		for _, w := range wants {
			if !slices.Contains(got, w) {
				t.Errorf("safetyCrossFamilyExcludes(%q) = %v, missing %q", model, got, w)
			}
		}
	}
	for _, bad := range []struct{ model, forbid string }{
		{"01-ai/yi-large", "*yi*"},
		{"microsoft/phi-4", "*phi*"},
		{"stepfun/step-2-16k", "*step*"},
		{"ollama-eshu/llama3.3:70b", "*llama*"},
	} {
		got, _ := safetyCrossFamilyExcludes(bad.model)
		if slices.Contains(got, bad.forbid) {
			t.Errorf("safetyCrossFamilyExcludes(%q) = %v, must not contain overbroad glob %q", bad.model, got, bad.forbid)
		}
	}
	for _, route := range []string{"", "free", "extract/safety", "LLM gateway · extract/safety", "allenai/olmo-3-32b", "cognitivecomputations/dolphin-3", "ollama-eshu/olmo-3"} {
		if got, ok := safetyCrossFamilyExcludes(route); ok || len(got) != 0 {
			t.Errorf("safetyCrossFamilyExcludes(%q) = (%v, %v), want (nil, false)", route, got, ok)
		}
	}

	// Newly-included models (WP-2977) must resolve to distinct families so
	// cross-family safety feedback never drops them as unknown.
	for _, m := range []string{
		"nvidia/inkling-2-mini",
		"ollama-eshu/huihui_ai/Qwen4-abliterated:35b-a3b-UD-IQ3_S",
		"nvidia/qwen/qwen4-35b-a3b",
		"nvidia/z-ai/glm-5.3-flash",
		"nvidia/minimaxai/minimax-m3.1-flash",
		"opencode/mimo-v2.6-flash-free",
		"upstage/solar-mini-4-5:free",
		"kilo/recursive/flint-v1.1:free",
	} {
		if got, ok := safetyCrossFamilyExcludes(m); !ok || len(got) == 0 {
			t.Errorf("safetyCrossFamilyExcludes(%q) = (%v, %v), want non-empty excludes", m, got, ok)
		}
	}
	if safetyModelsShareFamily("ollama-eshu/huihui_ai/Qwen4-abliterated:35b-a3b-UD-IQ3_S", "nvidia/inkling-2-mini") {
		t.Error("local qwen4 and inkling-2-mini must be recognized as independent families")
	}
	if !safetyModelsShareFamily("ollama-eshu/huihui_ai/Qwen4-abliterated:35b-a3b-UD-IQ3_S", "nvidia/qwen/qwen4-35b-a3b") {
		t.Error("local qwen4 and hosted qwen4 must share the qwen family")
	}

	// Set-intersection, exact/leaf, and unlisted-family fail-closed post-check
	// catch hybrid siblings, route fallbacks, and unrecognized model families (c11640 / 5894.9).
	if !safetyModelsShareFamily("LLM gateway · aisingapore/qwen-sea-lion-v4", "LLM gateway · aisingapore/sea-lion-v3") {
		t.Error("qwen-sea-lion and sea-lion must be detected as sharing a family")
	}
	if !safetyModelsShareFamily("LLM gateway · aisingapore/gemma-sea-lion-v5", "google/gemma-3-27b") {
		t.Error("gemma-sea-lion and gemma must be detected as sharing a family")
	}
	if !safetyModelsShareFamily("openrouter/custom-model", "nvidia/custom-model") {
		t.Error("same leaf model across providers must share family")
	}
	if !safetyModelsShareFamily("allenai/olmo-3-32b", "allenai/olmo-3-7b-instruct") {
		t.Error("unlisted sibling models must fail closed as sharing family")
	}
	if !safetyModelsShareFamily("deepseek/deepseek-v4.1-flash", "allenai/olmo-3-32b") {
		t.Error("unlisted auditor model family must fail closed as sharing family")
	}
	if !safetyModelsShareFamily("deepseek/deepseek-v4.1-flash", "LLM gateway · extract/safety") {
		t.Error("unresolved route auditor must fail closed as sharing family")
	}
	if safetyModelsShareFamily("LLM gateway · aisingapore/qwen-sea-lion-v4", "LLM gateway · deepseek/deepseek-v4.1-flash") {
		t.Error("qwen-sea-lion and deepseek must be independent")
	}
	if safetyModelsShareFamily("ollama-eshu/deepseek-r1:32b", "ollama-eshu/kimi-k2") {
		t.Error("ollama-hosted deepseek and kimi must be independent (c11796)")
	}
	if !safetyModelsShareFamily("ollama-eshu/olmo-3", "ollama-other/olmo-3-7b") {
		t.Error("ollama-hosted unlisted olmo-3 models must fail closed as sharing family (c11796)")
	}

	// Exceeding maxExcludes (32) must fail closed (nil, false) instead of
	// silently truncating tail family globs (7106.3).
	manyFams := "provider/claude-gpt-mistral-llama-cohere-sealion-gemma-qwen-glm-minimax-mimo-inkling-solar-flint-nemotron-phi-step-yi-granite-doubao-hunyuan-kimi-deepseek-gemini-grok-muse"
	if got, ok := safetyCrossFamilyExcludes(manyFams); ok || got != nil {
		t.Errorf("safetyCrossFamilyExcludes(>maxExcludes) = (%d globs, %v), want (nil, false)", len(got), ok)
	}
}
