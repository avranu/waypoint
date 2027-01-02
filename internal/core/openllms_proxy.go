package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

const (
	// OpenLLMsProxyBodyMax bounds a single proxied OpenAI-compatible request
	// body sent by a runner to /api/v1/runner/jobs/{id}/openllms/* (WP-3057).
	OpenLLMsProxyBodyMax = 32 << 20

	// openLLMsProxyModelsBodyMax bounds a buffered GET /models JSON response
	// validated before returning under Waypoint's origin (c13119).
	openLLMsProxyModelsBodyMax = 4 << 20

	// openLLMsProxyMaxCallsPerJob caps proxied requests per active runner job
	// as a runaway-loop safety net (matching gatewayHelperMaxCallsPerJob).
	openLLMsProxyMaxCallsPerJob = 4000
)

// OpenLLMsProxyResponse is a live upstream OpenAI-compatible HTTP response
// returned by Service.OpenLLMsProxy for an active opencode/openllms/* runner
// job (WP-3057). Callers must close Body.
type OpenLLMsProxyResponse struct {
	StatusCode int
	Header     http.Header
	Body       io.ReadCloser
}

type openLLMsProxyJob struct {
	id             int64
	kind           string
	in             AgentJob
	left           time.Duration
	primaryModelID string
}

func openLLMsRouteID(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ""
	}
	const prefix = "openllms/"
	if len(trimmed) > len(prefix) && strings.EqualFold(trimmed[:len(prefix)], prefix) {
		return strings.TrimSpace(trimmed[len(prefix):])
	}
	return trimmed
}

func (s *Service) openLLMsProxyJobFor(ctx context.Context, actor *Actor, id int64) (*openLLMsProxyJob, error) {
	if err := actor.Need(PermRunnersHost); err != nil {
		return nil, err
	}
	if err := runnerActor(actor); err != nil {
		return nil, err
	}
	if actor.RunnerJob != 0 {
		return nil, ErrForbidden
	}
	var owner, timeout int64
	var started sql.NullInt64
	var state, kind, cli, input string
	var cancelRequested bool
	err := s.db.R.QueryRowContext(ctx, `SELECT owner_id, state, cancel_requested, kind, cli, input, timeout, started_at
		FROM runner_jobs WHERE id = ?`, id).
		Scan(&owner, &state, &cancelRequested, &kind, &cli, &input, &timeout, &started)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != actor.User.ID) {
		return nil, kernel.NotFound("job")
	}
	if err != nil {
		return nil, err
	}
	if state != "running" || cancelRequested {
		return nil, kernel.Invalid("job %d isn't running", id)
	}
	if kind != JobAgent && kind != JobReview && kind != JobAudit {
		return nil, kernel.Invalid("job %d isn't an opencode/openllms job", id)
	}
	var in AgentJob
	if err := json.Unmarshal([]byte(input), &in); err != nil {
		return nil, kernel.Invalid("job %d has unreadable input", id)
	}
	jobCLI := cmp(strings.TrimSpace(in.CLI), strings.TrimSpace(cli))
	primaryOpencode := jobCLI == "opencode" && (opencode.IsOpenLLMs(in.Model) || strings.TrimSpace(in.Model) == "")
	if !primaryOpencode {
		return nil, kernel.Invalid("job %d isn't an opencode/openllms job", id)
	}
	var left time.Duration
	if started.Valid && timeout > 0 {
		left = time.Duration(timeout)*time.Second - s.now().Sub(msTime(started.Int64))
		if left <= 0 {
			return nil, kernel.Invalid("job %d has run out of time", id)
		}
	}
	primaryModelID := gatewayFreeRoute
	if strings.TrimSpace(in.Model) != "" {
		primaryModelID = openLLMsRouteID(in.Model)
	}
	return &openLLMsProxyJob{
		id:             id,
		kind:           kind,
		in:             in,
		left:           left,
		primaryModelID: primaryModelID,
	}, nil
}

func (s *Service) openLLMsProxyProvider(ctx context.Context) (openLLMsProxyLLM, *AIProvider, []string, string) {
	pid := s.gatewayID(ctx)
	if pid == 0 {
		return nil, nil, nil, "no LLM gateway is set up on this Waypoint"
	}
	cl, ok := s.LLM.(openLLMsProxyLLM)
	if !ok {
		s.log.WarnContext(ctx, "LLM gateway is configured but Service.LLM does not implement openLLMsProxyLLM")
		return nil, nil, nil, "no LLM gateway is set up on this Waypoint"
	}
	p, err := s.aiProvider(ctx, pid)
	if err != nil || p.Kind != "openai" || strings.TrimSpace(p.BaseURL) == "" {
		return nil, nil, nil, "no OpenAI-compatible LLM gateway is set up on this Waypoint"
	}
	var extsRaw string
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(value, '') FROM server_settings WHERE key = ?`, settingGatewayExtensions).Scan(&extsRaw)
	var exts []string
	for _, x := range strings.Split(extsRaw, ",") {
		if x = strings.TrimSpace(x); x != "" {
			exts = append(exts, x)
		}
	}
	if !slices.Contains(exts, GatewayRoutes) || !slices.Contains(exts, GatewayRouting) {
		return nil, nil, nil, "LLM gateway must declare routes and routing extensions for OpenLLMs proxy"
	}
	return cl, p, exts, ""
}

func (s *Service) reserveOpenLLMsProxyCall(jobID int64) bool {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	if s.runners.openLLMsProxyCalls == nil {
		s.runners.openLLMsProxyCalls = map[int64]int{}
	}
	if s.runners.openLLMsProxyCalls[jobID] >= openLLMsProxyMaxCallsPerJob {
		return false
	}
	s.runners.openLLMsProxyCalls[jobID]++
	return true
}

func openLLMsProxyJSONError(status int, code, msg string) *OpenLLMsProxyResponse {
	b, _ := json.Marshal(struct {
		Error struct {
			Code    string `json:"code,omitempty"`
			Message string `json:"message"`
		} `json:"error"`
	}{
		Error: struct {
			Code    string `json:"code,omitempty"`
			Message string `json:"message"`
		}{Code: code, Message: msg},
	})
	h := http.Header{}
	h.Set("Content-Type", "application/json; charset=utf-8")
	return &OpenLLMsProxyResponse{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(bytes.NewReader(b)),
	}
}

func openLLMsAllowedModelsForJob(j *openLLMsProxyJob) []string {
	allowed := []string{gatewayFreeRoute}
	if id := strings.TrimSpace(j.primaryModelID); id != "" && !strings.EqualFold(id, gatewayFreeRoute) {
		allowed = append(allowed, id)
	}
	return allowed
}

func prepareOpenLLMsProxyBody(j *openLLMsProxyJob, body []byte, exts []string) ([]byte, error) {
	if !slices.Contains(exts, GatewayRoutes) || !slices.Contains(exts, GatewayRouting) {
		return nil, kernel.Invalid("LLM gateway must declare routes and routing extensions required by job %d", j.id)
	}
	allowExclude := slices.Contains(exts, GatewayExclude)
	if !allowExclude && len(j.in.GatewayExclude) > 0 {
		return nil, kernel.Invalid("LLM gateway does not support the exclude extension required by job %d", j.id)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, kernel.Invalid("request body is required")
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return nil, kernel.Invalid("invalid JSON request body")
	}
	var reqModel string
	if rawModel, ok := doc["model"]; ok && len(rawModel) > 0 {
		_ = json.Unmarshal(rawModel, &reqModel)
	}
	reqID := openLLMsRouteID(reqModel)
	if reqID == "" {
		return nil, kernel.Invalid("model is required")
	}
	allowed := openLLMsAllowedModelsForJob(j)
	if !slices.ContainsFunc(allowed, func(a string) bool { return strings.EqualFold(a, reqID) }) {
		return nil, kernel.Invalid("model %q is not allowed for job %d", reqModel, j.id)
	}

	// Strip case-variant "model" keys before setting validated doc["model"];
	// opencode.ApplyRouting strips case-variant routing/exclude/fallbacks keys
	// and enforces the shared routing/exclude policy against the exact same
	// route ID sent upstream (audits #7503.1, #7503.4, #7511.3, c13152).
	for k := range doc {
		if strings.EqualFold(k, "model") {
			delete(doc, k)
		}
	}
	raw, _ := json.Marshal(reqID)
	doc["model"] = raw

	if _, err := opencode.ApplyRouting(doc, reqID, opencode.RoutingPolicy{
		PrimaryModel:    j.primaryModelID,
		Weakest:         j.in.GatewayWeakest,
		Paid:            j.in.GatewayPaid,
		Priority:        j.in.GatewayPriority,
		Exclude:         j.in.GatewayExclude,
		Families:        j.in.GatewayFamilies,
		ExcludeFamilies: j.in.GatewayExcludeFamilies,
	}, opencode.RoutingApplyOptions{
		AllowRouting: true,
		AllowExclude: allowExclude,
	}); err != nil {
		return nil, kernel.Invalid("%s", err)
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return out, nil
}

type cancelOnCloseReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseReadCloser) Close() error {
	err := c.ReadCloser.Close()
	if c.cancel != nil {
		c.cancel()
	}
	return err
}

func scrubOpenLLMsUpstream(raw []byte, p *AIProvider) []byte {
	s := string(raw)
	if p != nil {
		if key := strings.TrimSpace(p.apiKey); key != "" {
			s = strings.ReplaceAll(s, key, "[redacted]")
		}
		if base := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/"); base != "" {
			s = strings.ReplaceAll(s, base, "[gateway]")
			if u, err := url.Parse(base); err == nil {
				if u.Host != "" {
					s = strings.ReplaceAll(s, u.Host, "[gateway]")
				}
				if hn := u.Hostname(); hn != "" && hn != u.Host {
					s = strings.ReplaceAll(s, hn, "[gateway]")
				}
			}
		}
	}
	return []byte(s)
}

func parseOpenLLMsProxyEndpoint(method, subPath string) (cleanPath string, isInference, isModels bool, err error) {
	cleanPath = strings.TrimRight(strings.TrimSpace(subPath), "/")
	isInference = method == http.MethodPost && (cleanPath == "/chat/completions" || cleanPath == "/responses")
	isModels = method == http.MethodGet && cleanPath == "/models"
	if !isInference && !isModels {
		return "", false, false, kernel.Invalid("unsupported OpenLLMs proxy endpoint %s %s", method, cleanPath)
	}
	return cleanPath, isInference, isModels, nil
}

// AuthorizeOpenLLMsProxy checks runner auth, job ownership, running/non-cancelled
// liveness, opencode eligibility, and endpoint validity so HTTP handlers can
// reject unauthorized callers before buffering a large request body (audit #7579.1).
func (s *Service) AuthorizeOpenLLMsProxy(ctx context.Context, actor *Actor, jobID int64, method, subPath string) error {
	if _, err := s.openLLMsProxyJobFor(ctx, actor, jobID); err != nil {
		return err
	}
	_, _, _, err := parseOpenLLMsProxyEndpoint(method, subPath)
	return err
}

// OpenLLMsProxy opens a streaming OpenAI-compatible request against Waypoint
// server's configured LLM gateway on behalf of an active opencode/openllms/*
// runner job. Enforces runner auth, job ownership, running/non-cancelled
// liveness, remaining timeout, per-job call limit, and server-side routing
// policy without exposing gateway credentials or upstream URLs (WP-3057).
func (s *Service) OpenLLMsProxy(ctx context.Context, actor *Actor, jobID int64, method, subPath, accept string, body []byte) (*OpenLLMsProxyResponse, error) {
	j, err := s.openLLMsProxyJobFor(ctx, actor, jobID)
	if err != nil {
		return nil, err
	}
	subPath, isInference, isModels, err := parseOpenLLMsProxyEndpoint(method, subPath)
	if err != nil {
		return nil, err
	}
	if len(body) > OpenLLMsProxyBodyMax {
		return nil, kernel.Invalid("request body too large")
	}

	cl, p, exts, why := s.openLLMsProxyProvider(ctx)
	if why != "" {
		s.log.WarnContext(ctx, "openllms proxy: unavailable", "job", jobID, "path", subPath, "reason", why)
		return openLLMsProxyJSONError(http.StatusServiceUnavailable, "no_gateway", why), nil
	}
	if !s.reserveOpenLLMsProxyCall(jobID) {
		s.log.WarnContext(ctx, "openllms proxy: call limit exceeded", "job", jobID, "limit", openLLMsProxyMaxCallsPerJob)
		return openLLMsProxyJSONError(http.StatusTooManyRequests, "call_limit",
			fmt.Sprintf("job %d exceeded the OpenLLMs proxy call limit (%d)", jobID, openLLMsProxyMaxCallsPerJob)), nil
	}

	var forwardBody []byte
	if isInference {
		forwardBody, err = prepareOpenLLMsProxyBody(j, body, exts)
		if err != nil {
			return nil, err
		}
	}

	upCtx := ctx
	var cancel context.CancelFunc
	if j.left > 0 {
		upCtx, cancel = context.WithTimeout(ctx, j.left)
	}
	resp, err := cl.OpenLLMsProxy(upCtx, p, method, subPath, accept, forwardBody)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		status := http.StatusBadGateway
		code := "unreachable"
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			status = http.StatusGatewayTimeout
			code = "timeout"
		}
		s.log.WarnContext(ctx, "openllms proxy: upstream error", "job", jobID, "path", subPath, "code", code, "err", aiPublicError(err))
		return openLLMsProxyJSONError(status, code, excerpt(aiPublicError(err), 300)), nil
	}

	// Never copy raw upstream Content-Type headers verbatim (a malicious upstream
	// could send HTML or duplicate Content-Type headers under Waypoint's origin;
	// c13111, c13119). Only copy safe metadata headers here and set a single
	// canonical, allowlisted Content-Type below.
	hdr := http.Header{}
	for _, k := range []string{servedModelHeader, barHeader, "Retry-After", "Cache-Control"} {
		for _, v := range resp.Header.Values(k) {
			hdr.Add(k, v)
		}
	}
	ctVals := resp.Header.Values("Content-Type")

	// Route all non-2xx responses (including 3xx redirects when redirects are
	// disabled on StreamClient) through the bounded scrubbing path and never
	// forward HTML Content-Type under Waypoint's origin (c13111, c13119, audit #7579.3).
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		if len(ctVals) == 1 {
			if mt, _, perr := mime.ParseMediaType(ctVals[0]); perr == nil && mt == "application/json" {
				hdr.Set("Content-Type", "application/json; charset=utf-8")
			}
		}
		if hdr.Get("Content-Type") == "" {
			hdr.Set("Content-Type", "text/plain; charset=utf-8")
		}
		s.log.WarnContext(ctx, "openllms proxy: upstream status", "job", jobID, "path", subPath, "status", resp.StatusCode, "served", hdr.Get(servedModelHeader))
		return &OpenLLMsProxyResponse{
			StatusCode: resp.StatusCode,
			Header:     hdr,
			Body:       io.NopCloser(bytes.NewReader(scrubOpenLLMsUpstream(errBody, p))),
		}, nil
	}

	// Allowlist and normalize 2xx upstream Content-Type before returning any
	// headers or body: application/json always, plus text/event-stream on
	// inference endpoints only. Reject multiple/conflicting Content-Type headers
	// or unsupported media types with 502 bad_content_type (c13111, c13119).
	canonicalCT := "application/json; charset=utf-8"
	if len(ctVals) > 1 {
		_ = resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		s.log.WarnContext(ctx, "openllms proxy: multiple upstream content-type headers", "job", jobID, "path", subPath)
		return openLLMsProxyJSONError(http.StatusBadGateway, "bad_content_type", "upstream returned multiple Content-Type headers"), nil
	}
	if len(ctVals) == 1 && strings.TrimSpace(ctVals[0]) != "" {
		mt, _, perr := mime.ParseMediaType(ctVals[0])
		switch {
		case perr == nil && mt == "application/json":
			canonicalCT = "application/json; charset=utf-8"
		case perr == nil && isInference && mt == "text/event-stream":
			canonicalCT = "text/event-stream; charset=utf-8"
		default:
			_ = resp.Body.Close()
			if cancel != nil {
				cancel()
			}
			s.log.WarnContext(ctx, "openllms proxy: unsupported upstream content-type", "job", jobID, "path", subPath, "content_type", ctVals[0])
			return openLLMsProxyJSONError(http.StatusBadGateway, "bad_content_type",
				fmt.Sprintf("upstream returned unsupported Content-Type %q", excerpt(ctVals[0], 120))), nil
		}
	}
	hdr.Set("Content-Type", canonicalCT)

	// GET /models is a small non-streaming JSON endpoint reachable via GET;
	// verify the buffered body is valid JSON before returning it under
	// Waypoint's origin (c13119).
	if isModels {
		modelsBody, rerr := io.ReadAll(io.LimitReader(resp.Body, openLLMsProxyModelsBodyMax+1))
		_ = resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return openLLMsProxyJSONError(http.StatusBadGateway, "bad_body", "failed reading upstream models response"), nil
		}
		if len(modelsBody) > openLLMsProxyModelsBodyMax || !json.Valid(modelsBody) {
			s.log.WarnContext(ctx, "openllms proxy: invalid upstream models JSON", "job", jobID, "bytes", len(modelsBody))
			return openLLMsProxyJSONError(http.StatusBadGateway, "bad_body", "upstream /models response was not valid JSON"), nil
		}
		return &OpenLLMsProxyResponse{
			StatusCode: resp.StatusCode,
			Header:     hdr,
			Body:       io.NopCloser(bytes.NewReader(modelsBody)),
		}, nil
	}

	s.log.DebugContext(ctx, "openllms proxy: streaming", "job", jobID, "path", subPath, "status", resp.StatusCode, "served", hdr.Get(servedModelHeader))
	return &OpenLLMsProxyResponse{
		StatusCode: resp.StatusCode,
		Header:     hdr,
		Body:       &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: cancel},
	}, nil
}

// OpenLLMsProxy executes one raw streaming OpenAI-compatible HTTP request
// against provider p using httpLLM's egress-protected StreamClient and p's
// server-side credentials (WP-3057).
func (c *httpLLM) OpenLLMsProxy(ctx context.Context, p *AIProvider, method, subPath, accept string, body []byte) (*http.Response, error) {
	var rd io.Reader
	if len(body) > 0 {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(p.BaseURL, "/")+subPath, rd)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(accept) != "" {
		req.Header.Set("Accept", accept)
	} else if method == http.MethodPost {
		req.Header.Set("Accept", "text/event-stream, application/json")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	return c.http.Do(req)
}
