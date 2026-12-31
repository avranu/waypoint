package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func clearLocalOpenLLMsEnv(t *testing.T) {
	t.Helper()
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, k := range []string{"OPENLLMS_BASE_URL", "LLM_GATEWAY_URL", "OPENLLMS_API_KEY", "LLM_GATEWAY_API_KEY", "OPENLLMS_API_KEY_FILE"} {
		t.Setenv(k, "")
	}
}

// TestRunnerOpencodeProxiesThroughWaypointServerWithoutLocalKeys proves WP-3057
// on the runner side:
//   - With NO local openllms-url/openllms-key files or env vars, registering
//     with a Waypoint server that supports openllms_proxy advertises
//     FeatureOpenLLMsProxy, records serverOpenLLMsProxy=true, emits no missing-
//     OpenLLMs warning, and executes opencode/openllms/* jobs through Waypoint's
//     authenticated /api/v1/runner/jobs/{id}/openllms/* proxy.
//   - The child opencode process only sees an ephemeral loopback token — NEVER
//     the runner's Waypoint auth token.
//   - Local override env/files still take precedence when present.
func TestRunnerOpencodeProxiesThroughWaypointServerWithoutLocalKeys(t *testing.T) {
	clearLocalOpenLLMsEnv(t)

	const runnerToken = "wp_runner_secret_token_3057"
	var (
		mu             sync.Mutex
		regFeatures    []string
		proxyAuth      string
		proxyPath      string
		proxyModel     string
		proxyCallCount int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runner/register":
			var reg struct {
				Features []string `json:"features"`
			}
			_ = json.NewDecoder(r.Body).Decode(&reg)
			mu.Lock()
			regFeatures = reg.Features
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             11,
				"features":       append(slices.Clone(reg.Features), core.FeatureOpenLLMs),
				"server_version": "test",
				"openllms_proxy": true,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runner/jobs/77/openllms/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			proxyAuth = r.Header.Get("Authorization")
			proxyPath = r.URL.Path
			proxyModel, _ = body["model"].(string)
			proxyCallCount++
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-code")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var logs bytes.Buffer
	c := &cli{
		cfg: Config{Server: srv.URL, Token: runnerToken},
		out: &logs,
		err: &logs,
	}
	p := &runnerProc{
		c:    c,
		opts: runnerOpts{Name: "chiron", MaxJobs: 1, CacheDir: t.TempDir(), AllowLocalRepos: true},
		clis: []runnerCLI{{Name: "opencode", Version: "1.2.3"}},
	}

	if err := p.register(context.Background()); err != nil {
		t.Fatalf("register: %v", err)
	}
	mu.Lock()
	if !slices.Contains(regFeatures, core.FeatureOpenLLMsProxy) {
		t.Fatalf("register features missing %q: %v", core.FeatureOpenLLMsProxy, regFeatures)
	}
	mu.Unlock()
	if !p.hasServerOpenLLMsProxy() {
		t.Fatal("hasServerOpenLLMsProxy = false, want true")
	}
	p.logOpenLLMsStatus(true)
	if strings.Contains(logs.String(), "Warning:") {
		t.Fatalf("unexpected missing-OpenLLMs warning when server proxy is active: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "proxied via Waypoint server") {
		t.Fatalf("expected server proxy startup info line, got: %s", logs.String())
	}

	// Verify opencodeDriver creates a loopback proxy even when routing fields
	// are empty, shielding runnerToken from OPENCODE_CONFIG_CONTENT.
	drv, err := p.opencodeDriver(context.Background(), agentJob{
		CLI:        "opencode",
		Model:      "openllms/code",
		Permission: "edit_run",
		JobID:      77,
	}, "Fix tests", "/bin/opencode", t.TempDir())
	if err != nil {
		t.Fatalf("opencodeDriver via server proxy: %v", err)
	}
	defer drv.close()

	cfgJSON := drv.env["OPENCODE_CONFIG_CONTENT"]
	if strings.Contains(cfgJSON, runnerToken) {
		t.Fatalf("OPENCODE_CONFIG_CONTENT leaked runner Waypoint token: %s", cfgJSON)
	}
	if strings.Contains(cfgJSON, srv.URL) {
		t.Fatalf("OPENCODE_CONFIG_CONTENT exposed server URL directly instead of loopback proxy: %s", cfgJSON)
	}
	var cfg struct {
		Provider struct {
			OpenLLMs struct {
				Options struct {
					BaseURL string `json:"baseURL"`
					APIKey  string `json:"apiKey"`
				} `json:"options"`
			} `json:"openllms"`
		} `json:"provider"`
	}
	if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
		t.Fatalf("unmarshal OPENCODE_CONFIG_CONTENT: %v", err)
	}
	if !strings.HasPrefix(cfg.Provider.OpenLLMs.Options.BaseURL, "http://127.0.0.1:") {
		t.Fatalf("baseURL = %q, want loopback proxy", cfg.Provider.OpenLLMs.Options.BaseURL)
	}

	// Send a real completion through the loopback proxy -> Waypoint server proxy.
	req, _ := http.NewRequest(http.MethodPost, cfg.Provider.OpenLLMs.Options.BaseURL+"/chat/completions", strings.NewReader(`{"model":"code","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+cfg.Provider.OpenLLMs.Options.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("loopback -> server proxy request: %v", err)
	}
	gotBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(gotBody), `"content":"ok"`) {
		t.Fatalf("proxy response = %d %s", resp.StatusCode, gotBody)
	}
	if drv.servedModel == nil || drv.servedModel() != "deepseek/deepseek-v4.1-code" {
		t.Fatalf("servedModel = %q, want deepseek/deepseek-v4.1-code", drv.servedModel())
	}
	mu.Lock()
	if proxyAuth != "Bearer "+runnerToken || proxyPath != "/api/v1/runner/jobs/77/openllms/chat/completions" || proxyModel != "code" || proxyCallCount != 1 {
		t.Fatalf("server proxy saw auth=%q path=%q model=%q count=%d", proxyAuth, proxyPath, proxyModel, proxyCallCount)
	}
	mu.Unlock()

	// Local override takes precedence over server proxy when configured.
	localHit := false
	localGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localHit = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"local"}}]}`))
	}))
	defer localGW.Close()
	t.Setenv("OPENLLMS_BASE_URL", localGW.URL)
	t.Setenv("OPENLLMS_API_KEY", "local-override-key")

	drvLocal, err := p.opencodeDriver(context.Background(), agentJob{
		CLI:        "opencode",
		Model:      "openllms/code",
		Permission: "edit_run",
		JobID:      77,
	}, "Fix tests", "/bin/opencode", t.TempDir())
	if err != nil {
		t.Fatalf("opencodeDriver with local override: %v", err)
	}
	if drvLocal.close != nil {
		defer drvLocal.close()
	}
	var cfgLocal struct {
		Provider struct {
			OpenLLMs struct {
				Options struct {
					BaseURL string `json:"baseURL"`
					APIKey  string `json:"apiKey"`
				} `json:"options"`
			} `json:"openllms"`
		} `json:"provider"`
	}
	_ = json.Unmarshal([]byte(drvLocal.env["OPENCODE_CONFIG_CONTENT"]), &cfgLocal)
	reqL, _ := http.NewRequest(http.MethodPost, cfgLocal.Provider.OpenLLMs.Options.BaseURL+"/chat/completions", strings.NewReader(`{"model":"code"}`))
	reqL.Header.Set("Authorization", "Bearer "+cfgLocal.Provider.OpenLLMs.Options.APIKey)
	respL, err := http.DefaultClient.Do(reqL)
	if err != nil {
		t.Fatalf("local override request: %v", err)
	}
	_, _ = io.ReadAll(respL.Body)
	_ = respL.Body.Close()
	if !localHit {
		t.Fatal("expected local override to take precedence over server proxy")
	}
}

// TestRunnerStartupWarningAndStatusWhenOpenLLMsUnavailable proves WP-3057's
// visibility guarantees:
//   - Runner startup emits an explicit warning when opencode is installed
//     without local OpenLLMs config or server OpenLLMs proxy.
//   - `wp runner ls` (`cmdRunnerStatus`) surfaces the missing FeatureOpenLLMs
//     warning for runners with opencode lacking FeatureOpenLLMs and omits it
//     for runners that have FeatureOpenLLMs or lack opencode.
func TestRunnerStartupWarningAndStatusWhenOpenLLMsUnavailable(t *testing.T) {
	clearLocalOpenLLMsEnv(t)

	now := time.Now()
	yes := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runner/register":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             22,
				"features":       []string{core.FeatureConfine, core.FeatureOpenLLMsProxy},
				"server_version": "test",
				"openllms_proxy": false,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/runners":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id": 1, "name": "legba", "os": "linux", "arch": "amd64", "version": "0.218.0",
					"online": true, "last_seen_at": now,
					"clis":     []map[string]any{{"name": "opencode", "signed_in": &yes}},
					"features": []string{core.FeatureConfine},
				},
				{
					"id": 2, "name": "eshu", "os": "linux", "arch": "amd64", "version": "0.218.0",
					"online": true, "last_seen_at": now,
					"clis":     []map[string]any{{"name": "opencode", "signed_in": &yes}},
					"features": []string{core.FeatureConfine, core.FeatureOpenLLMs},
				},
				{
					"id": 3, "name": "claude-box", "os": "linux", "arch": "amd64", "version": "0.218.0",
					"online": true, "last_seen_at": now,
					"clis":     []map[string]any{{"name": "claude", "signed_in": &yes}},
					"features": []string{core.FeatureConfine},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. Startup warning fires when opencode is installed without OpenLLMs.
	var logs bytes.Buffer
	c := &cli{cfg: Config{Server: srv.URL, Token: "runner-tok"}, out: &logs, err: &logs}
	p := &runnerProc{
		c:    c,
		opts: runnerOpts{Name: "legba", MaxJobs: 1, CacheDir: t.TempDir()},
		clis: []runnerCLI{{Name: "opencode", Version: "1.2.3"}},
	}
	if err := p.register(context.Background()); err != nil {
		t.Fatalf("register: %v", err)
	}
	p.logOpenLLMsStatus(true)
	if !strings.Contains(logs.String(), "Warning: opencode is installed, but OpenLLMs is not available") || !strings.Contains(logs.String(), "FeatureOpenLLMs") {
		t.Fatalf("expected explicit startup warning, got: %q", logs.String())
	}

	// Runner without opencode must NOT warn.
	var noOCLogs bytes.Buffer
	pNoOC := &runnerProc{
		c:    &cli{cfg: Config{Server: srv.URL, Token: "runner-tok"}, out: &noOCLogs, err: &noOCLogs},
		opts: runnerOpts{Name: "claude-box", MaxJobs: 1, CacheDir: t.TempDir()},
		clis: []runnerCLI{{Name: "claude", Version: "1.0.0"}},
	}
	if err := pNoOC.register(context.Background()); err != nil {
		t.Fatalf("register(no opencode): %v", err)
	}
	pNoOC.logOpenLLMsStatus(true)
	if strings.Contains(noOCLogs.String(), "Warning:") {
		t.Fatalf("unexpected OpenLLMs warning for runner without opencode: %q", noOCLogs.String())
	}

	// 2. wp runner ls surfaces warning ONLY for legba (opencode without FeatureOpenLLMs).
	var statusOut bytes.Buffer
	sc := &cli{cfg: Config{Server: srv.URL, Token: "runner-tok"}, out: &statusOut, err: &statusOut}
	if err := cmdRunnerStatus(sc, nil); err != nil {
		t.Fatalf("cmdRunnerStatus: %v", err)
	}
	out := statusOut.String()
	legbaIdx := strings.Index(out, "\nlegba ")
	eshuIdx := strings.Index(out, "\neshu ")
	claudeIdx := strings.Index(out, "\nclaude-box ")
	if legbaIdx < 0 || eshuIdx < 0 || claudeIdx < 0 {
		t.Fatalf("unexpected wp runner ls output:\n%s", out)
	}
	legbaBlock := out[legbaIdx:eshuIdx]
	eshuBlock := out[eshuIdx:claudeIdx]
	claudeBlock := out[claudeIdx:]
	if !strings.Contains(legbaBlock, "warning: opencode is installed without OpenLLMs") {
		t.Fatalf("legba block missing OpenLLMs warning:\n%s", legbaBlock)
	}
	if strings.Contains(eshuBlock, "warning: opencode") {
		t.Fatalf("eshu block unexpectedly warned:\n%s", eshuBlock)
	}
	if strings.Contains(claudeBlock, "warning: opencode") {
		t.Fatalf("claude-box block unexpectedly warned:\n%s", claudeBlock)
	}
}
