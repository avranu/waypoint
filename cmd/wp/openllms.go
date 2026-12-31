package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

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
// run with both built-in OpenCode Zen and personal paid OpenCode Go disabled.
func opencodeConfigJSON(gateway *openLLMsConfig, modelID string) (string, error) {
	return opencodeConfigJSONFor(gateway, modelID, false)
}

// opencodeConfigJSONFor builds the OPENCODE_CONFIG_CONTENT JSON of an opencode
// run. It always disables OpenCode's built-in Zen provider, and disables
// OpenCode Go unless allowGo is true (and gateway is nil), so no primary,
// default, or small/title call can silently burn Zen or personal paid
// opencode-go quota (WP-2473, WP-2883). With a gateway it registers OpenLLMs as
// an @ai-sdk/openai-compatible provider, pins "model" to the OpenLLMs route
// (defaulting empty modelID to openllms/free), and always points "small_model"
// at openllms/free (registering "free" beside modelID) so background
// session-title/summary calls stay off primary capability bars, paid pools,
// and OpenCode Zen/Go (WP-2870).
func opencodeConfigJSONFor(gateway *openLLMsConfig, modelID string, allowGo bool) (string, error) {
	disabled := []string{opencode.ZenProvider}
	if gateway != nil || !allowGo {
		disabled = append(disabled, opencode.GoProvider)
	}
	payload := map[string]any{
		"$schema":            "https://opencode.ai/config.json",
		"disabled_providers": disabled,
	}
	if gateway != nil {
		freeID := strings.TrimPrefix(opencode.OpenLLMsFree, openLLMsProviderPrefix)
		modelID = strings.TrimSpace(modelID)
		if modelID == "" {
			modelID = freeID
		}
		models := map[string]any{
			freeID: map[string]any{"name": freeID},
		}
		models[modelID] = map[string]any{"name": modelID}
		payload["model"] = openLLMsProviderPrefix + modelID
		payload["share"] = "disabled"
		payload["autoupdate"] = false
		payload["snapshot"] = false
		payload["small_model"] = opencode.OpenLLMsFree
		payload["provider"] = map[string]any{
			"openllms": map[string]any{
				"npm":  "@ai-sdk/openai-compatible",
				"name": "OpenLLMs",
				"options": map[string]any{
					"baseURL": gateway.BaseURL,
					"apiKey":  gateway.APIKey,
				},
				"models": models,
			},
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// openLLMsRouting specifies OpenLLMs capability-bar routing options injected
// into outgoing OpenAI-compatible chat/responses JSON bodies by the runner's
// loopback proxy when opencode runs an openllms/* route (WP-2538).
// PrimaryModel names the run's primary openllms/<id> so background small_model
// calls ("free") never inherit the primary capability bar, paid policy, or
// exclude list (WP-2870).
type openLLMsRouting struct {
	PrimaryModel    string
	Weakest         string
	Paid            string
	Priority        string
	Exclude         []string
	Families        []string
	ExcludeFamilies []string
}

func (r openLLMsRouting) active() bool {
	return strings.TrimSpace(r.Weakest) != "" ||
		strings.TrimSpace(r.Paid) != "" ||
		strings.TrimSpace(r.Priority) != "" ||
		len(r.Exclude) > 0 ||
		len(r.Families) > 0 ||
		len(r.ExcludeFamilies) > 0
}

// openLLMsRoutingProxy is an ephemeral loopback HTTP proxy that injects
// OpenLLMs routing fields (routing.weakest, routing.paid, routing.priority,
// exclude) into POST /v1/chat/completions and /v1/responses requests made by
// opencode, forwards them to the real OpenLLMs gateway with the real API key,
// and streams responses back without buffering.
type openLLMsRoutingProxy struct {
	baseURL     string
	token       string
	upstreamURL *url.URL
	apiKey      string
	routing     openLLMsRouting
	client      *http.Client
	srv         *http.Server
	closeOne    sync.Once

	mu           sync.Mutex
	closed       bool
	stopCtx      func() bool
	lastModel    string
	lastBar      string
	lastErrMsg   string
	lastErrCode  string
	lastHTTPCode int
}

const openLLMsProxyBodyLimit = 64 << 20

func writeOpenLLMsProxyError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}{
		Error: struct {
			Message string `json:"message"`
		}{Message: msg},
	})
}

func startOpenLLMsRoutingProxy(ctx context.Context, upstream openLLMsConfig, routing openLLMsRouting) (*openLLMsRoutingProxy, error) {
	if _, err := opencode.WeakestJSONValue(routing.Weakest); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for OpenLLMs routing proxy: %w", err)
	}
	var rawTok [24]byte
	if _, err := rand.Read(rawTok[:]); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("generate OpenLLMs proxy token: %w", err)
	}
	tok := hex.EncodeToString(rawTok[:])
	upstreamBase := strings.TrimRight(upstream.BaseURL, "/")
	upstreamURL, err := url.Parse(upstreamBase)
	if err != nil || (upstreamURL.Scheme != "http" && upstreamURL.Scheme != "https") || upstreamURL.Host == "" {
		_ = ln.Close()
		return nil, fmt.Errorf("invalid OpenLLMs upstream base URL %q", upstream.BaseURL)
	}

	px := &openLLMsRoutingProxy{
		baseURL:     "http://" + ln.Addr().String() + "/v1",
		token:       tok,
		upstreamURL: upstreamURL,
		apiKey:      upstream.APIKey,
		routing:     routing,
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	px.srv = &http.Server{
		Handler:           http.HandlerFunc(px.serveHTTP),
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		_ = px.srv.Serve(ln)
	}()
	if ctx != nil {
		stop := context.AfterFunc(ctx, px.Close)
		px.mu.Lock()
		if px.closed {
			px.mu.Unlock()
			stop()
		} else {
			px.stopCtx = stop
			px.mu.Unlock()
		}
	}
	return px, nil
}

func (p *openLLMsRoutingProxy) serveHTTP(w http.ResponseWriter, req *http.Request) {
	auth := req.Header.Get("Authorization")
	wantAuth := "Bearer " + p.token
	if len(auth) != len(wantAuth) || subtle.ConstantTimeCompare([]byte(auth), []byte(wantAuth)) != 1 {
		writeOpenLLMsProxyError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	subPath := req.URL.Path
	if strings.HasPrefix(subPath, "/v1/") {
		subPath = strings.TrimPrefix(subPath, "/v1")
	} else if subPath == "/v1" {
		subPath = ""
	}
	if subPath != "" && (!strings.HasPrefix(subPath, "/") || strings.Contains(subPath, "..") || strings.ContainsAny(subPath, "@\\")) {
		writeOpenLLMsProxyError(w, http.StatusBadRequest, "invalid path")
		return
	}
	if !isOpenLLMsAllowedRequest(req.Method, subPath) {
		writeOpenLLMsProxyError(w, http.StatusNotFound, "not found")
		return
	}
	target := *p.upstreamURL
	target.Path = strings.TrimRight(p.upstreamURL.Path, "/") + subPath
	target.RawPath = ""
	target.RawQuery = req.URL.RawQuery
	targetURL := target.String()

	var bodyBytes []byte
	if req.Body != nil {
		b, rerr := io.ReadAll(io.LimitReader(req.Body, openLLMsProxyBodyLimit+1))
		if rerr != nil {
			writeOpenLLMsProxyError(w, http.StatusBadRequest, "read request body failed")
			return
		}
		if int64(len(b)) > openLLMsProxyBodyLimit {
			writeOpenLLMsProxyError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		bodyBytes = b
	}

	inference := req.Method == http.MethodPost && isOpenLLMsInferencePath(subPath)
	smallModel := false
	if inference && len(bodyBytes) > 0 {
		injected, isSmall, err := injectOpenLLMsRouting(bodyBytes, p.routing)
		if err != nil {
			writeOpenLLMsProxyError(w, http.StatusBadRequest, err.Error())
			return
		}
		bodyBytes = injected
		smallModel = isSmall
	}
	trackPrimary := inference && !smallModel

	upReq, err := http.NewRequestWithContext(req.Context(), req.Method, targetURL, bytes.NewReader(bodyBytes)) // #nosec G704 -- configured OpenLLMs gateway URL with fixed scheme and host
	if err != nil {
		writeOpenLLMsProxyError(w, http.StatusBadGateway, "build upstream request failed")
		return
	}
	if ct := req.Header.Get("Content-Type"); ct != "" {
		upReq.Header.Set("Content-Type", ct)
	} else if len(bodyBytes) > 0 {
		upReq.Header.Set("Content-Type", "application/json")
	}
	if accept := req.Header.Get("Accept"); accept != "" {
		upReq.Header.Set("Accept", accept)
	}
	if ua := req.Header.Get("User-Agent"); ua != "" {
		upReq.Header.Set("User-Agent", ua)
	}
	upReq.Header.Set("Authorization", "Bearer "+p.apiKey)

	resp, err := p.client.Do(upReq) // #nosec G704 -- configured OpenLLMs gateway URL with fixed scheme and host
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			writeOpenLLMsProxyError(w, http.StatusGatewayTimeout, "request cancelled")
			return
		}
		if trackPrimary {
			p.noteError(http.StatusBadGateway, "", err.Error())
		}
		writeOpenLLMsProxyError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if trackPrimary {
		p.noteHeaders(resp.Header)
	}
	for k, vals := range resp.Header {
		switch strings.ToLower(k) {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailers", "transfer-encoding", "upgrade", "content-length":
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if trackPrimary {
			p.noteHTTPFailure(resp.StatusCode, errBody)
		}
		_, _ = w.Write(errBody)
		return
	}
	if trackPrimary {
		p.clearError()
	}

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) || req.Context().Err() != nil {
				return
			}
			// Headers and possibly partial SSE chunks were already sent; record
			// the stream abort and terminate the loopback transfer as broken so
			// opencode sees a transport error rather than clean HTTP 200 EOF (audit #7497.1).
			if trackPrimary {
				p.noteError(http.StatusBadGateway, "stream_aborted", rerr.Error())
			}
			panic(http.ErrAbortHandler)
		}
	}
}

func (p *openLLMsRoutingProxy) Close() {
	if p == nil {
		return
	}
	p.closeOne.Do(func() {
		p.mu.Lock()
		p.closed = true
		stop := p.stopCtx
		p.stopCtx = nil
		p.mu.Unlock()
		if stop != nil {
			stop()
		}
		if p.srv != nil {
			_ = p.srv.Close()
		}
	})
}

func (p *openLLMsRoutingProxy) clearError() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastHTTPCode = 0
	p.lastErrCode = ""
	p.lastErrMsg = ""
}

func (p *openLLMsRoutingProxy) servedModel() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastModel
}

func (p *openLLMsRoutingProxy) noteHeaders(h http.Header) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if m := strings.TrimSpace(h.Get("X-OpenLLMs-Model")); m != "" {
		p.lastModel = m
	}
	if b := strings.TrimSpace(h.Get("X-OpenLLMs-Bar")); b != "" {
		p.lastBar = b
	}
}

func (p *openLLMsRoutingProxy) noteError(status int, code, msg string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastHTTPCode = status
	p.lastErrCode = strings.TrimSpace(code)
	p.lastErrMsg = strings.TrimSpace(msg)
}

func (p *openLLMsRoutingProxy) noteHTTPFailure(status int, body []byte) {
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && (env.Error.Code != "" || env.Error.Message != "") {
		p.noteError(status, env.Error.Code, env.Error.Message)
		return
	}
	p.noteError(status, "", strings.TrimSpace(string(body)))
}

func (p *openLLMsRoutingProxy) lastErrorSummary() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastErrCode == "" && p.lastErrMsg == "" {
		return ""
	}
	if p.lastErrCode != "" && p.lastErrMsg != "" && !strings.Contains(strings.ToLower(p.lastErrMsg), strings.ToLower(p.lastErrCode)) {
		return p.lastErrCode + ": " + p.lastErrMsg
	}
	if p.lastErrMsg != "" {
		return p.lastErrMsg
	}
	return p.lastErrCode
}

func isOpenLLMsInferencePath(subPath string) bool {
	p := strings.TrimRight(strings.TrimSpace(subPath), "/")
	return p == "/chat/completions" || p == "/responses"
}

func isOpenLLMsAllowedRequest(method, subPath string) bool {
	p := strings.TrimRight(strings.TrimSpace(subPath), "/")
	switch {
	case method == http.MethodPost && isOpenLLMsInferencePath(p):
		return true
	case method == http.MethodGet && p == "/models":
		return true
	default:
		return false
	}
}

func isOpenLLMsFreeModel(model string) bool {
	m := strings.TrimSpace(model)
	freeID := strings.TrimPrefix(opencode.OpenLLMsFree, openLLMsProviderPrefix)
	return strings.EqualFold(m, freeID) || strings.EqualFold(m, opencode.OpenLLMsFree)
}

func injectOpenLLMsRouting(body []byte, r openLLMsRouting) ([]byte, bool, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return nil, false, fmt.Errorf("invalid JSON request body")
	}
	var reqModel string
	if rawModel, ok := doc["model"]; ok && len(rawModel) > 0 {
		_ = json.Unmarshal(rawModel, &reqModel)
	}
	routingMap := map[string]any{}
	if existing, ok := doc["routing"]; ok && len(existing) > 0 {
		_ = json.Unmarshal(existing, &routingMap)
		if routingMap == nil {
			routingMap = map[string]any{}
		}
	}
	freeReq := isOpenLLMsFreeModel(reqModel)
	freeID := strings.TrimPrefix(opencode.OpenLLMsFree, openLLMsProviderPrefix)
	smallModel := freeReq && !strings.EqualFold(strings.TrimSpace(r.PrimaryModel), freeID)

	if freeReq {
		delete(routingMap, "weakest")
		routingMap["paid"] = "never"
		if pr := strings.TrimSpace(r.Priority); pr != "" {
			routingMap["priority"] = pr
		}
		if smallModel {
			delete(routingMap, "families")
			delete(routingMap, "exclude_families")
		} else {
			if len(r.Families) > 0 {
				routingMap["families"] = r.Families
			}
			if len(r.ExcludeFamilies) > 0 {
				routingMap["exclude_families"] = r.ExcludeFamilies
			}
		}
	} else {
		w, err := opencode.WeakestJSONValue(r.Weakest)
		if err != nil {
			return nil, false, err
		}
		if w != nil {
			routingMap["weakest"] = w
		}
		if p := strings.TrimSpace(r.Paid); p != "" {
			routingMap["paid"] = p
		}
		if pr := strings.TrimSpace(r.Priority); pr != "" {
			routingMap["priority"] = pr
		}
		if len(r.Families) > 0 {
			routingMap["families"] = r.Families
		}
		if len(r.ExcludeFamilies) > 0 {
			routingMap["exclude_families"] = r.ExcludeFamilies
		}
	}
	if len(routingMap) > 0 {
		raw, err := json.Marshal(routingMap)
		if err != nil {
			return nil, false, err
		}
		doc["routing"] = raw
	}
	if !smallModel && len(r.Exclude) > 0 {
		raw, err := json.Marshal(r.Exclude)
		if err != nil {
			return nil, false, err
		}
		doc["exclude"] = raw
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, false, err
	}
	return out, smallModel, nil
}
