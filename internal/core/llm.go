package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/opencode"
)

// LLM is what Waypoint needs from a language model provider: the models it
// offers, and one structured completion. Swappable in tests.
type LLM interface {
	Models(ctx context.Context, p *AIProvider) ([]AIModel, error)
	// Complete asks model for JSON matching schema and returns it raw, with
	// the model that answered when the provider says ("" means model): a
	// gateway answers a route like "free" with one of many.
	Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error)
}

// AIModel is one model a provider offers.
type AIModel struct {
	ID   string `json:"id"` // what to pass back as the model
	Name string `json:"name"`
	Free bool   `json:"free"`
	// ContextLength is the model's window in tokens, where the provider
	// says (OpenLLMs, OpenRouter); 0 unknown.
	ContextLength int `json:"context_length,omitempty"`
	// Price is the USD-per-million-token pricing reported by the provider
	// (OpenLLMs price_per_million_tokens or OpenRouter pricing), nil when unknown.
	Price *ModelPrice `json:"price,omitempty"`
}

type httpLLM struct {
	http      *http.Client
	plainJSON sync.Map
	// noStreamUsage holds "<baseURL>\x00<model>" keys that answered 400 to stream_options, so they aren't asked again.
	noStreamUsage sync.Map
}

func streamUsageKey(baseURL, model string) string { return baseURL + "\x00" + model }

func rejectsStreamOptions(body string) bool {
	lower := strings.ToLower(body)
	return strings.Contains(lower, "stream_options") || strings.Contains(lower, "include_usage")
}

// tokenUsage is the usage object providers report: OpenAI's chat completions say prompt_tokens and
// completion_tokens, the Responses-style APIs input_tokens and output_tokens.
type tokenUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
}

func (u *tokenUsage) hasCounts() bool {
	return u != nil && (u.PromptTokens > 0 || u.CompletionTokens > 0 || u.InputTokens > 0 || u.OutputTokens > 0)
}

func (u *tokenUsage) counts() (in, out int64) {
	if u == nil {
		return 0, 0
	}
	in, out = u.PromptTokens, u.CompletionTokens
	if in <= 0 {
		in = u.InputTokens
	}
	if out <= 0 {
		out = u.OutputTokens
	}
	return in, out
}

func (c *httpLLM) Models(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	switch p.Kind {
	case "opencode":
		return c.opencodeModels(ctx, p)
	case "ollama":
		return c.ollamaModels(ctx, p)
	}
	return c.openaiModels(ctx, p)
}

func (c *httpLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	switch p.Kind {
	case "opencode":
		raw, err := c.opencodeComplete(ctx, p, model, system, prompt, schema)
		return raw, "", err
	case "ollama":
		raw, err := c.ollamaComplete(ctx, p, model, system, prompt, schema)
		return raw, "", err
	}
	return c.openaiComplete(ctx, p, model, nil, system, prompt, schema)
}

// CompleteWithFallbacks is Complete for a gateway: fallbacks are the models
// it tries, in the same request, when model can't answer.
func (c *httpLLM) CompleteWithFallbacks(ctx context.Context, p *AIProvider, model string, fallbacks []string, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	return c.openaiComplete(ctx, p, model, fallbacks, system, prompt, schema)
}

// KeyUsage reads a gateway key's daily request limit and today's requests
// (GET /v1/key, the gateway's key extension), for the budget (ai_budget.go).
func (c *httpLLM) KeyUsage(ctx context.Context, p *AIProvider) (int, int, error) {
	var out struct {
		Policy struct {
			Limits struct {
				RPD int `json:"rpd"`
			} `json:"limits"`
		} `json:"policy"`
		Usage struct {
			DayRequests int `json:"day_requests"`
		} `json:"usage"`
	}
	if err := c.call(ctx, p, http.MethodGet, "/key", nil, &out); err != nil {
		return 0, 0, err
	}
	return out.Policy.Limits.RPD, out.Usage.DayRequests, nil
}

// call does one JSON request against a provider.
func (c *httpLLM) call(ctx context.Context, p *AIProvider, method, path string, body, out any) error {
	resp, err := c.send(ctx, p, method, path, body, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// maxAnswer bounds what Waypoint reads of one provider response.
const maxAnswer = 8 << 20

// llmHeaderTimeout is how long a provider has to start its response. The
// rest is the call's context's to bound (EgressPolicy.StreamClient), so
// every call to a provider has a deadline.
const llmHeaderTimeout = 6 * time.Minute

// Waiting out rate limits: a 429 with Retry-After is retried after that
// long, a few times, while the wait fits in the call's deadline; otherwise
// it is the caller's to handle (a chain moves on to its next model).
const (
	maxRateRetries = 3
	maxRetryAfter  = 2 * time.Minute
)

// send does one request against a provider and returns a response with a
// success status, its body unread; any other status is an *llmError.
func (c *httpLLM) send(ctx context.Context, p *AIProvider, method, path string, body any, accept string) (*http.Response, error) {
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	for try := 0; ; try++ {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(p.BaseURL, "/")+path, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", accept)
		if a := gatewayAskOf(ctx); a != nil && a.requestID != "" {
			req.Header.Set("X-Request-ID", a.requestID)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		switch {
		case p.apiKey == "":
		case p.Kind == "opencode":
			req.SetBasicAuth("opencode", p.apiKey)
		default:
			req.Header.Set("Authorization", "Bearer "+p.apiKey)
		}
		resp, err := c.http.Do(req)
		usageSinkOf(ctx).sentOne(resp)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 300 {
			return resp, nil
		}
		eb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		rawBody := string(eb)
		errType, errCode, hasEnv := gatewayErrorFields(rawBody)
		le := &llmError{
			status:        resp.StatusCode,
			body:          excerpt(rawBody, 300),
			errType:       errType,
			errCode:       errCode,
			hasEnvelope:   hasEnv,
			cooldownHint:  hasCooldownOrLimitSignal(rawBody),
			candidateHint: strings.Contains(strings.ToLower(rawBody), "candidate"),
			served:        resp.Header.Get(servedModelHeader),
		}
		wait, ok := retryAfter(resp.Header.Get("Retry-After"), time.Now())
		if ok {
			le.retryAfter = wait
		}
		if (resp.StatusCode != http.StatusTooManyRequests && !le.noModelAtBar()) || !ok || try == maxRateRetries || wait > maxRetryAfter {
			return nil, le
		}
		if d, has := ctx.Deadline(); has && time.Until(d) < wait {
			return nil, le
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// retryAfter reads a Retry-After header: seconds, or an HTTP date.
func retryAfter(h string, now time.Time) (time.Duration, bool) {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(h); err == nil {
		return time.Duration(min(max(n, 0), 366*24*3600)) * time.Second, true
	}
	if t, err := http.ParseTime(h); err == nil {
		return max(t.Sub(now), 0), true
	}
	return 0, false
}

// modelError is a failure the model (or its provider) reported in its own
// words, safe to show: "APIError: rate limited", "free tier …".
type modelError struct{ name, code, msg string }

func (e *modelError) Error() string { return e.name + ": " + e.msg }

// noModelAtBar reports whether a streamed/provider error is the gateway's
// no_model_at_bar refusal (sent over SSE after HTTP 200 headers were flushed,
// where no HTTP 503 status or Retry-After header can be carried; WP-2951).
func (e *modelError) noModelAtBar() bool {
	if e == nil {
		return false
	}
	if strings.EqualFold(e.code, gatewayNoModelAtBar) {
		return true
	}
	if strings.EqualFold(e.name, "api_error") || strings.EqualFold(e.name, "server_error") {
		low := strings.ToLower(e.msg)
		return strings.Contains(low, "nothing at the quality bar") || strings.Contains(low, gatewayNoModelAtBar)
	}
	return false
}

type llmError struct {
	status        int
	body          string
	retryAfter    time.Duration
	errType       string
	errCode       string
	hasEnvelope   bool
	cooldownHint  bool
	candidateHint bool
	served        string
}

// hasCooldownOrLimitSignal reports whether a gateway error message indicates
// candidate models exist at the bar but are temporarily cooling down or at a
// limit (as opposed to permanent structural unavailability; WP-2951).
func hasCooldownOrLimitSignal(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "cooling down") ||
		strings.Contains(low, "at a limit") ||
		strings.Contains(low, "at limit")
}

// envelope returns the gateway error type and code parsed before body
// truncation (falling back to parsing body when constructed directly).
func (e *llmError) envelope() (errType, errCode string, ok bool) {
	if e.hasEnvelope {
		return e.errType, e.errCode, true
	}
	return gatewayErrorFields(e.body)
}

// noModelAtBar: the gateway has no model at the request's routing.weakest
// (a 503 whose error envelope has that code; Retry-After when some are only
// busy). The code is read as the task path reads it (gatewayErrorFields), so a
// model's own text that mentions it, or another status, is not this.
func (e *llmError) noModelAtBar() bool {
	_, code, _ := e.envelope()
	return e.status == http.StatusServiceUnavailable && code == gatewayNoModelAtBar
}

func (e *llmError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.status, e.body) }

func (c *httpLLM) opencodeModels(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	var res struct {
		All []struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Models map[string]struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				Cost *struct {
					Input  float64 `json:"input"`
					Output float64 `json:"output"`
				} `json:"cost"`
			} `json:"models"`
		} `json:"all"`
		Connected []string `json:"connected"`
	}
	if err := c.call(ctx, p, http.MethodGet, "/provider", nil, &res); err != nil {
		return nil, err
	}
	var out []AIModel
	for _, prov := range res.All {
		if !slices.Contains(res.Connected, prov.ID) {
			continue
		}
		for id, m := range prov.Models {
			name := m.Name
			if name == "" {
				name = id
			}
			free := m.Cost != nil && m.Cost.Input == 0 && m.Cost.Output == 0
			out = append(out, AIModel{ID: prov.ID + "/" + id, Name: prov.Name + ": " + name, Free: free})
		}
	}
	sortModels(out)
	return out, nil
}

func (c *httpLLM) opencodeComplete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, error) {
	if _, plain := c.plainJSON.Load(model); !plain {
		raw, err := c.opencodeAsk(ctx, p, model, system, prompt, schema, true)
		if !rejectsStructured(err) {
			return raw, err
		}
		c.plainJSON.Store(model, true)
	}
	return c.opencodeAsk(ctx, p, model, system, prompt, schema, false)
}

// rejectsStructured: the model can't give opencode's structured answer.
func rejectsStructured(err error) bool {
	var me *modelError
	if !errors.As(err, &me) {
		return false
	}
	return strings.Contains(me.msg, "tool_choice") || me.name == "StructuredOutputError"
}

// opencodeAsk runs one prompt in a fresh session. structured asks opencode
// for an answer matching schema; otherwise the schema goes in the system
// prompt and the JSON is taken from the reply's text.
func (c *httpLLM) opencodeAsk(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any, structured bool) (json.RawMessage, error) {
	providerID, modelID, ok := strings.Cut(model, "/")
	if !ok {
		return nil, invalid("opencode models look like provider/model")
	}
	var sess struct {
		ID         string `json:"id"`
		Permission []struct {
			Permission, Pattern, Action string
		} `json:"permission"`
	}
	if err := c.call(ctx, p, http.MethodPost, "/session", map[string]any{
		"title":      "Waypoint",
		"permission": []map[string]string{{"permission": "*", "pattern": "*", "action": "ask"}},
	}, &sess); err != nil {
		return nil, err
	}
	asks := slices.ContainsFunc(sess.Permission, func(r struct{ Permission, Pattern, Action string }) bool {
		return r.Permission == "*" && r.Pattern == "*" && r.Action == "ask"
	})
	if !asks {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		_ = c.call(cctx, p, http.MethodDelete, "/session/"+sess.ID, nil, nil)
		cancel()
		return nil, &modelError{name: "Unsupported opencode", msg: "this server doesn't accept session permission rules; upgrade opencode"}
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = c.call(cctx, p, http.MethodDelete, "/session/"+sess.ID, nil, nil)
	}()
	stop := make(chan struct{})
	defer close(stop)
	go c.opencodeRefuseTools(ctx, p, sess.ID, stop)

	body := map[string]any{
		"model":  map[string]string{"providerID": providerID, "modelID": modelID},
		"system": system,
		"parts":  []map[string]string{{"type": "text", "text": prompt}},
	}
	if structured {
		body["format"] = map[string]any{"type": "json_schema", "schema": schema, "retryCount": 2}
	} else {
		sb, _ := json.Marshal(schema)
		body["system"] = system + "\nReply with only a JSON object matching this schema, no prose and no code fence: " + string(sb)
	}
	var res struct {
		Info struct {
			Structured json.RawMessage `json:"structured"`
			// Tokens is what the assistant message cost; Cache is read and written prompt tokens,
			// which opencode keeps apart from Input.
			Tokens *struct {
				Input     int64 `json:"input"`
				Output    int64 `json:"output"`
				Reasoning int64 `json:"reasoning"`
				Cache     struct {
					Read  int64 `json:"read"`
					Write int64 `json:"write"`
				} `json:"cache"`
			} `json:"tokens"`
			Error *struct {
				Name string `json:"name"`
				Data struct {
					Message string `json:"message"`
				} `json:"data"`
			} `json:"error"`
		} `json:"info"`
		Parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"parts"`
	}
	if err := c.call(ctx, p, http.MethodPost, "/session/"+sess.ID+"/message", body, &res); err != nil {
		return nil, err
	}
	if t := res.Info.Tokens; t != nil {
		// As OpenAI counts them: the prompt includes cached tokens, the completion includes reasoning.
		usageSinkOf(ctx).addTokens(t.Input+t.Cache.Read+t.Cache.Write, t.Output+t.Reasoning)
	}
	if res.Info.Error != nil {
		return nil, &modelError{name: res.Info.Error.Name, msg: res.Info.Error.Data.Message}
	}
	if !structured {
		text := ""
		for _, part := range res.Parts {
			if part.Type == "text" && strings.TrimSpace(part.Text) != "" {
				text = part.Text
			}
		}
		if text == "" {
			return nil, errors.New("the model gave no answer")
		}
		return extractAnswerJSON(ctx, text)
	}
	if len(res.Info.Structured) == 0 || string(res.Info.Structured) == "null" {
		return nil, errors.New("the model gave no structured answer")
	}
	return res.Info.Structured, nil
}

// opencodeRefuseTools rejects every permission request from the session
// until stop closes.
func (c *httpLLM) opencodeRefuseTools(ctx context.Context, p *AIProvider, sessionID string, stop <-chan struct{}) {
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		var pending []struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionID"`
		}
		if err := c.call(ctx, p, http.MethodGet, "/permission", nil, &pending); err != nil {
			continue
		}
		for _, r := range pending {
			if r.SessionID != sessionID {
				continue
			}
			_ = c.call(ctx, p, http.MethodPost, "/permission/"+r.ID+"/reply", map[string]string{
				"reply":   "reject",
				"message": "No tools are available. Answer from the text you were given.",
			}, nil)
		}
	}
}

func (c *httpLLM) openaiModels(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	var res struct {
		Data []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Free    bool   `json:"free"` // where the gateway says
			Context int    `json:"context_length"`
			// OpenLLMs /v1/models native per-million-token pricing.
			PricePerMillion *struct {
				Input      float64 `json:"input"`
				Output     float64 `json:"output"`
				CacheRead  float64 `json:"cache_read"`
				CacheWrite float64 `json:"cache_write"`
			} `json:"price_per_million_tokens"`
			Pricing *struct {
				Prompt          string `json:"prompt"`
				Completion      string `json:"completion"`
				InputCacheRead  string `json:"input_cache_read"`
				InputCacheWrite string `json:"input_cache_write"`
			} `json:"pricing"` // OpenRouter (USD per token)
		} `json:"data"`
	}
	if err := c.call(ctx, p, http.MethodGet, "/models", nil, &res); err != nil {
		return nil, err
	}
	out := make([]AIModel, 0, len(res.Data))
	for _, m := range res.Data {
		name := m.Name
		if name == "" {
			name = m.ID
		}
		var price *ModelPrice
		if m.PricePerMillion != nil && (m.PricePerMillion.Input > 0 || m.PricePerMillion.Output > 0) {
			price = &ModelPrice{
				Model:        m.ID,
				Input:        m.PricePerMillion.Input,
				Output:       m.PricePerMillion.Output,
				CacheWrite5m: m.PricePerMillion.CacheWrite,
				CacheRead:    m.PricePerMillion.CacheRead,
			}
		} else if m.Pricing != nil {
			inTok, errIn := strconv.ParseFloat(strings.TrimSpace(m.Pricing.Prompt), 64)
			outTok, errOut := strconv.ParseFloat(strings.TrimSpace(m.Pricing.Completion), 64)
			if errIn == nil && errOut == nil && (inTok > 0 || outTok > 0) {
				crTok, _ := strconv.ParseFloat(strings.TrimSpace(m.Pricing.InputCacheRead), 64)
				cwTok, _ := strconv.ParseFloat(strings.TrimSpace(m.Pricing.InputCacheWrite), 64)
				price = &ModelPrice{
					Model:        m.ID,
					Input:        inTok * 1e6,
					Output:       outTok * 1e6,
					CacheWrite5m: cwTok * 1e6,
					CacheRead:    crTok * 1e6,
				}
			}
		}
		free := m.Free || strings.HasSuffix(m.ID, ":free") || (m.Pricing != nil && m.Pricing.Prompt == "0" && m.Pricing.Completion == "0")
		out = append(out, AIModel{ID: m.ID, Name: name, Free: free, ContextLength: m.Context, Price: price})
	}
	sortModels(out)
	return out, nil
}

// openaiComplete streams the answer: free models and a gateway's fallback
// chain can take minutes, and a stream (with the gateway's keep-alives)
// survives proxies that drop a silent connection.
func (c *httpLLM) openaiComplete(ctx context.Context, p *AIProvider, model string, fallbacks []string, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	sb, _ := json.Marshal(schema)
	body := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": system + "\nReply with only a raw JSON object matching this schema (include every required key at the top level, no wrapper object, no prose, no code fence): " + string(sb)},
			{"role": "user", "content": prompt},
		},
		"response_format": map[string]any{
			"type":        "json_schema",
			"json_schema": map[string]any{"name": "result", "schema": schema, "strict": true},
		},
		"stream":     true,
		"max_tokens": maxTokensOf(ctx),
	}
	usageCacheKey := streamUsageKey(p.BaseURL, model)
	if _, refused := c.noStreamUsage.Load(usageCacheKey); !refused {
		// Without this a stream carries no usage; some proxies answer 400 to it (below).
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	if len(fallbacks) > 0 {
		body["fallbacks"] = fallbacks
	}
	if a := gatewayAskOf(ctx); a != nil {
		routing := map[string]any{}
		if a.paid != "" {
			routing["paid"] = a.paid
		}
		if a.priority != "" {
			routing["priority"] = a.priority
		}
		w, err := opencode.WeakestJSONValue(a.weakest)
		if err != nil {
			return nil, "", err
		}
		if w != nil {
			routing["weakest"] = w
		}
		if len(routing) > 0 {
			body["routing"] = routing
		}
	}
	if ex := gatewayExcludeOf(ctx); len(ex) > 0 {
		body["exclude"] = ex
	}
	text, served, err := c.openaiChat(ctx, p, body)
	// A 400 means the provider refused the schema (response_format) or stream_options. The error says which when it
	// can; otherwise the schema goes first, then stream_options, one retry each.
	droppedOpts := false
	for retry := 0; retry < 2; retry++ {
		var le *llmError
		if !errors.As(err, &le) || le.status != http.StatusBadRequest {
			break
		}
		_, hasOpts := body["stream_options"]
		_, strict := body["response_format"].(map[string]any)["json_schema"]
		dropOpts := hasOpts && (rejectsStreamOptions(le.body) || !strict)
		switch {
		case dropOpts:
			delete(body, "stream_options")
			droppedOpts = true
		case strict:
			body["response_format"] = map[string]any{"type": "json_object"}
		default:
			retry = 2
			continue
		}
		text, served, err = c.openaiChat(ctx, p, body)
	}
	if droppedOpts && err == nil {
		c.noStreamUsage.Store(usageCacheKey, true) // it was stream_options the provider refused: don't ask it again
	}
	if err != nil {
		return nil, served, err
	}
	if strings.TrimSpace(text) == "" {
		return nil, served, errors.New("the model gave no answer")
	}
	raw, err := extractAnswerJSON(ctx, text)
	return raw, served, err
}

// openaiChat sends one chat completion and returns the answer's text and
// the model that gave it: the gateway's servedModelHeader, else the
// response's own model field. It reads a stream, or a plain response from a
// server that ignores "stream".
func (c *httpLLM) openaiChat(ctx context.Context, p *AIProvider, body map[string]any) (string, string, error) {
	resp, err := c.send(ctx, p, http.MethodPost, "/chat/completions", body, "text/event-stream, application/json")
	if err != nil {
		var le *llmError
		if errors.As(err, &le) && le.served != "" && !le.noModelAtBar() && le.status != http.StatusBadRequest {
			return "", le.served, err
		}
		return "", "", err
	}
	defer resp.Body.Close()
	served := resp.Header.Get(servedModelHeader)
	type chatError struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		var res struct {
			Model   string `json:"model"`
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage *tokenUsage `json:"usage"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&res); err != nil {
			return "", served, err
		}
		usageSinkOf(ctx).addTokens(res.Usage.counts())
		if served == "" {
			served = res.Model
		}
		if len(res.Choices) == 0 {
			return "", served, errors.New("the model gave no answer")
		}
		return res.Choices[0].Message.Content, served, nil
	}
	var text strings.Builder
	// Providers send usage once, in a last chunk, or on every chunk as a running total: keep the latest and report once.
	var usage *tokenUsage
	defer func() { usageSinkOf(ctx).addTokens(usage.counts()) }()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), maxAnswer)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return text.String(), served, nil
		}
		var chunk struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Error *chatError  `json:"error"`
			Usage *tokenUsage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return "", served, fmt.Errorf("unreadable stream: %w", err)
		}
		if chunk.Usage.hasCounts() {
			usage = chunk.Usage
		}
		if chunk.Error != nil {
			name := chunk.Error.Type
			if name == "" {
				name = "error"
			}
			var code string
			if chunk.Error.Code != nil {
				code = strings.TrimSpace(fmt.Sprint(chunk.Error.Code))
			}
			return "", served, &modelError{name: name, code: code, msg: excerpt(chunk.Error.Message, 300)}
		}
		if served == "" {
			served = chunk.Model
		}
		if len(chunk.Choices) > 0 {
			if text.Len()+len(chunk.Choices[0].Delta.Content) > maxAnswer {
				return "", served, errors.New("the answer was too long")
			}
			text.WriteString(chunk.Choices[0].Delta.Content)
		}
	}
	if err := sc.Err(); err != nil {
		return "", served, err
	}
	return text.String(), served, nil
}

func (c *httpLLM) ollamaModels(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	var res struct {
		Models []struct {
			Name    string `json:"name"`
			Details struct {
				ParameterSize string `json:"parameter_size"`
			} `json:"details"`
		} `json:"models"`
	}
	if err := c.call(ctx, p, http.MethodGet, "/api/tags", nil, &res); err != nil {
		return nil, err
	}
	out := make([]AIModel, 0, len(res.Models))
	for _, m := range res.Models {
		name := m.Name
		if m.Details.ParameterSize != "" {
			name += " (" + m.Details.ParameterSize + ")"
		}
		out = append(out, AIModel{ID: m.Name, Name: name, Free: true})
	}
	sortModels(out)
	return out, nil
}

// Ollama's context window, in tokens, sized to the prompt: about three
// characters a token, room to answer, within what local models take.
const (
	ollamaMinCtx = 8192
	ollamaMaxCtx = 65536
	ollamaAnswer = 2048
)

func ollamaContext(chars int) int {
	n := chars/3 + ollamaAnswer
	n = (n + 4095) / 4096 * 4096
	return min(max(n, ollamaMinCtx), ollamaMaxCtx)
}

func (c *httpLLM) ollamaComplete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, error) {
	body := map[string]any{
		"model": model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": prompt},
		},
		"stream":  false,
		"format":  schema,
		"options": map[string]any{"temperature": 0, "num_ctx": ollamaContext(len(system) + len(prompt))},
	}
	var res struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Error           string `json:"error"`
		PromptEvalCount int64  `json:"prompt_eval_count"`
		EvalCount       int64  `json:"eval_count"`
	}
	if err := c.call(ctx, p, http.MethodPost, "/api/chat", body, &res); err != nil {
		return nil, err
	}
	usageSinkOf(ctx).addTokens(res.PromptEvalCount, res.EvalCount)
	if res.Error != "" {
		return nil, &modelError{name: "ollama", msg: excerpt(res.Error, 300)}
	}
	if strings.TrimSpace(res.Message.Content) == "" {
		return nil, errors.New("the model gave no answer")
	}
	return extractAnswerJSON(ctx, res.Message.Content)
}

// extractJSON finds the JSON object in a reply that may wrap it in prose or
// a code fence.
func extractJSON(s string) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") && json.Valid([]byte(trimmed)) {
		return json.RawMessage(trimmed), nil
	}
	if raw, ok := extractFencedJSON(s); ok {
		return raw, nil
	}
	if raw, ok := extractTopLevelJSONObject(s); ok {
		return raw, nil
	}
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return nil, errors.New("the model's answer wasn't JSON")
	}
	return nil, errors.New("the model's answer wasn't valid JSON")
}

// extractFencedJSON returns the last fenced code block whose content is a valid
// JSON object.
func extractFencedJSON(s string) (json.RawMessage, bool) {
	var last json.RawMessage
	for rest := s; ; {
		i := strings.Index(rest, "```")
		if i < 0 {
			break
		}
		body := rest[i+3:]
		end := strings.Index(body, "```")
		if end < 0 {
			break
		}
		block := body[:end]
		rest = body[end+3:]
		if nl := strings.IndexByte(block, '\n'); nl >= 0 {
			first := strings.TrimSpace(block[:nl])
			if first == "" || !strings.HasPrefix(first, "{") {
				block = block[nl+1:]
			}
		} else {
			block = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(block), "json"))
		}
		block = strings.TrimSpace(block)
		if strings.HasPrefix(block, "{") && strings.HasSuffix(block, "}") && json.Valid([]byte(block)) {
			last = json.RawMessage(block)
		}
	}
	return last, len(last) > 0
}

// extractTopLevelJSONObject scans top-level balanced {...} spans (respecting
// JSON strings and escapes) and returns the last valid JSON object. An unclosed
// outer object never reaches depth 0, leaving truncated JSON for salvageFindings.
func extractTopLevelJSONObject(s string) (json.RawMessage, bool) {
	var last json.RawMessage
	depth := 0
	start := -1
	inStr := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if depth == 0 {
			if c == '{' {
				start = i
				depth = 1
				inStr, esc = false, false
			}
			continue
		}
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				cand := json.RawMessage(s[start : i+1])
				if json.Valid(cand) {
					last = cand
				}
				start = -1
			}
		}
	}
	return last, len(last) > 0
}

// sortModels puts free models first, then by name.
func sortModels(ms []AIModel) {
	slices.SortFunc(ms, func(a, b AIModel) int {
		if a.Free != b.Free {
			if a.Free {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
}

// defaultMaxTokens caps an answer when its caller named no cap: every call
// here asks for a small JSON object (a title, a verdict, a few findings),
// reasoning included, so 8k is several times what a good answer takes.
const defaultMaxTokens = 8192

type maxTokensKey struct{}

// withMaxTokens sets the cap for gateway calls made with ctx, for answers
// that run longer than the default (review findings, verdicts).
func withMaxTokens(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, maxTokensKey{}, n)
}

func maxTokensOf(ctx context.Context) int {
	if n, _ := ctx.Value(maxTokensKey{}).(int); n > 0 {
		return n
	}
	return defaultMaxTokens
}

// salvageKey asks the completion paths to keep the findings a cut-off
// answer finished (WP-1421): the review call sets it, nothing else does.
type salvageKey struct{}

// salvageNote is what the call's last answer left behind: whether it was
// salvaged and how many findings it held. The review reads it after the call.
type salvageNote struct {
	mu       sync.Mutex
	answers  int
	findings int
}

// withSalvage returns ctx with salvage on, and the note it fills.
func withSalvage(ctx context.Context) (context.Context, *salvageNote) {
	n := &salvageNote{}
	return context.WithValue(ctx, salvageKey{}, n), n
}

// extractAnswerJSON is extractJSON, and when ctx asks for salvage, falls
// back to the findings a cut-off answer finished.
func extractAnswerJSON(ctx context.Context, s string) (json.RawMessage, error) {
	n, _ := ctx.Value(salvageKey{}).(*salvageNote)
	raw, err := extractJSON(s)
	if n == nil {
		return raw, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.answers, n.findings = 0, 0
	if err == nil {
		return raw, nil
	}
	saved, count, ok := salvageFindings(s)
	if !ok {
		return nil, err
	}
	n.answers, n.findings = 1, count
	return saved, nil
}

// salvageFindings takes an answer cut off inside its JSON, {"findings":[{…},
// {…},{… cut, or cut after the array closed, and returns valid JSON holding
// the findings it finished, with how many. It is not ok for any other
// shape (a kept element that is not an object; a scalar in the dropped tail
// past the last whole object is dropped with it), and for a cut
// inside the first finding (no findings is not a salvage). It reads strings with their
// escapes and keeps a stack of open brackets, so a brace or quote inside a
// string is text. Callers use it only on an answer extractJSON rejected.
func salvageFindings(s string) (json.RawMessage, int, bool) {
	from := 0
	for try := 0; try < 5; try++ {
		i := strings.Index(s[from:], "{")
		if i < 0 {
			return nil, 0, false
		}
		start := from + i
		if raw, n, ok := salvageFrom(s[start:]); ok {
			return raw, n, true
		}
		from = start + 1
	}
	return nil, 0, false
}

func salvageFrom(s string) (json.RawMessage, int, bool) {
	var (
		stack    []byte
		inStr    bool
		esc      bool
		strStart int
		lastKey  string
		keyReady bool
		arrStart = -1
		lastEnd  = -1
		count    int
		closed   bool
	)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
				if len(stack) == 1 && stack[0] == '{' && arrStart < 0 {
					if k, err := strconv.Unquote(s[strStart : i+1]); err == nil {
						lastKey, keyReady = k, true
					}
				}
			}
			continue
		}
		switch c {
		case '"':
			inStr, strStart = true, i
			keyReady = false
		case ':':
			if !keyReady || len(stack) != 1 {
				lastKey = ""
			}
			keyReady = false
		case '{', '[':
			if c == '[' && len(stack) == 1 && stack[0] == '{' && lastKey == "findings" && arrStart < 0 {
				arrStart = i + 1
			}
			stack = append(stack, c)
		case '}', ']':
			if len(stack) == 0 || (c == '}') != (stack[len(stack)-1] == '{') {
				return nil, 0, false
			}
			stack = stack[:len(stack)-1]
			if arrStart >= 0 && !closed && len(stack) == 2 {
				if c != '}' {
					return nil, 0, false
				}
				lastEnd = i + 1
				count++
			}
			if arrStart >= 0 && len(stack) == 1 {
				closed = true
			}
			if len(stack) == 0 {
				return nil, 0, false
			}
		}
	}
	if arrStart < 0 || lastEnd < 0 || (len(stack) < 2 && !closed) {
		return nil, 0, false
	}
	raw := json.RawMessage(`{"findings":[` + s[arrStart:lastEnd] + `]}`)
	if !json.Valid(raw) {
		return nil, 0, false
	}
	var doc struct {
		Findings []json.RawMessage `json:"findings"`
	}
	if json.Unmarshal(raw, &doc) != nil || len(doc.Findings) != count {
		return nil, 0, false
	}
	for _, f := range doc.Findings {
		if len(f) == 0 || f[0] != '{' {
			return nil, 0, false
		}
	}
	return raw, count, true
}
