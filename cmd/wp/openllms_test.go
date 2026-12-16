package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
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
	if parsed["small_model"] != "openllms/orcarouter/deepseek/deepseek-v4.1-flash-free" {
		t.Errorf("small_model = %v", parsed["small_model"])
	}
	if dp, _ := parsed["disabled_providers"].([]any); len(dp) != 1 || dp[0] != "opencode" {
		t.Errorf("disabled_providers = %v, want [opencode]", parsed["disabled_providers"])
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
		if dp, _ := got["disabled_providers"].([]any); len(dp) != 1 || dp[0] != "opencode" {
			t.Errorf("opencodeDriver(%q) disabled_providers = %v, want [opencode]", model, got["disabled_providers"])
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
	if got["model"] != nil || got["small_model"] != nil {
		t.Errorf("a run naming no model overrides the person's own default: %v", got)
	}
	if got := config("openrouter/some/model"); got["provider"] != nil {
		t.Errorf("another provider's model was handed the OpenLLMs key: %v", got["provider"])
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
