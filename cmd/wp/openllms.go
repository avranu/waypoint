package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"git.jmann.me/claude/waypoint/internal/opencode"
)

const openLLMsProviderPrefix = "openllms/"

// openLLMsConfig holds the resolved OpenLLMs gateway endpoint and API key
// used when routing OpenCode-backed models (such as `wp scout --models deepseek`
// or `openllms/*`) through OpenLLMs instead of direct OpenCode Zen.
type openLLMsConfig struct {
	BaseURL string
	APIKey  string
}

func openLLMsConfigDir() string {
	if d := strings.TrimSpace(os.Getenv("WAYPOINT_CONFIG_DIR")); d != "" {
		return d
	}
	base := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME"))
	if base == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			base = filepath.Join(home, ".config")
		}
	}
	if base == "" {
		return ""
	}
	return filepath.Join(base, "waypoint")
}

func readTrimmedConfigFile(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }()
	b, err := root.ReadFile(filepath.Base(path))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func normalizeOpenLLMsBaseURL(raw string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return "", fmt.Errorf("OpenLLMs base URL is not configured: set OPENLLMS_BASE_URL (or LLM_GATEWAY_URL)")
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
// LLM_GATEWAY_API_KEY / OPENLLMS_API_KEY_FILE) and falls back to files in
// Waypoint's config directory (openllms-url, openllms-key).
func resolveOpenLLMsConfig() (openLLMsConfig, error) {
	cfgDir := openLLMsConfigDir()

	rawBase := strings.TrimSpace(os.Getenv("OPENLLMS_BASE_URL"))
	if rawBase == "" {
		rawBase = strings.TrimSpace(os.Getenv("LLM_GATEWAY_URL"))
	}
	if rawBase == "" && cfgDir != "" {
		rawBase = readTrimmedConfigFile(filepath.Join(cfgDir, "openllms-url"))
	}
	baseURL, err := normalizeOpenLLMsBaseURL(rawBase)
	if err != nil {
		return openLLMsConfig{}, err
	}

	key := strings.TrimSpace(os.Getenv("OPENLLMS_API_KEY"))
	if key == "" {
		key = strings.TrimSpace(os.Getenv("LLM_GATEWAY_API_KEY"))
	}
	if key == "" {
		if kf := strings.TrimSpace(os.Getenv("OPENLLMS_API_KEY_FILE")); kf != "" {
			key = readTrimmedConfigFile(kf)
		}
	}
	var keyPath string
	if cfgDir != "" {
		keyPath = filepath.Join(cfgDir, "openllms-key")
		if key == "" {
			key = readTrimmedConfigFile(keyPath)
		}
	}
	if key == "" {
		if keyPath != "" {
			return openLLMsConfig{}, fmt.Errorf("OpenLLMs API key is not configured: set OPENLLMS_API_KEY (or LLM_GATEWAY_API_KEY / OPENLLMS_API_KEY_FILE) or place the key in %s", keyPath)
		}
		return openLLMsConfig{}, fmt.Errorf("OpenLLMs API key is not configured: set OPENLLMS_API_KEY (or LLM_GATEWAY_API_KEY / OPENLLMS_API_KEY_FILE)")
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

// opencodeConfigJSON builds the OPENCODE_CONFIG_CONTENT JSON of an opencode
// run. It always disables OpenCode's built-in Zen provider, so no primary,
// default or small/title call can hit OpenCode Zen directly. With a gateway it
// registers OpenLLMs as an @ai-sdk/openai-compatible provider: modelID is the
// model the run names, or "" for a run that names none, which is offered
// OpenLLMs' free model while a default set in the person's own opencode config
// still wins.
func opencodeConfigJSON(gateway *openLLMsConfig, modelID string) (string, error) {
	payload := map[string]any{
		"$schema":            "https://opencode.ai/config.json",
		"disabled_providers": []string{opencode.ZenProvider},
	}
	if gateway != nil {
		if modelID == "" {
			modelID = strings.TrimPrefix(opencode.OpenLLMsFree, openLLMsProviderPrefix)
		} else {
			payload["share"] = "disabled"
			payload["autoupdate"] = false
			payload["snapshot"] = false
			payload["small_model"] = openLLMsProviderPrefix + modelID
		}
		payload["provider"] = map[string]any{
			"openllms": map[string]any{
				"npm":  "@ai-sdk/openai-compatible",
				"name": "OpenLLMs",
				"options": map[string]any{
					"baseURL": gateway.BaseURL,
					"apiKey":  gateway.APIKey,
				},
				"models": map[string]any{
					modelID: map[string]any{
						"name": modelID,
					},
				},
			},
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
