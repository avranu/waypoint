// Package qwenclient provides a direct local client for Basalt-served Qwen4
// models (defaulting to basalt-eshu / qwen4-35b-a3b-abliterated), along with
// liveness and KV-cache backpressure telemetry, a bounded fan-out worker pool,
// and a fail-closed frontier escalation gate.
package qwenclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the OpenAI-compatible v1 endpoint on the local eshu Basalt host.
	DefaultBaseURL = "http://10.2.0.142:11435/v1"
	// DefaultModel is the local Qwen4 NVFP4 model served on eshu.
	DefaultModel = "qwen4-35b-a3b-abliterated"
	// DefaultProviderName is the provider key read from ~/.config/opencode/opencode.jsonc.
	DefaultProviderName = "basalt-eshu"

	// DefaultHealthTimeout bounds fast liveness and metrics probes.
	DefaultHealthTimeout = 3 * time.Second
	// DefaultCompletionTimeout allows for cold prefills and slot contention.
	DefaultCompletionTimeout = 180 * time.Second
	// MaxCompletionTimeout caps completion timeouts to prevent indefinite hangs.
	MaxCompletionTimeout = 10 * time.Minute

	// EnvBaseURL overrides the Qwen4 base URL.
	EnvBaseURL = "WP_QWEN_BASE_URL"
	// EnvModel overrides the Qwen4 model identifier.
	EnvModel = "WP_QWEN_MODEL"
	// EnvAPIKey overrides the optional Bearer key sent to the server.
	EnvAPIKey = "WP_QWEN_API_KEY" // #nosec G101 -- env var name, not a credential
	// EnvOpenCodeConfig overrides the path to opencode.jsonc.
	EnvOpenCodeConfig = "WP_OPENCODE_CONFIG"

	maxRedirectHops = 10
)

var (
	// ErrInvalidConfig indicates an invalid endpoint URL or configuration value.
	ErrInvalidConfig = errors.New("qwenclient: invalid config")
	// ErrInsecureRedirect is returned when an HTTP redirect attempts an HTTPS->HTTP downgrade.
	ErrInsecureRedirect = errors.New("qwenclient: refusing HTTPS to HTTP redirect")
	// ErrCrossHostAuthRedirect is returned when an HTTP redirect would send an Authorization header to a different host.
	ErrCrossHostAuthRedirect = errors.New("qwenclient: refusing cross-host redirect with Authorization header")
)

// Config controls endpoint discovery, authentication, and HTTP timeouts for a Client.
type Config struct {
	BaseURL               string
	Model                 string
	APIKey                string
	ProviderName          string
	OpenCodeConfigPath    string
	DisableEnv            bool
	DisableOpenCodeConfig bool
	HealthTimeout         time.Duration
	CompletionTimeout     time.Duration
	HTTPClient            *http.Client
}

// ResolvedConfig is the normalized, validated configuration used by a Client.
type ResolvedConfig struct {
	BaseURL           string
	RootURL           string
	Model             string
	APIKey            string
	HealthTimeout     time.Duration
	CompletionTimeout time.Duration
	BaseURLSource     string
	ModelSource       string
}

type openCodeFile struct {
	Provider map[string]openCodeProvider `json:"provider"`
}

type openCodeProvider struct {
	Options struct {
		BaseURL string `json:"baseURL"`
		APIKey  string `json:"apiKey"`
	} `json:"options"`
	Models map[string]json.RawMessage `json:"models"`
}

// ResolveConfig discovers and validates the Qwen4 endpoint configuration with
// priority: explicit Config > environment variables > opencode.jsonc > defaults.
func ResolveConfig(cfg Config) (ResolvedConfig, error) {
	providerName := strings.TrimSpace(cfg.ProviderName)
	if providerName == "" {
		providerName = DefaultProviderName
	}

	var fileBaseURL, fileModel, fileAPIKey string
	if !cfg.DisableOpenCodeConfig {
		ocPath := strings.TrimSpace(cfg.OpenCodeConfigPath)
		if ocPath == "" && !cfg.DisableEnv {
			ocPath = strings.TrimSpace(os.Getenv(EnvOpenCodeConfig))
		}
		if ocPath == "" {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				ocPath = filepath.Join(home, ".config", "opencode", "opencode.jsonc")
			}
		}
		if ocPath != "" {
			pBase, pModel, pKey, err := loadOpenCodeProvider(ocPath, providerName)
			if err != nil {
				// Only fail hard when the caller explicitly specified OpenCodeConfigPath.
				if strings.TrimSpace(cfg.OpenCodeConfigPath) != "" {
					return ResolvedConfig{}, fmt.Errorf("%w: reading %s: %v", ErrInvalidConfig, ocPath, err)
				}
			} else {
				fileBaseURL, fileModel, fileAPIKey = pBase, pModel, pKey
			}
		}
	}

	baseURL, baseSource := pickValue(
		cfg.BaseURL, "explicit",
		envIfEnabled(EnvBaseURL, cfg.DisableEnv), "env",
		fileBaseURL, "opencode.jsonc",
		DefaultBaseURL, "default",
	)
	model, modelSource := pickValue(
		cfg.Model, "explicit",
		envIfEnabled(EnvModel, cfg.DisableEnv), "env",
		fileModel, "opencode.jsonc",
		DefaultModel, "default",
	)
	apiKey, _ := pickValue(
		cfg.APIKey, "explicit",
		envIfEnabled(EnvAPIKey, cfg.DisableEnv), "env",
		fileAPIKey, "opencode.jsonc",
		"", "default",
	)

	normBase, rootURL, err := normalizeBaseAndRootURL(baseURL)
	if err != nil {
		return ResolvedConfig{}, err
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return ResolvedConfig{}, fmt.Errorf("%w: model must not be empty", ErrInvalidConfig)
	}

	healthTimeout := cfg.HealthTimeout
	if healthTimeout <= 0 {
		healthTimeout = DefaultHealthTimeout
	}
	completionTimeout := cfg.CompletionTimeout
	if completionTimeout <= 0 {
		completionTimeout = DefaultCompletionTimeout
	}
	if completionTimeout > MaxCompletionTimeout {
		completionTimeout = MaxCompletionTimeout
	}

	return ResolvedConfig{
		BaseURL:           normBase,
		RootURL:           rootURL,
		Model:             model,
		APIKey:            strings.TrimSpace(apiKey),
		HealthTimeout:     healthTimeout,
		CompletionTimeout: completionTimeout,
		BaseURLSource:     baseSource,
		ModelSource:       modelSource,
	}, nil
}

func envIfEnabled(key string, disabled bool) string {
	if disabled {
		return ""
	}
	return os.Getenv(key)
}

func pickValue(
	v1, s1 string,
	v2, s2 string,
	v3, s3 string,
	v4, s4 string,
) (string, string) {
	if t := strings.TrimSpace(v1); t != "" {
		return t, s1
	}
	if t := strings.TrimSpace(v2); t != "" {
		return t, s2
	}
	if t := strings.TrimSpace(v3); t != "" {
		return t, s3
	}
	return strings.TrimSpace(v4), s4
}

func normalizeBaseAndRootURL(raw string) (baseURL, rootURL string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", fmt.Errorf("%w: base URL must not be empty", ErrInvalidConfig)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", fmt.Errorf("%w: parse base URL %q: %v", ErrInvalidConfig, raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", fmt.Errorf("%w: unsupported URL scheme %q (want http or https)", ErrInvalidConfig, u.Scheme)
	}
	if u.Host == "" {
		return "", "", fmt.Errorf("%w: base URL %q has empty host", ErrInvalidConfig, raw)
	}
	u.Scheme = scheme
	u.Fragment = ""
	u.RawQuery = ""
	u.Path = strings.TrimRight(u.Path, "/")
	baseURL = strings.TrimRight(u.String(), "/")

	rootU := *u
	if rootU.Path == "/v1" {
		rootU.Path = ""
	} else if strings.HasSuffix(rootU.Path, "/v1") {
		rootU.Path = strings.TrimSuffix(rootU.Path, "/v1")
	}
	rootURL = strings.TrimRight(rootU.String(), "/")
	return baseURL, rootURL, nil
}

func loadOpenCodeProvider(path, providerName string) (baseURL, model, apiKey string, err error) {
	raw, err := os.ReadFile(path) // #nosec G304,G703 -- reads local user opencode config path
	if err != nil {
		return "", "", "", err
	}
	clean := StripJSONC(raw)
	var cfg openCodeFile
	if err := json.Unmarshal(clean, &cfg); err != nil {
		return "", "", "", fmt.Errorf("decode opencode.jsonc: %w", err)
	}
	prov, ok := cfg.Provider[providerName]
	if !ok {
		return "", "", "", nil
	}
	baseURL = strings.TrimSpace(prov.Options.BaseURL)
	apiKey = strings.TrimSpace(prov.Options.APIKey)
	if len(prov.Models) > 0 {
		if _, hasDefault := prov.Models[DefaultModel]; hasDefault {
			model = DefaultModel
		} else {
			keys := make([]string, 0, len(prov.Models))
			for k := range prov.Models {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			model = keys[0]
		}
	}
	return baseURL, model, apiKey, nil
}

// StripJSONC removes // line comments, /* ... */ block comments, and trailing
// commas before } or ] outside double-quoted JSON strings.
func StripJSONC(src []byte) []byte {
	noComments := stripJSONCComments(src)
	return stripTrailingCommas(noComments)
}

func stripJSONCComments(src []byte) []byte {
	out := make([]byte, 0, len(src))
	inString := false
	escaped := false

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}

		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}

		if c == '/' && i+1 < len(src) {
			next := src[i+1]
			if next == '/' {
				i += 2
				for i < len(src) && src[i] != '\n' {
					i++
				}
				if i < len(src) && src[i] == '\n' {
					out = append(out, '\n')
				}
				continue
			}
			if next == '*' {
				i += 2
				for i+1 < len(src) && (src[i] != '*' || src[i+1] != '/') {
					if src[i] == '\n' {
						out = append(out, '\n')
					}
					i++
				}
				if i+1 < len(src) {
					i++ // skip '/'
				}
				continue
			}
		}

		out = append(out, c)
	}
	return out
}

func stripTrailingCommas(src []byte) []byte {
	out := make([]byte, 0, len(src))
	inString := false
	escaped := false

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}

		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}

		if c == ',' {
			j := i + 1
			for j < len(src) && isJSONSpace(src[j]) {
				j++
			}
			if j < len(src) && (src[j] == '}' || src[j] == ']') {
				continue
			}
		}

		out = append(out, c)
	}
	return bytes.TrimSpace(out)
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// buildHTTPClient clones an explicit client (or builds one backed by
// http.DefaultTransport) and installs a redirect guard that refuses
// HTTPS->HTTP downgrades and cross-host Authorization header leakage.
func buildHTTPClient(custom *http.Client) *http.Client {
	if custom != nil {
		cloned := *custom
		origCheck := custom.CheckRedirect
		cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if err := safeCheckRedirect(req, via); err != nil {
				return err
			}
			if origCheck != nil {
				return origCheck(req, via)
			}
			return nil
		}
		return &cloned
	}
	return &http.Client{
		Transport:     http.DefaultTransport,
		CheckRedirect: safeCheckRedirect,
	}
}

func safeCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirectHops {
		return fmt.Errorf("qwenclient: stopped after %d redirects", maxRedirectHops)
	}
	if len(via) == 0 {
		return nil
	}

	origin := via[0]
	for _, prev := range via {
		if strings.EqualFold(prev.URL.Scheme, "https") && strings.EqualFold(req.URL.Scheme, "http") {
			req.Header.Del("Authorization")
			return fmt.Errorf("%w: %s -> %s", ErrInsecureRedirect, prev.URL.Redacted(), req.URL.Redacted())
		}
	}

	hasAuth := req.Header.Get("Authorization") != ""
	if !hasAuth {
		for _, prev := range via {
			if prev.Header.Get("Authorization") != "" {
				hasAuth = true
				break
			}
		}
	}
	if hasAuth && !sameHostPort(origin.URL, req.URL) {
		req.Header.Del("Authorization")
		return fmt.Errorf("%w: %s -> %s", ErrCrossHostAuthRedirect, origin.URL.Host, req.URL.Host)
	}
	return nil
}

func sameHostPort(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(canonicalHostPort(a), canonicalHostPort(b))
}

func canonicalHostPort(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return host + ":" + port
}
