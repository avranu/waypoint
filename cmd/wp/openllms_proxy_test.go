package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
		proxyHadRoute  bool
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
			_, proxyHadRoute = body["routing"]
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
		opts: runnerOpts{Name: "runner1", MaxJobs: 1, CacheDir: t.TempDir(), AllowLocalRepos: true},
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
	if proxyHadRoute {
		t.Fatalf("loopback proxy redundantly injected routing on server-proxied request (audit #7549.3)")
	}
	mu.Unlock()

	// Empty Model fallback (Model: "") via server proxy must also start the
	// loopback proxy, shield runnerToken, and forward without runner-side
	// routing injection (c13151, audit #7549.3).
	drvEmpty, err := p.opencodeDriver(context.Background(), agentJob{
		CLI:            "opencode",
		Model:          "",
		Permission:     "edit_run",
		JobID:          77,
		GatewayPaid:    "never",
		GatewayWeakest: "qwen3-coder-30b",
	}, "Fix tests", "/bin/opencode", t.TempDir())
	if err != nil {
		t.Fatalf("opencodeDriver(empty model) via server proxy: %v", err)
	}
	defer drvEmpty.close()
	emptyCfgJSON := drvEmpty.env["OPENCODE_CONFIG_CONTENT"]
	if strings.Contains(emptyCfgJSON, runnerToken) {
		t.Fatalf("empty-model OPENCODE_CONFIG_CONTENT leaked runner Waypoint token: %s", emptyCfgJSON)
	}
	var emptyCfg struct {
		Model    string `json:"model"`
		Provider struct {
			OpenLLMs struct {
				Options struct {
					BaseURL string `json:"baseURL"`
					APIKey  string `json:"apiKey"`
				} `json:"options"`
			} `json:"openllms"`
		} `json:"provider"`
	}
	if err := json.Unmarshal([]byte(emptyCfgJSON), &emptyCfg); err != nil {
		t.Fatalf("unmarshal empty-model OPENCODE_CONFIG_CONTENT: %v", err)
	}
	if emptyCfg.Model != "openllms/free" || !strings.HasPrefix(emptyCfg.Provider.OpenLLMs.Options.BaseURL, "http://127.0.0.1:") {
		t.Fatalf("empty-model config = %+v, want openllms/free via loopback proxy", emptyCfg)
	}
	reqEmpty, _ := http.NewRequest(http.MethodPost, emptyCfg.Provider.OpenLLMs.Options.BaseURL+"/chat/completions", strings.NewReader(`{"model":"free","messages":[{"role":"user","content":"hi"}]}`))
	reqEmpty.Header.Set("Authorization", "Bearer "+emptyCfg.Provider.OpenLLMs.Options.APIKey)
	reqEmpty.Header.Set("Content-Type", "application/json")
	respEmpty, err := http.DefaultClient.Do(reqEmpty)
	if err != nil {
		t.Fatalf("empty-model loopback -> server proxy request: %v", err)
	}
	_, _ = io.ReadAll(respEmpty.Body)
	_ = respEmpty.Body.Close()
	mu.Lock()
	if proxyHadRoute {
		t.Fatalf("empty-model server-proxied request redundantly injected routing on runner side (audit #7549.3)")
	}
	if proxyModel != "free" || proxyCallCount != 2 {
		t.Fatalf("empty-model proxy saw model=%q count=%d", proxyModel, proxyCallCount)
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
					"id": 1, "name": "runner2", "os": "linux", "arch": "amd64", "version": "0.218.0",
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
		opts: runnerOpts{Name: "runner2", MaxJobs: 1, CacheDir: t.TempDir()},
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

	// 2. wp runner ls surfaces warning ONLY for runner2 (opencode without FeatureOpenLLMs).
	var statusOut bytes.Buffer
	sc := &cli{cfg: Config{Server: srv.URL, Token: "runner-tok"}, out: &statusOut, err: &statusOut}
	if err := cmdRunnerStatus(sc, nil); err != nil {
		t.Fatalf("cmdRunnerStatus: %v", err)
	}
	out := statusOut.String()
	runner2Idx := strings.Index(out, "\nrunner2 ")
	eshuIdx := strings.Index(out, "\neshu ")
	claudeIdx := strings.Index(out, "\nclaude-box ")
	if runner2Idx < 0 || eshuIdx < 0 || claudeIdx < 0 {
		t.Fatalf("unexpected wp runner ls output:\n%s", out)
	}
	runner2Block := out[runner2Idx:eshuIdx]
	eshuBlock := out[eshuIdx:claudeIdx]
	claudeBlock := out[claudeIdx:]
	if !strings.Contains(runner2Block, "warning: opencode is installed without OpenLLMs") {
		t.Fatalf("runner2 block missing OpenLLMs warning:\n%s", runner2Block)
	}
	if strings.Contains(eshuBlock, "warning: opencode") {
		t.Fatalf("eshu block unexpectedly warned:\n%s", eshuBlock)
	}
	if strings.Contains(claudeBlock, "warning: opencode") {
		t.Fatalf("claude-box block unexpectedly warned:\n%s", claudeBlock)
	}
}

// TestPrePushFixUsesServerOpenLLMsProxyWithoutLocalKeys proves audit #7487.1:
// prePushFix propagates run.id into in2.JobID so server-proxied opencode/openllms/*
// jobs without local openllms-url/openllms-key can run automatic pre-push fixes.
func TestPrePushFixUsesServerOpenLLMsProxyWithoutLocalKeys(t *testing.T) {
	clearLocalOpenLLMsEnv(t)

	var proxyCalls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/runner/jobs/77/openllms/chat/completions" {
			mu.Lock()
			proxyCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-code")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"fixed"}}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	work := t.TempDir()
	fakeCLI(t, "opencode", `#!/bin/sh
case "$*" in *"--help"*) echo "  --format  format: default or json"; exit 0;; esac
python3 - "$OPENCODE_CONFIG_CONTENT" <<'PY'
import json, sys, urllib.request
cfg = json.loads(sys.argv[1])
opts = cfg["provider"]["openllms"]["options"]
req = urllib.request.Request(
    opts["baseURL"].rstrip("/") + "/chat/completions",
    data=json.dumps({"model": "code", "messages": [{"role": "user", "content": "fix"}]}).encode(),
    headers={"Authorization": "Bearer " + opts["apiKey"], "Content-Type": "application/json"},
    method="POST",
)
with urllib.request.urlopen(req, timeout=5) as resp:
    assert resp.status == 200
PY
echo '{"type":"text","part":{"text":"fixed"}}'
echo '{"type":"step_finish","part":{"tokens":{"input":3,"output":2},"cost":0}}'
`)
	bin, err := exec.LookPath("opencode")
	if err != nil {
		t.Fatalf("LookPath(opencode): %v", err)
	}

	var logs bytes.Buffer
	p := &runnerProc{
		c:    &cli{cfg: Config{Server: srv.URL, Token: "runner-tok"}, out: &logs, err: &logs},
		opts: runnerOpts{Name: "runner1", MaxJobs: 1, CacheDir: t.TempDir()},
	}
	p.setServerOpenLLMsProxy(true)
	run := newRun(time.Minute)
	run.id = 77
	_, cancel, clock := p.jobClock(context.Background(), run, 0)
	defer cancel()

	// Intentionally pass agentJob with JobID == 0 (just as execAgent does).
	fixFn := p.prePushFix(run, agentJob{
		CLI:        "opencode",
		Model:      "openllms/code",
		Permission: "edit_run",
	}, bin, work, os.Environ(), clock)
	if _, err := fixFn(context.Background(), "gofmt failed"); err != nil {
		t.Fatalf("prePushFix failed on server-proxied opencode job: %v", err)
	}
	mu.Lock()
	got := proxyCalls
	mu.Unlock()
	if got != 1 {
		t.Fatalf("server OpenLLMs proxy calls = %d, want 1", got)
	}
}

// TestHelpersGatewayFailureDoesNotLoopBackToServerOpenLLMsProxy proves audit #7487.3:
// without local OpenLLMs config, newHelpers must NOT report hasLocalOpenLLMs() == true,
// so /gateway/chat call_limit or no_gateway failures never fall back to spawning
// opencode against the same server's /openllms/* endpoint.
func TestHelpersGatewayFailureDoesNotLoopBackToServerOpenLLMsProxy(t *testing.T) {
	clearLocalOpenLLMsEnv(t)
	_ = fakeCLI(t, "opencode", "#!/bin/sh\nexit 0\n")

	var openllmsHits int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/gateway/chat"):
			_ = json.NewEncoder(w).Encode(core.GatewayHelperChatResponse{
				HTTPStatus: http.StatusTooManyRequests,
				ErrorKind:  "call_limit",
				Error:      "helper proxy call limit reached",
			})
		case strings.Contains(r.URL.Path, "/openllms/"):
			mu.Lock()
			openllmsHits++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var logs bytes.Buffer
	p := &runnerProc{
		c:    &cli{cfg: Config{Server: srv.URL, Token: "runner-tok"}, out: &logs, err: &logs},
		opts: runnerOpts{Name: "runner1", MaxJobs: 1, CacheDir: t.TempDir()},
	}
	p.setServerOpenLLMsProxy(true)
	run := newRun(time.Minute)
	run.id = 88

	env := p.newHelpers(run, &auditHelpers{
		CLI:           core.GatewayCLI,
		Model:         "openllms/review",
		FallbackCLI:   "opencode",
		FallbackModel: "openllms/review",
	}, t.TempDir())
	if env.hasLocalOpenLLMs() {
		t.Fatal("hasLocalOpenLLMs() = true without local OpenLLMs config")
	}
	_, err := env.runHelperModelUntil(context.Background(), "haiku", "check diff", "", time.Now().Add(15*time.Second), 15*time.Second, true)
	if err == nil || !strings.Contains(err.Error(), "call limit") {
		t.Fatalf("err = %v, want call limit error without local fallback", err)
	}
	mu.Lock()
	hits := openllmsHits
	mu.Unlock()
	if hits != 0 {
		t.Fatalf("helper looped back into /openllms/* %d time(s) after gateway/chat call_limit", hits)
	}

	// Explicit Helpers.CLI == "opencode" without local config uses gateway proxy
	// instead of spawning opencode when server proxy is available.
	envOC := p.newHelpers(run, &auditHelpers{
		CLI:   "opencode",
		Model: "openllms/review",
	}, t.TempDir())
	if envOC.skip != "" || !envOC.useGatewayProxy.Load() || envOC.useOpenLLMs.Load() {
		t.Fatalf("opencode helpers without local config: skip=%q useGatewayProxy=%v useOpenLLMs=%v, want gateway proxy",
			envOC.skip, envOC.useGatewayProxy.Load(), envOC.useOpenLLMs.Load())
	}
}

// TestRunnerPollToggleAndRegisterFeaturesFallback proves audits #7487.12 and #7487.13:
// register falls back to FeatureOpenLLMs when openllms_proxy is omitted, and
// poll updates serverOpenLLMsProxy while deduping repeated warnings until recovery.
func TestRunnerPollToggleAndRegisterFeaturesFallback(t *testing.T) {
	clearLocalOpenLLMsEnv(t)

	var (
		mu        sync.Mutex
		pollProxy *bool
	)
	boolPtr := func(v bool) *bool { return &v }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runner/register":
			// Omit openllms_proxy (false), include FeatureOpenLLMs in returned features.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             33,
				"features":       []string{core.FeatureConfine, core.FeatureOpenLLMsProxy, core.FeatureOpenLLMs},
				"server_version": "test",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runner/poll":
			mu.Lock()
			v := pollProxy
			mu.Unlock()
			resp := map[string]any{"server_version": "test"}
			if v != nil {
				resp["openllms_proxy"] = *v
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var logs bytes.Buffer
	p := &runnerProc{
		c:    &cli{cfg: Config{Server: srv.URL, Token: "runner-tok"}, out: &logs, err: &logs},
		opts: runnerOpts{Name: "runner1", MaxJobs: 1, PollWait: 0, CacheDir: t.TempDir()},
		clis: []runnerCLI{{Name: "opencode", Version: "1.2.3"}},
	}

	// Register fallback via Features when openllms_proxy is omitted.
	if err := p.register(context.Background()); err != nil {
		t.Fatalf("register: %v", err)
	}
	if !p.hasServerOpenLLMsProxy() {
		t.Fatal("register fallback failed: hasServerOpenLLMsProxy() = false when server returned FeatureOpenLLMs")
	}

	// Audit #7511.1: poll omitting openllms_proxy must NOT clobber the
	// register-time Features fallback to false.
	if _, err := p.poll(context.Background(), 1, []string{laneHeavy}); err != nil {
		t.Fatalf("poll 0 (omit openllms_proxy): %v", err)
	}
	if !p.hasServerOpenLLMsProxy() {
		t.Fatal("poll omitting openllms_proxy overwrote register Features fallback to false")
	}

	// Poll returns explicit openllms_proxy=false twice: warning must log exactly once.
	mu.Lock()
	pollProxy = boolPtr(false)
	mu.Unlock()
	if _, err := p.poll(context.Background(), 1, []string{laneHeavy}); err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	if p.hasServerOpenLLMsProxy() {
		t.Fatal("hasServerOpenLLMsProxy() = true after poll returned false")
	}
	if _, err := p.poll(context.Background(), 1, []string{laneHeavy}); err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	const warnPhrase = "Warning: opencode is installed, but OpenLLMs is not available"
	if n := strings.Count(logs.String(), warnPhrase); n != 1 {
		t.Fatalf("warning count after two false polls = %d, want 1 (logs:\n%s)", n, logs.String())
	}

	// Poll recovers (true) then drops again (false): warning re-arms and logs a second time.
	mu.Lock()
	pollProxy = boolPtr(true)
	mu.Unlock()
	if _, err := p.poll(context.Background(), 1, []string{laneHeavy}); err != nil {
		t.Fatalf("poll 3 (recover): %v", err)
	}
	if !p.hasServerOpenLLMsProxy() {
		t.Fatal("hasServerOpenLLMsProxy() = false after poll recovered")
	}
	mu.Lock()
	pollProxy = boolPtr(false)
	mu.Unlock()
	if _, err := p.poll(context.Background(), 1, []string{laneHeavy}); err != nil {
		t.Fatalf("poll 4 (drop again): %v", err)
	}
	if n := strings.Count(logs.String(), warnPhrase); n != 2 {
		t.Fatalf("warning count after recover+drop = %d, want 2 (logs:\n%s)", n, logs.String())
	}

	// Audit #7569.2: explicit register openllms_proxy=false MUST take precedence
	// over FeatureOpenLLMs in returned features (distinguishing explicit false
	// from an omitted field on older servers).
	srvExplicitFalse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/runner/register" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             34,
				"features":       []string{core.FeatureConfine, core.FeatureOpenLLMsProxy, core.FeatureOpenLLMs},
				"server_version": "test",
				"openllms_proxy": false,
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srvExplicitFalse.Close()
	p2 := &runnerProc{
		c:    &cli{cfg: Config{Server: srvExplicitFalse.URL, Token: "runner-tok"}, out: &logs, err: &logs},
		opts: runnerOpts{Name: "runner1", MaxJobs: 1, PollWait: 0, CacheDir: t.TempDir()},
		clis: []runnerCLI{{Name: "opencode", Version: "1.2.3"}},
	}
	if err := p2.register(context.Background()); err != nil {
		t.Fatalf("register(explicit false): %v", err)
	}
	if p2.hasServerOpenLLMsProxy() {
		t.Fatal("explicit register openllms_proxy=false was overridden by Features fallback")
	}
}

// TestLoopbackProxyAbortsMidStreamUpstreamDrop proves audit #7497.1:
// when the upstream (Waypoint server proxy or direct OpenLLMs) aborts a chunked
// 200 SSE stream mid-flight, openLLMsRoutingProxy records the stream error and
// aborts the loopback response via http.ErrAbortHandler rather than sending a
// clean chunked EOF to opencode.
func TestLoopbackProxyAbortsMidStreamUpstreamDrop(t *testing.T) {
	clearLocalOpenLLMsEnv(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/runner/jobs/77/openllms/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
		chunk := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"
		_, _ = fmt.Fprintf(rw, "%x\r\n%s\r\n", len(chunk), chunk)
		_ = rw.Flush()
		_ = conn.Close()
	}))
	defer srv.Close()

	var logs bytes.Buffer
	p := &runnerProc{
		c:    &cli{cfg: Config{Server: srv.URL, Token: "runner-tok"}, out: &logs, err: &logs},
		opts: runnerOpts{Name: "runner1", MaxJobs: 1, CacheDir: t.TempDir()},
	}
	p.setServerOpenLLMsProxy(true)

	drv, err := p.opencodeDriver(context.Background(), agentJob{
		CLI:        "opencode",
		Model:      "openllms/code",
		Permission: "edit_run",
		JobID:      77,
	}, "Fix", "/bin/opencode", t.TempDir())
	if err != nil {
		t.Fatalf("opencodeDriver: %v", err)
	}
	defer drv.close()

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
	if err := json.Unmarshal([]byte(drv.env["OPENCODE_CONFIG_CONTENT"]), &cfg); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	req, _ := http.NewRequest(http.MethodPost, cfg.Provider.OpenLLMs.Options.BaseURL+"/chat/completions", strings.NewReader(`{"model":"code","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+cfg.Provider.OpenLLMs.Options.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("loopback POST: %v", err)
	}
	_, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr == nil {
		t.Fatal("loopback proxy turned mid-stream upstream drop into clean HTTP 200 EOF")
	}
	if _, _, _, ferr := drv.finish(nil); ferr == nil || !strings.Contains(ferr.Error(), "stream_aborted") {
		t.Fatalf("drv.finish error = %v, want stream_aborted error summary", ferr)
	}

	// Audit #7503.6: non-primary small-model ("free", trackPrimary=false) stream
	// abort still terminates the loopback transfer as a broken stream without
	// recording a primary stream_aborted error.
	drv2, err := p.opencodeDriver(context.Background(), agentJob{
		CLI:        "opencode",
		Model:      "openllms/code",
		Permission: "edit_run",
		JobID:      77,
	}, "Fix", "/bin/opencode", t.TempDir())
	if err != nil {
		t.Fatalf("opencodeDriver(non-primary): %v", err)
	}
	defer drv2.close()
	var cfg2 struct {
		Provider struct {
			OpenLLMs struct {
				Options struct {
					BaseURL string `json:"baseURL"`
					APIKey  string `json:"apiKey"`
				} `json:"options"`
			} `json:"openllms"`
		} `json:"provider"`
	}
	if err := json.Unmarshal([]byte(drv2.env["OPENCODE_CONFIG_CONTENT"]), &cfg2); err != nil {
		t.Fatalf("unmarshal config2: %v", err)
	}
	reqSmall, _ := http.NewRequest(http.MethodPost, cfg2.Provider.OpenLLMs.Options.BaseURL+"/chat/completions", strings.NewReader(`{"model":"free","stream":true,"messages":[{"role":"user","content":"title"}]}`))
	reqSmall.Header.Set("Authorization", "Bearer "+cfg2.Provider.OpenLLMs.Options.APIKey)
	reqSmall.Header.Set("Content-Type", "application/json")
	respSmall, err := http.DefaultClient.Do(reqSmall)
	if err != nil {
		t.Fatalf("loopback small-model POST: %v", err)
	}
	_, readSmallErr := io.ReadAll(respSmall.Body)
	_ = respSmall.Body.Close()
	if readSmallErr == nil {
		t.Fatal("small-model mid-stream drop returned clean HTTP 200 EOF")
	}
	if _, _, _, ferr := drv2.finish(nil); ferr != nil && strings.Contains(ferr.Error(), "stream_aborted") {
		t.Fatalf("non-primary stream abort recorded primary stream_aborted error: %v", ferr)
	}
}

// TestLoopbackProxyClientCancelDoesNotRecordStreamAborted proves audits #7503.8
// and #7511.2: when the downstream client cancels mid-stream
// (req.Context().Err() != nil), openLLMsRoutingProxy returns cleanly without
// recording stream_aborted. Synchronization uses upstreamDone + px.srv.Shutdown
// (no unsynchronized time.Sleep).
func TestLoopbackProxyClientCancelDoesNotRecordStreamAborted(t *testing.T) {
	clearLocalOpenLLMsEnv(t)

	upstreamDone := make(chan struct{})
	releaseUpstream := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(upstreamDone)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		if fl != nil {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-releaseUpstream:
		}
	}))
	defer func() {
		close(releaseUpstream)
		srv.Close()
	}()

	px, err := startOpenLLMsRoutingProxy(context.Background(), openLLMsConfig{
		BaseURL: srv.URL,
		APIKey:  "runner-tok",
	}, openLLMsRouting{PrimaryModel: "code"})
	if err != nil {
		t.Fatalf("startOpenLLMsRoutingProxy: %v", err)
	}
	defer px.Close()

	reqCtx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, px.baseURL+"/chat/completions", strings.NewReader(`{"model":"code","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+px.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("loopback POST: %v", err)
	}
	buf := make([]byte, 128)
	if _, err := resp.Body.Read(buf); err != nil {
		t.Fatalf("initial SSE read: %v", err)
	}
	cancel()
	_ = resp.Body.Close()

	select {
	case <-upstreamDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upstream handler to observe client cancel")
	}
	// Shutdown blocks until the active loopback serveHTTP call has completely returned.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutCancel()
	if err := px.srv.Shutdown(shutCtx); err != nil {
		t.Fatalf("loopback Shutdown: %v", err)
	}
	if summary := px.lastErrorSummary(); summary != "" {
		t.Fatalf("client cancel unexpectedly recorded stream error: %q", summary)
	}
}

// TestExecAgentProxiesOpenLLMsThroughWaypointServerWithoutLocalKeys proves
// audit #7497.7: driving execAgent (with in.JobID == 0 and run.id == 91) on a
// runner without local OpenLLMs credentials routes opencode/openllms/* jobs
// through /api/v1/runner/jobs/91/openllms/chat/completions and records served_model.
func TestExecAgentProxiesOpenLLMsThroughWaypointServerWithoutLocalKeys(t *testing.T) {
	clearLocalOpenLLMsEnv(t)

	var (
		mu        sync.Mutex
		gotPath   string
		gotAuth   string
		callCount int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/runner/jobs/91/openllms/chat/completions" {
			mu.Lock()
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			callCount++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-code")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	remote := newGitRepo(t)
	fakeCLI(t, "opencode", `#!/bin/sh
case "$*" in *"--help"*) echo "  --format  format: default or json"; exit 0;; esac
python3 - "$OPENCODE_CONFIG_CONTENT" <<'PY'
import json, sys, urllib.request
cfg = json.loads(sys.argv[1])
opts = cfg["provider"]["openllms"]["options"]
assert opts["baseURL"].startswith("http://127.0.0.1:"), opts["baseURL"]
assert opts["apiKey"] != "runner-exec-tok"
req = urllib.request.Request(
    opts["baseURL"].rstrip("/") + "/chat/completions",
    data=json.dumps({"model": "code", "messages": [{"role": "user", "content": "hi"}]}).encode(),
    headers={"Authorization": "Bearer " + opts["apiKey"], "Content-Type": "application/json"},
    method="POST",
)
with urllib.request.urlopen(req, timeout=5) as resp:
    assert resp.status == 200
PY
echo '{"type":"text","part":{"text":"{\"summary\":\"ok\",\"findings\":[]}"}}'
echo '{"type":"step_finish","part":{"tokens":{"input":5,"output":2},"cost":0}}'
`)

	var logs bytes.Buffer
	p := &runnerProc{
		c:    &cli{cfg: Config{Server: srv.URL, Token: "runner-exec-tok"}, out: &logs, err: &logs},
		opts: runnerOpts{Name: "runner1", MaxJobs: 1, CacheDir: t.TempDir(), AllowLocalRepos: true},
	}
	p.setServerOpenLLMsProxy(true)
	run := newRun(time.Minute)
	run.id = 91

	o := p.execAgent(context.Background(), run, "audit", agentJob{
		CLI:        "opencode",
		Model:      "openllms/code",
		Repo:       remote,
		Prompt:     "Audit",
		ReadOnly:   true,
		Permission: "read",
	})
	if o.State != "done" {
		t.Fatalf("execAgent state=%q err=%q", o.State, o.Error)
	}
	mu.Lock()
	if callCount != 1 || gotPath != "/api/v1/runner/jobs/91/openllms/chat/completions" || gotAuth != "Bearer runner-exec-tok" {
		t.Fatalf("server proxy saw count=%d path=%q auth=%q", callCount, gotPath, gotAuth)
	}
	mu.Unlock()
	res, _ := o.Result.(map[string]any)
	if res["served_model"] != "openllms/deepseek/deepseek-v4.1-code" {
		t.Fatalf("served_model = %v, want openllms/deepseek/deepseek-v4.1-code", res["served_model"])
	}
}

// TestExecAgentEmptyModelOpencodeSignInGateWithServerProxy proves audit #7503.5:
// for an empty-model opencode job with SignedIn=false and no local OpenLLMs
// config, execAgent fails closed with "isn't signed in" when the server proxy
// is unavailable, and skips the sign-in check to route through openllms/free
// via the server proxy when serverOpenLLMsProxy is active and run.id > 0.
func TestExecAgentEmptyModelOpencodeSignInGateWithServerProxy(t *testing.T) {
	clearLocalOpenLLMsEnv(t)

	var (
		mu       sync.Mutex
		gotPath  string
		gotModel string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/runner/jobs/92/openllms/chat/completions" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotPath = r.URL.Path
			gotModel, _ = body["model"].(string)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"done"}}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	remote := newGitRepo(t)
	fakeCLI(t, "opencode", `#!/bin/sh
case "$*" in *"--help"*) echo "  --format  format: default or json"; exit 0;; esac
python3 - "$OPENCODE_CONFIG_CONTENT" <<'PY'
import json, sys, urllib.request
cfg = json.loads(sys.argv[1])
opts = cfg["provider"]["openllms"]["options"]
req = urllib.request.Request(
    opts["baseURL"].rstrip("/") + "/chat/completions",
    data=json.dumps({"model": "free", "messages": [{"role": "user", "content": "hi"}]}).encode(),
    headers={"Authorization": "Bearer " + opts["apiKey"], "Content-Type": "application/json"},
    method="POST",
)
with urllib.request.urlopen(req, timeout=5) as resp:
    assert resp.status == 200
PY
echo '{"type":"text","part":{"text":"ok"}}'
echo '{"type":"step_finish","part":{"tokens":{"input":3,"output":1},"cost":0}}'
`)

	no := false
	var logs bytes.Buffer
	p := &runnerProc{
		c:    &cli{cfg: Config{Server: srv.URL, Token: "runner-exec-tok"}, out: &logs, err: &logs},
		opts: runnerOpts{Name: "runner1", MaxJobs: 1, CacheDir: t.TempDir(), AllowLocalRepos: true},
		clis: []runnerCLI{{Name: "opencode", SignedIn: &no}},
	}

	// Negative case: no local OpenLLMs config and no server proxy -> fails with sign-in error.
	runNoProxy := newRun(time.Minute)
	runNoProxy.id = 92
	oFail := p.execAgent(context.Background(), runNoProxy, "agent", agentJob{
		CLI:        "opencode",
		Model:      "",
		Repo:       remote,
		Prompt:     "Help",
		ReadOnly:   true,
		Permission: "read",
	})
	if oFail.State != "failed" || !strings.Contains(oFail.Error, "isn't signed in") {
		t.Fatalf("without server proxy: state=%q err=%q, want failed with \"isn't signed in\"", oFail.State, oFail.Error)
	}

	// Positive case: server proxy enabled + run.id > 0 -> skips sign-in gate and proxies via server.
	p.setServerOpenLLMsProxy(true)

	// Audit #7569.4: direct checks on jobID <= 0 and run == nil / run.id == 0 gates.
	if _, ok := p.resolveServerOpenLLMsProxy(0); ok {
		t.Fatal("resolveServerOpenLLMsProxy(0) = true, want false")
	}
	if _, ok := p.resolveServerOpenLLMsProxy(-1); ok {
		t.Fatal("resolveServerOpenLLMsProxy(-1) = true, want false")
	}
	oNilRun := p.execAgent(context.Background(), nil, "agent", agentJob{
		CLI:        "opencode",
		Model:      "",
		Repo:       remote,
		Prompt:     "Help",
		ReadOnly:   true,
		Permission: "read",
	})
	if oNilRun.State != "failed" || !strings.Contains(oNilRun.Error, "isn't signed in") {
		t.Fatalf("with server proxy but nil run: state=%q err=%q, want failed with \"isn't signed in\"", oNilRun.State, oNilRun.Error)
	}
	runZero := newRun(time.Minute)
	runZero.id = 0
	oZeroRun := p.execAgent(context.Background(), runZero, "agent", agentJob{
		CLI:        "opencode",
		Model:      "",
		Repo:       remote,
		Prompt:     "Help",
		ReadOnly:   true,
		Permission: "read",
	})
	if oZeroRun.State != "failed" || !strings.Contains(oZeroRun.Error, "isn't signed in") {
		t.Fatalf("with server proxy but run.id==0: state=%q err=%q, want failed with \"isn't signed in\"", oZeroRun.State, oZeroRun.Error)
	}

	runWithProxy := newRun(time.Minute)
	runWithProxy.id = 92
	oOK := p.execAgent(context.Background(), runWithProxy, "agent", agentJob{
		CLI:        "opencode",
		Model:      "",
		Repo:       remote,
		Prompt:     "Help",
		ReadOnly:   true,
		Permission: "read",
	})
	if oOK.State != "done" {
		t.Fatalf("with server proxy: state=%q err=%q", oOK.State, oOK.Error)
	}
	mu.Lock()
	if gotPath != "/api/v1/runner/jobs/92/openllms/chat/completions" || gotModel != "free" {
		t.Fatalf("proxy saw path=%q model=%q, want /api/v1/runner/jobs/92/openllms/chat/completions model=free", gotPath, gotModel)
	}
	mu.Unlock()
}

// TestInjectOpenLLMsRoutingStripsClientPolicy proves audit #7519.2: the runner
// loopback proxy enforces the same authoritative client-policy stripping as the
// server proxy (stripping client "fallbacks", "exclude", and case-variant
// "Routing"/"Exclude"/"Fallbacks" keys even when policy.Exclude is empty).
func TestInjectOpenLLMsRoutingStripsClientPolicy(t *testing.T) {
	in := []byte(`{"model":"code","fallbacks":["anthropic/claude-opus-4"],"Fallbacks":["openai/gpt-5"],"routing":{"paid":"allowed","custom":"x"},"Routing":{"weakest":"tiny"},"exclude":["keep/*"],"Exclude":["also/*"],"messages":[{"role":"user","content":"hi"}]}`)
	out, small, err := injectOpenLLMsRouting(in, openLLMsRouting{
		PrimaryModel: "code",
		Weakest:      "qwen3-coder-30b",
		Paid:         "never",
	})
	if err != nil || small {
		t.Fatalf("injectOpenLLMsRouting: small=%v err=%v", small, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"fallbacks", "Fallbacks", "Routing", "exclude", "Exclude"} {
		if _, ok := doc[forbidden]; ok {
			t.Errorf("loopback routing leaked forbidden key %q: %s", forbidden, out)
		}
	}
	rt, _ := doc["routing"].(map[string]any)
	if rt["paid"] != "never" || rt["weakest"] != "qwen3-coder-30b" {
		t.Fatalf("unexpected routing: %+v", rt)
	}
	if _, ok := rt["custom"]; ok {
		t.Errorf("loopback routing merged untrusted client key routing.custom: %+v", rt)
	}
}

// TestServerProxiedLoopbackRejectsMalformedInferenceBodies proves c13167:
// the server-proxied (passThroughBody) loopback proxy rejects malformed,
// empty, non-object, or non-string-model inference bodies with 400 locally
// without forwarding them upstream or clobbering primary servedModel/lastError.
func TestServerProxiedLoopbackRejectsMalformedInferenceBodies(t *testing.T) {
	clearLocalOpenLLMsEnv(t)

	var (
		mu        sync.Mutex
		callCount int
	)
	wpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		callCount++
		mu.Unlock()
		var doc map[string]any
		if err := json.NewDecoder(r.Body).Decode(&doc); err != nil || doc == nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-OpenLLMs-Model", "bad/malformed")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"bad_body","message":"upstream saw malformed body"}}`))
			return
		}
		if doc["model"] == "free" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-OpenLLMs-Model", "small/model")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"small_down","message":"small model unavailable"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-code")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer wpSrv.Close()

	c := &cli{cfg: Config{Server: wpSrv.URL, Token: "runner-tok"}}
	p := &runnerProc{c: c, serverOpenLLMsProxy: true}
	drv, err := p.opencodeDriver(context.Background(), agentJob{
		CLI:        "opencode",
		Model:      "openllms/code",
		Permission: "edit_run",
		JobID:      88,
	}, "Fix tests", "/bin/opencode", t.TempDir())
	if err != nil {
		t.Fatalf("opencodeDriver: %v", err)
	}
	defer drv.close()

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
	if err := json.Unmarshal([]byte(drv.env["OPENCODE_CONFIG_CONTENT"]), &cfg); err != nil {
		t.Fatalf("unmarshal OPENCODE_CONFIG_CONTENT: %v", err)
	}

	post := func(body string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, cfg.Provider.OpenLLMs.Options.BaseURL+"/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+cfg.Provider.OpenLLMs.Options.APIKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /chat/completions %q: %v", body, err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp
	}

	// 1. Seed primary servedModel with a valid primary call.
	if resp := post(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("primary status = %d, want 200", resp.StatusCode)
	}
	if got := drv.servedModel(); got != "deepseek/deepseek-v4.1-code" {
		t.Fatalf("servedModel = %q, want deepseek/deepseek-v4.1-code", got)
	}

	// 2. Malformed, empty, non-object, and non-string-model bodies must be
	// rejected with 400 locally without calling upstream or polluting primary telemetry.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"malformed_json", `{not-json`},
		{"null_json", `null`},
		{"array_json", `[]`},
		{"empty_body", ``},
		{"non_string_model", `{"model":123,"messages":[]}`},
	} {
		resp := post(tc.body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", tc.name, resp.StatusCode)
		}
		if got := drv.servedModel(); got != "deepseek/deepseek-v4.1-code" {
			t.Errorf("%s: servedModel clobbered to %q", tc.name, got)
		}
		if _, _, _, ferr := drv.finish(nil); ferr != nil && strings.Contains(ferr.Error(), "bad_body") {
			t.Errorf("%s: drv.finish recorded upstream error %v", tc.name, ferr)
		}
	}
	mu.Lock()
	if callCount != 1 {
		t.Errorf("upstream callCount = %d after malformed bodies, want 1 (none forwarded)", callCount)
	}
	mu.Unlock()

	// 3. Valid small-model call still forwards without overwriting primary telemetry.
	if resp := post(`{"model":"free","messages":[{"role":"user","content":"title"}]}`); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("small_model status = %d, want 503", resp.StatusCode)
	}
	if got := drv.servedModel(); got != "deepseek/deepseek-v4.1-code" {
		t.Errorf("servedModel clobbered by small_model to %q", got)
	}
	if _, _, _, ferr := drv.finish(nil); ferr != nil && strings.Contains(ferr.Error(), "small_down") {
		t.Errorf("drv.finish recorded small_model error %v", ferr)
	}
}
