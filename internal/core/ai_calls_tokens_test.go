package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

const tokenAnswer = `{"points": 3, "confidence": "high", "reason": "small"}`

// tokenEnv sets up a real HTTP LLM client and one provider of kind at srv, and returns a one-model chain.
func tokenEnv(t *testing.T, kind, base string) (*env, []ChainModel) {
	t.Helper()
	e := newEnv(t)
	e.s.LLM = &httpLLM{http: EgressPolicy{AllowLoopback: true}.Client(10 * time.Second)}
	name := "tokens " + kind
	p, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	return e, []ChainModel{{ProviderID: p.ID, Model: "m"}}
}

// callTokens runs the chain and returns the one ai_calls row's tokens, and what the caller's sink saw.
func callTokens(t *testing.T, e *env, chain []ChainModel) (in, out, sinkIn, sinkOut int64) {
	t.Helper()
	ctx, sink := withUsageSink(e.ctx)
	var res map[string]any
	if _, _, err := e.s.runChain(ctx, chain, estimateSystem, "prompt", estimateSchema, &res, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT tokens_in, tokens_out FROM ai_calls ORDER BY id DESC LIMIT 1`).Scan(&in, &out); err != nil {
		t.Fatal(err)
	}
	sinkIn, sinkOut = sink.tokens()
	return
}

func sse(w http.ResponseWriter, lines ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, l := range lines {
		w.Write([]byte("data: " + l + "\n\n"))
	}
}

func streamChunks(content string) []string {
	b, _ := json.Marshal(content)
	return []string{`{"model":"m","choices":[{"delta":{"content":` + string(b) + `}}]}`}
}

func TestAICallTokensStreamingOpenAI(t *testing.T) {
	var sawOpts atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		so, _ := body["stream_options"].(map[string]any)
		sawOpts.Store(so["include_usage"] == true)
		lines := streamChunks(tokenAnswer)
		// The usage arrives in a last chunk with no choices; an earlier chunk's running total must not add up.
		lines = append(lines, `{"model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
			`{"model":"m","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":34}}`, `[DONE]`)
		sse(w, lines...)
	}))
	defer srv.Close()
	e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
	in, out, sin, sout := callTokens(t, e, chain)
	if !sawOpts.Load() {
		t.Error("the request did not ask for stream_options.include_usage")
	}
	if in != 120 || out != 34 {
		t.Errorf("ai_calls tokens = %d in, %d out; want 120, 34", in, out)
	}
	if sin != 120 || sout != 34 {
		t.Errorf("the caller's sink saw %d in, %d out; want 120, 34", sin, sout)
	}
}

func TestAICallTokensStreamRejectsStreamOptions(t *testing.T) {
	var requests, withOpts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["stream_options"]; ok {
			withOpts.Add(1)
			w.WriteHeader(400)
			w.Write([]byte(`{"error":{"message":"unknown parameter: stream_options"}}`))
			return
		}
		if rf := body["response_format"].(map[string]any); rf["type"] != "json_schema" {
			t.Errorf("response_format was downgraded to %v though only stream_options was refused", rf["type"])
		}
		sse(w, append(streamChunks(tokenAnswer), `[DONE]`)...)
	}))
	defer srv.Close()
	e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
	callTokens(t, e, chain)
	if requests.Load() != 2 || withOpts.Load() != 1 {
		t.Errorf("%d requests, %d with stream_options; want 2, 1", requests.Load(), withOpts.Load())
	}
	// The refusal is remembered: the next call goes straight without it.
	callTokens(t, e, chain)
	if requests.Load() != 3 || withOpts.Load() != 1 {
		t.Errorf("after the second call: %d requests, %d with stream_options; want 3, 1", requests.Load(), withOpts.Load())
	}
}

// A provider that refuses both the schema and stream_options is walked down both, in two retries.
func TestAICallTokensStreamRejectsSchemaAndStreamOptions(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		_, opts := body["stream_options"]
		if rf := body["response_format"].(map[string]any); rf["type"] == "json_schema" || opts {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"bad request"}`))
			return
		}
		sse(w, append(streamChunks(tokenAnswer), `[DONE]`)...)
	}))
	defer srv.Close()
	e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
	callTokens(t, e, chain)
	if requests.Load() != 3 {
		t.Errorf("%d requests, want 3", requests.Load())
	}
}

// The existing schema fallback is unchanged when the provider takes stream_options.
func TestAICallTokensStreamKeepsSchemaFallback(t *testing.T) {
	var requests, withOpts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["stream_options"]; ok {
			withOpts.Add(1)
		}
		if rf := body["response_format"].(map[string]any); rf["type"] == "json_schema" {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"response_format json_schema unsupported"}`))
			return
		}
		sse(w, append(streamChunks(tokenAnswer), `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":5}}`, `[DONE]`)...)
	}))
	defer srv.Close()
	e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
	in, out, _, _ := callTokens(t, e, chain)
	if requests.Load() != 2 || withOpts.Load() != 2 || in != 7 || out != 5 {
		t.Errorf("%d requests (%d with stream_options), tokens %d/%d; want 2 (2), 7/5", requests.Load(), withOpts.Load(), in, out)
	}
}

func TestAICallTokensNonStreamingOpenAI(t *testing.T) {
	for name, usage := range map[string]string{
		"chat":      `{"prompt_tokens":41,"completion_tokens":9,"total_tokens":50}`,
		"responses": `{"input_tokens":41,"output_tokens":9}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := json.Marshal(tokenAnswer)
				w.Write([]byte(`{"model":"m","choices":[{"message":{"content":` + string(b) + `}}],"usage":` + usage + `}`))
			}))
			defer srv.Close()
			e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
			in, out, _, _ := callTokens(t, e, chain)
			if in != 41 || out != 9 {
				t.Errorf("tokens = %d in, %d out; want 41, 9", in, out)
			}
		})
	}
}

func TestAICallTokensNoUsageIsZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, append(streamChunks(tokenAnswer), `[DONE]`)...)
	}))
	defer srv.Close()
	e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
	if in, out, _, _ := callTokens(t, e, chain); in != 0 || out != 0 {
		t.Errorf("tokens = %d, %d; want 0, 0", in, out)
	}
}

func TestAICallTokensOllama(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := json.Marshal(tokenAnswer)
		w.Write([]byte(`{"model":"m","message":{"role":"assistant","content":` + string(b) + `},"done":true,"prompt_eval_count":88,"eval_count":21}`))
	}))
	defer srv.Close()
	e, chain := tokenEnv(t, "ollama", srv.URL)
	if in, out, _, _ := callTokens(t, e, chain); in != 88 || out != 21 {
		t.Errorf("tokens = %d in, %d out; want 88, 21", in, out)
	}
}

func TestAICallTokensOpencode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/session":
			w.Write([]byte(`{"id":"ses_1","permission":[{"permission":"*","pattern":"*","action":"ask"}]}`))
		case r.Method == "GET" && r.URL.Path == "/permission":
			w.Write([]byte(`[]`))
		case r.Method == "POST" && r.URL.Path == "/session/ses_1/message":
			w.Write([]byte(`{"info":{"structured":` + tokenAnswer + `,"tokens":{"input":50,"output":10,"reasoning":5,"cache":{"read":30,"write":0}}},"parts":[]}`))
		default:
			w.WriteHeader(200)
			w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	e, chain := tokenEnv(t, "opencode", srv.URL)
	chain[0].Model = "prov/m"
	if in, out, _, _ := callTokens(t, e, chain); in != 80 || out != 15 {
		t.Errorf("tokens = %d in, %d out; want 80, 15", in, out)
	}
}

func TestUsageSinkTokens(t *testing.T) {
	var nilSink *usageSink
	nilSink.addTokens(5, 5)
	if in, out := nilSink.tokens(); in != 0 || out != 0 {
		t.Errorf("nil sink = %d, %d", in, out)
	}
	_, sink := withUsageSink(context.Background())
	sink.addTokens(10, -4)
	sink.addTokens(0, 7)
	sink.addTokens(5, 0)
	if in, out := sink.tokens(); in != 15 || out != 7 {
		t.Errorf("sink = %d, %d; want 15, 7", in, out)
	}
}

func TestAICallTokensStreamRejectsIncludeUsageCaseInsensitive(t *testing.T) {
	for name, errBody := range map[string]string{
		"include_usage":  `{"error":{"message":"Unsupported parameter: include_usage"}}`,
		"STREAM_OPTIONS": `{"error":{"message":"Invalid field: STREAM_OPTIONS"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			var requests, withOpts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var body map[string]any
				json.NewDecoder(r.Body).Decode(&body)
				if _, ok := body["stream_options"]; ok {
					withOpts.Add(1)
					w.WriteHeader(http.StatusBadRequest)
					w.Write([]byte(errBody))
					return
				}
				if rf := body["response_format"].(map[string]any); rf["type"] != "json_schema" {
					t.Errorf("response_format was downgraded to %v though only stream_options/include_usage was refused", rf["type"])
				}
				sse(w, append(streamChunks(tokenAnswer), `[DONE]`)...)
			}))
			defer srv.Close()
			e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
			callTokens(t, e, chain)
			if requests.Load() != 2 || withOpts.Load() != 1 {
				t.Errorf("%d requests, %d with stream_options; want 2, 1", requests.Load(), withOpts.Load())
			}
		})
	}
}

func TestAICallTokensNoStreamUsagePerModel(t *testing.T) {
	var modelAWithOpts, modelBWithOpts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		model, _ := body["model"].(string)
		_, hasOpts := body["stream_options"]
		if model == "model-a" {
			if hasOpts {
				modelAWithOpts.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":{"message":"Unsupported parameter: include_usage"}}`))
				return
			}
			sse(w, append(streamChunks(tokenAnswer), `[DONE]`)...)
			return
		}
		if hasOpts {
			modelBWithOpts.Add(1)
		}
		sse(w, append(streamChunks(tokenAnswer),
			`{"model":"model-b","choices":[],"usage":{"prompt_tokens":90,"completion_tokens":15}}`,
			`[DONE]`)...)
	}))
	defer srv.Close()
	e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
	chainA := []ChainModel{{ProviderID: chain[0].ProviderID, Model: "model-a"}}
	chainB := []ChainModel{{ProviderID: chain[0].ProviderID, Model: "model-b"}}

	callTokens(t, e, chainA)
	callTokens(t, e, chainA)
	if modelAWithOpts.Load() != 1 {
		t.Errorf("model-a sent stream_options %d times, want 1 (cached after refusal)", modelAWithOpts.Load())
	}

	in, out, sin, sout := callTokens(t, e, chainB)
	if modelBWithOpts.Load() != 1 {
		t.Errorf("model-b sent stream_options %d times, want 1 (must not inherit model-a refusal)", modelBWithOpts.Load())
	}
	if in != 90 || out != 15 || sin != 90 || sout != 15 {
		t.Errorf("model-b tokens = ai_calls(%d,%d) sink(%d,%d); want 90, 15", in, out, sin, sout)
	}
}

func TestAICallTokensStreamTrailingEmptyUsagePreserved(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lines := append(streamChunks(tokenAnswer),
			`{"model":"m","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":34}}`,
			`{"model":"m","choices":[],"usage":{}}`,
			`{"model":"m","choices":[],"usage":{"prompt_tokens":0,"completion_tokens":0}}`,
			`[DONE]`,
		)
		sse(w, lines...)
	}))
	defer srv.Close()
	e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
	in, out, sin, sout := callTokens(t, e, chain)
	if in != 120 || out != 34 || sin != 120 || sout != 34 {
		t.Errorf("tokens = ai_calls(%d,%d) sink(%d,%d); want 120, 34", in, out, sin, sout)
	}
}

func TestCompleteWithToolsTokens(t *testing.T) {
	var turns atomic.Int32
	var sawOptsTurn1, sawOptsTurn2 atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		so, _ := body["stream_options"].(map[string]any)
		hasOpts := so["include_usage"] == true
		if turns.Add(1) == 1 {
			sawOptsTurn1.Store(hasOpts)
			sse(w,
				`{"model":"m","choices":[{"delta":{"tool_calls":[{"index":0,"id":"tc1","function":{"name":"lookup","arguments":"{}"}}]}}]}`,
				`{"model":"m","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20}}`,
				`{"model":"m","choices":[],"usage":{}}`,
				`[DONE]`,
			)
			return
		}
		sawOptsTurn2.Store(hasOpts)
		b, _ := json.Marshal(tokenAnswer)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"model":"m","choices":[{"message":{"content":` + string(b) + `}}],"usage":{"prompt_tokens":150,"completion_tokens":30}}`))
	}))
	defer srv.Close()

	e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
	ctx := withLLMTools(e.ctx, &llmToolConfig{
		tools: []ToolDef{{Name: "lookup", Description: "lookup", Parameters: map[string]any{"type": "object"}}},
		exec:  func(context.Context, string, json.RawMessage) string { return "ok" },
	})
	ctx, sink := withUsageSink(ctx)
	var res map[string]any
	if _, _, err := e.s.runChain(ctx, chain, estimateSystem, "prompt", estimateSchema, &res, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if !sawOptsTurn1.Load() || !sawOptsTurn2.Load() {
		t.Errorf("stream_options.include_usage: turn1=%v turn2=%v; want true, true", sawOptsTurn1.Load(), sawOptsTurn2.Load())
	}
	var in, out int64
	if err := e.s.db.R.QueryRowContext(e.ctx, `SELECT tokens_in, tokens_out FROM ai_calls ORDER BY id DESC LIMIT 1`).Scan(&in, &out); err != nil {
		t.Fatal(err)
	}
	sin, sout := sink.tokens()
	if in != 250 || out != 50 {
		t.Errorf("ai_calls tokens = %d in, %d out; want 250, 50", in, out)
	}
	if sin != 250 || sout != 50 {
		t.Errorf("usageSink tokens = %d in, %d out; want 250, 50", sin, sout)
	}
}

func TestCompleteWithToolsRejectsIncludeUsage(t *testing.T) {
	var requests, withOpts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["stream_options"]; ok {
			withOpts.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"message":"Unsupported parameter: include_usage"}}`))
			return
		}
		if rf, _ := body["response_format"].(map[string]any); rf == nil || rf["type"] != "json_schema" {
			t.Errorf("response_format was dropped/downgraded to %v though only include_usage was refused", rf)
		}
		sse(w, append(streamChunks(tokenAnswer), `[DONE]`)...)
	}))
	defer srv.Close()

	e, chain := tokenEnv(t, "openai", srv.URL+"/v1")
	ctx := withLLMTools(e.ctx, &llmToolConfig{
		tools: []ToolDef{{Name: "lookup", Description: "lookup", Parameters: map[string]any{"type": "object"}}},
		exec:  func(context.Context, string, json.RawMessage) string { return "ok" },
	})
	var res map[string]any
	if _, _, err := e.s.runChain(ctx, chain, estimateSystem, "prompt", estimateSchema, &res, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 || withOpts.Load() != 1 {
		t.Errorf("first call: %d requests, %d with stream_options; want 2, 1", requests.Load(), withOpts.Load())
	}
	// Cached refusal skips stream_options on the next call for the same model.
	if _, _, err := e.s.runChain(ctx, chain, estimateSystem, "prompt", estimateSchema, &res, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 3 || withOpts.Load() != 1 {
		t.Errorf("second call: %d requests, %d with stream_options; want 3, 1", requests.Load(), withOpts.Load())
	}
}
