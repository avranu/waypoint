package verifyloop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	maxWPAPIRedirects = 10
	maxWPAPIRespBytes = 16 * 1024 * 1024
)

// WPConfig holds resolved Waypoint server connection credentials.
type WPConfig struct {
	Server     string `json:"server"`
	URL        string `json:"url,omitempty"`
	Token      string `json:"token"`
	ConfigPath string `json:"-"`
}

// ResolveWaypointConfigPath locates Waypoint's config.json honoring
// WAYPOINT_CONFIG_DIR and XDG_CONFIG_HOME before falling back to ~/.config/waypoint/config.json.
func ResolveWaypointConfigPath(hostHome string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if dir := strings.TrimSpace(getenv("WAYPOINT_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "config.json")
	}
	if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "waypoint", "config.json")
	}
	if hostHome == "" {
		if h, err := os.UserHomeDir(); err == nil {
			hostHome = h
		}
	}
	return filepath.Join(hostHome, ".config", "waypoint", "config.json")
}

// ResolveWaypointConfig reads Waypoint server URL and bearer token from env
// (WAYPOINT_SERVER / WAYPOINT_TOKEN) with fallback to config.json.
func ResolveWaypointConfig(hostHome string, getenv func(string) string) (WPConfig, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfgPath := ResolveWaypointConfigPath(hostHome, getenv)
	envServer := strings.TrimRight(strings.TrimSpace(getenv("WAYPOINT_SERVER")), "/")
	envToken := strings.TrimSpace(getenv("WAYPOINT_TOKEN"))

	var fileCfg WPConfig
	// #nosec G304 -- reads local Waypoint CLI config resolved from user config dir
	data, err := os.ReadFile(filepath.Clean(cfgPath))
	if err != nil {
		if envServer == "" || envToken == "" {
			return WPConfig{}, fmt.Errorf("read waypoint config %s (and WAYPOINT_SERVER/WAYPOINT_TOKEN not both set): %w", cfgPath, err)
		}
	} else if jsonErr := json.Unmarshal(data, &fileCfg); jsonErr != nil {
		if envServer == "" || envToken == "" {
			return WPConfig{}, fmt.Errorf("parse waypoint config %s: %w", cfgPath, jsonErr)
		}
	}

	server := envServer
	if server == "" {
		server = strings.TrimRight(strings.TrimSpace(fileCfg.Server), "/")
	}
	if server == "" {
		server = strings.TrimRight(strings.TrimSpace(fileCfg.URL), "/")
	}
	token := envToken
	if token == "" {
		token = strings.TrimSpace(fileCfg.Token)
	}
	if server == "" || token == "" {
		return WPConfig{}, fmt.Errorf("waypoint config %s missing server or token", cfgPath)
	}
	return WPConfig{
		Server:     server,
		Token:      token,
		ConfigPath: cfgPath,
	}, nil
}

// WPAPIError represents a non-2xx HTTP response from the Waypoint server.
type WPAPIError struct {
	Method     string
	URL        string
	StatusCode int
	Body       string
}

func (e *WPAPIError) Error() string {
	return fmt.Sprintf("waypoint API %s %s failed with status %d: %s", e.Method, e.URL, e.StatusCode, e.Body)
}

// WPClient is a strongly-typed Waypoint HTTP API client hardened against
// HTTPS->HTTP redirect downgrades and cross-host Authorization header leaks (c13241).
type WPClient struct {
	baseURL    *url.URL
	token      string
	httpClient *http.Client
}

// NewWPClient validates cfg and creates a hardened WPClient.
func NewWPClient(cfg WPConfig, transport http.RoundTripper) (*WPClient, error) {
	rawBase := strings.TrimRight(strings.TrimSpace(cfg.Server), "/")
	if rawBase == "" {
		return nil, fmt.Errorf("waypoint client requires non-empty server URL")
	}
	parsed, err := url.Parse(rawBase)
	if err != nil {
		return nil, fmt.Errorf("parse waypoint server URL %q: %w", rawBase, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid waypoint server URL %q: expected http(s)://host", rawBase)
	}

	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxWPAPIRedirects {
				return errors.New("stopped after too many redirects")
			}
			if len(via) == 0 {
				return nil
			}
			// c13241: refuse any HTTPS -> non-HTTPS downgrade across the entire redirect chain.
			for _, prev := range via {
				if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
					return fmt.Errorf("refusing HTTPS to %s redirect downgrade to %s", req.URL.Scheme, req.URL.Host)
				}
			}
			// c13241: compare against initial origin (via[0]) so multi-hop subdomain redirects
			// cannot re-attach Authorization or Cookie headers.
			if !sameOrigin(via[0].URL, req.URL) {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}

	return &WPClient{
		baseURL:    parsed,
		token:      cfg.Token,
		httpClient: client,
	}, nil
}

func canonicalOrigin(u *url.URL) (scheme, host, port string, ok bool) {
	if u == nil {
		return "", "", "", false
	}
	scheme = strings.ToLower(strings.TrimSpace(u.Scheme))
	host = strings.ToLower(strings.TrimSpace(u.Hostname()))
	if scheme == "" || host == "" {
		return "", "", "", false
	}
	port = u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return scheme, host, port, true
}

func sameOrigin(a, b *url.URL) bool {
	as, ah, ap, aok := canonicalOrigin(a)
	bs, bh, bp, bok := canonicalOrigin(b)
	return aok && bok && as == bs && ah == bh && ap == bp
}

// DoJSON sends an authenticated JSON request to apiPath and decodes the response
// into respOut (when non-nil).
func (c *WPClient) DoJSON(ctx context.Context, method, apiPath string, reqBody, respOut any) (err error) {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, mErr := json.Marshal(reqBody)
		if mErr != nil {
			return fmt.Errorf("marshal request body: %w", mErr)
		}
		bodyReader = bytes.NewReader(encoded)
	}

	relPath := apiPath
	if !strings.HasPrefix(relPath, "/") {
		relPath = "/" + relPath
	}
	fullURL := c.baseURL.String() + relPath

	req, reqErr := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if reqErr != nil {
		return fmt.Errorf("build request %s %s: %w", method, fullURL, reqErr)
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, doErr := c.httpClient.Do(req)
	if doErr != nil {
		return fmt.Errorf("waypoint API %s %s: %w", method, fullURL, doErr)
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close waypoint API response body: %w", closeErr)
		}
	}()

	rawResp, readErr := io.ReadAll(io.LimitReader(resp.Body, maxWPAPIRespBytes+1))
	if readErr != nil {
		return fmt.Errorf("read waypoint API response %s %s: %w", method, fullURL, readErr)
	}
	if len(rawResp) > maxWPAPIRespBytes {
		return fmt.Errorf("waypoint API response %s %s exceeded %d bytes", method, fullURL, maxWPAPIRespBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(rawResp))
		if len(snippet) > 512 {
			snippet = snippet[:512]
		}
		return &WPAPIError{
			Method:     method,
			URL:        fullURL,
			StatusCode: resp.StatusCode,
			Body:       snippet,
		}
	}

	if respOut != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(rawResp))
		dec.UseNumber()
		if err := dec.Decode(respOut); err != nil {
			return fmt.Errorf("decode waypoint API response %s %s: %w", method, fullURL, err)
		}
	}
	return nil
}

// WPRequest is a strongly-typed Waypoint inbox request DTO (ID is int64, never float64).
type WPRequest struct {
	ID        int64           `json:"id"`
	Key       string          `json:"key,omitempty"`
	Project   string          `json:"project,omitempty"`
	Kind      string          `json:"kind,omitempty"`
	Status    string          `json:"status,omitempty"`
	Title     string          `json:"title,omitempty"`
	Body      string          `json:"body,omitempty"`
	URL       string          `json:"url,omitempty"`
	CreatedAt string          `json:"created_at,omitempty"`
	UpdatedAt string          `json:"updated_at,omitempty"`
	Raw       json.RawMessage `json:"-"`
}

// IDString formats ID cleanly in base 10 (never scientific notation).
func (r WPRequest) IDString() string {
	return strconv.FormatInt(r.ID, 10)
}

// WPIssue is a strongly-typed Waypoint issue DTO.
type WPIssue struct {
	ID          int64  `json:"id"`
	Key         string `json:"key"`
	Project     string `json:"project,omitempty"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	Status      string `json:"status,omitempty"`
	Priority    string `json:"priority,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

type dismissRequestBody struct {
	Message string `json:"message"`
}

// ListRequests fetches Waypoint requests filtered by status (e.g. "open").
func (c *WPClient) ListRequests(ctx context.Context, status string) ([]WPRequest, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	path := "/api/requests"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out []WPRequest
	if err := c.DoJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetIssue fetches a single Waypoint issue by key (e.g. "WP-123").
func (c *WPClient) GetIssue(ctx context.Context, key string) (*WPIssue, error) {
	if strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("get issue: empty key")
	}
	var out WPIssue
	if err := c.DoJSON(ctx, http.MethodGet, "/api/issues/"+url.PathEscape(key), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DismissRequest dismisses a Waypoint request by integer ID with a message.
func (c *WPClient) DismissRequest(ctx context.Context, id int64, message string) error {
	if id <= 0 {
		return fmt.Errorf("dismiss request: invalid id %d", id)
	}
	path := "/api/requests/" + strconv.FormatInt(id, 10) + "/dismiss"
	return c.DoJSON(ctx, http.MethodPost, path, dismissRequestBody{Message: message}, nil)
}
