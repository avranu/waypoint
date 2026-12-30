package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/opencode"
)

func setupHelperGateway(t *testing.T, s *Service, url, apiKey string, exts []string) {
	t.Helper()
	s.LLM = &httpLLM{http: EgressPolicy{AllowLoopback: true}.Client(10 * time.Second)}
	if err := s.EnsureLLMGateway(t.Context(), GatewaySetup{
		BaseURL:    url,
		APIKey:     apiKey,
		Extensions: exts,
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}
}

// TestExhaustedClaudeKeepsHelpersWithServerGatewayProxyRunner proves that when
// Claude Code quota is exhausted and Waypoint server has a configured LLM
// gateway, an online runner advertising FeatureGatewayHelpers (with NO local
// opencode, NO local Claude, and NO FeatureOpenLLMs / local OPENLLMS_API_KEY)
// keeps audit helpers active instead of omitting them with "quota", claims the
// job without deferral, and receives CLI=GatewayCLI helpers (WP-2742).
func TestExhaustedClaudeKeepsHelpersWithServerGatewayProxyRunner(t *testing.T) {
	be := newBabysitEnv(t)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"}}]}`))
	}))
	defer gw.Close()
	setupHelperGateway(t, be.s, gw.URL, "olm_server_secret_key", GatewayExtensions)

	yes := true
	// runner1: has cursor only — NO claude, NO opencode, NO FeatureOpenLLMs.
	runner1, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "runner1",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "cursor", SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayAudit, FeatureGatewayHelpers},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Exhaust Claude quota (both seven_day 100% and auditSpent).
	week := be.clockNow().Add(48 * time.Hour)
	if _, err := be.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, span, percent, resets_at, session) VALUES (?, ?, 'seven_day', 100, ?, 's')`,
		be.admin.User.ID, be.clockNow().UnixMilli(), week.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	be.s.auditSpent.note(be.clockNow(), be.admin.User.ID, claudeCLI, "haiku")

	a, err := be.s.RequestAudit(be.ctx, be.admin, AuditInput{
		Project:      be.p.Key,
		Repo:         "me/app",
		Target:       "branch",
		Ref:          "feat-gw-helpers",
		Base:         "main",
		Instructions: "audit change",
		purpose:      AuditReview,
		chain:        []AgentModel{{CLI: "cursor", Model: "grok-4.7"}},
		owner:        be.admin.User.ID,
		helpers:      &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check goals"}}},
	})
	if err != nil {
		t.Fatalf("RequestAudit: %v", err)
	}
	be.s.Wait()

	got, err := be.s.GetAudit(be.ctx, be.admin, a.ID)
	if err != nil || got.JobID == nil {
		t.Fatalf("GetAudit = %+v, %v", got, err)
	}

	// 1. Queued job must NOT omit helpers.
	stored := agentJobForID(t, be.s, *got.JobID)
	if stored.Helpers == nil || stored.HelpersOmitted != "" {
		t.Fatalf("stored job helpers=%+v omitted=%q, want helpers kept via server gateway proxy", stored.Helpers, stored.HelpersOmitted)
	}

	// 2. runner1 claims the job and receives Helpers.CLI == GatewayCLI.
	zero := 0.0
	w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runner1.ID, Wait: &zero})
	if err != nil {
		t.Fatal(err)
	}
	if w.Job == nil || w.Job.ID != *got.JobID {
		t.Fatalf("runner1 poll = %+v, want job #%d", w.Job, *got.JobID)
	}
	claimed := agentJobOf(t, w.Job)
	if claimed.Helpers == nil || claimed.Helpers.CLI != GatewayCLI || claimed.Helpers.Model != opencode.OpenLLMsVerify ||
		claimed.Helpers.Weakest != reviewFloorBar || claimed.Helpers.JudgeWeakest != elevatedAuditBar || claimed.Helpers.FallbackCLI != "" {
		t.Fatalf("claimed helpers = %+v, want CLI=%q Model=%q Weakest=%q JudgeWeakest=%q",
			claimed.Helpers, GatewayCLI, opencode.OpenLLMsVerify, reviewFloorBar, elevatedAuditBar)
	}

	// 3. When Claude quota IS healthy on a runner with claude + FeatureGatewayHelpers
	//    (still no opencode / no FeatureOpenLLMs), helpers keep primary claude/haiku
	//    with FallbackCLI=GatewayCLI for seamless mid-run failover.
	be2 := newBabysitEnv(t)
	setupHelperGateway(t, be2.s, gw.URL, "olm_server_secret_key", GatewayExtensions)
	claudeGW, err := be2.s.RegisterRunner(be2.ctx, be2.admin, RunnerRegistration{
		Name:     "claude-gw-box",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayHelpers},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
	resolvedHealthy := be2.s.resolveAuditHelpersForRunner(be2.ctx, be2.admin.User.ID, claudeGW, base)
	if resolvedHealthy.CLI != claudeCLI || resolvedHealthy.FallbackCLI != GatewayCLI || resolvedHealthy.FallbackModel != opencode.OpenLLMsVerify {
		t.Fatalf("healthy claude+FeatureGatewayHelpers = %+v, want primary claude + FallbackCLI=gateway", resolvedHealthy)
	}

	// 4. Without a configured server LLM gateway, FeatureGatewayHelpers alone
	//    does NOT prevent quota omission (no broken proxy routing).
	be3 := newBabysitEnv(t)
	if _, err := be3.s.RegisterRunner(be3.ctx, be3.admin, RunnerRegistration{
		Name:     "runner1-no-gw",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "cursor", SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayHelpers},
	}); err != nil {
		t.Fatal(err)
	}
	be3.s.auditSpent.note(be3.clockNow(), be3.admin.User.ID, claudeCLI, "haiku")
	a3, err := be3.s.RequestAudit(be3.ctx, be3.admin, AuditInput{
		Project:      be3.p.Key,
		Repo:         "me/app",
		Target:       "branch",
		Ref:          "feat-no-gw",
		Base:         "main",
		Instructions: "audit change",
		purpose:      AuditReview,
		chain:        []AgentModel{{CLI: "cursor", Model: "grok-4.7"}},
		owner:        be3.admin.User.ID,
		helpers:      &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check goals"}}},
	})
	if err != nil {
		t.Fatalf("RequestAudit (no gw): %v", err)
	}
	be3.s.Wait()
	got3, _ := be3.s.GetAudit(be3.ctx, be3.admin, a3.ID)
	stored3 := agentJobForID(t, be3.s, *got3.JobID)
	if stored3.Helpers != nil || stored3.HelpersOmitted != "quota" {
		t.Fatalf("no server gateway: helpers=%+v omitted=%q, want nil and \"quota\"", stored3.Helpers, stored3.HelpersOmitted)
	}
}

// TestGatewayHelperChatSecurityAndRouting verifies GatewayHelperChat enforces:
//   - Server-side model route & OpenLLMs capability bar per helper role (panel, judge, read, verify, combine)
//   - Server API key injection without ever leaking the key or gateway URL in responses/errors
//   - SSE streaming + tool_calls + cached tokens + cost parsing, plus stream_options 400 fallback
//   - Structured error mapping on 503 no_model_at_bar
//   - Ownership, runnerActor (no agents/read-only), running-audit-with-helpers, and per-job call cap checks
func TestGatewayHelperChatSecurityAndRouting(t *testing.T) {
	const serverSecret = "olm_top_secret_server_key_999"
	be := newBabysitEnv(t)

	type upstreamReq struct {
		Auth          string
		Model         string
		Fallbacks     []string
		Weakest       any
		Paid          string
		HasTools      bool
		HasRespFormat bool
		HasStreamOpts bool
	}
	var mu sync.Mutex
	var seen []upstreamReq
	mode := "sse_tool"

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model     string   `json:"model"`
			Fallbacks []string `json:"fallbacks"`
			Routing   struct {
				Weakest any    `json:"weakest"`
				Paid    string `json:"paid"`
			} `json:"routing"`
			Tools          []json.RawMessage `json:"tools"`
			ResponseFormat json.RawMessage   `json:"response_format"`
			StreamOptions  json.RawMessage   `json:"stream_options"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		curMode := mode
		seen = append(seen, upstreamReq{
			Auth:          r.Header.Get("Authorization"),
			Model:         body.Model,
			Fallbacks:     body.Fallbacks,
			Weakest:       body.Routing.Weakest,
			Paid:          body.Routing.Paid,
			HasTools:      len(body.Tools) > 0,
			HasRespFormat: len(body.ResponseFormat) > 0,
			HasStreamOpts: len(body.StreamOptions) > 0,
		})
		mu.Unlock()

		switch curMode {
		case "sse_tool":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set(servedModelHeader, "deepseek/deepseek-v4.1-flash")
			w.Header().Set(barHeader, "weakest="+reviewFloorBar)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{\\\"path\\\":\\\"a.go\\\"}\"}}]}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":30,\"cost\":0.004,\"prompt_tokens_details\":{\"cached_tokens\":80}}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "json_final":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(servedModelHeader, "qwen/qwen3-coder-plus")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"model":"qwen/qwen3-coder-plus","choices":[{"message":{"content":"{\"verdict\":\"confirmed\",\"evidence\":\"a.go:1\"}"}}],"usage":{"prompt_tokens":50,"completion_tokens":15,"cost":0.002}}`)
		case "reject_stream_opts_once":
			if len(body.StreamOptions) > 0 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"unknown parameter stream_options"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(servedModelHeader, "deepseek/deepseek-v4.1-flash")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"findings\":[],\"same\":[]}"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
		case "no_model_at_bar":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"no_model_at_bar","message":"no healthy model at bar"}}`)
		}
	}))
	defer gw.Close()
	setupHelperGateway(t, be.s, gw.URL, serverSecret, GatewayExtensions)

	yes := true
	runner1, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "runner1-chat",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "cursor", SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayHelpers},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue and claim a cursor audit job with helpers (proving main CLI need not be GatewayCLI).
	helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true, Panel: []PanelCheck{{Name: "goals", Ask: "check"}}}}, "PR")
	raw, _ := json.Marshal(AgentJob{
		CLI:        "cursor",
		Model:      "grok-4.7",
		Prompt:     "Audit diff",
		Repo:       "https://git.example.com/me/app.git",
		Base:       "main",
		ReadOnly:   true,
		Permission: AgentRead,
		Helpers:    helpers,
	})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind:     JobAudit,
		OwnerID:  be.admin.User.ID,
		Input:    raw,
		Source:   auditSource,
		SourceID: 99,
		Timeout:  600,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob: %v", err)
	}

	// Queued (not yet running) job must be rejected.
	userMsg := json.RawMessage(`{"role":"user","content":"check a.go"}`)
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}}); err == nil {
		t.Fatal("queued job allowed GatewayHelperChat")
	}

	zero := 0.0
	w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runner1.ID, Wait: &zero})
	if err != nil || w.Job == nil || w.Job.ID != job.ID {
		t.Fatalf("poll = %+v, %v", w, err)
	}

	// 1. Panel role -> model="review", weakest=reviewFloorBar, SSE tool calls + tokens + cached tokens + cost.
	toolSpec := json.RawMessage(`{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}`)
	resp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{
		Role:     "panel",
		Messages: []json.RawMessage{userMsg},
		Tools:    []json.RawMessage{toolSpec},
	})
	if err != nil {
		t.Fatalf("GatewayHelperChat(panel): %v", err)
	}
	if resp.Model != "deepseek/deepseek-v4.1-flash" || resp.Bar != "weakest="+reviewFloorBar ||
		resp.InputTokens != 120 || resp.OutputTokens != 30 || resp.CacheReadTokens != 80 || resp.CostUSD != 0.004 ||
		len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Name != "read_file" || resp.ToolCalls[0].ID != "call_1" {
		t.Fatalf("panel response = %+v", resp)
	}
	respBytes, _ := json.Marshal(resp)
	if strings.Contains(string(respBytes), serverSecret) || strings.Contains(string(respBytes), gw.URL) {
		t.Fatalf("response leaked server secret or URL: %s", respBytes)
	}

	// 2. Judge role -> model="review", weakest=elevatedAuditBar.
	mu.Lock()
	mode = "json_final"
	mu.Unlock()
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{
		Role:     "judge",
		Messages: []json.RawMessage{userMsg},
	}); err != nil {
		t.Fatalf("GatewayHelperChat(judge): %v", err)
	}

	// 3. Verify role -> model="review-verify", weakest=reviewFloorBar.
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{
		Role:     "verify",
		Messages: []json.RawMessage{userMsg},
	}); err != nil {
		t.Fatalf("GatewayHelperChat(verify): %v", err)
	}

	// 4. Combine role with stream_options rejection retry -> succeeds cleanly.
	mu.Lock()
	mode = "reject_stream_opts_once"
	mu.Unlock()
	combResp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{
		Role:           "combine",
		Messages:       []json.RawMessage{userMsg},
		ResponseFormat: json.RawMessage(`{"type":"json_object"}`),
	})
	if err != nil || combResp.ErrorKind != "" || !strings.Contains(combResp.Content, "findings") {
		t.Fatalf("combine response = %+v, %v", combResp, err)
	}

	// 5. Upstream 503 no_model_at_bar -> structured ErrorKind without leaking URL/secret.
	mu.Lock()
	mode = "no_model_at_bar"
	mu.Unlock()
	barResp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{
		Role:     "read",
		Messages: []json.RawMessage{userMsg},
	})
	if err != nil {
		t.Fatalf("GatewayHelperChat(no_model_at_bar): %v", err)
	}
	if barResp.ErrorKind != gatewayNoModelAtBar || barResp.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("barResp = %+v, want error_kind=%q status=503", barResp, gatewayNoModelAtBar)
	}
	if strings.Contains(barResp.Error, serverSecret) || strings.Contains(barResp.Error, gw.URL) {
		t.Fatalf("barResp leaked secret/URL: %q", barResp.Error)
	}

	// Verify server-side upstream routing invariants.
	mu.Lock()
	reqs := append([]upstreamReq(nil), seen...)
	mu.Unlock()
	if len(reqs) < 5 {
		t.Fatalf("expected >=5 upstream calls, got %d: %+v", len(reqs), reqs)
	}
	for i, r := range reqs {
		if r.Auth != "Bearer "+serverSecret {
			t.Errorf("req[%d] auth = %q, want server Bearer key", i, r.Auth)
		}
		if r.Paid != "never" {
			t.Errorf("req[%d] paid = %q, want never", i, r.Paid)
		}
	}
	if reqs[0].Model != gatewayReviewRoute || !slices.Equal(reqs[0].Fallbacks, []string{gatewayFreeRoute}) || !weakestMatches(reqs[0].Weakest, reviewFloorBar) || !reqs[0].HasTools {
		t.Errorf("panel upstream req = %+v", reqs[0])
	}
	if reqs[1].Model != gatewayReviewRoute || !slices.Equal(reqs[1].Fallbacks, []string{gatewayFreeRoute}) || !weakestMatches(reqs[1].Weakest, elevatedAuditBar) {
		t.Errorf("judge upstream req = %+v", reqs[1])
	}
	if reqs[2].Model != gatewayVerifyRoute || !slices.Equal(reqs[2].Fallbacks, []string{gatewayFreeRoute}) || !weakestMatches(reqs[2].Weakest, reviewFloorBar) {
		t.Errorf("verify upstream req = %+v", reqs[2])
	}

	// 6. Auth & validation boundaries.
	other := be.user("other", false)
	if _, err := be.s.GatewayHelperChat(be.ctx, other, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user err = %v, want ErrNotFound", err)
	}
	agentActor := &Actor{User: be.admin.User, Agent: "anthropic/claude"}
	if _, err := be.s.GatewayHelperChat(be.ctx, agentActor, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}}); err == nil {
		t.Fatal("agent actor allowed GatewayHelperChat")
	}
	roActor := &Actor{User: be.admin.User, ReadOnly: true}
	if _, err := be.s.GatewayHelperChat(be.ctx, roActor, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}}); err == nil {
		t.Fatal("read-only actor allowed GatewayHelperChat")
	}
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "arbitrary-model", Messages: []json.RawMessage{userMsg}}); err == nil {
		t.Fatal("invalid role accepted")
	}
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{json.RawMessage(`{"role":"hacker","content":"x"}`)}}); err == nil {
		t.Fatal("invalid message role accepted")
	}

	// 7. Per-job call cap returns structured call_limit error and is cleaned up on finish.
	be.s.runners.mu.Lock()
	be.s.runners.gatewayHelperCalls[job.ID] = gatewayHelperMaxCallsPerJob
	be.s.runners.mu.Unlock()
	capResp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}})
	if err != nil {
		t.Fatalf("at call limit err = %v, want structured call_limit response", err)
	}
	if capResp.ErrorKind != "call_limit" || capResp.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("at call limit resp = %+v, want error_kind=call_limit status=429", capResp)
	}

	if _, err := be.s.FinishRunnerJob(be.ctx, be.admin, job.ID, RunnerFinish{State: "done"}); err != nil {
		t.Fatalf("FinishRunnerJob: %v", err)
	}
	be.s.runners.mu.Lock()
	_, stillTracked := be.s.runners.gatewayHelperCalls[job.ID]
	be.s.runners.mu.Unlock()
	if stillTracked {
		t.Fatal("gatewayHelperCalls entry leaked after job finished")
	}
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}}); err == nil {
		t.Fatal("finished job allowed GatewayHelperChat")
	}
}

// TestGatewayHelperChatLimitsClampsAndErrors proves:
//   - Multi-turn batched helper conversations up to GatewayHelperMaxMessages (e.g. 92 messages)
//     succeed, while empty or >GatewayHelperMaxMessages, >16 tools, bad tool_choice, and
//     invalid response_format are rejected (5837.1, 5837.4).
//   - max_tokens defaults to 8192 and clamps to [256, 16384] (5837.4).
//   - Upstream 429, 502, deadline exceeded, and transport failures map cleanly to
//     rate_limit, upstream_error, timeout, and unreachable (5837.4).
//   - no_gateway returns ErrorKind="no_gateway" without incrementing per-job call count (5837.4).
func TestGatewayHelperChatLimitsClampsAndErrors(t *testing.T) {
	be := newBabysitEnv(t)

	var mu sync.Mutex
	var lastMaxTokens int
	upstreamMode := "ok"

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		lastMaxTokens = body.MaxTokens
		mode := upstreamMode
		mu.Unlock()

		switch mode {
		case "ok":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(servedModelHeader, "deepseek/deepseek-v4.1-flash")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"leads\":[]}"}}]}`)
		case "rate_limit":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"slow down"}}`)
		case "upstream_502":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `bad gateway`)
		case "slow":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}
	}))
	defer gw.Close()
	setupHelperGateway(t, be.s, gw.URL, "olm_limits_key", GatewayExtensions)

	yes := true
	runner1, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name:     "runner1-limits",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "cursor", SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayHelpers},
	})
	if err != nil {
		t.Fatal(err)
	}
	helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
	rawIn, _ := json.Marshal(AgentJob{
		CLI: "cursor", Model: "grok-4.7", Prompt: "Audit", Repo: "https://git.example.com/me/app.git",
		Base: "main", ReadOnly: true, Permission: AgentRead, Helpers: helpers,
	})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: be.admin.User.ID, Input: rawIn, Source: auditSource, SourceID: 101, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: runner1.ID, Wait: &zero}); err != nil || w.Job == nil {
		t.Fatalf("poll = %+v, %v", w, err)
	}

	userMsg := json.RawMessage(`{"role":"user","content":"hi"}`)
	// 1. 92 messages (10 turns of 8 batched tool calls) MUST be accepted (5837.1).
	msgs92 := make([]json.RawMessage, 92)
	for i := range msgs92 {
		msgs92[i] = userMsg
	}
	if resp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: msgs92}); err != nil || resp.ErrorKind != "" {
		t.Fatalf("92 messages failed: resp=%+v err=%v", resp, err)
	}

	// 2. Validation bounds: empty messages, >max messages, >16 tools, bad tool_choice, non-object response_format.
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel"}); err == nil {
		t.Fatal("empty messages accepted")
	}
	tooManyMsgs := make([]json.RawMessage, GatewayHelperMaxMessages+1)
	for i := range tooManyMsgs {
		tooManyMsgs[i] = userMsg
	}
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: tooManyMsgs}); err == nil {
		t.Fatal("over-limit messages accepted")
	}
	tooManyTools := make([]json.RawMessage, gatewayHelperMaxTools+1)
	for i := range tooManyTools {
		tooManyTools[i] = json.RawMessage(`{"type":"function"}`)
	}
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}, Tools: tooManyTools}); err == nil {
		t.Fatal("over-limit tools accepted")
	}
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}, ToolChoice: "required"}); err == nil {
		t.Fatal("invalid tool_choice accepted")
	}
	if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}, ResponseFormat: json.RawMessage(`"bad"`)}); err == nil {
		t.Fatal("non-object response_format accepted")
	}

	// 3. max_tokens default and clamps.
	for _, tc := range []struct {
		in   int
		want int
	}{
		{0, gatewayHelperDefaultTokens},
		{10, gatewayHelperMinTokens},
		{99999, gatewayHelperMaxTokens},
	} {
		if _, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}, MaxTokens: tc.in}); err != nil {
			t.Fatalf("max_tokens=%d err: %v", tc.in, err)
		}
		mu.Lock()
		gotMax := lastMaxTokens
		mu.Unlock()
		if gotMax != tc.want {
			t.Errorf("max_tokens(%d) sent %d, want %d", tc.in, gotMax, tc.want)
		}
	}

	// 4. Error-kind mappings: rate_limit (429), upstream_error (502), timeout, unreachable.
	mu.Lock()
	upstreamMode = "rate_limit"
	mu.Unlock()
	if r429, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}}); err != nil || r429.ErrorKind != "rate_limit" || r429.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("429 mapping = %+v, %v", r429, err)
	}
	mu.Lock()
	upstreamMode = "upstream_502"
	mu.Unlock()
	if r502, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}}); err != nil || r502.ErrorKind != "upstream_error" || r502.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("502 mapping = %+v, %v", r502, err)
	}
	mu.Lock()
	upstreamMode = "slow"
	mu.Unlock()
	tctx, cancel := context.WithTimeout(be.ctx, 80*time.Millisecond)
	defer cancel()
	if rTO, err := be.s.GatewayHelperChat(tctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}}); err != nil || rTO.ErrorKind != "timeout" {
		t.Fatalf("timeout mapping = %+v, %v", rTO, err)
	}

	// Unreachable gateway -> ErrorKind="unreachable".
	gw.Close()
	if rUnreach, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}}); err != nil || rUnreach.ErrorKind != "unreachable" {
		t.Fatalf("unreachable mapping = %+v, %v", rUnreach, err)
	}

	// 5. no_gateway early return must NOT increment per-job call counter.
	beNoGW := newBabysitEnv(t)
	runner2, err := beNoGW.s.RegisterRunner(beNoGW.ctx, beNoGW.admin, RunnerRegistration{
		Name:     "runner1-nogw-call",
		Version:  "test",
		CLIs:     []RunnerCLI{{Name: "cursor", SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayHelpers},
	})
	if err != nil {
		t.Fatal(err)
	}
	job2, err := beNoGW.s.EnqueueRunnerJob(beNoGW.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: beNoGW.admin.User.ID, Input: rawIn, Source: auditSource, SourceID: 102, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if w, err := beNoGW.s.RunnerPoll(beNoGW.ctx, beNoGW.admin, RunnerPoll{Runner: runner2.ID, Wait: &zero}); err != nil || w.Job == nil {
		t.Fatalf("poll2 = %+v, %v", w, err)
	}
	noGWResp, err := beNoGW.s.GatewayHelperChat(beNoGW.ctx, beNoGW.admin, job2.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}})
	if err != nil || noGWResp.ErrorKind != "no_gateway" || noGWResp.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("no_gateway resp = %+v, %v", noGWResp, err)
	}
	beNoGW.s.runners.mu.Lock()
	calls2 := beNoGW.s.runners.gatewayHelperCalls[job2.ID]
	beNoGW.s.runners.mu.Unlock()
	if calls2 != 0 {
		t.Fatalf("no_gateway incremented call counter to %d, want 0", calls2)
	}
}

// TestGatewayHelperChatHonorsAndUpdatesAIBudget proves (5858.1, 5858.2, 5858.3, 5929.1, c11630):
//   - A parked gateway key (from another AI call's daily-quota 429) short-circuits
//     GatewayHelperChat with ErrorKind="quota" without sending upstream or consuming calls.
//   - A helper-originated daily-quota 429 parks the gateway key via noteWait so
//     both subsequent helper calls and server-side AI calls see gatewayParked != nil.
//   - With GatewayRoutes + GatewayFallbacks, helper requests share exact aiBudget
//     cooldown keys ("review-verify,free" and "review,free") and upstream fallbacks
//     with normal runChain requests in both directions (helper->normal and normal->helper).
//   - Without GatewayFallbacks, helper requests omit fallbacks and share bare route
//     cooldown keys ("review-verify") with normal runChain requests.
//   - With GatewayKey when the key still has daily request room (WP-2137), an
//     upstream quota 429 downgrades ErrorKind to "rate_limit" and does not park the key.
//   - gatewayHelperCallTimeout stays strictly below llmHeaderTimeout (6m) and
//     gatewayHelperMaxCallsPerJob covers a full expanded audit (>= 3500 calls).
//   - openLLMsHelperRunnersForQ(ctx, q, nil) returns nil without querying DB.
func TestGatewayHelperChatHonorsAndUpdatesAIBudget(t *testing.T) {
	if gatewayHelperCallTimeout >= llmHeaderTimeout {
		t.Fatalf("gatewayHelperCallTimeout (%s) must be strictly less than llmHeaderTimeout (%s)", gatewayHelperCallTimeout, llmHeaderTimeout)
	}
	if gatewayHelperMaxCallsPerJob < 3500 {
		t.Fatalf("gatewayHelperMaxCallsPerJob = %d, want >= 3500 to cover expanded audits", gatewayHelperMaxCallsPerJob)
	}

	be := newBabysitEnv(t)
	if got := be.s.openLLMsHelperRunnersForQ(be.ctx, nil, nil); got != nil {
		t.Fatalf("openLLMsHelperRunnersForQ(nil runner) = %+v, want nil without DB access", got)
	}

	var mu sync.Mutex
	var upstreamHits int
	var lastModel string
	var lastFallbacks []string
	mode := "ok"
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/key" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"key_x","policy":{"limits":{"rpm":60,"rpd":1000}},"usage":{"day_requests":10}}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model     string   `json:"model"`
			Fallbacks []string `json:"fallbacks"`
		}
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		upstreamHits++
		lastModel = body.Model
		lastFallbacks = body.Fallbacks
		cur := mode
		mu.Unlock()
		switch cur {
		case "daily_quota":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"insufficient_quota","code":"quota","message":"daily request limit reached"}}`)
		case "upstream_quota_retry_after":
			w.Header().Set("Retry-After", "600")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"insufficient_quota","code":"quota","message":"upstream provider quota"}}`)
		case "busy_retry_after":
			w.Header().Set("Retry-After", "600")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"rate_limit","message":"route cooling down"}}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{}"}}]}`)
		}
	}))
	defer gw.Close()
	// Omit GatewayKey first so daily-quota 429 parks the key directly without /key probe,
	// while including GatewayFallbacks to match production GatewayExtensions (5929.1).
	setupHelperGateway(t, be.s, gw.URL, "olm_budget_key", []string{GatewayRoutes, GatewayFallbacks, GatewayRouting})
	pid := be.s.gatewayID(be.ctx)

	yes := true
	r1, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name: "runner1-budget", Version: "test",
		CLIs:     []RunnerCLI{{Name: "cursor", SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayHelpers},
	})
	if err != nil {
		t.Fatal(err)
	}
	helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
	rawIn, _ := json.Marshal(AgentJob{
		CLI: "cursor", Model: "grok-4.7", Prompt: "Audit", Repo: "https://git.example.com/me/app.git",
		Base: "main", ReadOnly: true, Permission: AgentRead, Helpers: helpers,
	})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: be.admin.User.ID, Input: rawIn, Source: auditSource, SourceID: 201, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r1.ID, Wait: &zero}); err != nil || w.Job == nil {
		t.Fatalf("poll = %+v, %v", w, err)
	}
	userMsg := json.RawMessage(`{"role":"user","content":"check"}`)

	// 1. Pre-parked gateway key short-circuits before hitting upstream or incrementing calls.
	be.s.parkAI(pid, be.clockNow().Add(time.Hour))
	resp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}})
	if err != nil || resp.ErrorKind != "quota" || resp.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("parked key resp = %+v, %v; want error_kind=quota status=429", resp, err)
	}
	mu.Lock()
	hitsAfterParked := upstreamHits
	mu.Unlock()
	if hitsAfterParked != 0 {
		t.Fatalf("upstream hit %d times while gateway key parked, want 0", hitsAfterParked)
	}
	be.s.runners.mu.Lock()
	callsAfterParked := be.s.runners.gatewayHelperCalls[job.ID]
	be.s.runners.mu.Unlock()
	if callsAfterParked != 0 {
		t.Fatalf("parked key incremented call count to %d, want 0", callsAfterParked)
	}

	// Clear park and test route-level Retry-After parking across helper <-> normal chains (5929.1).
	be.s.aib.mu.Lock()
	delete(be.s.aib.parked, pid)
	be.s.aib.mu.Unlock()

	mu.Lock()
	mode = "busy_retry_after"
	mu.Unlock()
	busyResp1, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "verify", Messages: []json.RawMessage{userMsg}})
	if err != nil || busyResp1.ErrorKind != "rate_limit" {
		t.Fatalf("busyResp1 = %+v, %v", busyResp1, err)
	}
	mu.Lock()
	gotModel, gotFallbacks := lastModel, slices.Clone(lastFallbacks)
	mu.Unlock()
	if gotModel != gatewayVerifyRoute || !slices.Equal(gotFallbacks, []string{gatewayFreeRoute}) {
		t.Fatalf("helper verify asked model=%q fallbacks=%v, want %q [%q]", gotModel, gotFallbacks, gatewayVerifyRoute, gatewayFreeRoute)
	}
	// Follow-up helper verify call short-circuits without hitting upstream.
	busyResp2, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "verify", Messages: []json.RawMessage{userMsg}})
	if err != nil || busyResp2.ErrorKind != "rate_limit" {
		t.Fatalf("busyResp2 = %+v, %v", busyResp2, err)
	}
	gatewayOnly := func(chain []ChainModel) []ChainModel {
		var out []ChainModel
		for _, cm := range chain {
			if cm.CLI == "" && cm.ProviderID == pid {
				out = append(out, cm)
			}
		}
		return out
	}

	// Normal verify_review chain MUST observe the helper-originated cooldown without hitting upstream (5929.1).
	verifyChainRaw, err := be.s.taskChain(be.ctx, "verify_review")
	verifyChain := gatewayOnly(verifyChainRaw)
	if err != nil || len(verifyChain) != 2 || verifyChain[0].Model != gatewayVerifyRoute || verifyChain[1].Model != gatewayFreeRoute {
		t.Fatalf("taskChain(verify_review) gateway entries = %+v, %v", verifyChain, err)
	}
	var verifyOut struct{}
	_, verifyAttempts, verifyErr := be.s.runChain(aiContext(be.ctx, "verify_review"), verifyChain, "sys", "prompt", map[string]any{"type": "object"}, &verifyOut, time.Minute)
	var verifyWait *aiWaitError
	if !errors.As(verifyErr, &verifyWait) || verifyWait.why != "busy" || len(verifyAttempts) == 0 || verifyAttempts[0].Outcome != "rate_limit" {
		t.Fatalf("normal verify_review after helper park: err=%v attempts=%+v, want busy aiWaitError", verifyErr, verifyAttempts)
	}
	mu.Lock()
	hitsAfterHelperVerifyPark := upstreamHits
	mu.Unlock()
	if hitsAfterHelperVerifyPark != 1 {
		t.Fatalf("upstream hit %d times across helper+normal verify park, want 1", hitsAfterHelperVerifyPark)
	}

	// Reverse direction (5929.1): normal review chain 429+Retry-After parks "review,free",
	// and helper panel/judge calls MUST observe it without hitting upstream or consuming helper calls.
	reviewChainRaw, err := be.s.taskChain(be.ctx, "review")
	reviewChain := gatewayOnly(reviewChainRaw)
	if err != nil || len(reviewChain) != 2 || reviewChain[0].Model != gatewayReviewRoute || reviewChain[1].Model != gatewayFreeRoute {
		t.Fatalf("taskChain(review) gateway entries = %+v, %v", reviewChain, err)
	}
	var revOut struct{}
	_, _, revErr := be.s.runChain(aiContext(be.ctx, "review"), reviewChain, "sys", "prompt", map[string]any{"type": "object"}, &revOut, time.Minute)
	var revWait *aiWaitError
	if !errors.As(revErr, &revWait) || revWait.why != "busy" {
		t.Fatalf("normal review chain busy err = %v, want busy aiWaitError", revErr)
	}
	be.s.runners.mu.Lock()
	callsBeforePanel := be.s.runners.gatewayHelperCalls[job.ID]
	be.s.runners.mu.Unlock()
	for _, role := range []string{"panel", "judge", "combine"} {
		rParked, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: role, Messages: []json.RawMessage{userMsg}})
		if err != nil || rParked.ErrorKind != "rate_limit" || rParked.HTTPStatus != http.StatusTooManyRequests {
			t.Fatalf("helper %s after normal review park = %+v, %v; want rate_limit 429", role, rParked, err)
		}
	}
	mu.Lock()
	hitsAfterNormalReviewPark := upstreamHits
	mu.Unlock()
	if hitsAfterNormalReviewPark != 2 {
		t.Fatalf("upstream hit %d times after normal review park + 3 helper calls, want 2", hitsAfterNormalReviewPark)
	}
	be.s.runners.mu.Lock()
	callsAfterPanel := be.s.runners.gatewayHelperCalls[job.ID]
	be.s.runners.mu.Unlock()
	if callsAfterPanel != callsBeforePanel {
		t.Fatalf("parked helper calls incremented counter from %d to %d", callsBeforePanel, callsAfterPanel)
	}

	// Clear busy parks and test without GatewayFallbacks: helper omits fallbacks and shares bare route key.
	be.s.aib.mu.Lock()
	clear(be.s.aib.busy)
	be.s.aib.mu.Unlock()
	if err := be.s.setGatewayExtensions(be.ctx, []string{GatewayRoutes, GatewayRouting}); err != nil {
		t.Fatalf("setGatewayExtensions(no fallbacks): %v", err)
	}
	bareResp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "verify", Messages: []json.RawMessage{userMsg}})
	if err != nil || bareResp.ErrorKind != "rate_limit" {
		t.Fatalf("bare verify resp = %+v, %v", bareResp, err)
	}
	mu.Lock()
	bareModel, bareFallbacks := lastModel, slices.Clone(lastFallbacks)
	mu.Unlock()
	if bareModel != gatewayVerifyRoute || len(bareFallbacks) != 0 {
		t.Fatalf("no-fallbacks helper verify asked model=%q fallbacks=%v, want %q nil", bareModel, bareFallbacks, gatewayVerifyRoute)
	}
	// Normal verify_review chain without GatewayFallbacks also observes bare "review-verify" park (only its first entry hits the parked route; free would try next).
	if w := be.s.askParkedTask(pid, gatewayVerifyRoute, "", "verify_review"); w == nil || w.why != "busy" {
		t.Fatalf("askParkedTask(review-verify) without GatewayFallbacks = %+v, want busy", w)
	}

	// Restore GatewayFallbacks + add GatewayKey: upstream quota 429 while key still has daily room
	// must NOT park the whole gateway key and must downgrade ErrorKind to "rate_limit" (WP-2137).
	be.s.aib.mu.Lock()
	clear(be.s.aib.busy)
	be.s.aib.mu.Unlock()
	if err := be.s.setGatewayExtensions(be.ctx, []string{GatewayRoutes, GatewayFallbacks, GatewayRouting, GatewayKey}); err != nil {
		t.Fatalf("setGatewayExtensions(with key): %v", err)
	}
	mu.Lock()
	mode = "upstream_quota_retry_after"
	mu.Unlock()
	upResp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "verify", Messages: []json.RawMessage{userMsg}})
	if err != nil || upResp.ErrorKind != "rate_limit" {
		t.Fatalf("upstream quota with key room resp = %+v, %v; want error_kind=rate_limit", upResp, err)
	}
	if w := be.s.gatewayParked(be.ctx, pid); w != nil {
		t.Fatalf("gatewayParked after upstream quota with key room = %+v, want nil", w)
	}

	// 2. Without GatewayKey, helper-originated daily-quota 429 parks the whole gateway key for everyone.
	be.s.aib.mu.Lock()
	clear(be.s.aib.busy)
	be.s.aib.mu.Unlock()
	if err := be.s.setGatewayExtensions(be.ctx, []string{GatewayRoutes, GatewayFallbacks, GatewayRouting}); err != nil {
		t.Fatalf("setGatewayExtensions(without key): %v", err)
	}
	mu.Lock()
	mode = "daily_quota"
	mu.Unlock()
	qResp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}})
	if err != nil || qResp.ErrorKind != "quota" || qResp.HTTPStatus != http.StatusTooManyRequests {
		t.Fatalf("daily quota resp = %+v, %v", qResp, err)
	}
	if w := be.s.gatewayParked(be.ctx, pid); w == nil || w.why != "quota" {
		t.Fatalf("gatewayParked after helper daily-quota 429 = %+v, want quota wait", w)
	}
	// Follow-up call must short-circuit without another upstream hit.
	qResp2, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "panel", Messages: []json.RawMessage{userMsg}})
	if err != nil || qResp2.ErrorKind != "quota" {
		t.Fatalf("qResp2 = %+v, %v", qResp2, err)
	}
	mu.Lock()
	hitsAfterQuota := upstreamHits
	mu.Unlock()
	if hitsAfterQuota != 5 {
		t.Fatalf("upstream hit %d times total, want 5 (verify busy + review busy + bare verify busy + upstream quota w/ room + daily quota)", hitsAfterQuota)
	}
}

// TestGatewayHelperFreeOnlyNoModelAtBarDoesNotPoisonSharedPark proves (WP-2870)
// that a paid="never" no_model_at_bar response with Retry-After on GatewayHelperChat
// (e.g. role="judge" at elevatedAuditBar on "review,free") returns ErrorKind=no_model_at_bar
// without parking shared askPark{"review,free"} or flipping normalWaits(pid) to true
// for paid-allowed reviews and surplus capacity.
func TestGatewayHelperFreeOnlyNoModelAtBarDoesNotPoisonSharedPark(t *testing.T) {
	be := newBabysitEnv(t)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"code":"no_model_at_bar","message":"no free model at judge bar"}}`)
	}))
	defer gw.Close()
	setupHelperGateway(t, be.s, gw.URL, "olm_nobar_key", []string{GatewayRoutes, GatewayFallbacks, GatewayRouting})
	pid := be.s.gatewayID(be.ctx)

	yes := true
	r1, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name: "runner1-nobar", Version: "test",
		CLIs:     []RunnerCLI{{Name: "cursor", SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayHelpers},
	})
	if err != nil {
		t.Fatal(err)
	}
	helpers := auditHelpersFor(AuditInput{purpose: AuditReview, helpers: &AuditHelpers{Verify: true}}, "PR")
	rawIn, _ := json.Marshal(AgentJob{
		CLI: "cursor", Model: "grok-4.7", Prompt: "Audit", Repo: "https://git.example.com/me/app.git",
		Base: "main", ReadOnly: true, Permission: AgentRead, Helpers: helpers,
	})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: be.admin.User.ID, Input: rawIn, Source: auditSource, SourceID: 202, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r1.ID, Wait: &zero}); err != nil || w.Job == nil {
		t.Fatalf("poll = %+v, %v", w, err)
	}

	userMsg := json.RawMessage(`{"role":"user","content":"judge candidate"}`)
	resp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "judge", Messages: []json.RawMessage{userMsg}})
	if err != nil {
		t.Fatalf("GatewayHelperChat(judge): %v", err)
	}
	if resp.ErrorKind != gatewayNoModelAtBar || resp.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("resp = %+v, want error_kind=%q status=503", resp, gatewayNoModelAtBar)
	}
	if w := be.s.askParkedTask(pid, gatewayReviewRoute+","+gatewayFreeRoute, "", "review"); w != nil {
		t.Fatalf("free-only helper no_model_at_bar poisoned shared review,free askPark: %+v", w)
	}
	if be.s.normalWaits(pid) {
		t.Fatal("free-only helper no_model_at_bar flipped normalWaits(pid) to true, stalling surplus work")
	}

	// Same isolation for paid="never" runChain callers (e.g. request_review on review,free).
	reqCtx := withGatewayRouting(aiContext(be.ctx, requestReviewAITask), requestReviewRouting(1))
	chain := []ChainModel{{ProviderID: pid, Model: gatewayReviewRoute}, {ProviderID: pid, Model: gatewayFreeRoute}}
	var out map[string]any
	_, _, callErr := be.s.runChain(reqCtx, chain, "sys", "prompt", map[string]any{"type": "object"}, &out, time.Minute)
	if callErr == nil {
		t.Fatal("expected runChain to fail on 503 no_model_at_bar")
	}
	if w := be.s.askParkedTask(pid, gatewayReviewRoute+","+gatewayFreeRoute, "", "review"); w != nil {
		t.Fatalf("free-only request_review no_model_at_bar poisoned shared review,free askPark: %+v", w)
	}
	if be.s.normalWaits(pid) {
		t.Fatal("free-only request_review no_model_at_bar flipped normalWaits(pid) to true")
	}
}

// TestGatewayHelperChatTopLevelExcludeDerivedFromPrimaryAudit proves that
// GatewayHelperChat sends OpenLLMs family exclusion at top-level body["exclude"]
// (never buried inside body["routing"]), gated on GatewayExclude, and derives
// the primary audit's model family even when Helpers.Exclude was not persisted.
func TestGatewayHelperChatTopLevelExcludeDerivedFromPrimaryAudit(t *testing.T) {
	be := newBabysitEnv(t)
	var gotBody map[string]any
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-flash")
		_, _ = io.WriteString(w, `{"id":"cmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"{\"ok\":true}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	defer gw.Close()
	setupHelperGateway(t, be.s, gw.URL, "olm_excl_key", []string{GatewayRoutes, GatewayFallbacks, GatewayRouting, GatewayExclude})

	yes := true
	r1, err := be.s.RegisterRunner(be.ctx, be.admin, RunnerRegistration{
		Name: "runner-excl", Version: "test",
		CLIs:     []RunnerCLI{{Name: claudeCLI, SignedIn: &yes}},
		Features: []string{FeatureAudit, FeatureGatewayHelpers},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Helpers.Exclude intentionally empty: GatewayHelperChat must still derive
	// Claude exclusion from the primary claude/sonnet audit job.
	rawIn, _ := json.Marshal(AgentJob{
		CLI: claudeCLI, Model: "sonnet", Prompt: "Audit", Repo: "https://git.example.com/me/app.git",
		Base: "main", ReadOnly: true, Permission: AgentRead,
		Helpers: &AuditHelpers{CLI: GatewayCLI, Model: helperFallbackModel, Verify: true},
	})
	job, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: be.admin.User.ID, Input: rawIn, Source: auditSource, SourceID: 205, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if w, err := be.s.RunnerPoll(be.ctx, be.admin, RunnerPoll{Runner: r1.ID, Wait: &zero}); err != nil || w.Job == nil {
		t.Fatalf("poll = %+v, %v", w, err)
	}

	userMsg := json.RawMessage(`{"role":"user","content":"verify finding"}`)
	resp, err := be.s.GatewayHelperChat(be.ctx, be.admin, job.ID, GatewayHelperChatRequest{Role: "verify", Messages: []json.RawMessage{userMsg}})
	if err != nil || resp.ErrorKind != "" {
		t.Fatalf("GatewayHelperChat(verify) = %+v, err=%v", resp, err)
	}
	topExcl, _ := gotBody["exclude"].([]any)
	if len(topExcl) == 0 {
		t.Fatalf("expected top-level body[\"exclude\"] populated from primary Claude audit, got body=%+v", gotBody)
	}
	if routing, ok := gotBody["routing"].(map[string]any); ok {
		if _, leaked := routing["exclude"]; leaked {
			t.Fatalf("exclude must be top-level, not inside body[\"routing\"]: %+v", routing)
		}
	}
}
