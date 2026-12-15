package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenLLMsConfigResolutionAndOpenCodePayload(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	t.Setenv("OPENLLMS_BASE_URL", "")
	t.Setenv("LLM_GATEWAY_URL", "")
	t.Setenv("OPENLLMS_API_KEY", "")
	t.Setenv("LLM_GATEWAY_API_KEY", "")

	// Missing API key everywhere returns an actionable error.
	if _, err := resolveOpenLLMsConfig(); err == nil || !strings.Contains(err.Error(), "OPENLLMS_API_KEY") {
		t.Fatalf("expected missing key error, got %v", err)
	}

	// Key file fallback + default URL.
	writeFile(t, filepath.Join(xdg, "urbanlens-llm", "openllms-key"), "  file-secret-key \n")
	cfg, err := resolveOpenLLMsConfig()
	if err != nil {
		t.Fatalf("resolveOpenLLMsConfig with key file: %v", err)
	}
	if cfg.BaseURL != defaultOpenLLMsBaseURL || cfg.APIKey != "file-secret-key" {
		t.Fatalf("got %+v, want BaseURL=%q APIKey=%q", cfg, defaultOpenLLMsBaseURL, "file-secret-key")
	}

	// LLM_GATEWAY_* fallback normalizes root URL by adding /v1.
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

	// opencodeOpenLLMsConfigJSON disables built-in opencode Zen provider and registers openllms.
	raw, err := opencodeOpenLLMsConfigJSON(openLLMsConfig{BaseURL: "https://llm.jmann.me/v1", APIKey: "k1"}, "orcarouter/deepseek/deepseek-v4.1-flash-free")
	if err != nil {
		t.Fatalf("opencodeOpenLLMsConfigJSON: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if parsed["small_model"] != "openllms/orcarouter/deepseek/deepseek-v4.1-flash-free" {
		t.Errorf("small_model = %v", parsed["small_model"])
	}
	if dp, _ := parsed["disabled_providers"].([]any); len(dp) != 1 || dp[0] != "opencode" {
		t.Errorf("disabled_providers = %v, want [opencode]", parsed["disabled_providers"])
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
