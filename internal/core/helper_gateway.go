package core

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

const (
	// GatewayHelperChatBodyMax bounds a single proxied helper chat request body
	// sent by a runner to POST /api/v1/runner/jobs/{id}/gateway/chat (WP-2742).
	GatewayHelperChatBodyMax = 4 << 20

	// GatewayHelperMaxMessages bounds the OpenAI messages slice accepted by the
	// helper proxy. Shared with cmd/wp so a 10-turn helper loop with up to 8
	// batched tool calls per turn (2 + 10*9 + 2 = 94 messages) stays well under
	// the cap with headroom for final JSON nudges (5837.1).
	GatewayHelperMaxMessages = 160

	gatewayHelperMaxTools = 16
	// gatewayHelperMaxCallsPerJob is a runaway-loop safety net well above a
	// worst-case expanded audit (20 panel checks + judges + batched reads + up
	// to 100 verifications + re-verifications + combine across 11 turns/call).
	// Real quota and rate limits are enforced by s.aiBudget (aiWait/noteWait)
	// and the upstream OpenLLMs gateway (WP-2742, 5858.1, 5858.2).
	gatewayHelperMaxCallsPerJob = 4000
	gatewayHelperDefaultTokens  = 8192
	gatewayHelperMinTokens      = 256
	gatewayHelperMaxTokens      = 16384
	// gatewayHelperCallTimeout caps one upstream chat turn strictly below
	// llmHeaderTimeout (6m, llm.go) so slow non-streaming responses hit the
	// structured call timeout before StreamClient's header timeout, while
	// covering every single-turn helper (judge 5m, combine 3m) and leaving room
	// for tool execution and follow-up turns within helperPanelEach (7m)
	// (5858.3, 5858.4).
	gatewayHelperCallTimeout = 5 * time.Minute
)

// GatewayHelperChatRequest is one turn of a runner's provider-agnostic audit
// helper loop proxied through Waypoint server's authenticated LLM gateway
// (WP-2742). The server — never the runner — supplies the upstream gateway URL,
// API key, route/model, and OpenLLMs capability bar from the job's own
// AuditHelpers config.
type GatewayHelperChatRequest struct {
	Role           string            `json:"role"`
	Messages       []json.RawMessage `json:"messages"`
	Tools          []json.RawMessage `json:"tools,omitempty"`
	ToolChoice     string            `json:"tool_choice,omitempty"`
	ResponseFormat json.RawMessage   `json:"response_format,omitempty"`
	MaxTokens      int               `json:"max_tokens,omitempty"`
}

// GatewayHelperToolCall is one function tool call requested by the upstream
// model during a proxied helper chat turn.
type GatewayHelperToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// GatewayHelperChatResponse is the server's reply to one proxied audit helper
// chat turn. Upstream gateway failures (no_model_at_bar, rate limits, quota,
// no_gateway, 5xx) are returned in ErrorKind/Error/HTTPStatus without leaking
// server credentials or internal URLs.
type GatewayHelperChatResponse struct {
	Content         string                  `json:"content,omitempty"`
	ToolCalls       []GatewayHelperToolCall `json:"tool_calls,omitempty"`
	Model           string                  `json:"model,omitempty"`
	Bar             string                  `json:"bar,omitempty"`
	InputTokens     int64                   `json:"input_tokens,omitempty"`
	OutputTokens    int64                   `json:"output_tokens,omitempty"`
	CacheReadTokens int64                   `json:"cache_read_tokens,omitempty"`
	CostUSD         float64                 `json:"cost_usd,omitempty"`
	ErrorKind       string                  `json:"error_kind,omitempty"`
	Error           string                  `json:"error,omitempty"`
	HTTPStatus      int                     `json:"http_status,omitempty"`
}

// gatewayHelperChatLLM is implemented by httpLLM to execute one proxied
// OpenAI-compatible chat/completions turn against the server's LLM gateway.
type gatewayHelperChatLLM interface {
	GatewayHelperChat(ctx context.Context, p *AIProvider, body map[string]any) (*GatewayHelperChatResponse, error)
}

func helperHasOpenLLMsFallback(h *AuditHelpers) bool {
	return h != nil && (h.FallbackCLI == helperFallbackCLI || h.FallbackCLI == GatewayCLI)
}

func helperAllowsGatewayProxy(h *AuditHelpers) bool {
	return h != nil && (h.CLI == GatewayCLI || helperHasOpenLLMsFallback(h))
}

// openLLMsHelperReady reports whether online runner r can run OpenLLMs audit
// helpers: either via Waypoint server's authenticated OpenLLMs proxy
// (FeatureGatewayHelpers when the server has a configured LLM gateway,
// requiring no local opencode or OPENLLMS_API_KEY on the runner; WP-2742), or
// via legacy local opencode + FeatureOpenLLMs (WP-2538).
func openLLMsHelperReady(r *Runner, serverGW bool) bool {
	if r == nil || !r.Online {
		return false
	}
	if serverGW && slices.Contains(r.Features, FeatureGatewayHelpers) {
		return true
	}
	return opencodeOpenLLMsReady(r)
}

func (s *Service) hasGatewayHelpers(ctx context.Context) bool {
	return s.hasGatewayHelpersQ(ctx, s.db.R)
}

func (s *Service) runnerOpenLLMsHelperReadyQ(ctx context.Context, q queryer, r *Runner) bool {
	if r == nil || !r.Online {
		return false
	}
	if opencodeOpenLLMsReady(r) {
		return true
	}
	return slices.Contains(r.Features, FeatureGatewayHelpers) && s.hasGatewayHelpersQ(ctx, q)
}

// hasGatewayHelpersQ reports whether Waypoint server has a configured
// OpenAI-compatible LLM gateway capable of proxying audit helper chat turns.
func (s *Service) hasGatewayHelpersQ(ctx context.Context, q queryer) bool {
	if _, ok := s.LLM.(gatewayHelperChatLLM); !ok {
		return false
	}
	var id int64
	var kind, baseURL string
	err := q.QueryRowContext(ctx, `SELECT a.id, a.kind, a.base_url FROM server_settings p
		JOIN ai_providers a ON a.id = CAST(p.value AS INTEGER)
		WHERE p.key = ?`, settingGatewayProvider).Scan(&id, &kind, &baseURL)
	if err != nil || id == 0 || kind != "openai" || strings.TrimSpace(baseURL) == "" {
		return false
	}
	var exts, model string
	_ = q.QueryRowContext(ctx, `SELECT coalesce(value, '') FROM server_settings WHERE key = ?`, settingGatewayExtensions).Scan(&exts)
	if slices.Contains(strings.Split(exts, ","), GatewayRoutes) {
		return true
	}
	_ = q.QueryRowContext(ctx, `SELECT coalesce(value, '') FROM server_settings WHERE key = ?`, settingGatewayModel).Scan(&model)
	return strings.TrimSpace(model) != ""
}

func (s *Service) gatewayHelperProvider(ctx context.Context) (gatewayHelperChatLLM, *AIProvider, []string, string, string) {
	pid := s.gatewayID(ctx)
	if pid == 0 {
		return nil, nil, nil, "", "no LLM gateway is set up on this Waypoint"
	}
	cl, ok := s.LLM.(gatewayHelperChatLLM)
	if !ok {
		s.log.WarnContext(ctx, "LLM gateway is configured but Service.LLM does not implement gatewayHelperChatLLM")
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

func (s *Service) gatewayHelperJobFor(ctx context.Context, actor *Actor, id int64) (*gatewayJob, error) {
	if err := actor.Need(PermRunnersHost); err != nil {
		return nil, err
	}
	if err := runnerActor(actor); err != nil {
		return nil, err
	}
	var owner, sourceID, timeout int64
	var started sql.NullInt64
	var state, kind, input, source string
	var cancelRequested bool
	err := s.db.R.QueryRowContext(ctx, `SELECT owner_id, state, cancel_requested, kind, input, source, source_id, timeout, started_at
		FROM runner_jobs WHERE id = ?`, id).
		Scan(&owner, &state, &cancelRequested, &kind, &input, &source, &sourceID, &timeout, &started)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != actor.User.ID) {
		return nil, kernel.NotFound("job")
	}
	if err != nil {
		return nil, err
	}
	j := &gatewayJob{id: id, running: state == "running" && !cancelRequested}
	if kind != JobAudit || source != auditSource || sourceID == 0 || json.Unmarshal([]byte(input), &j.in) != nil {
		return nil, kernel.Invalid("job %d isn't an audit job", id)
	}
	j.auditID = sourceID
	if !j.running {
		return nil, kernel.Invalid("job %d isn't running", id)
	}
	if !helperAllowsGatewayProxy(j.in.Helpers) {
		return nil, kernel.Invalid("job %d doesn't use gateway helpers", id)
	}
	if started.Valid {
		j.left = time.Duration(timeout)*time.Second - s.now().Sub(msTime(started.Int64))
		if j.left <= 0 {
			return nil, kernel.Invalid("job %d has run out of time", id)
		}
	}
	return j, nil
}

func validateGatewayHelperChatRequest(req GatewayHelperChatRequest) error {
	switch req.Role {
	case "panel", "judge", "read", "verify", "combine":
	default:
		return kernel.Invalid("helper role %q must be panel, judge, read, verify, or combine", req.Role)
	}
	if len(req.Messages) == 0 || len(req.Messages) > GatewayHelperMaxMessages {
		return kernel.Invalid("messages must contain between 1 and %d items", GatewayHelperMaxMessages)
	}
	for i, raw := range req.Messages {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			return kernel.Invalid("message %d must be a JSON object", i)
		}
		var role string
		if err := json.Unmarshal(obj["role"], &role); err != nil {
			return kernel.Invalid("message %d must have a string role", i)
		}
		switch role {
		case "system", "user", "assistant", "tool":
		default:
			return kernel.Invalid("message %d has unsupported role %q", i, role)
		}
	}
	if len(req.Tools) > gatewayHelperMaxTools {
		return kernel.Invalid("at most %d tools may be attached", gatewayHelperMaxTools)
	}
	for i, raw := range req.Tools {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			return kernel.Invalid("tool %d must be a JSON object", i)
		}
	}
	switch req.ToolChoice {
	case "", "auto", "none":
	default:
		return kernel.Invalid("tool_choice must be empty, auto, or none")
	}
	if len(req.ResponseFormat) > 0 {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(req.ResponseFormat, &obj); err != nil || obj == nil {
			return kernel.Invalid("response_format must be a JSON object")
		}
	}
	return nil
}

func (s *Service) reserveGatewayHelperCall(jobID int64) bool {
	s.runners.mu.Lock()
	defer s.runners.mu.Unlock()
	if s.runners.gatewayHelperCalls == nil {
		s.runners.gatewayHelperCalls = map[int64]int{}
	}
	if s.runners.gatewayHelperCalls[jobID] >= gatewayHelperMaxCallsPerJob {
		return false
	}
	s.runners.gatewayHelperCalls[jobID]++
	return true
}

// gatewayHelperAsk maps a helper role to the canonical gateway model,
// fallbacks, aiBudget cooldown key (matching ai_chain.go's
// strings.Join(asked, ",")), and capability bar using gatewayModels(task) as
// the single source of truth (WP-2742, 5929.1).
func gatewayHelperAsk(role string, h *AuditHelpers, exts []string, defaultModel string) (model string, fallbacks []string, names, bar string) {
	weakest := reviewFloorBar
	judgeWeakest := elevatedAuditBar
	if h != nil {
		if w := strings.TrimSpace(h.Weakest); w != "" {
			weakest = w
		}
		if jw := strings.TrimSpace(h.JudgeWeakest); jw != "" {
			judgeWeakest = jw
		}
	}
	task := "review"
	bar = weakest
	switch role {
	case "read", "verify":
		task = "verify_review"
	case "judge":
		bar = judgeWeakest
	}
	if !slices.Contains(exts, GatewayRoutes) {
		return defaultModel, nil, defaultModel, bar
	}
	asked := gatewayModels(task)
	model = asked[0]
	if slices.Contains(exts, GatewayFallbacks) && len(asked) > 1 {
		fallbacks = asked[1:]
		return model, fallbacks, strings.Join(asked, ","), bar
	}
	return model, nil, model, bar
}

// GatewayHelperChat proxies one OpenAI-compatible chat/completions turn for a
// running audit job's helpers through Waypoint server's authenticated LLM
// gateway, enforcing the job's ownership, liveness, call budget, and server-side
// OpenLLMs route and capability bar without ever exposing gateway credentials
// to the runner (WP-2742).
func (s *Service) GatewayHelperChat(ctx context.Context, actor *Actor, jobID int64, req GatewayHelperChatRequest) (*GatewayHelperChatResponse, error) {
	j, err := s.gatewayHelperJobFor(ctx, actor, jobID)
	if err != nil {
		return nil, err
	}
	if err := validateGatewayHelperChatRequest(req); err != nil {
		return nil, err
	}
	cl, p, exts, defaultModel, why := s.gatewayHelperProvider(ctx)
	if why != "" {
		return &GatewayHelperChatResponse{
			HTTPStatus: http.StatusServiceUnavailable,
			ErrorKind:  "no_gateway",
			Error:      why,
		}, nil
	}

	model, fallbacks, names, bar := gatewayHelperAsk(req.Role, j.in.Helpers, exts, defaultModel)
	var weakestVal any
	if slices.Contains(exts, GatewayRouting) {
		var werr error
		weakestVal, werr = opencode.WeakestJSONValue(bar)
		if werr != nil {
			return nil, kernel.Invalid("%s", werr)
		}
	}
	aiCtx := aiContext(ctx, "audit_helper:"+req.Role)
	if w := s.aiWait(aiCtx, p.ID, names); w != nil {
		kind := "rate_limit"
		if w.why == "quota" {
			kind = "quota"
		}
		return &GatewayHelperChatResponse{
			HTTPStatus: http.StatusTooManyRequests,
			ErrorKind:  kind,
			Error:      w.Error(),
		}, nil
	}
	if !s.reserveGatewayHelperCall(jobID) {
		return &GatewayHelperChatResponse{
			HTTPStatus: http.StatusTooManyRequests,
			ErrorKind:  "call_limit",
			Error:      fmt.Sprintf("job %d exceeded the helper proxy call limit (%d)", jobID, gatewayHelperMaxCallsPerJob),
		}, nil
	}

	maxTok := req.MaxTokens
	if maxTok <= 0 {
		maxTok = gatewayHelperDefaultTokens
	}
	maxTok = min(max(maxTok, gatewayHelperMinTokens), gatewayHelperMaxTokens)

	body := map[string]any{
		"model":      model,
		"messages":   req.Messages,
		"max_tokens": maxTok,
	}
	if len(fallbacks) > 0 {
		body["fallbacks"] = fallbacks
	}
	if len(req.Tools) > 0 {
		body["tools"] = req.Tools
		if req.ToolChoice != "" {
			body["tool_choice"] = req.ToolChoice
		} else {
			body["tool_choice"] = "auto"
		}
	}
	if len(req.ResponseFormat) > 0 {
		body["response_format"] = req.ResponseFormat
	}
	if slices.Contains(exts, GatewayRouting) {
		routing := map[string]any{"paid": "never"}
		if weakestVal != nil {
			routing["weakest"] = weakestVal
		}
		body["routing"] = routing
	}
	// OpenLLMs expects "exclude" at the top level of the chat request body,
	// gated on GatewayExclude. Compute from stored Helpers.Exclude or derive
	// directly from the job's primary audit model/CLI so anti-self-verification
	// works even when claim-time rewrites are not persisted to SQLite.
	if slices.Contains(exts, GatewayExclude) {
		var excl []string
		if j.in.Helpers != nil && len(j.in.Helpers.Exclude) > 0 {
			excl = j.in.Helpers.Exclude
		} else if ref := primaryAuditRef(j.in); ref != "" {
			excl = gatewayExcludeFor(ref)
		}
		if len(excl) == 0 && len(j.in.GatewayExclude) > 0 {
			if cleaned, err := cleanGatewayExclude(j.in.GatewayExclude); err == nil && len(cleaned) > 0 {
				excl = cleaned
			}
		}
		if len(excl) > 0 {
			body["exclude"] = excl
		}
	}

	callLimit := gatewayHelperCallTimeout
	if j.left > 0 && j.left < callLimit {
		callLimit = j.left
	}
	cctx, cancel := context.WithTimeout(aiCtx, callLimit)
	defer cancel()

	resp, err := cl.GatewayHelperChat(cctx, p, body)
	if err != nil {
		out := gatewayHelperErrorResponse(err)
		var le *llmError
		isNoBar := errors.As(err, &le) && le.noModelAtBar()
		// A free-only (paid="never") no_model_at_bar miss says no free model met
		// this helper's bar (e.g. elevatedAuditBar for judge), not that the
		// shared route is rate-limited or paid-allowed review / surplus capacity
		// is gone. Skip noteWait so helpers never poison shared askPark/normalWaits
		// (the runner's per-bar circuit breaker handles retries; WP-2870).
		if ctx.Err() == nil && !isNoBar {
			waitErr := s.noteWait(aiCtx, p.ID, names, err)
			if waitErr != nil && waitErr.why == "quota" {
				out.ErrorKind = "quota"
				if out.HTTPStatus == 0 {
					out.HTTPStatus = http.StatusTooManyRequests
				}
			} else if errors.As(err, &le) && le.dailyQuota() {
				// Key still has daily request room, so this 429 came from an
				// upstream provider rather than exhausting our key's daily
				// limit (matching ai_chain.go / WP-2137).
				out.ErrorKind = "rate_limit"
			}
		}
		return out, nil
	}
	if resp.Model != "" {
		resp.Model = gatewayModelName(resp.Model)
	}
	if resp.Bar != "" {
		resp.Bar = excerpt(resp.Bar, 300)
	}
	return resp, nil
}

func gatewayHelperErrorResponse(err error) *GatewayHelperChatResponse {
	var le *llmError
	if errors.As(err, &le) {
		errType, errCode, _ := le.envelope()
		kind := cmp(errCode, errType)
		msg := ""
		var env gatewayErrorEnvelope
		if json.Unmarshal([]byte(le.body), &env) == nil && env.Error != nil {
			msg = excerpt(rawJSONString(env.Error.Message), 300)
		}
		if msg == "" {
			msg = aiPublicError(err)
		}
		switch {
		case le.noModelAtBar():
			kind = gatewayNoModelAtBar
		case kind == "" && le.status == http.StatusTooManyRequests:
			kind = "rate_limit"
		case kind == "":
			kind = "upstream_error"
		}
		return &GatewayHelperChatResponse{
			HTTPStatus: le.status,
			ErrorKind:  kind,
			Error:      msg,
		}
	}
	var me *modelError
	if errors.As(err, &me) {
		return &GatewayHelperChatResponse{
			HTTPStatus: http.StatusBadGateway,
			ErrorKind:  cmp(gatewayWord(me.code), cmp(gatewayWord(me.name), "model_error")),
			Error:      excerpt(me.Error(), 300),
		}
	}
	kind := "unreachable"
	if errors.Is(err, context.DeadlineExceeded) {
		kind = "timeout"
	}
	return &GatewayHelperChatResponse{
		HTTPStatus: http.StatusBadGateway,
		ErrorKind:  kind,
		Error:      excerpt(aiPublicError(err), 300),
	}
}

type helperTokenUsage struct {
	PromptTokens        int64   `json:"prompt_tokens"`
	CompletionTokens    int64   `json:"completion_tokens"`
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	Cost                float64 `json:"cost"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *helperTokenUsage) hasCounts() bool {
	return u != nil && (u.PromptTokens > 0 || u.CompletionTokens > 0 || u.InputTokens > 0 || u.OutputTokens > 0 || u.Cost > 0)
}

func (u *helperTokenUsage) counts() (in, out, cached int64, cost float64) {
	if u == nil {
		return 0, 0, 0, 0
	}
	in, out = u.PromptTokens, u.CompletionTokens
	if in <= 0 {
		in = u.InputTokens
	}
	if out <= 0 {
		out = u.OutputTokens
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		cached = u.PromptTokensDetails.CachedTokens
	}
	if u.Cost > 0 {
		cost = u.Cost
	}
	return in, out, cached, cost
}

// GatewayHelperChat sends one streaming/JSON OpenAI-compatible chat completion
// turn to p and returns content, tool calls, served model, bar, and token usage.
// Mirrors CompleteWithTools' compatibility fallbacks for stream_options and
// response_format on HTTP 400.
func (c *httpLLM) GatewayHelperChat(ctx context.Context, p *AIProvider, baseBody map[string]any) (*GatewayHelperChatResponse, error) {
	model, _ := baseBody["model"].(string)
	_, hasTools := baseBody["tools"]
	_, hasRespFormat := baseBody["response_format"]
	usageCacheKey := streamUsageKey(p.BaseURL, model)
	_, refusedStreamOpts := c.noStreamUsage.Load(usageCacheKey)

	useStreamOpts := !refusedStreamOpts
	useRespFormat := hasRespFormat
	plainJSON := false

	cloneBody := func() map[string]any {
		body := make(map[string]any, len(baseBody)+2)
		for k, v := range baseBody {
			if k == "response_format" {
				continue
			}
			body[k] = v
		}
		body["stream"] = true
		if useStreamOpts {
			body["stream_options"] = map[string]any{"include_usage": true}
		}
		if useRespFormat {
			if plainJSON {
				body["response_format"] = map[string]any{"type": "json_object"}
			} else if rf, ok := baseBody["response_format"]; ok {
				body["response_format"] = rf
			}
		}
		return body
	}

	resp, err := c.openaiHelperChatOnce(ctx, p, cloneBody())
	droppedOpts := false
	for retry := 0; retry < 2; retry++ {
		var le *llmError
		if !errors.As(err, &le) || le.status != http.StatusBadRequest {
			break
		}
		canDowngradeRF := (hasTools && useRespFormat) || (!hasTools && useRespFormat && !plainJSON)
		dropOpts := useStreamOpts && (rejectsStreamOptions(le.body) || !canDowngradeRF)
		switch {
		case dropOpts:
			useStreamOpts = false
			droppedOpts = true
		case hasTools && useRespFormat:
			useRespFormat = false
		case !hasTools && useRespFormat && !plainJSON:
			plainJSON = true
		default:
			retry = 2
			continue
		}
		resp, err = c.openaiHelperChatOnce(ctx, p, cloneBody())
	}
	if droppedOpts && err == nil {
		c.noStreamUsage.Store(usageCacheKey, true)
	}
	return resp, err
}

func (c *httpLLM) openaiHelperChatOnce(ctx context.Context, p *AIProvider, body map[string]any) (*GatewayHelperChatResponse, error) {
	resp, err := c.send(ctx, p, http.MethodPost, "/chat/completions", body, "text/event-stream, application/json")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	served := strings.TrimSpace(resp.Header.Get(servedModelHeader))
	bar := strings.TrimSpace(resp.Header.Get(barHeader))

	type chatError struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		var res struct {
			Model   string  `json:"model"`
			CostUSD float64 `json:"cost_usd"`
			Choices []struct {
				Message struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
			Usage *helperTokenUsage `json:"usage"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&res); err != nil {
			return nil, err
		}
		inTok, outTok, cachedTok, cost := res.Usage.counts()
		if cost <= 0 && res.CostUSD > 0 {
			cost = res.CostUSD
		}
		usageSinkOf(ctx).addTokens(inTok, outTok)
		if served == "" {
			served = strings.TrimSpace(res.Model)
		}
		if len(res.Choices) == 0 {
			return nil, errors.New("the model gave no answer")
		}
		msg := res.Choices[0].Message
		calls := make([]GatewayHelperToolCall, 0, len(msg.ToolCalls))
		for _, tc := range msg.ToolCalls {
			if tc.Function.Name == "" {
				continue
			}
			calls = append(calls, GatewayHelperToolCall{
				ID:        tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			})
		}
		return &GatewayHelperChatResponse{
			Content:         msg.Content,
			ToolCalls:       calls,
			Model:           served,
			Bar:             bar,
			InputTokens:     inTok,
			OutputTokens:    outTok,
			CacheReadTokens: cachedTok,
			CostUSD:         cost,
		}, nil
	}

	var text strings.Builder
	var usage *helperTokenUsage
	var topCost float64
	type accCall struct {
		id, name string
		args     strings.Builder
	}
	var calls []*accCall
	ensureCall := func(idx int) *accCall {
		if idx < 0 {
			idx = 0
		}
		for len(calls) <= idx {
			calls = append(calls, &accCall{})
		}
		return calls[idx]
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), maxAnswer)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Model   string  `json:"model"`
			CostUSD float64 `json:"cost_usd"`
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Error *chatError        `json:"error"`
			Usage *helperTokenUsage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return nil, fmt.Errorf("unreadable stream: %w", err)
		}
		if chunk.Usage.hasCounts() {
			usage = chunk.Usage
		}
		if chunk.CostUSD > 0 {
			topCost = chunk.CostUSD
		}
		if chunk.Error != nil {
			name := chunk.Error.Type
			if name == "" {
				name = "error"
			}
			code := ""
			if s, ok := chunk.Error.Code.(string); ok {
				code = s
			}
			return nil, &modelError{name: name, code: code, msg: excerpt(chunk.Error.Message, 300)}
		}
		if served == "" {
			served = strings.TrimSpace(chunk.Model)
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		d := chunk.Choices[0].Delta
		if d.Content != "" {
			if text.Len()+len(d.Content) > maxAnswer {
				return nil, errors.New("the answer was too long")
			}
			text.WriteString(d.Content)
		}
		for _, tc := range d.ToolCalls {
			if tc.Index > 32 {
				continue
			}
			ac := ensureCall(tc.Index)
			if tc.ID != "" {
				ac.id = tc.ID
			}
			if tc.Function.Name != "" {
				ac.name += tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				if ac.args.Len()+len(tc.Function.Arguments) > maxAnswer {
					return nil, errors.New("tool call arguments were too long")
				}
				ac.args.WriteString(tc.Function.Arguments)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	inTok, outTok, cachedTok, cost := usage.counts()
	if cost <= 0 && topCost > 0 {
		cost = topCost
	}
	usageSinkOf(ctx).addTokens(inTok, outTok)
	outCalls := make([]GatewayHelperToolCall, 0, len(calls))
	for _, ac := range calls {
		if ac.name == "" {
			continue
		}
		outCalls = append(outCalls, GatewayHelperToolCall{
			ID:        ac.id,
			Name:      ac.name,
			Arguments: ac.args.String(),
		})
	}
	return &GatewayHelperChatResponse{
		Content:         text.String(),
		ToolCalls:       outCalls,
		Model:           served,
		Bar:             bar,
		InputTokens:     inTok,
		OutputTokens:    outTok,
		CacheReadTokens: cachedTok,
		CostUSD:         cost,
	}, nil
}
