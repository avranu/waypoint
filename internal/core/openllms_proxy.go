package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	id              int64
	kind            string
	in              AgentJob
	left            time.Duration
	primaryOpencode bool
	primaryModelID  string
	helperOpencode  bool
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
	helperOpencode := kind == JobAudit && in.Helpers != nil && (in.Helpers.CLI == "opencode" || in.Helpers.FallbackCLI == "opencode")
	if !primaryOpencode && !helperOpencode {
		return nil, kernel.Invalid("job %d isn't an opencode/openllms job", id)
	}
	var left time.Duration
	if started.Valid && timeout > 0 {
		left = time.Duration(timeout)*time.Second - s.now().Sub(msTime(started.Int64))
		if left <= 0 {
			return nil, kernel.Invalid("job %d has run out of time", id)
		}
	}
	primaryModelID := ""
	if primaryOpencode {
		if strings.TrimSpace(in.Model) == "" {
			primaryModelID = gatewayFreeRoute
		} else {
			primaryModelID = openLLMsRouteID(in.Model)
		}
	}
	return &openLLMsProxyJob{
		id:              id,
		kind:            kind,
		in:              in,
		left:            left,
		primaryOpencode: primaryOpencode,
		primaryModelID:  primaryModelID,
		helperOpencode:  helperOpencode,
	}, nil
}

func (s *Service) openLLMsProxyProvider(ctx context.Context) (openLLMsProxyLLM, *AIProvider, []string, string, string) {
	pid := s.gatewayID(ctx)
	if pid == 0 {
		return nil, nil, nil, "", "no LLM gateway is set up on this Waypoint"
	}
	cl, ok := s.LLM.(openLLMsProxyLLM)
	if !ok {
		s.log.WarnContext(ctx, "LLM gateway is configured but Service.LLM does not implement openLLMsProxyLLM")
		return nil, nil, nil, "", "no LLM gateway is set up on this Waypoint"
	}
	p, err := s.aiProvider(ctx, pid)
	if err != nil || p.Kind != "openai" || strings.TrimSpace(p.BaseURL) == "" {
		return nil, nil, nil, "", "no OpenAI-compatible LLM gateway is set up on this Waypoint"
	}
	var extsRaw, model string
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(value, '') FROM server_settings WHERE key = ?`, settingGatewayExtensions).Scan(&extsRaw)
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(value, '') FROM server_settings WHERE key = ?`, settingGatewayModel).Scan(&model)
	var exts []string
	for _, x := range strings.Split(extsRaw, ",") {
		if x = strings.TrimSpace(x); x != "" {
			exts = append(exts, x)
		}
	}
	model = strings.TrimSpace(model)
	if !slices.Contains(exts, GatewayRoutes) && model == "" {
		return nil, nil, nil, "", "no gateway routes or default model is configured on this Waypoint"
	}
	return cl, p, exts, model, ""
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
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		for _, have := range allowed {
			if strings.EqualFold(have, id) {
				return
			}
		}
		allowed = append(allowed, id)
	}
	if j.primaryOpencode {
		add(j.primaryModelID)
	}
	if j.helperOpencode {
		add("review")
		add("review-verify")
		if j.in.Helpers != nil {
			if opencode.IsOpenLLMs(j.in.Helpers.Model) {
				add(openLLMsRouteID(j.in.Helpers.Model))
			}
			if opencode.IsOpenLLMs(j.in.Helpers.FallbackModel) {
				add(openLLMsRouteID(j.in.Helpers.FallbackModel))
			}
		}
	}
	return allowed
}

func prepareOpenLLMsProxyBody(j *openLLMsProxyJob, body []byte, exts []string, defaultModel string) ([]byte, error) {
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

	// Capture any client-provided weakest only for audit helper calls (where
	// panel vs judge helpers use two distinct server-approved bars). Everything
	// else is derived strictly from the DB job record.
	var clientRouting struct {
		Weakest any `json:"weakest"`
	}
	if rawRouting, ok := doc["routing"]; ok && len(rawRouting) > 0 {
		_ = json.Unmarshal(rawRouting, &clientRouting)
	}
	delete(doc, "routing")
	delete(doc, "exclude")

	if !slices.Contains(exts, GatewayRoutes) {
		if defaultModel != "" {
			raw, _ := json.Marshal(defaultModel)
			doc["model"] = raw
		}
	} else {
		raw, _ := json.Marshal(reqID)
		doc["model"] = raw
	}

	if slices.Contains(exts, GatewayRouting) {
		isFree := strings.EqualFold(reqID, gatewayFreeRoute)
		isPrimary := j.primaryOpencode && strings.EqualFold(reqID, j.primaryModelID)
		isSmallModel := isFree && j.primaryOpencode && !strings.EqualFold(j.primaryModelID, gatewayFreeRoute)

		routingMap := map[string]any{}
		switch {
		case isFree:
			routingMap["paid"] = "never"
			if j.primaryOpencode {
				if pr := strings.TrimSpace(j.in.GatewayPriority); pr != "" {
					routingMap["priority"] = pr
				}
				if !isSmallModel {
					if len(j.in.GatewayFamilies) > 0 {
						routingMap["families"] = j.in.GatewayFamilies
					}
					if len(j.in.GatewayExcludeFamilies) > 0 {
						routingMap["exclude_families"] = j.in.GatewayExcludeFamilies
					}
					if len(j.in.GatewayExclude) > 0 && slices.Contains(exts, GatewayExclude) {
						raw, _ := json.Marshal(j.in.GatewayExclude)
						doc["exclude"] = raw
					}
				}
			}
		case isPrimary:
			if w, err := opencode.WeakestJSONValue(j.in.GatewayWeakest); err != nil {
				return nil, kernel.Invalid("%s", err)
			} else if w != nil {
				routingMap["weakest"] = w
			}
			if p := strings.TrimSpace(j.in.GatewayPaid); p != "" {
				routingMap["paid"] = p
			}
			if pr := strings.TrimSpace(j.in.GatewayPriority); pr != "" {
				routingMap["priority"] = pr
			}
			if len(j.in.GatewayFamilies) > 0 {
				routingMap["families"] = j.in.GatewayFamilies
			}
			if len(j.in.GatewayExcludeFamilies) > 0 {
				routingMap["exclude_families"] = j.in.GatewayExcludeFamilies
			}
			if len(j.in.GatewayExclude) > 0 && slices.Contains(exts, GatewayExclude) {
				raw, _ := json.Marshal(j.in.GatewayExclude)
				doc["exclude"] = raw
			}
		case j.helperOpencode:
			routingMap["paid"] = "never"
			weakest := reviewFloorBar
			judgeWeakest := elevatedAuditBar
			if j.in.Helpers != nil {
				if w := strings.TrimSpace(j.in.Helpers.Weakest); w != "" {
					weakest = w
				}
				if jw := strings.TrimSpace(j.in.Helpers.JudgeWeakest); jw != "" {
					judgeWeakest = jw
				}
			}
			bar := weakest
			if s, ok := clientRouting.Weakest.(string); ok && strings.EqualFold(strings.TrimSpace(s), judgeWeakest) {
				bar = judgeWeakest
			}
			if w, err := opencode.WeakestJSONValue(bar); err != nil {
				return nil, kernel.Invalid("%s", err)
			} else if w != nil {
				routingMap["weakest"] = w
			}
		}
		if len(routingMap) > 0 {
			raw, err := json.Marshal(routingMap)
			if err != nil {
				return nil, err
			}
			doc["routing"] = raw
		}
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
			if u, err := url.Parse(base); err == nil && u.Host != "" {
				s = strings.ReplaceAll(s, u.Host, "[gateway]")
			}
		}
	}
	return []byte(s)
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
	subPath = strings.TrimRight(strings.TrimSpace(subPath), "/")
	isInference := method == http.MethodPost && (subPath == "/chat/completions" || subPath == "/responses")
	isModels := method == http.MethodGet && subPath == "/models"
	if !isInference && !isModels {
		return nil, kernel.Invalid("unsupported OpenLLMs proxy endpoint %s %s", method, subPath)
	}
	if len(body) > OpenLLMsProxyBodyMax {
		return nil, kernel.Invalid("request body too large")
	}

	cl, p, exts, defaultModel, why := s.openLLMsProxyProvider(ctx)
	if why != "" {
		return openLLMsProxyJSONError(http.StatusServiceUnavailable, "no_gateway", why), nil
	}
	if !s.reserveOpenLLMsProxyCall(jobID) {
		return openLLMsProxyJSONError(http.StatusTooManyRequests, "call_limit",
			fmt.Sprintf("job %d exceeded the OpenLLMs proxy call limit (%d)", jobID, openLLMsProxyMaxCallsPerJob)), nil
	}

	var forwardBody []byte
	if isInference {
		forwardBody, err = prepareOpenLLMsProxyBody(j, body, exts, defaultModel)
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
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
			code = "timeout"
		}
		return openLLMsProxyJSONError(status, code, excerpt(aiPublicError(err), 300)), nil
	}

	hdr := http.Header{}
	for _, k := range []string{"Content-Type", servedModelHeader, barHeader, "Retry-After", "Cache-Control"} {
		for _, v := range resp.Header.Values(k) {
			hdr.Add(k, v)
		}
	}
	if hdr.Get("Content-Type") == "" {
		hdr.Set("Content-Type", "application/json; charset=utf-8")
	}

	if resp.StatusCode >= 400 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
		if cancel != nil {
			cancel()
		}
		return &OpenLLMsProxyResponse{
			StatusCode: resp.StatusCode,
			Header:     hdr,
			Body:       io.NopCloser(bytes.NewReader(scrubOpenLLMsUpstream(errBody, p))),
		}, nil
	}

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
