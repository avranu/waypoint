package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

func TestOpenLLMsConfigResolutionAndOpenCodePayload(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENLLMS_BASE_URL", "")
	t.Setenv("LLM_GATEWAY_URL", "")
	t.Setenv("OPENLLMS_API_KEY", "")
	t.Setenv("LLM_GATEWAY_API_KEY", "")
	t.Setenv("OPENLLMS_API_KEY_FILE", "")

	// Missing URL returns an actionable error.
	if _, err := resolveOpenLLMsConfig(); err == nil || !strings.Contains(err.Error(), "OPENLLMS_BASE_URL") {
		t.Fatalf("expected missing URL error, got %v", err)
	}

	// Config directory fallback files (openllms-url + openllms-key).
	writeFile(t, filepath.Join(cfgDir, "openllms-url"), "https://llm.example.net\n")
	if _, err := resolveOpenLLMsConfig(); err == nil || !strings.Contains(err.Error(), "OPENLLMS_API_KEY") {
		t.Fatalf("expected missing key error once URL is set, got %v", err)
	}
	writeFile(t, filepath.Join(cfgDir, "openllms-key"), "  file-secret-key \n")
	cfg, err := resolveOpenLLMsConfig()
	if err != nil {
		t.Fatalf("resolveOpenLLMsConfig with config files: %v", err)
	}
	if cfg.BaseURL != "https://llm.example.net/v1" || cfg.APIKey != "file-secret-key" {
		t.Fatalf("got %+v, want BaseURL=https://llm.example.net/v1 APIKey=file-secret-key", cfg)
	}

	// OPENLLMS_API_KEY_FILE overrides config-dir openllms-key.
	altKeyFile := filepath.Join(t.TempDir(), "custom-openllms-key")
	writeFile(t, altKeyFile, "env-file-key\n")
	t.Setenv("OPENLLMS_API_KEY_FILE", altKeyFile)
	cfg, err = resolveOpenLLMsConfig()
	if err != nil || cfg.APIKey != "env-file-key" {
		t.Fatalf("OPENLLMS_API_KEY_FILE: got %+v (%v), want env-file-key", cfg, err)
	}

	// LLM_GATEWAY_* overrides files and normalizes root URL by adding /v1.
	t.Setenv("LLM_GATEWAY_URL", "https://gw.example.test/")
	t.Setenv("LLM_GATEWAY_API_KEY", "gw-key")
	cfg, err = resolveOpenLLMsConfig()
	if err != nil {
		t.Fatalf("resolveOpenLLMsConfig with LLM_GATEWAY_*: %v", err)
	}
	if cfg.BaseURL != "https://gw.example.test/v1" || cfg.APIKey != "gw-key" {
		t.Fatalf("got %+v, want gw.example.test/v1 + gw-key", cfg)
	}

	// OPENLLMS_* takes precedence over LLM_GATEWAY_*.
	t.Setenv("OPENLLMS_BASE_URL", "https://openllms.example.test/custom/v1/")
	t.Setenv("OPENLLMS_API_KEY", "ol-key")
	cfg, err = resolveOpenLLMsConfig()
	if err != nil {
		t.Fatalf("resolveOpenLLMsConfig with OPENLLMS_*: %v", err)
	}
	if cfg.BaseURL != "https://openllms.example.test/custom/v1" || cfg.APIKey != "ol-key" {
		t.Fatalf("got %+v, want openllms.example.test/custom/v1 + ol-key", cfg)
	}

	// Invalid URL scheme is rejected.
	t.Setenv("OPENLLMS_BASE_URL", "ftp://bad.example.test")
	if _, err := resolveOpenLLMsConfig(); err == nil {
		t.Fatalf("expected invalid scheme error")
	}

	// opencodeConfigJSON disables built-in opencode Zen provider and registers openllms.
	raw, err := opencodeConfigJSON(&openLLMsConfig{BaseURL: "https://llm.example.net/v1", APIKey: "k1"}, "orcarouter/deepseek/deepseek-v4.1-flash-free")
	if err != nil {
		t.Fatalf("opencodeConfigJSON: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if parsed["model"] != "openllms/orcarouter/deepseek/deepseek-v4.1-flash-free" {
		t.Errorf("model = %v", parsed["model"])
	}
	if parsed["small_model"] != "openllms/free" {
		t.Errorf("small_model = %v, want openllms/free", parsed["small_model"])
	}
	provModels := parsed["provider"].(map[string]any)["openllms"].(map[string]any)["models"].(map[string]any)
	if provModels["free"] == nil || provModels["orcarouter/deepseek/deepseek-v4.1-flash-free"] == nil {
		t.Errorf("openllms models = %+v, want both primary and free registered", provModels)
	}
	if dp, _ := parsed["disabled_providers"].([]any); len(dp) != 2 || dp[0] != "opencode" || dp[1] != "opencode-go" {
		t.Errorf("disabled_providers = %v, want [opencode opencode-go]", parsed["disabled_providers"])
	}
}

func TestOpencodeDriverRejectsDirectOpenCodeZen(t *testing.T) {
	p := &runnerProc{ocFormatKnown: true, ocFormat: true}
	for _, zen := range []string{
		"opencode/deepseek-v4.1-flash-free",
		"OPENCODE/muse-spark-1.3-contributor-free",
		"opencode/beam-free",
		"beam-free",
		" big-pickle ",
	} {
		_, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", Model: zen, ReadOnly: true, Permission: "read"}, "p", "/bin/opencode", "/w/job1")
		if err == nil || !strings.Contains(err.Error(), "OpenCode Zen") || !strings.Contains(err.Error(), "openllms/") {
			t.Errorf("opencodeDriver(%q) = %v, want direct OpenCode Zen error", zen, err)
		}
	}
}

// A run that names no model, or another provider's, still turns OpenCode Zen
// off: opencode's own default and its small model are Zen's otherwise.
func TestOpencodeDriverAlwaysDisablesOpenCodeZen(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, k := range []string{"OPENLLMS_BASE_URL", "LLM_GATEWAY_URL", "OPENLLMS_API_KEY", "LLM_GATEWAY_API_KEY", "OPENLLMS_API_KEY_FILE"} {
		t.Setenv(k, "")
	}
	config := func(model string) map[string]any {
		t.Helper()
		p := &runnerProc{ocFormatKnown: true, ocFormat: true}
		d, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", Model: model, ReadOnly: true, Permission: "read"}, "p", "/bin/opencode", "/w/job1")
		if err != nil {
			t.Fatalf("opencodeDriver(%q): %v", model, err)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(d.env["OPENCODE_CONFIG_CONTENT"]), &got); err != nil {
			t.Fatalf("opencodeDriver(%q) config %q: %v", model, d.env["OPENCODE_CONFIG_CONTENT"], err)
		}
		if dp, _ := got["disabled_providers"].([]any); len(dp) != 2 || dp[0] != "opencode" || dp[1] != "opencode-go" {
			t.Errorf("opencodeDriver(%q) disabled_providers = %v, want [opencode opencode-go]", model, got["disabled_providers"])
		}
		return got
	}
	for _, model := range []string{"", "openrouter/some/model"} {
		if got := config(model); got["provider"] != nil {
			t.Errorf("no OpenLLMs is set up, but %q registers %v", model, got["provider"])
		}
	}

	t.Setenv("OPENLLMS_BASE_URL", "https://llm.example.net")
	t.Setenv("OPENLLMS_API_KEY", "k1")
	got := config("")
	provider, _ := got["provider"].(map[string]any)
	gateway, _ := provider["openllms"].(map[string]any)
	models, _ := gateway["models"].(map[string]any)
	if models["free"] == nil {
		t.Errorf("a run naming no model is not offered openllms/free: %v", got)
	}
	if got["model"] != "openllms/free" || got["small_model"] != "openllms/free" {
		t.Errorf("a run naming no model must pin openllms/free in config: %v", got)
	}
	if got := config("openrouter/some/model"); got["provider"] != nil {
		t.Errorf("another provider's model was handed the OpenLLMs key: %v", got["provider"])
	}
}

// WP-2883: empty-model opencode jobs must explicitly select openllms/free via
// both --model and OPENCODE_CONFIG_CONTENT["model"], drop host *_API_KEY env
// vars (keepKeys=false), and disable opencode-go alongside Zen unless in.Model
// explicitly requests opencode-go/<model>.
func TestOpencodeDriverEmptyModelRoutesExplicitlyToOpenLLMsAndDisablesOpenCodeGo(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, k := range []string{"OPENLLMS_BASE_URL", "LLM_GATEWAY_URL", "OPENLLMS_API_KEY", "LLM_GATEWAY_API_KEY", "OPENLLMS_API_KEY_FILE"} {
		t.Setenv(k, "")
	}
	parseCfg := func(t *testing.T, raw string) map[string]any {
		t.Helper()
		var got map[string]any
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("unmarshal OPENCODE_CONFIG_CONTENT %q: %v", raw, err)
		}
		return got
	}
	disabledSet := func(cfg map[string]any) []string {
		raw, _ := cfg["disabled_providers"].([]any)
		out := make([]string, 0, len(raw))
		for _, v := range raw {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	argAfter := func(args []string, flag string) (string, bool) {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == flag {
				return args[i+1], true
			}
		}
		return "", false
	}

	p := &runnerProc{ocFormatKnown: true, ocFormat: true}

	// Without OpenLLMs configured, empty-model still disables both opencode (Zen)
	// and opencode-go so personal paid subscription quota is never used implicitly.
	dNoGW, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", ReadOnly: true, Permission: "read"}, "p", "/bin/opencode", "/w/job1")
	if err != nil {
		t.Fatalf("opencodeDriver without OpenLLMs: %v", err)
	}
	cfgNoGW := parseCfg(t, dNoGW.env["OPENCODE_CONFIG_CONTENT"])
	if dp := disabledSet(cfgNoGW); !slices.Contains(dp, "opencode") || !slices.Contains(dp, "opencode-go") {
		t.Errorf("no-gateway empty-model disabled_providers = %v, want both opencode and opencode-go", dp)
	}
	if _, hasModel := argAfter(dNoGW.args, "--model"); hasModel {
		t.Errorf("no-gateway empty-model unexpectedly passed --model: %v", dNoGW.args)
	}
	if dNoGW.keepKeys {
		t.Errorf("no-gateway empty-model read-only keepKeys = true, want false (WP-2711)")
	}
	dNoGWEdit, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", Permission: "edit_run"}, "p", "/bin/opencode", "/w/job1")
	if err != nil {
		t.Fatalf("opencodeDriver edit_run without OpenLLMs: %v", err)
	}
	if !dNoGWEdit.keepKeys {
		t.Errorf("no-gateway empty-model edit_run keepKeys = false, want true")
	}

	// With OpenLLMs configured, empty-model must explicitly route through
	// openllms/free (--model + config "model"), disable opencode-go, and strip
	// host API keys (keepKeys=false).
	t.Setenv("OPENLLMS_BASE_URL", "https://llm.example.net")
	t.Setenv("OPENLLMS_API_KEY", "k1")

	dEmpty, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", ReadOnly: true, Permission: "read"}, "p", "/bin/opencode", "/w/job1")
	if err != nil {
		t.Fatalf("opencodeDriver empty model with OpenLLMs: %v", err)
	}
	if gotModel, ok := argAfter(dEmpty.args, "--model"); !ok || gotModel != "openllms/free" {
		t.Errorf("empty-model with OpenLLMs args = %v, want --model openllms/free", dEmpty.args)
	}
	if dEmpty.keepKeys {
		t.Errorf("empty-model with OpenLLMs keepKeys = true, want false")
	}
	cfgEmpty := parseCfg(t, dEmpty.env["OPENCODE_CONFIG_CONTENT"])
	if cfgEmpty["model"] != "openllms/free" {
		t.Errorf("empty-model config model = %v, want openllms/free", cfgEmpty["model"])
	}
	if cfgEmpty["small_model"] != "openllms/free" {
		t.Errorf("empty-model config small_model = %v, want openllms/free", cfgEmpty["small_model"])
	}
	if dp := disabledSet(cfgEmpty); !slices.Contains(dp, "opencode") || !slices.Contains(dp, "opencode-go") {
		t.Errorf("empty-model with OpenLLMs disabled_providers = %v, want both opencode and opencode-go", dp)
	}

	// Explicit openllms/<id> also sets config "model" and disables opencode-go.
	dExplicit, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", Model: "openllms/code", Permission: "edit_run"}, "p", "/bin/opencode", "/w/job1")
	if err != nil {
		t.Fatalf("opencodeDriver openllms/code: %v", err)
	}
	if gotModel, ok := argAfter(dExplicit.args, "--model"); !ok || gotModel != "openllms/code" {
		t.Errorf("openllms/code args = %v, want --model openllms/code", dExplicit.args)
	}
	if dExplicit.keepKeys {
		t.Errorf("openllms/code keepKeys = true, want false")
	}
	cfgExplicit := parseCfg(t, dExplicit.env["OPENCODE_CONFIG_CONTENT"])
	if cfgExplicit["model"] != "openllms/code" {
		t.Errorf("openllms/code config model = %v, want openllms/code", cfgExplicit["model"])
	}
	if cfgExplicit["small_model"] != "openllms/free" {
		t.Errorf("openllms/code config small_model = %v, want openllms/free", cfgExplicit["small_model"])
	}
	if dp := disabledSet(cfgExplicit); !slices.Contains(dp, "opencode") || !slices.Contains(dp, "opencode-go") {
		t.Errorf("openllms/code disabled_providers = %v, want both opencode and opencode-go", dp)
	}

	// Explicit openrouter/<model> still disables opencode and opencode-go and does not attach OpenLLMs.
	dOther, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", Model: "openrouter/some/model", ReadOnly: true, Permission: "read"}, "p", "/bin/opencode", "/w/job1")
	if err != nil {
		t.Fatalf("opencodeDriver openrouter: %v", err)
	}
	if dOther.keepKeys {
		t.Errorf("openrouter read-only keepKeys = true, want false (WP-2711)")
	}
	dOtherEdit, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", Model: "openrouter/some/model", Permission: "edit_run"}, "p", "/bin/opencode", "/w/job1")
	if err != nil {
		t.Fatalf("opencodeDriver openrouter edit_run: %v", err)
	}
	if !dOtherEdit.keepKeys {
		t.Errorf("openrouter edit_run keepKeys = false, want true")
	}
	cfgOther := parseCfg(t, dOther.env["OPENCODE_CONFIG_CONTENT"])
	if dp := disabledSet(cfgOther); !slices.Contains(dp, "opencode") || !slices.Contains(dp, "opencode-go") {
		t.Errorf("openrouter disabled_providers = %v, want both opencode and opencode-go", dp)
	}
	if cfgOther["provider"] != nil {
		t.Errorf("openrouter unexpectedly attached provider: %v", cfgOther["provider"])
	}

	// Explicit opencode-go/<model> keeps opencode-go enabled (while Zen remains disabled).
	dGo, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", Model: "opencode-go/muse-ember-1.1", ReadOnly: true, Permission: "read"}, "p", "/bin/opencode", "/w/job1")
	if err != nil {
		t.Fatalf("opencodeDriver opencode-go: %v", err)
	}
	if gotModel, ok := argAfter(dGo.args, "--model"); !ok || gotModel != "opencode-go/muse-ember-1.1" {
		t.Errorf("opencode-go args = %v, want --model opencode-go/muse-ember-1.1", dGo.args)
	}
	if dGo.keepKeys {
		t.Errorf("opencode-go read-only keepKeys = true, want false (WP-2711)")
	}
	dGoEdit, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", Model: "opencode-go/muse-ember-1.1", Permission: "edit_run"}, "p", "/bin/opencode", "/w/job1")
	if err != nil {
		t.Fatalf("opencodeDriver opencode-go edit_run: %v", err)
	}
	if !dGoEdit.keepKeys {
		t.Errorf("opencode-go edit_run keepKeys = false, want true")
	}
	cfgGo := parseCfg(t, dGo.env["OPENCODE_CONFIG_CONTENT"])
	if dp := disabledSet(cfgGo); !slices.Contains(dp, "opencode") || slices.Contains(dp, "opencode-go") {
		t.Errorf("explicit opencode-go disabled_providers = %v, want [opencode] only", dp)
	}
	if cfgGo["provider"] != nil {
		t.Errorf("explicit opencode-go unexpectedly attached OpenLLMs provider: %v", cfgGo["provider"])
	}

	// Direct opencodeConfigJSON(gateway, "") and whitespace-only modelID also pin model + disable opencode-go.
	for _, emptyID := range []string{"", "   "} {
		rawEmpty, err := opencodeConfigJSON(&openLLMsConfig{BaseURL: "https://llm.example.net/v1", APIKey: "k1"}, emptyID)
		if err != nil {
			t.Fatalf("opencodeConfigJSON(%q): %v", emptyID, err)
		}
		parsedEmpty := parseCfg(t, rawEmpty)
		if parsedEmpty["model"] != "openllms/free" {
			t.Errorf("opencodeConfigJSON(gw, %q) model = %v, want openllms/free", emptyID, parsedEmpty["model"])
		}
		if dp := disabledSet(parsedEmpty); !slices.Contains(dp, "opencode") || !slices.Contains(dp, "opencode-go") {
			t.Errorf("opencodeConfigJSON(gw, %q) disabled_providers = %v, want both opencode and opencode-go", emptyID, dp)
		}
	}

	// Malformed trailing-slash models ("openllms/", "opencode-go/") must be rejected
	// instead of launching opencode with keepKeys=true.
	for _, bad := range []string{"openllms/", "openllms/   ", "opencode-go/", "openrouter/"} {
		if _, err := p.opencodeDriver(context.Background(), agentJob{CLI: "opencode", Model: bad, ReadOnly: true, Permission: "read"}, "p", "/bin/opencode", "/w/job1"); err == nil {
			t.Errorf("opencodeDriver(%q) succeeded, want missing model name error", bad)
		}
	}
}

func TestOpenLLMsModelID(t *testing.T) {
	if id, ok := openLLMsModelID("openllms/free"); !ok || id != "free" {
		t.Errorf("got (%q, %v), want (free, true)", id, ok)
	}
	if id, ok := openLLMsModelID("OpenLLMs/orcarouter/deepseek/deepseek-v4.1-flash-free"); !ok || id != "orcarouter/deepseek/deepseek-v4.1-flash-free" {
		t.Errorf("got (%q, %v)", id, ok)
	}
	for _, non := range []string{"", "openllms/", "opencode/deepseek-v4.1-flash-free", "claude/haiku"} {
		if id, ok := openLLMsModelID(non); ok {
			t.Errorf("openLLMsModelID(%q) = (%q, true), want false", non, id)
		}
	}
}

func TestOpenLLMsRoutingProxyInjectsCapabilityBarAndProtectsAPIKey(t *testing.T) {
	var (
		gotAuth    string
		gotPath    string
		gotBody    map[string]any
		failBar    bool
		hitCounter int
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCounter++
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = nil
		_ = json.Unmarshal(b, &gotBody)
		if failBar {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"nothing at the quality bar"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-OpenLLMs-Model", "kilo-vpn/meta/muse-ember-1.1:free")
		w.Header().Set("X-OpenLLMs-Bar", "weakest=deepseek-v4.1-flash;model=muse-ember-1.1;from=request")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"ok\":true}\n\n"))
	}))
	defer upstream.Close()

	const realSecret = "real-openllms-secret-key"
	t.Setenv("OPENLLMS_BASE_URL", upstream.URL+"/custom/v1")
	t.Setenv("OPENLLMS_API_KEY", realSecret)

	p := &runnerProc{ocFormatKnown: true, ocFormat: true}
	drv, err := p.opencodeDriver(context.Background(), agentJob{
		CLI:            "opencode",
		Model:          "openllms/code",
		Permission:     "edit_run",
		GatewayWeakest: core.ReviewFloorBar,
		GatewayPaid:    "fallback",
		GatewayExclude: []string{"*claude*"},
	}, "fix tests", "/bin/opencode", t.TempDir())
	if err != nil {
		t.Fatalf("opencodeDriver: %v", err)
	}
	if drv.close == nil {
		t.Fatal("expected drv.close for active routing proxy")
	}
	defer drv.close()

	cfgRaw := drv.env["OPENCODE_CONFIG_CONTENT"]
	if strings.Contains(cfgRaw, realSecret) {
		t.Fatalf("OPENCODE_CONFIG_CONTENT leaked real API key")
	}
	var cfg map[string]any
	if err := json.Unmarshal([]byte(cfgRaw), &cfg); err != nil {
		t.Fatalf("unmarshal OPENCODE_CONFIG_CONTENT: %v", err)
	}
	opts := cfg["provider"].(map[string]any)["openllms"].(map[string]any)["options"].(map[string]any)
	proxyBase := opts["baseURL"].(string)
	proxyTok := opts["apiKey"].(string)
	if !strings.HasPrefix(proxyBase, "http://127.0.0.1:") || !strings.HasSuffix(proxyBase, "/v1") {
		t.Fatalf("proxyBase = %q, want http://127.0.0.1:<port>/v1", proxyBase)
	}

	// Wrong token is rejected with 401.
	badReq, _ := http.NewRequest(http.MethodPost, proxyBase+"/chat/completions", bytes.NewReader([]byte(`{"model":"code"}`)))
	badReq.Header.Set("Authorization", "Bearer wrong-token")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("bad auth request: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", badResp.StatusCode)
	}

	// Non-allowlisted sub-paths and methods are rejected with 404 before attaching the real API key (review c10635).
	hitsBefore := hitCounter
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/admin/keys"},
		{http.MethodPost, "/files"},
		{http.MethodDelete, "/models"},
		{http.MethodGet, "/chat/completions"},
		{http.MethodPost, "/models"},
		{http.MethodGet, ""},
	} {
		disReq, _ := http.NewRequest(tc.method, proxyBase+tc.path, nil)
		disReq.Header.Set("Authorization", "Bearer "+proxyTok)
		disResp, err := http.DefaultClient.Do(disReq)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = disResp.Body.Close()
		if disResp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s status = %d, want 404", tc.method, tc.path, disResp.StatusCode)
		}
	}
	if hitCounter != hitsBefore {
		t.Fatalf("disallowed proxy requests reached upstream %d times, want 0", hitCounter-hitsBefore)
	}

	// GET /models is allowlisted and does not overwrite servedModel.
	modelsReq, _ := http.NewRequest(http.MethodGet, proxyBase+"/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+proxyTok)
	modelsResp, err := http.DefaultClient.Do(modelsReq)
	if err != nil {
		t.Fatalf("GET /models: %v", err)
	}
	_ = modelsResp.Body.Close()
	if modelsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /models status = %d, want 200", modelsResp.StatusCode)
	}
	if drv.servedModel() != "" {
		t.Errorf("GET /models unexpectedly updated servedModel = %q", drv.servedModel())
	}

	// Valid request injects routing.weakest, routing.paid, exclude, and forwards real API key.
	req, _ := http.NewRequest(http.MethodPost, proxyBase+"/chat/completions", bytes.NewReader([]byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`)))
	req.Header.Set("Authorization", "Bearer "+proxyTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(bodyBytes), `"ok":true`) {
		t.Fatalf("proxy response = %d %q", resp.StatusCode, string(bodyBytes))
	}
	if resp.Header.Get("X-OpenLLMs-Model") != "kilo-vpn/meta/muse-ember-1.1:free" {
		t.Errorf("X-OpenLLMs-Model = %q", resp.Header.Get("X-OpenLLMs-Model"))
	}
	if gotAuth != "Bearer "+realSecret {
		t.Errorf("upstream Authorization = %q, want real secret", gotAuth)
	}
	if gotPath != "/custom/v1/chat/completions" {
		t.Errorf("upstream path = %q, want /custom/v1/chat/completions", gotPath)
	}
	routing, _ := gotBody["routing"].(map[string]any)
	wantWeakest, _ := opencode.ParseWeakest(core.ReviewFloorBar)
	gotWeakest, _ := routing["weakest"].([]any)
	if len(gotWeakest) != len(wantWeakest) || gotWeakest[0] != wantWeakest[0] || gotWeakest[1] != wantWeakest[1] || routing["paid"] != "fallback" {
		t.Errorf("upstream routing = %+v, want weakest=%v paid=fallback", routing, wantWeakest)
	}
	if ex, _ := gotBody["exclude"].([]any); len(ex) != 1 || ex[0] != "*claude*" {
		t.Errorf("upstream exclude = %+v", gotBody["exclude"])
	}

	// Upstream 503 no_model_at_bar is surfaced cleanly by drv.finish when opencode outputs no text.
	failBar = true
	req2, _ := http.NewRequest(http.MethodPost, proxyBase+"/chat/completions", bytes.NewReader([]byte(`{"model":"code","routing":null}`)))
	req2.Header.Set("Authorization", "Bearer "+proxyTok)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("503 request: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp2.StatusCode)
	}
	if _, _, _, ferr := drv.finish(nil); ferr == nil || !strings.Contains(ferr.Error(), "no_model_at_bar") || !strings.Contains(ferr.Error(), "opencode reported an error") {
		t.Fatalf("drv.finish error = %v, want opencode reported an error with no_model_at_bar", ferr)
	}

	// Subsequent 200 OK clears stale proxy error, and in-band stream error takes precedence over proxy errors.
	failBar = false
	reqOK, _ := http.NewRequest(http.MethodPost, proxyBase+"/chat/completions", bytes.NewReader([]byte(`{"model":"code","routing":null}`)))
	reqOK.Header.Set("Authorization", "Bearer "+proxyTok)
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatalf("200 recovery request: %v", err)
	}
	_, _ = io.ReadAll(respOK.Body)
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("status after recovery = %d, want 200", respOK.StatusCode)
	}
	if drv.servedModel == nil || drv.servedModel() != "kilo-vpn/meta/muse-ember-1.1:free" {
		t.Errorf("servedModel = %q, want kilo-vpn/meta/muse-ember-1.1:free", drv.servedModel())
	}
	drv.line([]byte(`{"type":"error","error":{"data":{"message":"context length exceeded"}}}`), newLogSink())
	if _, _, _, ferr := drv.finish(nil); ferr == nil || !strings.Contains(ferr.Error(), "context length exceeded") {
		t.Fatalf("drv.finish after recovery + stream error = %v, want context length exceeded", ferr)
	}

	// Closing the driver shuts down the loopback listener.
	drv.close()
	req3, _ := http.NewRequest(http.MethodGet, proxyBase+"/models", nil)
	req3.Header.Set("Authorization", "Bearer "+proxyTok)
	if r3, err := http.DefaultClient.Do(req3); err == nil {
		_ = r3.Body.Close()
		t.Fatalf("proxy still accepted connection after drv.close()")
	}

	// Already-cancelled context must not race on stopCtx in startOpenLLMsRoutingProxy.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	px2, err := startOpenLLMsRoutingProxy(cancelledCtx, openLLMsConfig{BaseURL: upstream.URL + "/v1", APIKey: realSecret}, openLLMsRouting{Weakest: core.ReviewFloorBar})
	if err != nil {
		t.Fatalf("startOpenLLMsRoutingProxy with cancelled ctx: %v", err)
	}
	px2.Close()

	// Invalid non-empty weakest fails closed at proxy startup and in
	// injectOpenLLMsRouting rather than forwarding an unbarred request (7131.1).
	if pxBad, err := startOpenLLMsRoutingProxy(context.Background(), openLLMsConfig{BaseURL: upstream.URL + "/v1", APIKey: realSecret}, openLLMsRouting{Weakest: "deepseek-v4.1-flash,"}); err == nil {
		pxBad.Close()
		t.Fatalf("startOpenLLMsRoutingProxy accepted invalid weakest")
	}
	if _, _, err := injectOpenLLMsRouting([]byte(`{"model":"code"}`), openLLMsRouting{Weakest: "deepseek-v4.1-flash, ;bad"}); err == nil {
		t.Fatalf("injectOpenLLMsRouting accepted invalid weakest")
	}
}

func TestRunnerFeatureListAdvertisesOpenLLMsWhenConfigured(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, k := range []string{"OPENLLMS_BASE_URL", "LLM_GATEWAY_URL", "OPENLLMS_API_KEY", "LLM_GATEWAY_API_KEY", "OPENLLMS_API_KEY_FILE"} {
		t.Setenv(k, "")
	}
	if slices.Contains(runnerFeatureList(), core.FeatureOpenLLMs) {
		t.Errorf("runnerFeatureList advertised %q without OpenLLMs config", core.FeatureOpenLLMs)
	}
	t.Setenv("OPENLLMS_BASE_URL", "https://llm.example.test")
	t.Setenv("OPENLLMS_API_KEY", "secret")
	if !slices.Contains(runnerFeatureList(), core.FeatureOpenLLMs) {
		t.Errorf("runnerFeatureList missing %q when OpenLLMs is configured", core.FeatureOpenLLMs)
	}
}

func TestExecAgentOpenLLMsRecordsServedModel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OpenLLMs-Model", "kilo-vpn/meta/muse-ember-1.1:free")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	t.Setenv("OPENLLMS_BASE_URL", upstream.URL)
	t.Setenv("OPENLLMS_API_KEY", "test-secret")

	remote := newGitRepo(t)
	p := newTestProc(t)
	fakeCLI(t, "opencode", `#!/bin/sh
case "$*" in *"--help"*) echo "  --format  format: default or json"; exit 0;; esac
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
    assert resp.status == 200
PY
echo '{"type":"text","part":{"text":"{\"summary\":\"ok\",\"findings\":[]}"}}'
echo '{"type":"step_finish","part":{"tokens":{"input":5,"output":2},"cost":0}}'
`)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "audit", agentJob{
		CLI:            "opencode",
		Model:          "openllms/review-verify",
		Prompt:         "Check marks",
		Repo:           remote,
		ReadOnly:       true,
		Permission:     "read",
		GatewayWeakest: core.ReviewFloorBar,
		GatewayPaid:    "fallback",
	})
	if o.State != "done" {
		t.Fatalf("execAgent = %+v\n%s", o, run.out.text())
	}
	res, _ := o.Result.(map[string]any)
	if res["served_model"] != "openllms/kilo-vpn/meta/muse-ember-1.1:free" {
		t.Fatalf("result[served_model] = %v, want openllms/kilo-vpn/meta/muse-ember-1.1:free", res["served_model"])
	}
}

func TestOpenLLMsProxyErrorBodyIsValidJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	// Include quotes, backslashes, control bytes, and invalid UTF-8 bytes that
	// fmt %q would escape as \x.. (invalid JSON, review c10647).
	writeOpenLLMsProxyError(rec, http.StatusBadGateway, "bad \"upstream\" \x01\xff error")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("proxy error body is not valid JSON (%v): %s", err, rec.Body.String())
	}
	if !strings.Contains(env.Error.Message, `bad "upstream"`) {
		t.Fatalf("decoded message = %q", env.Error.Message)
	}
}

func TestExecAgentEmptyModelOpencodeSkipsSignInCheckWhenOpenLLMsConfigured(t *testing.T) {
	t.Setenv("OPENLLMS_BASE_URL", "https://llm.example.net")
	t.Setenv("OPENLLMS_API_KEY", "test-secret")

	remote := newGitRepo(t)
	p := newTestProc(t)
	no := false
	p.clis = []runnerCLI{{Name: "opencode", SignedIn: &no}}
	fakeCLI(t, "opencode", `#!/bin/sh
case "$*" in *"--help"*) echo "  --format  format: default or json"; exit 0;; esac
echo '{"type":"text","part":{"text":"{\"findings\":[]}"}}'
echo '{"type":"step_finish","part":{"tokens":{"input":3,"output":1},"cost":0}}'
`)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "review", agentJob{
		CLI:        "opencode",
		Prompt:     "Review diff",
		Repo:       remote,
		ReadOnly:   true,
		Permission: "read",
	})
	if o.State != "done" {
		t.Fatalf("execAgent with empty Model and OpenLLMs configured failed: %+v\n%s", o, run.out.text())
	}
}

func TestOpenLLMsSmallModelUsesFreeRouteAndNeverPaid(t *testing.T) {
	type seenReq struct {
		Path    string
		Model   string
		Routing map[string]any
		Exclude []any
	}
	var (
		reqs        []seenReq
		smallFail   bool
		primaryFail bool
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		model, _ := body["model"].(string)
		routing, _ := body["routing"].(map[string]any)
		exclude, _ := body["exclude"].([]any)
		reqs = append(reqs, seenReq{
			Path:    r.URL.Path,
			Model:   model,
			Routing: routing,
			Exclude: exclude,
		})
		if model == "free" && smallFail {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"small model busy"}}`))
			return
		}
		if model != "free" && primaryFail {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"primary bar empty"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if model == "free" {
			w.Header().Set("X-OpenLLMs-Model", "free-title/tiny-model")
		} else {
			w.Header().Set("X-OpenLLMs-Model", "primary/strong-model")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	t.Setenv("OPENLLMS_BASE_URL", upstream.URL+"/v1")
	t.Setenv("OPENLLMS_API_KEY", "test-secret")

	p := &runnerProc{ocFormatKnown: true, ocFormat: true}
	drv, err := p.opencodeDriver(context.Background(), agentJob{
		CLI:            "opencode",
		Model:          "openllms/code",
		Permission:     "edit_run",
		GatewayWeakest: core.ReviewFloorBar,
		GatewayPaid:    "fallback",
		GatewayExclude: []string{"*claude*"},
	}, "fix tests", "/bin/opencode", t.TempDir())
	if err != nil {
		t.Fatalf("opencodeDriver: %v", err)
	}
	defer drv.close()

	var cfg map[string]any
	if err := json.Unmarshal([]byte(drv.env["OPENCODE_CONFIG_CONTENT"]), &cfg); err != nil {
		t.Fatalf("unmarshal OPENCODE_CONFIG_CONTENT: %v", err)
	}
	if cfg["small_model"] != "openllms/free" {
		t.Fatalf("small_model = %v, want openllms/free", cfg["small_model"])
	}
	if dp, _ := cfg["disabled_providers"].([]any); len(dp) != 2 || dp[0] != "opencode" || dp[1] != "opencode-go" {
		t.Fatalf("disabled_providers = %v, want [opencode opencode-go]", cfg["disabled_providers"])
	}
	openllmsCfg := cfg["provider"].(map[string]any)["openllms"].(map[string]any)
	models := openllmsCfg["models"].(map[string]any)
	if models["code"] == nil || models["free"] == nil {
		t.Fatalf("provider.openllms.models = %+v, want both code and free", models)
	}
	opts := openllmsCfg["options"].(map[string]any)
	proxyBase := opts["baseURL"].(string)
	proxyTok := opts["apiKey"].(string)

	post := func(path, payload string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, proxyBase+path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+proxyTok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp
	}

	// 1. Primary request keeps primary routing (weakest, paid, exclude) and records servedModel.
	if resp := post("/chat/completions", `{"model":"code","messages":[{"role":"user","content":"fix"}]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("primary status = %d, want 200", resp.StatusCode)
	}
	if drv.servedModel() != "primary/strong-model" {
		t.Fatalf("servedModel after primary = %q, want primary/strong-model", drv.servedModel())
	}

	// 2. Background small_model request (/chat/completions and /responses) forces paid="never",
	// strips weakest and exclude, and must NOT overwrite primary servedModel.
	if resp := post("/chat/completions", `{"model":"free","routing":{"weakest":"claude haiku"},"messages":[{"role":"user","content":"title"}]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("small_model chat status = %d, want 200", resp.StatusCode)
	}
	if resp := post("/responses", `{"model":"openllms/free","input":"summarize"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("small_model responses status = %d, want 200", resp.StatusCode)
	}
	if drv.servedModel() != "primary/strong-model" {
		t.Fatalf("small_model overwrote servedModel to %q, want primary/strong-model", drv.servedModel())
	}

	// 3. Background small_model failure must NOT pollute primary drv.finish error summary,
	// and a subsequent 200 OK on small_model must NOT clear a real primary HTTP error.
	smallFail = true
	if resp := post("/chat/completions", `{"model":"free","messages":[{"role":"user","content":"title"}]}`); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("failing small_model status = %d, want 503", resp.StatusCode)
	}
	if _, _, _, ferr := drv.finish(nil); ferr == nil || strings.Contains(ferr.Error(), "small model busy") {
		t.Fatalf("small_model failure polluted primary drv.finish error: %v", ferr)
	}
	smallFail = false
	primaryFail = true
	if resp := post("/chat/completions", `{"model":"code","messages":[{"role":"user","content":"fix"}]}`); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("failing primary status = %d, want 503", resp.StatusCode)
	}
	primaryFail = false
	if resp := post("/chat/completions", `{"model":"free","messages":[{"role":"user","content":"title"}]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("200 small_model after primary 503 status = %d, want 200", resp.StatusCode)
	}
	if _, _, _, ferr := drv.finish(nil); ferr == nil || !strings.Contains(ferr.Error(), "primary bar empty") {
		t.Fatalf("small_model 200 cleared primary error: %v", ferr)
	}

	if len(reqs) != 6 {
		t.Fatalf("upstream received %d requests, want 6", len(reqs))
	}
	wantWeakest, _ := opencode.ParseWeakest(core.ReviewFloorBar)
	gotWeakest, _ := reqs[0].Routing["weakest"].([]any)
	if len(gotWeakest) != len(wantWeakest) || gotWeakest[0] != wantWeakest[0] || gotWeakest[1] != wantWeakest[1] || reqs[0].Routing["paid"] != "fallback" || len(reqs[0].Exclude) != 1 {
		t.Errorf("primary request routing/exclude = %+v / %+v", reqs[0].Routing, reqs[0].Exclude)
	}
	for _, idx := range []int{1, 2} {
		if reqs[idx].Routing["paid"] != "never" {
			t.Errorf("small_model req[%d] paid = %v, want never", idx, reqs[idx].Routing["paid"])
		}
		if _, hasWeakest := reqs[idx].Routing["weakest"]; hasWeakest {
			t.Errorf("small_model req[%d] leaked weakest = %v", idx, reqs[idx].Routing["weakest"])
		}
		if len(reqs[idx].Exclude) != 0 {
			t.Errorf("small_model req[%d] leaked exclude = %v", idx, reqs[idx].Exclude)
		}
	}

	// 4. Even when the primary model itself is openllms/free with GatewayPaid="fallback",
	// the proxy forces paid="never" and omits weakest while keeping primary exclude.
	reqs = nil
	smallFail = false
	drvFree, err := p.opencodeDriver(context.Background(), agentJob{
		CLI:            "opencode",
		Model:          "openllms/free",
		Permission:     "read",
		GatewayWeakest: core.ReviewFloorBar,
		GatewayPaid:    "fallback",
		GatewayExclude: []string{"*claude*"},
	}, "check", "/bin/opencode", t.TempDir())
	if err != nil {
		t.Fatalf("opencodeDriver(free): %v", err)
	}
	defer drvFree.close()
	var cfgFree map[string]any
	_ = json.Unmarshal([]byte(drvFree.env["OPENCODE_CONFIG_CONTENT"]), &cfgFree)
	optsFree := cfgFree["provider"].(map[string]any)["openllms"].(map[string]any)["options"].(map[string]any)
	reqFree, _ := http.NewRequest(http.MethodPost, optsFree["baseURL"].(string)+"/chat/completions", strings.NewReader(`{"model":"free","messages":[{"role":"user","content":"hi"}]}`))
	reqFree.Header.Set("Authorization", "Bearer "+optsFree["apiKey"].(string))
	reqFree.Header.Set("Content-Type", "application/json")
	respFree, err := http.DefaultClient.Do(reqFree)
	if err != nil {
		t.Fatalf("free proxy POST: %v", err)
	}
	_, _ = io.ReadAll(respFree.Body)
	_ = respFree.Body.Close()
	if len(reqs) != 1 || reqs[0].Routing["paid"] != "never" {
		t.Fatalf("primary openllms/free reqs = %+v, want paid=never", reqs)
	}
	if _, hasWeakest := reqs[0].Routing["weakest"]; hasWeakest {
		t.Errorf("primary openllms/free leaked weakest = %v", reqs[0].Routing["weakest"])
	}
	if len(reqs[0].Exclude) != 1 {
		t.Errorf("primary openllms/free dropped exclude = %v", reqs[0].Exclude)
	}
}

func TestInjectOpenLLMsRoutingFamilies(t *testing.T) {
	r := openLLMsRouting{
		PrimaryModel:    "audit",
		Weakest:         core.ReviewFloorBar,
		Paid:            "allowed",
		Families:        []string{"gemini"},
		ExcludeFamilies: []string{"claude"},
	}
	if !r.active() {
		t.Fatal("openLLMsRouting with families should be active")
	}
	out, smallModel, err := injectOpenLLMsRouting([]byte(`{"model":"audit","messages":[]}`), r)
	if err != nil || smallModel {
		t.Fatalf("injectOpenLLMsRouting(audit) = (small=%v, err=%v), want (false, nil)", smallModel, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	rt, _ := doc["routing"].(map[string]any)
	fams, _ := rt["families"].([]any)
	exFams, _ := rt["exclude_families"].([]any)
	if len(fams) != 1 || fams[0] != "gemini" || len(exFams) != 1 || exFams[0] != "claude" {
		t.Fatalf("routing = %+v, want families=[gemini] exclude_families=[claude]", rt)
	}

	// Small-model "free" calls must never inherit primary families/exclude_families.
	outFree, smallFree, errFree := injectOpenLLMsRouting([]byte(`{"model":"free","messages":[]}`), r)
	if errFree != nil || !smallFree {
		t.Fatalf("injectOpenLLMsRouting(free) = (small=%v, err=%v), want (true, nil)", smallFree, errFree)
	}
	var freeDoc map[string]any
	if err := json.Unmarshal(outFree, &freeDoc); err != nil {
		t.Fatal(err)
	}
	freeRT, _ := freeDoc["routing"].(map[string]any)
	if _, has := freeRT["families"]; has {
		t.Errorf("free small-model leaked families: %v", freeRT["families"])
	}
	if _, has := freeRT["exclude_families"]; has {
		t.Errorf("free small-model leaked exclude_families: %v", freeRT["exclude_families"])
	}
}
