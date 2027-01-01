package verifyloop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// WaypointConfig holds the resolved Waypoint REST server URL and bearer token.
type WaypointConfig struct {
	Server  string
	Token   string
	CfgPath string
}

// ResolveWaypointConfigPath resolves Waypoint's config.json honoring
// WAYPOINT_CONFIG_DIR and XDG_CONFIG_HOME before ~/.config/waypoint/config.json.
func ResolveWaypointConfigPath(hostHome string, env []string) string {
	lookup := makeEnvLookup(env)
	if dir := lookup("WAYPOINT_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "config.json")
	}
	if xdg := lookup("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "waypoint", "config.json")
	}
	if hostHome == "" {
		if h, err := os.UserHomeDir(); err == nil {
			hostHome = h
		}
	}
	return filepath.Join(hostHome, ".config", "waypoint", "config.json")
}

// ReadWaypointConfig resolves server and token, giving WAYPOINT_SERVER and
// WAYPOINT_TOKEN precedence over config.json (and allowing config.json to be
// absent when both env vars are set).
func ReadWaypointConfig(hostHome string, env []string) (WaypointConfig, error) {
	cfgPath := ResolveWaypointConfigPath(hostHome, env)
	lookup := makeEnvLookup(env)
	envServer := strings.TrimRight(strings.TrimSpace(lookup("WAYPOINT_SERVER")), "/")
	envToken := strings.TrimSpace(lookup("WAYPOINT_TOKEN"))

	var raw struct {
		Server string `json:"server"`
		URL    string `json:"url"`
		Token  string `json:"token"`
	}
	if b, err := os.ReadFile(cfgPath); err != nil { // #nosec G304 -- Waypoint CLI config file
		if envServer == "" || envToken == "" {
			return WaypointConfig{}, fmt.Errorf("missing Waypoint config at %s and WAYPOINT_SERVER/WAYPOINT_TOKEN not both set: %w", cfgPath, err)
		}
	} else {
		if jerr := json.Unmarshal(b, &raw); jerr != nil && (envServer == "" || envToken == "") {
			return WaypointConfig{}, fmt.Errorf("invalid Waypoint config at %s: %w", cfgPath, jerr)
		}
	}

	server := envServer
	if server == "" {
		server = strings.TrimRight(strings.TrimSpace(raw.Server), "/")
		if server == "" {
			server = strings.TrimRight(strings.TrimSpace(raw.URL), "/")
		}
	}
	token := envToken
	if token == "" {
		token = strings.TrimSpace(raw.Token)
	}
	if server == "" || token == "" {
		return WaypointConfig{}, fmt.Errorf("missing server/token in %s", cfgPath)
	}
	return WaypointConfig{
		Server:  server,
		Token:   token,
		CfgPath: cfgPath,
	}, nil
}

func makeEnvLookup(env []string) func(string) string {
	if len(env) == 0 {
		return os.Getenv
	}
	m := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return func(k string) string { return m[k] }
}

// WPClient is the shared HTTP client for Waypoint REST endpoints used by all adapters (WP-3123/WP-3126).
type WPClient struct {
	Config WaypointConfig
	HTTP   *http.Client
}

// NewWPClient builds a WPClient from a verify-loop Config.
func NewWPClient(cfg Config) (*WPClient, error) {
	wcfg, err := ReadWaypointConfig(cfg.HostHome, cfg.Env)
	if err != nil {
		return nil, err
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 25 * time.Second}
	}
	return &WPClient{Config: wcfg, HTTP: hc}, nil
}

// RequestJSON performs a JSON HTTP request against Waypoint and decodes the response into out.
// Surfaces response body read failures cleanly on non-2xx responses (Audit #7604.2).
func (c *WPClient) RequestJSON(ctx context.Context, method, apiPath string, body any, out any) error {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	rctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(rctx, method, c.Config.Server+apiPath, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Config.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if rerr != nil {
			return fmt.Errorf("%s %s -> HTTP %d: (body unreadable: %v)", method, apiPath, resp.StatusCode, rerr)
		}
		return fmt.Errorf("%s %s -> HTTP %d: %s", method, apiPath, resp.StatusCode, truncateStr(string(raw), 200))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// GetJSON issues a GET request and decodes the JSON body into out.
func (c *WPClient) GetJSON(ctx context.Context, apiPath string, out any) error {
	return c.RequestJSON(ctx, http.MethodGet, apiPath, nil, out)
}

// GetOptionalJSON issues a GET request and returns (ok, errMsg) without failing the caller.
func (c *WPClient) GetOptionalJSON(ctx context.Context, apiPath string, out any) (bool, string) {
	if err := c.GetJSON(ctx, apiPath, out); err != nil {
		return false, truncateStr(err.Error(), 240)
	}
	return true, ""
}

// PostJSON issues a POST request with JSON body and decodes the response into out.
func (c *WPClient) PostJSON(ctx context.Context, apiPath string, body any, out any) error {
	return c.RequestJSON(ctx, http.MethodPost, apiPath, body, out)
}

var remoteRepoSlugRe = regexp.MustCompile(`[:/]([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?$`)

// ParseRepoSlugFromRemoteURL extracts owner/name from an HTTPS or SSH git remote URL.
func ParseRepoSlugFromRemoteURL(rawURL string) string {
	m := remoteRepoSlugRe.FindStringSubmatch(strings.TrimSpace(rawURL))
	if m == nil {
		return ""
	}
	return m[1]
}

// DetectCurrentRepoSlug returns the origin owner/name slug for cwd, or "".
func DetectCurrentRepoSlug(cwd string, execFn ExecFunc) string {
	if execFn == nil {
		execFn = defaultExec
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := execFn(ctx, "git", "-C", cwd, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return ParseRepoSlugFromRemoteURL(string(out))
}

// DiscoverLocalRepos walks up to depth 3 under projectsRoot to map lowercase owner/name -> local path.
func DiscoverLocalRepos(projectsRoot string) map[string]string {
	m := map[string]string{}
	if projectsRoot == "" {
		return m
	}
	if _, err := os.Stat(projectsRoot); err != nil {
		return m
	}
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		if depth > 3 {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.Name() == ".git" {
				if slug := DetectCurrentRepoSlug(dir, nil); slug != "" {
					m[strings.ToLower(slug)] = dir
				}
				return
			}
		}
		for _, e := range entries {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || e.Name() == "node_modules" {
				continue
			}
			walk(filepath.Join(dir, e.Name()), depth+1)
		}
	}
	walk(projectsRoot, 0)
	return m
}

// DiscoverAllLocalRepos discovers repos under projectsRoot plus any explicit extraDirs
// (which take precedence over projectsRoot when present, e.g. active worktree).
func DiscoverAllLocalRepos(projectsRoot string, extraDirs []string, execFn ExecFunc) map[string]string {
	if execFn == nil {
		execFn = defaultExec
	}
	m := DiscoverLocalRepos(projectsRoot)
	for _, dir := range extraDirs {
		if dir == "" {
			continue
		}
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		out, err := execFn(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
		cancel()
		if err != nil {
			continue
		}
		top := strings.TrimSpace(string(out))
		if top == "" {
			continue
		}
		if slug := DetectCurrentRepoSlug(top, execFn); slug != "" {
			m[strings.ToLower(slug)] = top
		}
	}
	return m
}
