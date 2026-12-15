package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const (
	defaultOpenLLMsBaseURL = "https://llm.jmann.me/v1"
	openLLMsProviderPrefix = "openllms/"
)

// openLLMsConfig holds the resolved OpenLLMs gateway endpoint and API key
// used when routing OpenCode-backed models (such as `wp scout --models deepseek`
// or `openllms/*`) through OpenLLMs instead of direct OpenCode Zen.
type openLLMsConfig struct {
	BaseURL string
	APIKey  string
}

func openLLMsKeyFilePath() string {
	base := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			base = filepath.Join(home, ".config")
		}
	}
	if base == "" {
		return ""
	}
	return filepath.Join(base, "urbanlens-llm", "openllms-key")
}

func normalizeOpenLLMsBaseURL(raw string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return defaultOpenLLMsBaseURL, nil
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("invalid OpenLLMs base URL %q: expected an http:// or https:// URL", raw)
	}
	if strings.Trim(u.Path, "/") == "" {
		base += "/v1"
	}
	return base, nil
}

// resolveOpenLLMsConfig resolves the OpenLLMs gateway URL and API key from
// environment variables (OPENLLMS_BASE_URL / LLM_GATEWAY_URL, OPENLLMS_API_KEY /
// LLM_GATEWAY_API_KEY) and falls back to llm-task's key file
// ($XDG_CONFIG_HOME/urbanlens-llm/openllms-key).
func resolveOpenLLMsConfig() (openLLMsConfig, error) {
	rawBase := strings.TrimSpace(os.Getenv("OPENLLMS_BASE_URL"))
	if rawBase == "" {
		rawBase = strings.TrimSpace(os.Getenv("LLM_GATEWAY_URL"))
	}
	baseURL, err := normalizeOpenLLMsBaseURL(rawBase)
	if err != nil {
		return openLLMsConfig{}, err
	}

	key := strings.TrimSpace(os.Getenv("OPENLLMS_API_KEY"))
	if key == "" {
		key = strings.TrimSpace(os.Getenv("LLM_GATEWAY_API_KEY"))
	}
	keyPath := openLLMsKeyFilePath()
	if key == "" && keyPath != "" {
		if root, rerr := os.OpenRoot(filepath.Dir(keyPath)); rerr == nil {
			defer func() { _ = root.Close() }()
			if b, ferr := root.ReadFile(filepath.Base(keyPath)); ferr == nil {
				key = strings.TrimSpace(string(b))
			}
		}
	}
	if key == "" {
		if keyPath != "" {
			return openLLMsConfig{}, fmt.Errorf("OpenLLMs API key is not configured: set OPENLLMS_API_KEY (or LLM_GATEWAY_API_KEY) or place the key in %s", keyPath)
		}
		return openLLMsConfig{}, fmt.Errorf("OpenLLMs API key is not configured: set OPENLLMS_API_KEY (or LLM_GATEWAY_API_KEY)")
	}
	return openLLMsConfig{BaseURL: baseURL, APIKey: key}, nil
}

// openLLMsModelID extracts the upstream OpenLLMs model ID from an
// "openllms/<model>" model string.
func openLLMsModelID(model string) (string, bool) {
	trimmed := strings.TrimSpace(model)
	if len(trimmed) <= len(openLLMsProviderPrefix) || !strings.EqualFold(trimmed[:len(openLLMsProviderPrefix)], openLLMsProviderPrefix) {
		return "", false
	}
	id := strings.TrimSpace(trimmed[len(openLLMsProviderPrefix):])
	if id == "" {
		return "", false
	}
	return id, true
}

// opencodeOpenLLMsConfigJSON builds the OPENCODE_CONFIG_CONTENT JSON that
// registers OpenLLMs as an @ai-sdk/openai-compatible provider and disables
// OpenCode's built-in Zen provider so no primary or small/title call can hit
// OpenCode Zen directly.
func opencodeOpenLLMsConfigJSON(cfg openLLMsConfig, modelID string) (string, error) {
	fullModel := openLLMsProviderPrefix + modelID
	payload := map[string]any{
		"$schema":            "https://opencode.ai/config.json",
		"share":              "disabled",
		"autoupdate":         false,
		"snapshot":           false,
		"disabled_providers": []string{"opencode"},
		"small_model":        fullModel,
		"provider": map[string]any{
			"openllms": map[string]any{
				"npm":  "@ai-sdk/openai-compatible",
				"name": "OpenLLMs",
				"options": map[string]any{
					"baseURL": cfg.BaseURL,
					"apiKey":  cfg.APIKey,
				},
				"models": map[string]any{
					modelID: map[string]any{
						"name": modelID,
					},
				},
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
