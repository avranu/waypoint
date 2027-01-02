package qwenclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// MinThinkingMaxTokens is the floor enforced on max_tokens whenever
	// ReasoningEffort != "none", preventing reasoning tokens from exhausting
	// the budget before structured JSON is emitted.
	MinThinkingMaxTokens = 4096

	defaultNonThinkingMaxTokens = 2048
	maxCompletionResponseBytes  = 16 * 1024 * 1024
)

// ReasoningEffort constrains Basalt's reasoning_effort parameter to the exact
// set supported by Basalt-Ampere / Qwen4.
type ReasoningEffort string

const (
	ReasoningNone  ReasoningEffort = "none"
	ReasoningLow   ReasoningEffort = "low"
	ReasoningHigh  ReasoningEffort = "high"
	ReasoningXHigh ReasoningEffort = "xhigh"
)

// Valid reports whether r is one of the four Basalt-supported reasoning efforts.
func (r ReasoningEffort) Valid() bool {
	switch r {
	case ReasoningNone, ReasoningLow, ReasoningHigh, ReasoningXHigh:
		return true
	default:
		return false
	}
}

var (
	// ErrInvalidReasoningEffort indicates an unsupported reasoning_effort value.
	ErrInvalidReasoningEffort = errors.New("qwenclient: invalid reasoning_effort (allowed: none, low, high, xhigh)")
	// ErrTruncated indicates the completion did not finish with finish_reason="stop".
	ErrTruncated = errors.New("qwenclient: completion truncated")
	// ErrEmptyResponse indicates the server returned no choices or empty JSON content.
	ErrEmptyResponse = errors.New("qwenclient: empty completion response")
	// ErrInvalidJSON indicates the completion content could not be unmarshaled into the target type.
	ErrInvalidJSON = errors.New("qwenclient: invalid JSON completion")
)

// TruncatedError is a typed error wrapping ErrTruncated with finish metadata.
type TruncatedError struct {
	FinishReason     string
	CompletionTokens int
	ReasoningTokens  int
	MaxTokens        int
}

func (e *TruncatedError) Error() string {
	return fmt.Sprintf(
		"%s: finish_reason=%q completion_tokens=%d reasoning_tokens=%d max_tokens=%d",
		ErrTruncated.Error(), e.FinishReason, e.CompletionTokens, e.ReasoningTokens, e.MaxTokens,
	)
}

func (e *TruncatedError) Unwrap() error { return ErrTruncated }

// APIError captures a non-2xx HTTP response from the local Basalt server.
type APIError struct {
	StatusCode int
	Endpoint   string
	Body       string
}

func (e *APIError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("qwenclient: %s returned HTTP %d", e.Endpoint, e.StatusCode)
	}
	return fmt.Sprintf("qwenclient: %s returned HTTP %d: %s", e.Endpoint, e.StatusCode, e.Body)
}

// Message is a single OpenAI-compatible chat message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Float64 returns a pointer to v for optional float64 fields such as Temperature.
func Float64(v float64) *float64 { return &v }

// JSONRequest configures a structured JSON completion call.
// SystemPrompt is always emitted first as an immutable prefix to maximize
// Basalt's KV-cache prefix reuse across calls.
type JSONRequest struct {
	SystemPrompt    string
	UserPrompt      string
	ExtraMessages   []Message
	ReasoningEffort ReasoningEffort
	Temperature     *float64
	MaxTokens       int
	SchemaName      string
	JSONSchema      any
	Model           string
}

// CallTelemetry records token accounting, KV-cache reuse, and decode speed
// for a single completion call.
type CallTelemetry struct {
	WallTime         time.Duration
	PromptTokens     int
	CachedTokens     int
	CacheHitRatio    float64
	CompletionTokens int
	ReasoningTokens  int
	DecodeTokPerSec  float64
	PromptMs         float64
	PredictedMs      float64
	FinishReason     string
	Model            string
	RequestID        string
}

// JSONResponse holds the decoded structured output alongside raw text,
// reasoning trace, and telemetry.
type JSONResponse[T any] struct {
	Value            T
	RawContent       string
	ReasoningContent string
	Telemetry        CallTelemetry
}

// Client talks directly to a local Basalt/OpenAI-compatible Qwen4 server.
type Client struct {
	cfg        ResolvedConfig
	httpClient *http.Client
}

// New creates a new Qwen4 Client using ResolveConfig(cfg).
func New(cfg Config) (*Client, error) {
	resolved, err := ResolveConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Client{
		cfg:        resolved,
		httpClient: buildHTTPClient(cfg.HTTPClient),
	}, nil
}

// Config returns the resolved endpoint and timeout configuration.
func (c *Client) Config() ResolvedConfig { return c.cfg }

type chatCompletionRequest struct {
	Model           string         `json:"model"`
	Messages        []Message      `json:"messages"`
	ReasoningEffort string         `json:"reasoning_effort"`
	Temperature     float64        `json:"temperature"`
	MaxTokens       int            `json:"max_tokens"`
	ResponseFormat  responseFormat `json:"response_format"`
}

type responseFormat struct {
	Type       string            `json:"type"`
	JSONSchema *jsonSchemaFormat `json:"json_schema,omitempty"`
}

type jsonSchemaFormat struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

type chatCompletionResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		TotalTokens         int `json:"total_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
	Timings *struct {
		CacheN             int     `json:"cache_n"`
		PromptMs           float64 `json:"prompt_ms"`
		PredictedMs        float64 `json:"predicted_ms"`
		PredictedPerSecond float64 `json:"predicted_per_second"`
	} `json:"timings"`
}

// CompleteJSON sends a structured JSON chat completion to <baseURL>/chat/completions,
// enforces KV-cache prefix hygiene and thinking token floors, fails closed on
// non-"stop" finish reasons, and strictly decodes the response into T.
func CompleteJSON[T any](ctx context.Context, client *Client, req JSONRequest) (out JSONResponse[T], err error) {
	if client == nil {
		return out, fmt.Errorf("%w: client must not be nil", ErrInvalidConfig)
	}

	effort := req.ReasoningEffort
	if effort == "" {
		effort = ReasoningNone
	}
	if !effort.Valid() {
		return out, fmt.Errorf("%w: got %q", ErrInvalidReasoningEffort, req.ReasoningEffort)
	}

	messages := buildMessages(req)
	if len(messages) == 0 {
		return out, fmt.Errorf("%w: at least one prompt message is required", ErrInvalidConfig)
	}

	maxTokens := req.MaxTokens
	if effort != ReasoningNone {
		if maxTokens < MinThinkingMaxTokens {
			maxTokens = MinThinkingMaxTokens
		}
	} else if maxTokens <= 0 {
		maxTokens = defaultNonThinkingMaxTokens
	}

	temp := 0.0
	if req.Temperature != nil {
		temp = *req.Temperature
	}

	respFmt, err := buildResponseFormat(req.SchemaName, req.JSONSchema)
	if err != nil {
		return out, err
	}

	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = client.cfg.Model
	}

	payload := chatCompletionRequest{
		Model:           model,
		Messages:        messages,
		ReasoningEffort: string(effort),
		Temperature:     temp,
		MaxTokens:       maxTokens,
		ResponseFormat:  respFmt,
	}

	reqBody, err := json.Marshal(payload)
	if err != nil {
		return out, fmt.Errorf("qwenclient: marshal request: %w", err)
	}

	callCtx, cancel := withDefaultTimeout(ctx, client.cfg.CompletionTimeout)
	defer cancel()

	start := time.Now()
	httpReq, err := client.newRequest(callCtx, http.MethodPost, client.cfg.BaseURL+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		return out, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	httpResp, err := client.httpClient.Do(httpReq)
	if err != nil {
		out.Telemetry.WallTime = time.Since(start)
		return out, fmt.Errorf("qwenclient: chat completions request: %w", err)
	}
	defer func() {
		if closeErr := httpResp.Body.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("qwenclient: close completion body: %w", closeErr)
		}
	}()

	rawBody, readErr := io.ReadAll(io.LimitReader(httpResp.Body, maxCompletionResponseBytes))
	wallTime := time.Since(start)
	out.Telemetry.WallTime = wallTime
	if readErr != nil {
		return out, fmt.Errorf("qwenclient: read completion body: %w", readErr)
	}

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return out, &APIError{
			StatusCode: httpResp.StatusCode,
			Endpoint:   "/chat/completions",
			Body:       truncateForError(string(rawBody)),
		}
	}

	var parsed chatCompletionResponse
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return out, fmt.Errorf("%w: decode envelope: %v", ErrInvalidJSON, err)
	}
	if len(parsed.Choices) == 0 {
		return out, ErrEmptyResponse
	}

	choice := parsed.Choices[0]
	out.RawContent = choice.Message.Content
	out.ReasoningContent = choice.Message.ReasoningContent
	out.Telemetry = buildCallTelemetry(parsed, choice.FinishReason, model, wallTime)

	// Fail closed on any non-"stop" finish reason (e.g., "length", "content_filter").
	if choice.FinishReason != "stop" {
		return out, &TruncatedError{
			FinishReason:     choice.FinishReason,
			CompletionTokens: out.Telemetry.CompletionTokens,
			ReasoningTokens:  out.Telemetry.ReasoningTokens,
			MaxTokens:        maxTokens,
		}
	}

	cleanContent := stripMarkdownCodeFence(choice.Message.Content)
	if cleanContent == "" {
		return out, ErrEmptyResponse
	}
	if strings.EqualFold(strings.TrimSpace(cleanContent), "null") {
		return out, fmt.Errorf("%w: completion content was JSON null", ErrEmptyResponse)
	}

	var decoded T
	if err := json.Unmarshal([]byte(cleanContent), &decoded); err != nil {
		return out, fmt.Errorf("%w: %v", ErrInvalidJSON, err)
	}
	out.Value = decoded
	return out, nil
}

func buildMessages(req JSONRequest) []Message {
	msgs := make([]Message, 0, len(req.ExtraMessages)+2)
	if req.SystemPrompt != "" {
		msgs = append(msgs, Message{
			Role:    "system",
			Content: req.SystemPrompt,
		})
	}
	for _, m := range req.ExtraMessages {
		if m.Role == "" && m.Content == "" {
			continue
		}
		msgs = append(msgs, m)
	}
	if req.UserPrompt != "" {
		msgs = append(msgs, Message{
			Role:    "user",
			Content: req.UserPrompt,
		})
	}
	return msgs
}

func buildResponseFormat(schemaName string, schema any) (responseFormat, error) {
	if schema == nil {
		return responseFormat{Type: "json_object"}, nil
	}

	var rawSchema json.RawMessage
	switch s := schema.(type) {
	case json.RawMessage:
		trimmed := bytes.TrimSpace(s)
		if len(trimmed) == 0 {
			return responseFormat{Type: "json_object"}, nil
		}
		if !json.Valid(trimmed) {
			return responseFormat{}, fmt.Errorf("%w: JSONSchema is not valid JSON", ErrInvalidConfig)
		}
		rawSchema = trimmed
	case []byte:
		trimmed := bytes.TrimSpace(s)
		if len(trimmed) == 0 {
			return responseFormat{Type: "json_object"}, nil
		}
		if !json.Valid(trimmed) {
			return responseFormat{}, fmt.Errorf("%w: JSONSchema bytes are not valid JSON", ErrInvalidConfig)
		}
		rawSchema = json.RawMessage(trimmed)
	case string:
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return responseFormat{Type: "json_object"}, nil
		}
		if !json.Valid([]byte(trimmed)) {
			return responseFormat{}, fmt.Errorf("%w: JSONSchema string is not valid JSON", ErrInvalidConfig)
		}
		rawSchema = json.RawMessage(trimmed)
	default:
		encoded, err := json.Marshal(s)
		if err != nil {
			return responseFormat{}, fmt.Errorf("%w: marshal JSONSchema: %v", ErrInvalidConfig, err)
		}
		rawSchema = encoded
	}

	name := strings.TrimSpace(schemaName)
	if name == "" {
		name = "structured_response"
	}
	return responseFormat{
		Type: "json_schema",
		JSONSchema: &jsonSchemaFormat{
			Name:   name,
			Strict: true,
			Schema: rawSchema,
		},
	}, nil
}

func buildCallTelemetry(parsed chatCompletionResponse, finishReason, requestedModel string, wallTime time.Duration) CallTelemetry {
	promptTokens := parsed.Usage.PromptTokens
	completionTokens := parsed.Usage.CompletionTokens

	cachedTokens := 0
	if parsed.Usage.PromptTokensDetails != nil {
		cachedTokens = parsed.Usage.PromptTokensDetails.CachedTokens
	}
	if cachedTokens == 0 && parsed.Timings != nil && parsed.Timings.CacheN > 0 {
		cachedTokens = parsed.Timings.CacheN
	}

	reasoningTokens := 0
	if parsed.Usage.CompletionTokensDetails != nil {
		reasoningTokens = parsed.Usage.CompletionTokensDetails.ReasoningTokens
	}

	cacheHitRatio := 0.0
	if promptTokens > 0 && cachedTokens > 0 {
		cacheHitRatio = float64(cachedTokens) / float64(promptTokens)
		if cacheHitRatio > 1 {
			cacheHitRatio = 1
		}
	}

	decodeTokPerSec := 0.0
	var promptMs, predictedMs float64
	if parsed.Timings != nil {
		promptMs = parsed.Timings.PromptMs
		predictedMs = parsed.Timings.PredictedMs
		if parsed.Timings.PredictedPerSecond > 0 {
			decodeTokPerSec = parsed.Timings.PredictedPerSecond
		}
	}
	if decodeTokPerSec == 0 && completionTokens > 0 && wallTime > 0 {
		decodeTokPerSec = float64(completionTokens) / wallTime.Seconds()
	}

	model := strings.TrimSpace(parsed.Model)
	if model == "" {
		model = requestedModel
	}

	return CallTelemetry{
		WallTime:         wallTime,
		PromptTokens:     promptTokens,
		CachedTokens:     cachedTokens,
		CacheHitRatio:    cacheHitRatio,
		CompletionTokens: completionTokens,
		ReasoningTokens:  reasoningTokens,
		DecodeTokPerSec:  decodeTokPerSec,
		PromptMs:         promptMs,
		PredictedMs:      predictedMs,
		FinishReason:     finishReason,
		Model:            model,
		RequestID:        parsed.ID,
	}
}

// stripMarkdownCodeFence removes an outer ```json ... ``` or ``` ... ``` fence
// if a fallback OpenAI-compatible server wrapped JSON output in markdown.
func stripMarkdownCodeFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	nl := strings.IndexByte(trimmed, '\n')
	if nl == -1 {
		return trimmed
	}
	body := trimmed[nl+1:]
	if end := strings.LastIndex(body, "```"); end != -1 {
		body = body[:end]
	}
	return strings.TrimSpace(body)
}

func (c *Client) newRequest(ctx context.Context, method, targetURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, fmt.Errorf("qwenclient: build request: %w", err)
	}
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	return req, nil
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= d {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func truncateForError(s string) string {
	const limit = 512
	s = strings.TrimSpace(s)
	if len(s) <= limit {
		return s
	}
	return s[:limit] + "...(truncated)"
}
