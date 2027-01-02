package qwenclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeBody(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write test response: %v", err)
	}
}

func TestStripJSONCAndConfigDiscovery(t *testing.T) {
	jsonc := `{
  // Top-level comment with URL http://example.invalid/not-a-comment
  "provider": {
    /* Multi-line
       block comment */
    "basalt-eshu": {
      "name": "Basalt /* kept inside string */ // also kept",
      "options": {
        "baseURL": "http://127.0.0.1:19999/v1/", // trailing slash + comment
        "apiKey": "local-test-val",
      },
      "models": {
        "qwen4-35b-a3b-abliterated": {
          "name": "Qwen4 \"quoted\" // still inside string",
        },
      },
    },
  },
}
`
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "opencode.jsonc")
	if err := os.WriteFile(cfgPath, []byte(jsonc), 0o600); err != nil {
		t.Fatalf("write jsonc: %v", err)
	}

	// 1. Discover from opencode.jsonc when env is disabled.
	got, err := ResolveConfig(Config{
		OpenCodeConfigPath: cfgPath,
		DisableEnv:         true,
	})
	if err != nil {
		t.Fatalf("ResolveConfig(jsonc): %v", err)
	}
	if got.BaseURL != "http://127.0.0.1:19999/v1" {
		t.Fatalf("BaseURL = %q, want http://127.0.0.1:19999/v1", got.BaseURL)
	}
	if got.RootURL != "http://127.0.0.1:19999" {
		t.Fatalf("RootURL = %q, want http://127.0.0.1:19999", got.RootURL)
	}
	if got.Model != DefaultModel {
		t.Fatalf("Model = %q, want %q", got.Model, DefaultModel)
	}
	if got.APIKey != "local-test-val" {
		t.Fatalf("APIKey = %q, want local-test-val", got.APIKey)
	}
	if got.BaseURLSource != "opencode.jsonc" || got.ModelSource != "opencode.jsonc" {
		t.Fatalf("sources = (%q, %q), want opencode.jsonc", got.BaseURLSource, got.ModelSource)
	}

	// 2. Environment variables override opencode.jsonc.
	t.Setenv(EnvBaseURL, "http://127.0.0.1:28888/proxy/v1")
	t.Setenv(EnvModel, "qwen4-env-model")
	gotEnv, err := ResolveConfig(Config{
		OpenCodeConfigPath: cfgPath,
	})
	if err != nil {
		t.Fatalf("ResolveConfig(env): %v", err)
	}
	if gotEnv.BaseURL != "http://127.0.0.1:28888/proxy/v1" {
		t.Fatalf("env BaseURL = %q", gotEnv.BaseURL)
	}
	if gotEnv.RootURL != "http://127.0.0.1:28888/proxy" {
		t.Fatalf("env RootURL = %q, want http://127.0.0.1:28888/proxy", gotEnv.RootURL)
	}
	if gotEnv.Model != "qwen4-env-model" || gotEnv.ModelSource != "env" {
		t.Fatalf("env Model = %q (%q)", gotEnv.Model, gotEnv.ModelSource)
	}

	// 3. Explicit Config overrides env and clamps timeout to MaxCompletionTimeout.
	gotExplicit, err := ResolveConfig(Config{
		BaseURL:            "http://127.0.0.1:11435/v1",
		Model:              "explicit-model",
		OpenCodeConfigPath: cfgPath,
		CompletionTimeout:  30 * time.Minute,
	})
	if err != nil {
		t.Fatalf("ResolveConfig(explicit): %v", err)
	}
	if gotExplicit.BaseURLSource != "explicit" || gotExplicit.Model != "explicit-model" {
		t.Fatalf("explicit override failed: %+v", gotExplicit)
	}
	if gotExplicit.CompletionTimeout != MaxCompletionTimeout {
		t.Fatalf("CompletionTimeout = %v, want clamped %v", gotExplicit.CompletionTimeout, MaxCompletionTimeout)
	}
	if gotExplicit.HealthTimeout != DefaultHealthTimeout {
		t.Fatalf("HealthTimeout = %v, want %v", gotExplicit.HealthTimeout, DefaultHealthTimeout)
	}

	// 4. Defaults when env and opencode.jsonc are disabled.
	gotDef, err := ResolveConfig(Config{
		DisableEnv:            true,
		DisableOpenCodeConfig: true,
	})
	if err != nil {
		t.Fatalf("ResolveConfig(default): %v", err)
	}
	if gotDef.BaseURL != DefaultBaseURL || gotDef.RootURL != "http://10.2.0.142:11435" || gotDef.Model != DefaultModel {
		t.Fatalf("defaults mismatch: %+v", gotDef)
	}

	// 5. Invalid scheme rejected.
	if _, err := ResolveConfig(Config{
		BaseURL:               "ftp://127.0.0.1:11435/v1",
		DisableEnv:            true,
		DisableOpenCodeConfig: true,
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for ftp scheme, got %v", err)
	}
}

func TestRedirectSecurityGuards(t *testing.T) {
	// 1. HTTPS -> HTTP downgrade must be refused.
	httpTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		writeBody(t, w, `{"status":"ok","loaded":true}`)
	}))
	defer httpTarget.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpTarget.URL+"/health", http.StatusFound)
	}))
	defer tlsSrv.Close()

	tlsClient, err := New(Config{
		BaseURL:               tlsSrv.URL + "/v1",
		DisableEnv:            true,
		DisableOpenCodeConfig: true,
		HTTPClient:            tlsSrv.Client(),
	})
	if err != nil {
		t.Fatalf("New(tls): %v", err)
	}
	if _, err := tlsClient.Health(context.Background()); !errors.Is(err, ErrInsecureRedirect) {
		t.Fatalf("expected ErrInsecureRedirect on HTTPS->HTTP downgrade, got %v", err)
	}

	// 2. Cross-host redirect with Authorization header must be refused and never leak header.
	var leakedAuth atomic.Bool
	otherHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leakedAuth.Store(true)
		}
		w.WriteHeader(http.StatusOK)
		writeBody(t, w, `{"status":"ok","loaded":true}`)
	}))
	defer otherHost.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, otherHost.URL+"/health", http.StatusFound)
	}))
	defer originSrv.Close()

	authClient, err := New(Config{
		BaseURL:               originSrv.URL + "/v1",
		APIKey:                "local-basalt-test",
		DisableEnv:            true,
		DisableOpenCodeConfig: true,
	})
	if err != nil {
		t.Fatalf("New(auth): %v", err)
	}
	if _, err := authClient.Health(context.Background()); !errors.Is(err, ErrCrossHostAuthRedirect) {
		t.Fatalf("expected ErrCrossHostAuthRedirect, got %v", err)
	}
	if leakedAuth.Load() {
		t.Fatalf("Authorization header leaked to cross-host redirect target")
	}
}

func TestHealthMetricsAndHeadroom(t *testing.T) {
	healthBody := `{"status":"ok","max_context":262144,"model":"qwen4-35b-a3b-abliterated","loaded":true,"loading":false,"service":"basalt"}`
	metricsBody := `{
		"engine": {"model":"qwen4-35b-a3b-abliterated","batch_slots":8,"running":3,"preempted":0,"elastic_kv_ceiling":804176},
		"live": {
			"state":"generating",
			"tok_s":120.0,
			"queued":0,
			"slots":{"total":8,"active":3,"queue_depth":0},
			"kv":{"used_tokens":248896,"capacity_tokens":804176},
			"preempted":0
		}
	}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.Header().Set("Content-Type", "application/json")
			writeBody(t, w, healthBody)
		case "/metrics":
			w.Header().Set("Content-Type", "application/json")
			writeBody(t, w, metricsBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client, err := New(Config{
		BaseURL:               srv.URL + "/v1",
		DisableEnv:            true,
		DisableOpenCodeConfig: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	h, err := client.Health(context.Background())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if !h.OK || !h.Loaded || h.RawStatus != "ok" || h.Model != DefaultModel || h.MaxContext != 262144 {
		t.Fatalf("unexpected HealthStatus: %+v", h)
	}

	m, err := client.Metrics(context.Background())
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if m.ActiveSlots != 3 || m.TotalSlots != 8 || m.FreeSlots != 5 || m.QueueDepth != 0 {
		t.Fatalf("unexpected slot metrics: %+v", m)
	}
	if m.KVUsedTokens != 248896 || m.KVCapacityTokens != 804176 {
		t.Fatalf("unexpected KV metrics: %+v", m)
	}
	wantFrac := 248896.0 / 804176.0
	if math.Abs(m.KVFraction-wantFrac) > 1e-6 {
		t.Fatalf("KVFraction = %f, want %f", m.KVFraction, wantFrac)
	}

	hr, err := client.HasHeadroom(context.Background(), 2, 0.85)
	if err != nil {
		t.Fatalf("HasHeadroom: %v", err)
	}
	if !hr.OK {
		t.Fatalf("expected headroom OK, got reason=%q", hr.Reason)
	}

	// Asking for more free slots than available fails closed.
	hrNoSlots, err := client.HasHeadroom(context.Background(), 6, 0.85)
	if err != nil {
		t.Fatalf("HasHeadroom(no slots): %v", err)
	}
	if hrNoSlots.OK || !strings.Contains(hrNoSlots.Reason, "slot headroom") {
		t.Fatalf("expected slot headroom rejection, got %+v", hrNoSlots)
	}

	// Tight KV cap fails closed.
	hrNoKV, err := client.HasHeadroom(context.Background(), 1, 0.25)
	if err != nil {
		t.Fatalf("HasHeadroom(no KV): %v", err)
	}
	if hrNoKV.OK || !strings.Contains(hrNoKV.Reason, "KV cache pressure") {
		t.Fatalf("expected KV rejection, got %+v", hrNoKV)
	}

	// Prometheus text metrics fallback.
	promText := `
# HELP basalt_slots_active Active inference slots
# TYPE basalt_slots_active gauge
basalt_slots_active{model="qwen4"} 2
basalt_slots_idle{model="qwen4"} 6
llamacpp:requests_deferred 1
basalt_kv_used_tokens 400000
basalt_kv_capacity_tokens 800000
`
	pm, err := ParseMetrics([]byte(promText))
	if err != nil {
		t.Fatalf("ParseMetrics(prometheus): %v", err)
	}
	if pm.ActiveSlots != 2 || pm.TotalSlots != 8 || pm.FreeSlots != 6 || pm.QueueDepth != 1 {
		t.Fatalf("unexpected prometheus slots: %+v", pm)
	}
	if pm.KVUsedTokens != 400000 || pm.KVCapacityTokens != 800000 || math.Abs(pm.KVFraction-0.5) > 1e-6 {
		t.Fatalf("unexpected prometheus KV: %+v", pm)
	}

	// Empty / unrecognized JSON metrics payloads must fail closed instead of
	// producing zero capacities that bypass headroom checks.
	for _, payload := range []string{
		`{}`,
		`{"status":"ok"}`,
		`{"engine":{}}`,
		`{"live":{"state":"idle"}}`,
		`{"live":{"slots":{},"kv":{}}}`,
	} {
		if _, err := ParseMetrics([]byte(payload)); err == nil {
			t.Fatalf("ParseMetrics(%s): expected error, got nil", payload)
		}
	}

	// NaN thresholds and missing slot capacity must fail closed.
	hrNaN, err := client.HasHeadroom(context.Background(), 1, math.NaN())
	if err != nil {
		t.Fatalf("HasHeadroom(NaN): unexpected err=%v", err)
	}
	if hrNaN.OK {
		t.Fatalf("expected HasHeadroom with NaN maxKVFraction to fail closed, got %+v", hrNaN)
	}

	if ok, _ := evaluateMetricsHeadroom(MetricsSnapshot{
		TotalSlots: 8, FreeSlots: 8, KVCapacityTokens: 800000, KVFraction: math.NaN(),
	}, 1, 0.85); ok {
		t.Fatalf("expected evaluateMetricsHeadroom with NaN KVFraction to fail closed")
	}

	if ok, reason := evaluateMetricsHeadroom(MetricsSnapshot{
		TotalSlots: 0, FreeSlots: 0, KVCapacityTokens: 800000, KVUsedTokens: 1000, KVFraction: 0.001,
	}, 1, 0.85); ok || !strings.Contains(reason, "slot capacity unavailable") {
		t.Fatalf("expected TotalSlots==0 with minFreeSlots>0 to fail closed, got ok=%v reason=%q", ok, reason)
	}

	// HasHeadroom must fail closed when /metrics returns empty JSON {}.
	emptyMetricsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			writeBody(t, w, healthBody)
		case "/metrics":
			writeBody(t, w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer emptyMetricsSrv.Close()

	emptyMetricsClient, err := New(Config{
		BaseURL:               emptyMetricsSrv.URL + "/v1",
		DisableEnv:            true,
		DisableOpenCodeConfig: true,
	})
	if err != nil {
		t.Fatalf("New(emptyMetrics): %v", err)
	}
	hrEmpty, err := emptyMetricsClient.HasHeadroom(context.Background(), 1, 0.85)
	if err == nil || hrEmpty.OK {
		t.Fatalf("expected HasHeadroom to fail closed on empty {} metrics, got ok=%v err=%v", hrEmpty.OK, err)
	}
}

func TestCompleteJSONBehavior(t *testing.T) {
	type verdictPayload struct {
		Verdict    string  `json:"verdict"`
		Confidence float64 `json:"confidence"`
	}

	t.Run("strict schema, KV prefix, auto max_tokens >= 4096, and telemetry", func(t *testing.T) {
		var captured map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
				t.Errorf("decode request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			writeBody(t, w, `{
				"id": "chatcmpl-test-1",
				"model": "qwen4-35b-a3b-abliterated",
				"choices": [{
					"index": 0,
					"message": {
						"role": "assistant",
						"content": "{\"verdict\":\"pass\",\"confidence\":0.92}",
						"reasoning_content": "Checked all invariants."
					},
					"finish_reason": "stop"
				}],
				"usage": {
					"prompt_tokens": 1000,
					"completion_tokens": 120,
					"total_tokens": 1120,
					"prompt_tokens_details": {"cached_tokens": 800},
					"completion_tokens_details": {"reasoning_tokens": 90}
				},
				"timings": {
					"cache_n": 800,
					"prompt_ms": 42.5,
					"predicted_ms": 1500.0,
					"predicted_per_second": 80.0
				}
			}`)
		}))
		defer srv.Close()

		client, err := New(Config{
			BaseURL:               srv.URL + "/v1",
			DisableEnv:            true,
			DisableOpenCodeConfig: true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		schema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"verdict":    map[string]any{"type": "string"},
				"confidence": map[string]any{"type": "number"},
			},
			"required":             []string{"verdict", "confidence"},
			"additionalProperties": false,
		}

		resp, err := CompleteJSON[verdictPayload](context.Background(), client, JSONRequest{
			SystemPrompt:    "IMMUTABLE SYSTEM PREFIX",
			ExtraMessages:   []Message{{Role: "user", Content: "prior context"}},
			UserPrompt:      "inspect diff",
			ReasoningEffort: ReasoningLow,
			MaxTokens:       256, // deliberately low; must be raised to >= 4096
			SchemaName:      "verdict_schema",
			JSONSchema:      schema,
		})
		if err != nil {
			t.Fatalf("CompleteJSON: %v", err)
		}

		// Verify KV prefix order.
		msgs, ok := captured["messages"].([]any)
		if !ok || len(msgs) != 3 {
			t.Fatalf("messages = %#v, want 3 messages", captured["messages"])
		}
		firstMsg := msgs[0].(map[string]any)
		if firstMsg["role"] != "system" || firstMsg["content"] != "IMMUTABLE SYSTEM PREFIX" {
			t.Fatalf("first message must be immutable system prefix, got %#v", firstMsg)
		}

		// Verify auto max_tokens floor and temperature default 0.0.
		if gotMax := captured["max_tokens"].(float64); gotMax != float64(MinThinkingMaxTokens) {
			t.Fatalf("max_tokens = %v, want %d", gotMax, MinThinkingMaxTokens)
		}
		if gotTemp := captured["temperature"].(float64); gotTemp != 0.0 {
			t.Fatalf("temperature = %v, want 0.0", gotTemp)
		}
		if gotEffort := captured["reasoning_effort"].(string); gotEffort != "low" {
			t.Fatalf("reasoning_effort = %q, want low", gotEffort)
		}

		// Verify strict json_schema emission.
		rf := captured["response_format"].(map[string]any)
		if rf["type"] != "json_schema" {
			t.Fatalf("response_format.type = %v, want json_schema", rf["type"])
		}
		js := rf["json_schema"].(map[string]any)
		if js["name"] != "verdict_schema" || js["strict"] != true {
			t.Fatalf("json_schema = %#v", js)
		}

		// Verify decoded value and telemetry.
		if resp.Value.Verdict != "pass" || resp.Value.Confidence != 0.92 {
			t.Fatalf("decoded value = %+v", resp.Value)
		}
		if resp.ReasoningContent != "Checked all invariants." {
			t.Fatalf("ReasoningContent = %q", resp.ReasoningContent)
		}
		tel := resp.Telemetry
		if tel.PromptTokens != 1000 || tel.CachedTokens != 800 || math.Abs(tel.CacheHitRatio-0.8) > 1e-6 {
			t.Fatalf("cache telemetry mismatch: %+v", tel)
		}
		if tel.CompletionTokens != 120 || tel.ReasoningTokens != 90 || tel.DecodeTokPerSec != 80.0 || tel.FinishReason != "stop" {
			t.Fatalf("decode telemetry mismatch: %+v", tel)
		}
	})

	t.Run("rejects invalid reasoning_effort before network call", func(t *testing.T) {
		var called atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called.Store(true)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		client, err := New(Config{
			BaseURL:               srv.URL + "/v1",
			DisableEnv:            true,
			DisableOpenCodeConfig: true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		for _, bad := range []ReasoningEffort{"medium", "minimal", "max", "auto", "HIGH"} {
			_, err := CompleteJSON[verdictPayload](context.Background(), client, JSONRequest{
				UserPrompt:      "check",
				ReasoningEffort: bad,
			})
			if !errors.Is(err, ErrInvalidReasoningEffort) {
				t.Fatalf("effort %q: got err %v, want ErrInvalidReasoningEffort", bad, err)
			}
		}
		if called.Load() {
			t.Fatalf("server should not be called for invalid reasoning_effort")
		}
	})

	t.Run("fail-closed on finish_reason=length truncation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// Even if content happens to look parseable or half-JSON, finish_reason="length" MUST fail closed.
			writeBody(t, w, `{
				"id": "chatcmpl-trunc",
				"model": "qwen4-35b-a3b-abliterated",
				"choices": [{
					"index": 0,
					"message": {"role": "assistant", "content": "{\"verdict\":\"pass\""},
					"finish_reason": "length"
				}],
				"usage": {
					"prompt_tokens": 500,
					"completion_tokens": 4096,
					"completion_tokens_details": {"reasoning_tokens": 4090}
				}
			}`)
		}))
		defer srv.Close()

		client, err := New(Config{
			BaseURL:               srv.URL + "/v1",
			DisableEnv:            true,
			DisableOpenCodeConfig: true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		resp, err := CompleteJSON[verdictPayload](context.Background(), client, JSONRequest{
			UserPrompt:      "audit",
			ReasoningEffort: ReasoningHigh,
		})
		if !errors.Is(err, ErrTruncated) {
			t.Fatalf("expected ErrTruncated, got %v", err)
		}
		var truncErr *TruncatedError
		if !errors.As(err, &truncErr) || truncErr.FinishReason != "length" {
			t.Fatalf("expected *TruncatedError with finish_reason=length, got %v", err)
		}
		if resp.Telemetry.FinishReason != "length" || resp.Telemetry.ReasoningTokens != 4090 {
			t.Fatalf("telemetry should still be populated on truncation: %+v", resp.Telemetry)
		}
	})

	t.Run("markdown fence fallback and json_object mode", func(t *testing.T) {
		var rfType string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var reqBody map[string]any
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
				t.Errorf("decode: %v", err)
			}
			rfType = reqBody["response_format"].(map[string]any)["type"].(string)
			w.Header().Set("Content-Type", "application/json")
			writeBody(t, w, `{
				"id": "chatcmpl-fence",
				"model": "qwen4-35b-a3b-abliterated",
				"choices": [{
					"index": 0,
					"message": {
						"role": "assistant",
						"content": "`+"```json\\n{\\\"verdict\\\":\\\"warn\\\",\\\"confidence\\\":0.81}\\n```"+`"
					},
					"finish_reason": "stop"
				}],
				"usage": {"prompt_tokens": 50, "completion_tokens": 20}
			}`)
		}))
		defer srv.Close()

		client, err := New(Config{
			BaseURL:               srv.URL + "/v1",
			DisableEnv:            true,
			DisableOpenCodeConfig: true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		resp, err := CompleteJSON[verdictPayload](context.Background(), client, JSONRequest{
			UserPrompt: "classify",
		})
		if err != nil {
			t.Fatalf("CompleteJSON(fence): %v", err)
		}
		if rfType != "json_object" {
			t.Fatalf("response_format.type = %q, want json_object", rfType)
		}
		if resp.Value.Verdict != "warn" || resp.Value.Confidence != 0.81 {
			t.Fatalf("unexpected decoded value: %+v", resp.Value)
		}
	})

	t.Run("rejects literal JSON null content fail-closed", func(t *testing.T) {
		for _, content := range []string{
			`null`,
			`  NULL  `,
			"```json\nnull\n```",
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				encodedContent, err := json.Marshal(content)
				if err != nil {
					t.Errorf("marshal content: %v", err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				writeBody(t, w, fmt.Sprintf(`{
					"id": "chatcmpl-null",
					"model": "qwen4-35b-a3b-abliterated",
					"choices": [{
						"index": 0,
						"message": {"role": "assistant", "content": %s},
						"finish_reason": "stop"
					}],
					"usage": {"prompt_tokens": 10, "completion_tokens": 1}
				}`, string(encodedContent)))
			}))

			client, err := New(Config{
				BaseURL:               srv.URL + "/v1",
				DisableEnv:            true,
				DisableOpenCodeConfig: true,
			})
			if err != nil {
				srv.Close()
				t.Fatalf("New: %v", err)
			}

			_, err = CompleteJSON[verdictPayload](context.Background(), client, JSONRequest{
				UserPrompt: "audit",
			})
			srv.Close()
			if !errors.Is(err, ErrEmptyResponse) {
				t.Fatalf("content %q: expected ErrEmptyResponse, got %v", content, err)
			}
		}
	})
}

func TestPoolFanOutConcurrencyOrderCancellationAndBackpressure(t *testing.T) {
	t.Run("concurrency cap, input ordering, panic recovery, and clamping", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeBody(t, w, `{"live":{"slots":{"total":8,"active":1,"queue_depth":0},"kv":{"used_tokens":1000,"capacity_tokens":800000}}}`)
		}))
		defer srv.Close()

		client, err := New(Config{
			BaseURL:               srv.URL + "/v1",
			DisableEnv:            true,
			DisableOpenCodeConfig: true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		// Verify safe clamping when AllowHighConcurrency is false.
		clampedPool, err := NewPool(client, PoolConfig{MaxConcurrency: 16})
		if err != nil {
			t.Fatalf("NewPool(clamped): %v", err)
		}
		if clampedPool.Config().MaxConcurrency != MaxSafePoolConcurrency {
			t.Fatalf("MaxConcurrency = %d, want clamped %d", clampedPool.Config().MaxConcurrency, MaxSafePoolConcurrency)
		}

		// Verify NaN MaxKVFraction normalizes safely to DefaultPoolMaxKVFraction.
		nanPool, err := NewPool(client, PoolConfig{MaxKVFraction: math.NaN()})
		if err != nil {
			t.Fatalf("NewPool(NaN): %v", err)
		}
		if nanPool.Config().MaxKVFraction != DefaultPoolMaxKVFraction {
			t.Fatalf("MaxKVFraction(NaN) = %v, want %v", nanPool.Config().MaxKVFraction, DefaultPoolMaxKVFraction)
		}

		pool, err := NewPool(client, PoolConfig{
			MaxConcurrency:        2,
			DisablePrefillStagger: true,
		})
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}

		var inFlight atomic.Int32
		var peakInFlight atomic.Int32
		items := []int{0, 1, 2, 3, 4, 5}

		results := FanOut(context.Background(), pool, items, func(ctx context.Context, c *Client, item int) (string, error) {
			cur := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				prev := peakInFlight.Load()
				if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			// Stagger completion times inversely so later items finish earlier.
			time.Sleep(time.Duration(6-item) * 5 * time.Millisecond)
			if item == 3 {
				panic("simulated item panic")
			}
			return fmt.Sprintf("item-%d", item), nil
		})

		if peak := peakInFlight.Load(); peak > 2 {
			t.Fatalf("peak concurrency = %d, exceeded MaxConcurrency=2", peak)
		}
		if len(results) != len(items) {
			t.Fatalf("len(results) = %d, want %d", len(results), len(items))
		}
		for i, res := range results {
			if res.Index != i || res.Input != i {
				t.Fatalf("result[%d] order mismatch: %+v", i, res)
			}
			if i == 3 {
				if res.Err == nil || !strings.Contains(res.Err.Error(), "panicked") {
					t.Fatalf("expected recovered panic error on item 3, got %v", res.Err)
				}
				continue
			}
			if res.Err != nil || res.Output != fmt.Sprintf("item-%d", i) {
				t.Fatalf("result[%d] = (%q, %v), want item-%d", i, res.Output, res.Err, i)
			}
		}
	})

	t.Run("backpressure waits until headroom clears and fails closed on timeout", func(t *testing.T) {
		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := polls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n <= 2 {
				// First 2 probes report KV at 92% -> must wait.
				writeBody(t, w, `{"live":{"slots":{"total":8,"active":2,"queue_depth":0},"kv":{"used_tokens":736000,"capacity_tokens":800000}}}`)
				return
			}
			// Third probe recovers to 40% KV.
			writeBody(t, w, `{"live":{"slots":{"total":8,"active":2,"queue_depth":0},"kv":{"used_tokens":320000,"capacity_tokens":800000}}}`)
		}))
		defer srv.Close()

		client, err := New(Config{
			BaseURL:               srv.URL + "/v1",
			DisableEnv:            true,
			DisableOpenCodeConfig: true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		pool, err := NewPool(client, PoolConfig{
			MaxConcurrency:           1,
			MaxKVFraction:            0.85,
			MinFreeSlots:             1,
			DisablePrefillStagger:    true,
			BackpressurePollInterval: 10 * time.Millisecond,
			BackpressureWaitMax:      500 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}

		results := FanOut(context.Background(), pool, []string{"ok"}, func(ctx context.Context, c *Client, in string) (string, error) {
			return in + "-done", nil
		})
		if len(results) != 1 || results[0].Err != nil || results[0].Output != "ok-done" {
			t.Fatalf("backpressure recovery failed: %+v", results)
		}
		if polls.Load() < 3 {
			t.Fatalf("expected >= 3 metrics polls during backpressure wait, got %d", polls.Load())
		}

		// Now test permanent backpressure timeout.
		saturatedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeBody(t, w, `{"live":{"slots":{"total":8,"active":8,"queue_depth":2},"kv":{"used_tokens":760000,"capacity_tokens":800000}}}`)
		}))
		defer saturatedSrv.Close()

		satClient, err := New(Config{
			BaseURL:               saturatedSrv.URL + "/v1",
			DisableEnv:            true,
			DisableOpenCodeConfig: true,
		})
		if err != nil {
			t.Fatalf("New(sat): %v", err)
		}
		satPool, err := NewPool(satClient, PoolConfig{
			MaxConcurrency:           1,
			DisablePrefillStagger:    true,
			BackpressurePollInterval: 10 * time.Millisecond,
			BackpressureWaitMax:      40 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewPool(sat): %v", err)
		}
		satRes := FanOut(context.Background(), satPool, []string{"blocked"}, func(ctx context.Context, c *Client, in string) (string, error) {
			return "should-not-run", nil
		})
		if !errors.Is(satRes[0].Err, ErrBackpressureTimeout) {
			t.Fatalf("expected ErrBackpressureTimeout, got %v", satRes[0].Err)
		}
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeBody(t, w, `{"live":{"slots":{"total":8,"active":0,"queue_depth":0},"kv":{"used_tokens":0,"capacity_tokens":800000}}}`)
		}))
		defer srv.Close()

		client, err := New(Config{
			BaseURL:               srv.URL + "/v1",
			DisableEnv:            true,
			DisableOpenCodeConfig: true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		pool, err := NewPool(client, PoolConfig{
			MaxConcurrency:        1,
			DisableBackpressure:   true,
			DisablePrefillStagger: true,
		})
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		results := FanOut(ctx, pool, []int{0, 1, 2}, func(ctx context.Context, c *Client, in int) (int, error) {
			if in == 0 {
				cancel()
				return 100, nil
			}
			return in, ctx.Err()
		})
		if results[0].Err != nil || results[0].Output != 100 {
			t.Fatalf("item 0 unexpected: %+v", results[0])
		}
		if !errors.Is(results[2].Err, context.Canceled) {
			t.Fatalf("item 2 expected context.Canceled, got %v", results[2].Err)
		}
	})

	t.Run("checks fresh headroom after semaphore wait and releases sem on timeout", func(t *testing.T) {
		var saturated atomic.Bool
		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			polls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if saturated.Load() {
				writeBody(t, w, `{"live":{"slots":{"total":8,"active":8,"queue_depth":1},"kv":{"used_tokens":760000,"capacity_tokens":800000}}}`)
				return
			}
			writeBody(t, w, `{"live":{"slots":{"total":8,"active":1,"queue_depth":0},"kv":{"used_tokens":100000,"capacity_tokens":800000}}}`)
		}))
		defer srv.Close()

		client, err := New(Config{
			BaseURL:               srv.URL + "/v1",
			DisableEnv:            true,
			DisableOpenCodeConfig: true,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		pool, err := NewPool(client, PoolConfig{
			MaxConcurrency:           1,
			DisablePrefillStagger:    true,
			BackpressurePollInterval: 10 * time.Millisecond,
			BackpressureWaitMax:      50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewPool: %v", err)
		}

		// Caller 1 acquires the only semaphore slot while server is healthy.
		release1, err := pool.Acquire(context.Background())
		if err != nil {
			t.Fatalf("Acquire 1: %v", err)
		}
		if got := polls.Load(); got != 1 {
			t.Fatalf("expected 1 metrics poll after Acquire 1, got %d", got)
		}

		// Caller 2 blocks on p.sem while server is still healthy; it must NOT
		// check headroom prematurely before acquiring p.sem.
		type acquireResult struct {
			release func()
			err     error
		}
		ch2 := make(chan acquireResult, 1)
		go func() {
			rel, acqErr := pool.Acquire(context.Background())
			ch2 <- acquireResult{release: rel, err: acqErr}
		}()

		time.Sleep(25 * time.Millisecond)
		if got := polls.Load(); got != 1 {
			release1()
			t.Fatalf("Acquire 2 polled metrics while blocked on semaphore (polls=%d, want 1)", got)
		}

		// Flip server to saturated BEFORE releasing Caller 1.
		saturated.Store(true)
		release1()

		res2 := <-ch2
		if !errors.Is(res2.err, ErrBackpressureTimeout) {
			if res2.release != nil {
				res2.release()
			}
			t.Fatalf("Acquire 2 must fail closed on fresh saturated metrics after sem wait, got err=%v", res2.err)
		}

		// Verify Caller 2 released p.sem on backpressure error: Caller 3 succeeds once healthy.
		saturated.Store(false)
		ctx3, cancel3 := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel3()
		release3, err := pool.Acquire(ctx3)
		if err != nil {
			t.Fatalf("Acquire 3 after failed Acquire 2 should succeed (sem not leaked), got %v", err)
		}
		release3()
	})
}

func TestEvaluateEscalationFailClosed(t *testing.T) {
	def := DefaultPolicy()

	// Clean, high-confidence, evidenced, non-high-stakes low-severity assessment passes without escalation.
	clean := AssessmentMeta{
		Verdict:         "pass",
		Severity:        SeverityLow,
		Confidence:      0.91,
		ConfidenceLabel: ConfidenceHigh,
		Evidence:        []string{"internal/verifyloop/qwenclient/client.go:42 verified"},
		Files:           []string{"internal/verifyloop/qwenclient/client.go"},
	}
	dec := EvaluateEscalation(clean, def)
	if dec.EscalateToFrontier {
		t.Fatalf("expected clean assessment not to escalate, got reasons=%v", dec.Reasons)
	}
	if dec.TargetModel != DefaultFrontierModel {
		t.Fatalf("TargetModel = %q, want %q", dec.TargetModel, DefaultFrontierModel)
	}
	if !slices.Equal(dec.RiskDomains, []RiskDomain{RiskGeneral}) {
		t.Fatalf("RiskDomains = %v, want [general]", dec.RiskDomains)
	}

	// Table of fail-closed escalation triggers.
	cases := []struct {
		name       string
		mutate     func(m *AssessmentMeta)
		policy     EscalationPolicy
		wantSubstr string
		wantDomain RiskDomain
	}{
		{
			name:       "endpoint unavailable",
			mutate:     func(m *AssessmentMeta) { m.EndpointUnavailable = true },
			policy:     def,
			wantSubstr: "unavailable",
		},
		{
			name:       "truncated response",
			mutate:     func(m *AssessmentMeta) { m.Truncated = true },
			policy:     def,
			wantSubstr: "truncated",
		},
		{
			name: "model requested escalation",
			mutate: func(m *AssessmentMeta) {
				m.ModelRequestedEscalation = true
				m.ModelEscalationReason = "ambiguous race condition"
			},
			policy:     def,
			wantSubstr: "ambiguous race condition",
		},
		{
			name:       "low numeric confidence",
			mutate:     func(m *AssessmentMeta) { m.Confidence = 0.60 },
			policy:     def,
			wantSubstr: "below minimum threshold",
		},
		{
			name:       "missing zero confidence",
			mutate:     func(m *AssessmentMeta) { m.Confidence = 0 },
			policy:     def,
			wantSubstr: "invalid or missing confidence",
		},
		{
			name:       "NaN confidence",
			mutate:     func(m *AssessmentMeta) { m.Confidence = math.NaN() },
			policy:     def,
			wantSubstr: "invalid or missing confidence",
		},
		{
			name:       "low confidence label",
			mutate:     func(m *AssessmentMeta) { m.ConfidenceLabel = ConfidenceLow },
			policy:     def,
			wantSubstr: "confidence label is low",
		},
		{
			name:       "missing verdict",
			mutate:     func(m *AssessmentMeta) { m.Verdict = "   " },
			policy:     def,
			wantSubstr: "missing assessment verdict",
		},
		{
			name:       "missing evidence",
			mutate:     func(m *AssessmentMeta) { m.Evidence = []string{"", "   "} },
			policy:     def,
			wantSubstr: "no supporting evidence",
		},
		{
			name:       "high severity escalates by default",
			mutate:     func(m *AssessmentMeta) { m.Severity = SeverityHigh },
			policy:     def,
			wantSubstr: `severity "high"`,
		},
		{
			name:       "critical severity escalates even when EscalateHighSeverity=false if confidence < 0.90",
			mutate:     func(m *AssessmentMeta) { m.Severity = SeverityCritical; m.Confidence = 0.85 },
			policy:     func() EscalationPolicy { p := DefaultPolicy(); p.EscalateHighSeverity = false; return p }(),
			wantSubstr: "high-severity threshold",
		},
		{
			name:       "high-stakes auth path escalates and tags RiskAuth",
			mutate:     func(m *AssessmentMeta) { m.Files = []string{"internal/api/auth_middleware.go"} },
			policy:     def,
			wantSubstr: "high-stakes path",
			wantDomain: RiskAuth,
		},
		{
			name:       "high-stakes migration path escalates and tags RiskMigration",
			mutate:     func(m *AssessmentMeta) { m.Files = []string{"internal/db/migrations/0042_rbac.sql"} },
			policy:     def,
			wantSubstr: "migration",
			wantDomain: RiskMigration,
		},
		{
			name:       "strict policy escalates 0.80 confidence and mutex files",
			mutate:     func(m *AssessmentMeta) { m.Confidence = 0.80; m.Files = []string{"internal/worker/mutex_pool.go"} },
			policy:     StrictPolicy(),
			wantSubstr: "0.85",
			wantDomain: RiskConcurrency,
		},
		{
			name:   "normalized dot segment path matches multi-segment pattern",
			mutate: func(m *AssessmentMeta) { m.Files = []string{"internal/./auth/login.go"} },
			policy: func() EscalationPolicy {
				p := DefaultPolicy()
				p.HighStakesPathPatterns = []string{"internal/auth"}
				return p
			}(),
			wantSubstr: "high-stakes path",
			wantDomain: RiskAuth,
		},
		{
			name:   "normalized double slash path matches multi-segment pattern",
			mutate: func(m *AssessmentMeta) { m.Files = []string{"internal//auth/login.go"} },
			policy: func() EscalationPolicy {
				p := DefaultPolicy()
				p.HighStakesPathPatterns = []string{"internal/auth"}
				return p
			}(),
			wantSubstr: "high-stakes path",
			wantDomain: RiskAuth,
		},
		{
			name:   "normalized backslash path matches multi-segment pattern",
			mutate: func(m *AssessmentMeta) { m.Files = []string{`internal\auth\login.go`} },
			policy: func() EscalationPolicy {
				p := DefaultPolicy()
				p.HighStakesPathPatterns = []string{`./internal\auth/`}
				return p
			}(),
			wantSubstr: "high-stakes path",
			wantDomain: RiskAuth,
		},
		{
			name:   "normalized parent traversal path matches multi-segment pattern",
			mutate: func(m *AssessmentMeta) { m.Files = []string{"internal/foo/../auth/login.go"} },
			policy: func() EscalationPolicy {
				p := DefaultPolicy()
				p.HighStakesPathPatterns = []string{"internal//./auth"}
				return p
			}(),
			wantSubstr: "high-stakes path",
			wantDomain: RiskAuth,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := clean
			meta.Evidence = slices.Clone(clean.Evidence)
			meta.Files = slices.Clone(clean.Files)
			tc.mutate(&meta)

			got := EvaluateEscalation(meta, tc.policy)
			if !got.EscalateToFrontier {
				t.Fatalf("expected EscalateToFrontier=true, got false (reasons=%v)", got.Reasons)
			}
			if got.TargetModel != DefaultFrontierModel {
				t.Fatalf("TargetModel = %q, want %q", got.TargetModel, DefaultFrontierModel)
			}
			joined := strings.Join(got.Reasons, "; ")
			if !strings.Contains(joined, tc.wantSubstr) {
				t.Fatalf("reasons %q did not contain %q", joined, tc.wantSubstr)
			}
			if tc.wantDomain != "" && !slices.Contains(got.RiskDomains, tc.wantDomain) {
				t.Fatalf("RiskDomains = %v, want to include %q", got.RiskDomains, tc.wantDomain)
			}
		})
	}
}

func TestLiveEshuCompleteJSONAndMetrics(t *testing.T) {
	if os.Getenv("WP_QWEN_LIVE_TEST") != "1" {
		t.Skip("set WP_QWEN_LIVE_TEST=1 to run live eshu integration test")
	}

	client, err := New(Config{
		CompletionTimeout: 120 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cfg := client.Config()
	t.Logf("Resolved live config: base=%s root=%s model=%s (sources: base=%s model=%s)",
		cfg.BaseURL, cfg.RootURL, cfg.Model, cfg.BaseURLSource, cfg.ModelSource)

	ctx := context.Background()

	health, err := client.Health(ctx)
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if !health.OK || !health.Loaded {
		t.Fatalf("live eshu unhealthy: %+v", health)
	}
	t.Logf("Health: ok=%v loaded=%v status=%q model=%q max_ctx=%d latency=%v",
		health.OK, health.Loaded, health.RawStatus, health.Model, health.MaxContext, health.Latency)

	metrics, err := client.Metrics(ctx)
	if err != nil {
		t.Fatalf("Metrics: %v", err)
	}
	if metrics.TotalSlots <= 0 || metrics.KVCapacityTokens <= 0 {
		t.Fatalf("unexpected zero capacity in live metrics: %+v", metrics)
	}
	t.Logf("Metrics: slots=%d/%d (free=%d queued=%d) kv=%d/%d (%.1f%%) state=%q live_tok_s=%.1f latency=%v",
		metrics.ActiveSlots, metrics.TotalSlots, metrics.FreeSlots, metrics.QueueDepth,
		metrics.KVUsedTokens, metrics.KVCapacityTokens, metrics.KVFraction*100,
		metrics.LiveState, metrics.LiveTokPerSec, metrics.Latency)

	headroom, err := client.HasHeadroom(ctx, 1, 0.95)
	if err != nil {
		t.Fatalf("HasHeadroom: %v", err)
	}
	t.Logf("Headroom: ok=%v reason=%q", headroom.OK, headroom.Reason)

	type auditVerdict struct {
		Verdict    string   `json:"verdict"`
		Confidence float64  `json:"confidence"`
		Evidence   []string `json:"evidence"`
	}

	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"verdict":    map[string]any{"type": "string", "enum": []string{"pass", "fail", "needs_review"}},
			"confidence": map[string]any{"type": "number"},
			"evidence": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string"},
			},
		},
		"required":             []string{"verdict", "confidence", "evidence"},
		"additionalProperties": false,
	}

	// Build a realistic immutable system prompt (~3,000+ tokens, representative
	// of a verification rubric + context) so Basalt's slot KV prefix cache
	// triggers cleanly on back-to-back calls.
	var sb strings.Builder
	sb.WriteString("You are Waypoint's deterministic verification auditor. Follow all rules strictly and output JSON matching the schema.\n")
	for i := 1; i <= 115; i++ {
		fmt.Fprintf(&sb, "Rule %03d: Verify behavioral correctness, fail closed on ambiguity, cite exact file paths and line numbers, never ignore errors, and keep structured output concise.\n", i)
	}
	sharedPrefix := sb.String()

	// Call 1: cold prefill of sharedPrefix (reasoning_effort="none").
	resp1, err := CompleteJSON[auditVerdict](ctx, client, JSONRequest{
		SystemPrompt:    sharedPrefix,
		UserPrompt:      "Snippet A: `if err != nil { return fmt.Errorf(\"read: %w\", err) }`. Does this handle the error properly?",
		ReasoningEffort: ReasoningNone,
		MaxTokens:       256,
		SchemaName:      "audit_verdict",
		JSONSchema:      schema,
	})
	if err != nil {
		t.Fatalf("CompleteJSON call 1: %v", err)
	}
	t.Logf("Call 1 (cold, effort=none): verdict=%q conf=%.2f evidence=%d | prompt=%d cached=%d (%.1f%%) comp=%d reason=%d tok/s=%.1f wall=%v",
		resp1.Value.Verdict, resp1.Value.Confidence, len(resp1.Value.Evidence),
		resp1.Telemetry.PromptTokens, resp1.Telemetry.CachedTokens, resp1.Telemetry.CacheHitRatio*100,
		resp1.Telemetry.CompletionTokens, resp1.Telemetry.ReasoningTokens,
		resp1.Telemetry.DecodeTokPerSec, resp1.Telemetry.WallTime)

	// Call 2: exact same immutable SystemPrompt prefix -> should reuse KV cache!
	resp2, err := CompleteJSON[auditVerdict](ctx, client, JSONRequest{
		SystemPrompt:    sharedPrefix,
		UserPrompt:      "Snippet B: `if err != nil { return fmt.Errorf(\"write: %w\", err) }`. Does this handle the error properly?",
		ReasoningEffort: ReasoningNone,
		MaxTokens:       256,
		SchemaName:      "audit_verdict",
		JSONSchema:      schema,
	})
	if err != nil {
		t.Fatalf("CompleteJSON call 2: %v", err)
	}
	t.Logf("Call 2 (warm, effort=none): verdict=%q conf=%.2f evidence=%d | prompt=%d cached=%d (%.1f%%) comp=%d reason=%d tok/s=%.1f wall=%v",
		resp2.Value.Verdict, resp2.Value.Confidence, len(resp2.Value.Evidence),
		resp2.Telemetry.PromptTokens, resp2.Telemetry.CachedTokens, resp2.Telemetry.CacheHitRatio*100,
		resp2.Telemetry.CompletionTokens, resp2.Telemetry.ReasoningTokens,
		resp2.Telemetry.DecodeTokPerSec, resp2.Telemetry.WallTime)

	if resp2.Telemetry.CachedTokens <= 0 || resp2.Telemetry.CacheHitRatio <= 0 {
		if headroom.OK {
			t.Errorf("expected KV prefix cache reuse on call 2 when headroom is available, got cached=%d ratio=%.3f",
				resp2.Telemetry.CachedTokens, resp2.Telemetry.CacheHitRatio)
		} else {
			t.Logf("KV prefix cache evicted/unreused under live slot saturation (%s): cached=%d ratio=%.3f",
				headroom.Reason, resp2.Telemetry.CachedTokens, resp2.Telemetry.CacheHitRatio)
		}
	}

	// Call 3: reasoning_effort="low" verifying auto max_tokens>=4096 + strict JSON + prefix reuse.
	resp3, err := CompleteJSON[auditVerdict](ctx, client, JSONRequest{
		SystemPrompt:    sharedPrefix,
		UserPrompt:      "Snippet C: `_ = db.Close()` without checking error. Does this ignore an error?",
		ReasoningEffort: ReasoningLow,
		MaxTokens:       128, // auto-raised to >= 4096
		SchemaName:      "audit_verdict",
		JSONSchema:      schema,
	})
	if err != nil {
		t.Fatalf("CompleteJSON call 3 (low reasoning): %v", err)
	}
	t.Logf("Call 3 (warm, effort=low): verdict=%q conf=%.2f evidence=%d | prompt=%d cached=%d (%.1f%%) comp=%d reason=%d tok/s=%.1f wall=%v",
		resp3.Value.Verdict, resp3.Value.Confidence, len(resp3.Value.Evidence),
		resp3.Telemetry.PromptTokens, resp3.Telemetry.CachedTokens, resp3.Telemetry.CacheHitRatio*100,
		resp3.Telemetry.CompletionTokens, resp3.Telemetry.ReasoningTokens,
		resp3.Telemetry.DecodeTokPerSec, resp3.Telemetry.WallTime)
}
