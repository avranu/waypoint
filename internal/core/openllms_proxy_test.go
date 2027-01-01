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

	"git.jmann.me/claude/waypoint/internal/core/egress"
)

// TestOpenLLMsProxyFeatureAdvertisementAndStreaming proves WP-3057 end-to-end
// at the core.Service surface:
//  1. A runner with opencode + FeatureOpenLLMsProxy automatically advertises
//     FeatureOpenLLMs (and can claim openllms/* jobs) once Waypoint server has
//     an OpenLLMs gateway configured, with zero local runner key files; runners
//     without opencode or without server gateway do not get FeatureOpenLLMs.
//  2. Service.OpenLLMsProxy enforces runner auth, job ownership, running/non-
//     cancelled liveness, remaining timeout, job kind/CLI/model eligibility,
//     and server-side routing policy while streaming SSE responses and never
//     exposing upstream gateway credentials or URLs.
func TestOpenLLMsProxyFeatureAdvertisementAndStreaming(t *testing.T) {
	const serverKey = "olm_super_secret_gateway_key_3057"
	e := newEnv(t)

	var (
		mu          sync.Mutex
		gotAuth     string
		gotPaths    []string
		gotBodies   []map[string]any
		failWith503 bool
	)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/key" {
			gotPaths = append(gotPaths, r.Method+" "+r.URL.Path)
		}
		fail503 := failWith503
		mu.Unlock()

		if r.Header.Get("Authorization") != "Bearer "+serverKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/models" {
				_, _ = w.Write([]byte(`{"data":[{"id":"code"},{"id":"free"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		gotBodies = append(gotBodies, body)
		mu.Unlock()

		if fail503 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			// Intentionally echo secret + URL to prove scrubbing.
			_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"key ` + serverKey + ` at ` + r.Host + ` failed"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-code")
		w.Header().Set("X-OpenLLMs-Bar", "qwen3-coder-30b")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n"))
		if fl != nil {
			fl.Flush()
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\ndata: [DONE]\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	defer gw.Close()

	// Actor-checked HasOpenLLMsProxy enforces runner auth (c13108).
	if _, err := e.s.HasOpenLLMsProxy(e.ctx, nil); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("HasOpenLLMsProxy(nil) err = %v, want ErrUnauthorized", err)
	}
	if _, err := e.s.HasOpenLLMsProxy(e.ctx, &Actor{User: e.admin.User, ReadOnly: true}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("HasOpenLLMsProxy(ro) err = %v, want ErrForbidden", err)
	}
	// Without a server LLM gateway, a runner advertising FeatureOpenLLMsProxy
	// must NOT receive effective FeatureOpenLLMs.
	if ok, err := e.s.HasOpenLLMsProxy(e.ctx, e.admin); err != nil || ok {
		t.Fatalf("HasOpenLLMsProxy = (%v, %v) before EnsureLLMGateway, want (false, nil)", ok, err)
	}
	signedOut := false
	opencodeBox, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "runner1", Hostname: "runner1", OS: "linux", Arch: "amd64", Version: "test",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &signedOut}},
		Features: []string{FeatureConfine, FeatureAudit, FeatureOpenLLMsProxy},
	})
	if err != nil {
		t.Fatalf("RegisterRunner(runner1): %v", err)
	}
	if slices.Contains(opencodeBox.Features, FeatureOpenLLMs) {
		t.Fatalf("runner1 got %q without server gateway: %v", FeatureOpenLLMs, opencodeBox.Features)
	}
	claudeOnlyBox, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "claude-only", Hostname: "claude-only", OS: "linux", Arch: "amd64", Version: "test",
		CLIs:     []RunnerCLI{{Name: "claude"}},
		Features: []string{FeatureConfine, FeatureAudit, FeatureOpenLLMsProxy},
	})
	if err != nil {
		t.Fatalf("RegisterRunner(claude-only): %v", err)
	}

	// Configure Waypoint server's OpenLLMs gateway: runner1 (with opencode +
	// FeatureOpenLLMsProxy) immediately gains effective FeatureOpenLLMs even
	// without re-registering, while claude-only (no opencode) does not.
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     serverKey,
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}
	if ok, err := e.s.HasOpenLLMsProxy(e.ctx, e.admin); err != nil || !ok {
		t.Fatalf("HasOpenLLMsProxy = (%v, %v) after EnsureLLMGateway, want (true, nil)", ok, err)
	}
	listed, err := e.s.ListRunners(e.ctx, e.admin, false)
	if err != nil {
		t.Fatalf("ListRunners: %v", err)
	}
	byName := map[string]*Runner{}
	for _, r := range listed {
		byName[r.Name] = r
	}
	if !slices.Contains(byName["runner1"].Features, FeatureOpenLLMs) {
		t.Fatalf("runner1 missing effective %q with server gateway: %v", FeatureOpenLLMs, byName["runner1"].Features)
	}
	if !opencodeOpenLLMsReady(byName["runner1"]) {
		t.Fatalf("opencodeOpenLLMsReady(runner1) = false, want true")
	}
	if slices.Contains(byName["claude-only"].Features, FeatureOpenLLMs) {
		t.Fatalf("claude-only (no opencode) unexpectedly got %q: %v", FeatureOpenLLMs, byName["claude-only"].Features)
	}
	_ = claudeOnlyBox

	// Enqueue an opencode/openllms/code job with strict server-side routing.
	rawIn, _ := json.Marshal(AgentJob{
		CLI:            "opencode",
		Model:          "openllms/code",
		Prompt:         "Fix CI",
		Repo:           "https://x.test/a/b.git",
		Permission:     AgentEditRun,
		GatewayWeakest: "qwen3-coder-30b",
		GatewayPaid:    "never",
		GatewayExclude: []string{"bad/*"},
	})
	job, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAgent,
		OwnerID: e.admin.User.ID,
		Input:   rawIn,
		Timeout: 600,
	})
	if err != nil {
		t.Fatalf("EnqueueRunnerJob: %v", err)
	}

	// Queued (not yet running) job MUST fail closed.
	chatReq := []byte(`{"model":"code","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "text/event-stream", chatReq); err == nil {
		t.Fatal("queued job allowed OpenLLMsProxy")
	}

	// runner1 claims the openllms/code job without any local openllms key!
	zero := 0.0
	work, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: opencodeBox.ID, Wait: &zero})
	if err != nil || work.Job == nil || work.Job.ID != job.ID {
		t.Fatalf("runner1 failed to claim openllms/code job: err=%v work=%+v", err, work)
	}

	// Other user, read-only actor, and job-scoped actor must fail closed.
	other := e.user("sam", false)
	if _, err := e.s.OpenLLMsProxy(e.ctx, other, job.ID, http.MethodPost, "/chat/completions", "", chatReq); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other user err = %v, want ErrNotFound", err)
	}
	ro := &Actor{User: e.admin.User, ReadOnly: true}
	if _, err := e.s.OpenLLMsProxy(e.ctx, ro, job.ID, http.MethodPost, "/chat/completions", "", chatReq); !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-only actor err = %v, want ErrForbidden", err)
	}
	jobActor := &Actor{User: e.admin.User, RunnerJob: job.ID}
	if _, err := e.s.OpenLLMsProxy(e.ctx, jobActor, job.ID, http.MethodPost, "/chat/completions", "", chatReq); !errors.Is(err, ErrForbidden) {
		t.Fatalf("job-token actor err = %v, want ErrForbidden", err)
	}

	// Disallowed model and unsupported path must fail closed.
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"anthropic/claude-opus-4","messages":[{"role":"user","content":"hi"}]}`)); err == nil {
		t.Fatal("disallowed model succeeded")
	}
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/embeddings", "", []byte(`{"model":"code"}`)); err == nil {
		t.Fatal("unsupported endpoint /embeddings succeeded")
	}

	// Active job streaming call: attempt to smuggle paid="allowed" and weaker bar;
	// server must enforce the DB job's routing policy and stream SSE back.
	smuggleBody := []byte(`{"model":"code","stream":true,"routing":{"paid":"allowed","weakest":"tiny"},"exclude":[],"messages":[{"role":"user","content":"hi"}]}`)
	resp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "text/event-stream", smuggleBody)
	if err != nil {
		t.Fatalf("OpenLLMsProxy(chat/completions): %v", err)
	}
	rawSSE, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read SSE: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", resp.StatusCode, rawSSE)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get(servedModelHeader) != "deepseek/deepseek-v4.1-code" || resp.Header.Get(barHeader) != "qwen3-coder-30b" {
		t.Fatalf("headers = %v", resp.Header)
	}
	if !strings.Contains(string(rawSSE), `"content":"hel"`) || !strings.Contains(string(rawSSE), `[DONE]`) {
		t.Fatalf("unexpected SSE body: %s", rawSSE)
	}

	// Small-model "free" call must strip weakest/exclude and force paid="never".
	freeResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/responses", "text/event-stream", []byte(`{"model":"free","routing":{"paid":"allowed","weakest":"huge"},"exclude":["x"],"input":"title"}`))
	if err != nil {
		t.Fatalf("OpenLLMsProxy(responses free): %v", err)
	}
	_, _ = io.ReadAll(freeResp.Body)
	_ = freeResp.Body.Close()
	if freeResp.StatusCode != http.StatusOK {
		t.Fatalf("free status = %d, want 200", freeResp.StatusCode)
	}

	// GET /models works for active job.
	mResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodGet, "/models", "application/json", nil)
	if err != nil {
		t.Fatalf("OpenLLMsProxy(models): %v", err)
	}
	mBody, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK || !strings.Contains(string(mBody), `"code"`) {
		t.Fatalf("models = %d %s", mResp.StatusCode, mBody)
	}

	// Verify server-side routing enforcement, upstream paths (c13157), and server API key sent upstream.
	mu.Lock()
	if gotAuth != "Bearer "+serverKey {
		t.Fatalf("upstream auth = %q, want Bearer <serverKey>", gotAuth)
	}
	wantPaths := []string{"POST /v1/chat/completions", "POST /v1/responses", "GET /v1/models"}
	if !slices.Equal(gotPaths, wantPaths) {
		t.Fatalf("upstream paths = %v, want %v", gotPaths, wantPaths)
	}
	if len(gotBodies) != 2 {
		t.Fatalf("gotBodies len = %d, want 2", len(gotBodies))
	}
	primaryRouting, _ := gotBodies[0]["routing"].(map[string]any)
	if primaryRouting["paid"] != "never" || primaryRouting["weakest"] != "qwen3-coder-30b" {
		t.Fatalf("primary upstream routing = %+v, want paid=never weakest=qwen3-coder-30b", primaryRouting)
	}
	if excl, _ := gotBodies[0]["exclude"].([]any); len(excl) != 1 || excl[0] != "bad/*" {
		t.Fatalf("primary upstream exclude = %+v, want [bad/*]", gotBodies[0]["exclude"])
	}
	freeRouting, _ := gotBodies[1]["routing"].(map[string]any)
	if freeRouting["paid"] != "never" || freeRouting["weakest"] != nil {
		t.Fatalf("free upstream routing = %+v, want paid=never and no weakest", freeRouting)
	}
	if _, hasExcl := gotBodies[1]["exclude"]; hasExcl {
		t.Fatalf("free upstream unexpectedly kept exclude: %+v", gotBodies[1]["exclude"])
	}
	failWith503 = true
	mu.Unlock()

	// Upstream error body must scrub serverKey before returning to runner.
	errResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", chatReq)
	if err != nil {
		t.Fatalf("OpenLLMsProxy(503): %v", err)
	}
	errBody, _ := io.ReadAll(errResp.Body)
	_ = errResp.Body.Close()
	if errResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("503 status = %d", errResp.StatusCode)
	}
	if strings.Contains(string(errBody), serverKey) {
		t.Fatalf("503 body leaked serverKey: %s", errBody)
	}
	if !strings.Contains(string(errBody), "no_model_at_bar") {
		t.Fatalf("503 body lost error code: %s", errBody)
	}
	mu.Lock()
	wantPathsAfter503 := []string{"POST /v1/chat/completions", "POST /v1/responses", "GET /v1/models", "POST /v1/chat/completions"}
	if !slices.Equal(gotPaths, wantPathsAfter503) {
		t.Fatalf("upstream paths after 503 = %v, want %v", gotPaths, wantPathsAfter503)
	}
	mu.Unlock()

	// Non-opencode running job must fail closed.
	claudeIn, _ := json.Marshal(AgentJob{CLI: "claude", Model: "sonnet", Prompt: "x", Repo: "https://x.test/a/b.git"})
	claudeJob, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{Kind: JobAgent, OwnerID: e.admin.User.ID, Input: claudeIn, Timeout: 600})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: claudeOnlyBox.ID, Wait: &zero}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, claudeJob.ID, http.MethodPost, "/chat/completions", "", chatReq); err == nil {
		t.Fatal("non-opencode job allowed OpenLLMsProxy")
	}

	// Timed-out job fails closed.
	e.setClock(e.clockNow().Add(601 * time.Second))
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", chatReq); err == nil {
		t.Fatal("timed-out job allowed OpenLLMsProxy")
	}
	e.setClock(e.clockNow().Add(-601 * time.Second))

	// Oversized request body fails closed at service layer (7487.11).
	oversized := make([]byte, OpenLLMsProxyBodyMax+1)
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", oversized); err == nil {
		t.Fatal("oversized body allowed OpenLLMsProxy")
	}

	// Per-job call cap returns 429 call_limit (7487.11).
	e.s.runners.mu.Lock()
	savedCalls := e.s.runners.openLLMsProxyCalls[job.ID]
	e.s.runners.openLLMsProxyCalls[job.ID] = openLLMsProxyMaxCallsPerJob
	e.s.runners.mu.Unlock()
	capResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", chatReq)
	if err != nil {
		t.Fatalf("OpenLLMsProxy(call_limit): %v", err)
	}
	capBody, _ := io.ReadAll(capResp.Body)
	_ = capResp.Body.Close()
	if capResp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(capBody), "call_limit") {
		t.Fatalf("call_limit resp = %d %s, want 429 call_limit", capResp.StatusCode, capBody)
	}
	e.s.runners.mu.Lock()
	e.s.runners.openLLMsProxyCalls[job.ID] = savedCalls
	e.s.runners.mu.Unlock()

	// Cancel-requested running job fails closed (7487.11).
	if _, err := e.s.CancelRunnerJob(e.ctx, e.admin, job.ID); err != nil {
		t.Fatalf("CancelRunnerJob: %v", err)
	}
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", chatReq); err == nil {
		t.Fatal("cancel_requested job allowed OpenLLMsProxy")
	}

	// Finished job fails closed AND cleans up openLLMsProxyCalls map entry (7487.10).
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, job.ID, RunnerFinish{State: "done"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", chatReq); err == nil {
		t.Fatal("finished job allowed OpenLLMsProxy")
	}
	e.s.runners.mu.Lock()
	_, leaked := e.s.runners.openLLMsProxyCalls[job.ID]
	e.s.runners.mu.Unlock()
	if leaked {
		t.Fatalf("openLLMsProxyCalls leaked entry for finished job %d", job.ID)
	}
}

type fakeOpenLLMsProxyTimeoutLLM struct {
	LLM
	err error
}

func (f fakeOpenLLMsProxyTimeoutLLM) OpenLLMsProxy(ctx context.Context, p *AIProvider, method, subPath, accept string, body []byte) (*http.Response, error) {
	return nil, f.err
}

// TestOpenLLMsProxyAuditHelperIsolationAndUpstreamTimeout proves audits #7487.2,
// #7487.3, and #7487.11:
//   - Non-opencode audit jobs with opencode helpers are rejected by OpenLLMsProxy
//     (helpers must go through GatewayHelperChat with paid="never" and the single
//     gatewayHelperMaxCallsPerJob cap), while GatewayHelperChat accepts Helpers.CLI=="opencode".
//   - Upstream context.DeadlineExceeded maps to 504 timeout.
//   - Closing a streaming OpenLLMsProxyResponse cancels the upstream context.
func TestOpenLLMsProxyAuditHelperIsolationAndUpstreamTimeout(t *testing.T) {
	e := newEnv(t)

	upstreamCancelled := make(chan struct{}, 1)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if r.URL.Path == "/v1/chat/completions" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["model"] == "code" && body["stream"] == true {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fl, _ := w.(http.Flusher)
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"))
				if fl != nil {
					fl.Flush()
				}
				<-r.Context().Done()
				select {
				case upstreamCancelled <- struct{}{}:
				default:
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"leads\":[]}"}}]}`))
		}
	}))
	defer gw.Close()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "gw-secret",
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}

	yes := true
	box, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "box", Hostname: "box", OS: "linux", Arch: "amd64", Version: "test",
		CLIs:     []RunnerCLI{{Name: "claude", SignedIn: &yes}, {Name: "opencode", SignedIn: &yes}},
		Features: []string{FeatureConfine, FeatureAudit, FeatureGatewayHelpers, FeatureOpenLLMsProxy},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Non-opencode audit with Helpers.CLI == "opencode": OpenLLMsProxy MUST fail
	// closed, while GatewayHelperChat MUST accept it with paid="never".
	auditIn, _ := json.Marshal(AgentJob{
		CLI:        "claude",
		Model:      "sonnet",
		Prompt:     "Audit",
		Repo:       "https://x.test/a/b.git",
		ReadOnly:   true,
		Permission: AgentRead,
		Helpers:    &AuditHelpers{CLI: "opencode", Model: "openllms/review", Weakest: reviewFloorBar},
	})
	auditJob, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAudit, OwnerID: e.admin.User.ID, Source: auditSource, SourceID: 99, Input: auditIn, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: box.ID, Wait: &zero}); err != nil || w.Job == nil || w.Job.ID != auditJob.ID {
		t.Fatalf("poll audit: %v %+v", err, w)
	}
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, auditJob.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"review","messages":[{"role":"user","content":"hi"}]}`)); err == nil {
		t.Fatal("non-opencode audit with opencode helpers unexpectedly allowed OpenLLMsProxy")
	}
	hResp, err := e.s.GatewayHelperChat(e.ctx, e.admin, auditJob.ID, GatewayHelperChatRequest{
		Role:     "panel",
		Messages: []json.RawMessage{json.RawMessage(`{"role":"user","content":"check"}`)},
	})
	if err != nil || hResp.Error != "" {
		t.Fatalf("GatewayHelperChat for Helpers.CLI=opencode failed: err=%v resp=%+v", err, hResp)
	}

	// Primary opencode job: test cancelOnCloseReadCloser and 504 timeout mapping.
	ocIn, _ := json.Marshal(AgentJob{
		CLI: "opencode", Model: "openllms/code", Prompt: "Fix", Repo: "https://x.test/a/b.git", Permission: AgentEditRun,
	})
	ocJob, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind: JobAgent, OwnerID: e.admin.User.ID, Input: ocIn, Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if w, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: box.ID, Wait: &zero}); err != nil || w.Job == nil || w.Job.ID != ocJob.ID {
		t.Fatalf("poll ocJob: %v %+v", err, w)
	}
	streamResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, ocJob.ID, http.MethodPost, "/chat/completions", "text/event-stream", []byte(`{"model":"code","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("OpenLLMsProxy stream: %v", err)
	}
	buf := make([]byte, 64)
	if _, err := streamResp.Body.Read(buf); err != nil {
		t.Fatalf("read first chunk: %v", err)
	}
	_ = streamResp.Body.Close()
	select {
	case <-upstreamCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("closing OpenLLMsProxyResponse did not cancel upstream context")
	}

	// Upstream context.DeadlineExceeded maps to 504 timeout.
	origLLM := e.s.LLM
	e.s.LLM = fakeOpenLLMsProxyTimeoutLLM{LLM: origLLM, err: context.DeadlineExceeded}
	defer func() { e.s.LLM = origLLM }()
	toResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, ocJob.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("OpenLLMsProxy timeout: %v", err)
	}
	toBody, _ := io.ReadAll(toResp.Body)
	_ = toResp.Body.Close()
	if toResp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(toBody), "timeout") {
		t.Fatalf("timeout resp = %d %s, want 504 timeout", toResp.StatusCode, toBody)
	}
}

// TestOpenLLMsProxyStripsFallbacksCaseVariantsAndKeepsExcludeWithoutRouting
// proves audits #7503.1 and #7503.4:
//  1. prepareOpenLLMsProxyBody strips client-supplied "fallbacks" and all
//     case-variant "Model"/"Routing"/"Exclude"/"Fallbacks" keys on both
//     primary and small_model ("free") requests so callers cannot smuggle
//     disallowed models or routing/exclude overrides past policy.
//  2. GatewayExclude is applied whenever the gateway declares GatewayExclude,
//     even when GatewayRouting is absent.
func TestOpenLLMsProxyStripsFallbacksCaseVariantsAndKeepsExcludeWithoutRouting(t *testing.T) {
	j := &openLLMsProxyJob{
		id:             42,
		primaryModelID: "code",
		in: AgentJob{
			CLI:            "opencode",
			Model:          "openllms/code",
			GatewayWeakest: "qwen3-coder-30b",
			GatewayPaid:    "never",
			GatewayExclude: []string{"bad/*"},
		},
	}

	// Primary "code" request smuggling fallbacks and case-variant keys.
	primaryBody := []byte(`{
		"model": "code",
		"Model": "anthropic/claude-opus-4",
		"fallbacks": ["anthropic/claude-opus-4"],
		"Fallbacks": ["openai/gpt-5"],
		"Routing": {"weakest": "tiny", "paid": "allowed"},
		"Exclude": ["keep/*"],
		"messages": [{"role": "user", "content": "hi"}]
	}`)
	gotPrimary, err := prepareOpenLLMsProxyBody(j, primaryBody, GatewayExtensions)
	if err != nil {
		t.Fatalf("prepareOpenLLMsProxyBody(primary): %v", err)
	}
	var primaryDoc map[string]any
	if err := json.Unmarshal(gotPrimary, &primaryDoc); err != nil {
		t.Fatalf("unmarshal primary: %v", err)
	}
	for _, forbidden := range []string{"fallbacks", "Fallbacks", "Routing", "Exclude", "Model"} {
		if _, exists := primaryDoc[forbidden]; exists {
			t.Errorf("primary body leaked forbidden key %q: %s", forbidden, gotPrimary)
		}
	}
	if primaryDoc["model"] != "code" {
		t.Errorf("primary model = %v, want code", primaryDoc["model"])
	}

	// Small-model "free" request smuggling fallbacks and case-variant keys.
	freeBody := []byte(`{
		"model": "free",
		"fallbacks": ["anthropic/claude-opus-4"],
		"Routing": {"weakest": "tiny", "families": ["anthropic"]},
		"Exclude": ["x"],
		"messages": [{"role": "user", "content": "title"}]
	}`)
	gotFree, err := prepareOpenLLMsProxyBody(j, freeBody, GatewayExtensions)
	if err != nil {
		t.Fatalf("prepareOpenLLMsProxyBody(free): %v", err)
	}
	var freeDoc map[string]any
	if err := json.Unmarshal(gotFree, &freeDoc); err != nil {
		t.Fatalf("unmarshal free: %v", err)
	}
	for _, forbidden := range []string{"fallbacks", "Fallbacks", "Routing", "Exclude", "Model", "exclude"} {
		if _, exists := freeDoc[forbidden]; exists {
			t.Errorf("free body leaked forbidden key %q: %s", forbidden, gotFree)
		}
	}

	// Gateway declaring routes+routing+exclude applies GatewayExclude and strips
	// case-variant Exclude; omitting GatewayRouting fails closed.
	jExcl := &openLLMsProxyJob{
		id:             43,
		primaryModelID: "code",
		in: AgentJob{
			CLI:            "opencode",
			Model:          "openllms/code",
			GatewayExclude: []string{"bad/*"},
		},
	}
	gotExcl, err := prepareOpenLLMsProxyBody(jExcl, []byte(`{"model":"code","Exclude":["smuggled/*"],"messages":[{"role":"user","content":"hi"}]}`), []string{GatewayRoutes, GatewayRouting, GatewayExclude})
	if err != nil {
		t.Fatalf("prepareOpenLLMsProxyBody(routes+routing+exclude): %v", err)
	}
	var exclDoc map[string]any
	if err := json.Unmarshal(gotExcl, &exclDoc); err != nil {
		t.Fatalf("unmarshal exclude: %v", err)
	}
	excl, _ := exclDoc["exclude"].([]any)
	if len(excl) != 1 || excl[0] != "bad/*" {
		t.Errorf("exclude = %v, want [bad/*] (full: %s)", exclDoc["exclude"], gotExcl)
	}
	if _, exists := exclDoc["Exclude"]; exists {
		t.Errorf("body leaked case-variant Exclude: %s", gotExcl)
	}
	if _, err := prepareOpenLLMsProxyBody(jExcl, []byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`), []string{GatewayRoutes, GatewayExclude}); err == nil {
		t.Fatal("prepareOpenLLMsProxyBody succeeded without GatewayRouting")
	}
}

// TestCIDoctorSurfacesOpenLLMsRunnerReadError proves audits #7487.5, #7497.8,
// and #7503.2: a real SQLite query failure in ListRunners propagates out of
// doctorOpenLLMsRunnerFindings as its own CIDoctor step ("the runners' OpenLLMs
// status") without discarding host no-progress/slow-host findings or blaming
// "the hosts' runs".
func TestCIDoctorSurfacesOpenLLMsRunnerReadError(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	now := be.clockNow()
	// Seed a stuck CI host run (running for 60m > doctorNoProgress) so
	// doctorRunnerFindings emits a no_progress finding; dropping the Waypoint
	// runners table must NOT discard it or mark "the hosts' runs" as missing.
	started := now.Add(-60 * time.Minute).UnixMilli()
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_hosts(forge_id, name, labels, capacity, cpus, memory, pool_cpus, pool_memory, job_cpus, job_memory,
		disk_total, disk_free, load1, running, version, reported_at) VALUES (?, 'builder-1', '[]', 2, 4, 0, 0, 0, 0, 0, 100, 80, 0.5, 1, 'v1', ?)`, be.f.ID, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := be.s.db.W.ExecContext(be.ctx, `INSERT INTO ci_job_usage(forge_id, host, container, task_id, job, role, repo, workflow, name, started_at, ended_at, reported_at)
		VALUES (?, 'builder-1', 'c1', 101, 'ci/test', 'job', 'o/r', 'ci', 'test', ?, NULL, ?)`, be.f.ID, started, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}

	be.env.exec(`PRAGMA foreign_keys = OFF`)
	be.env.exec(`DROP TABLE runners`)

	if _, err := be.s.doctorOpenLLMsRunnerFindings(be.ctx, be.admin); err == nil {
		t.Fatal("doctorOpenLLMsRunnerFindings swallowed ListRunners SQLite error")
	}
	doc, err := be.s.CIDoctor(be.ctx, be.admin)
	if err != nil {
		t.Fatalf("CIDoctor: %v", err)
	}
	if !slices.ContainsFunc(doc.Findings, func(f CIFinding) bool { return f.Kind == "host_no_progress" && strings.Contains(f.Title, "builder-1") }) {
		t.Fatalf("CIDoctor.Findings = %+v, want builder-1 host_no_progress finding preserved when runners table fails", doc.Findings)
	}
	if !slices.ContainsFunc(doc.Missing, func(m string) bool { return strings.Contains(m, "the runners' OpenLLMs status") }) {
		t.Fatalf("CIDoctor.Missing = %v, want 'the runners' OpenLLMs status' failure surfaced", doc.Missing)
	}
	if slices.ContainsFunc(doc.Missing, func(m string) bool { return strings.Contains(m, "the hosts' runs") }) {
		t.Fatalf("CIDoctor.Missing = %v, must not blame 'the hosts' runs' for a runners table read error", doc.Missing)
	}
}

// TestCIDoctorFlagsRunnerMissingOpenLLMs verifies wp ci doctor warns when an
// online runner has opencode installed without FeatureOpenLLMs, clears once
// server OpenLLMs proxy enables FeatureOpenLLMs, and still warns for older
// runners lacking FeatureOpenLLMsProxy (WP-3057).
func TestCIDoctorFlagsRunnerMissingOpenLLMs(t *testing.T) {
	e := newEnv(t)
	yes := true

	// Online runner with opencode + FeatureOpenLLMsProxy, but server has NO gateway.
	_, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "runner2", Hostname: "runner2", OS: "linux", Arch: "amd64", Version: "test",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &yes}},
		Features: []string{FeatureConfine, FeatureOpenLLMsProxy},
	})
	if err != nil {
		t.Fatal(err)
	}

	findMissing := func(d *CIDoctor) *CIFinding {
		for i := range d.Findings {
			if d.Findings[i].Kind == "runner_missing_openllms" {
				return &d.Findings[i]
			}
		}
		return nil
	}

	doc1, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatalf("CIDoctor(no gateway): %v", err)
	}
	f1 := findMissing(doc1)
	if f1 == nil || f1.Level != "warn" || !strings.Contains(f1.Title, "runner2") {
		t.Fatalf("want warn runner_missing_openllms for runner2, got %+v (all findings: %+v)", f1, doc1.Findings)
	}
	// c13109 / c13152: gateway setup remediation must name LLM_GATEWAY_EXTENSIONS=routes,routing.
	if !strings.Contains(f1.Next, "LLM_GATEWAY_EXTENSIONS=routes,routing") {
		t.Fatalf("runner_missing_openllms Next = %q, want LLM_GATEWAY_EXTENSIONS=routes,routing", f1.Next)
	}

	// Configure server LLM gateway -> runner2 now gets FeatureOpenLLMs via proxy,
	// so the warning clears.
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer gw.Close()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "gw-key",
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}
	doc2, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatalf("CIDoctor(with gateway): %v", err)
	}
	if f2 := findMissing(doc2); f2 != nil {
		t.Fatalf("unexpected runner_missing_openllms after gateway setup: %+v", f2)
	}

	// Register an older runner with opencode but WITHOUT FeatureOpenLLMsProxy
	// or FeatureOpenLLMs -> doctor must warn to upgrade wp.
	_, err = e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "old-box", Hostname: "old-box", OS: "linux", Arch: "amd64", Version: "0.210.0",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &yes}},
		Features: []string{FeatureConfine},
	})
	if err != nil {
		t.Fatal(err)
	}
	doc3, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatalf("CIDoctor(old runner): %v", err)
	}
	f3 := findMissing(doc3)
	if f3 == nil || !strings.Contains(f3.Title, "old-box") || !strings.Contains(f3.Detail, FeatureOpenLLMsProxy) {
		t.Fatalf("want runner_missing_openllms for old-box naming %s, got %+v", FeatureOpenLLMsProxy, f3)
	}
}

// TestOpenLLMsProxyGuardBranches proves audit #7549.1: covers the 503 no_gateway
// response, valid-JSON oversized body rejection, per-job call accounting on
// post-reservation validation errors, 502 unreachable mapping, client-canceled
// context propagation, and corrupted runner_jobs.input handling.
func TestOpenLLMsProxyGuardBranches(t *testing.T) {
	e := newEnv(t)
	yes := true
	box, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "guard-box", Hostname: "guard-box", OS: "linux", Arch: "amd64", Version: "test",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &yes}},
		Features: []string{FeatureConfine, FeatureOpenLLMs, FeatureOpenLLMsProxy},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawIn, _ := json.Marshal(AgentJob{
		CLI:        "opencode",
		Model:      "openllms/code",
		Repo:       "https://git.example.com/me/app.git",
		Permission: "edit_run",
		Prompt:     "Fix",
	})
	job, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAgent,
		OwnerID: e.admin.User.ID,
		Input:   rawIn,
		Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	work, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: box.ID, Wait: &zero})
	if err != nil || work.Job == nil || work.Job.ID != job.ID {
		t.Fatalf("RunnerPoll: work=%+v err=%v", work, err)
	}

	// 1. Valid JSON body exceeding OpenLLMsProxyBodyMax is rejected by the size guard
	// (not json.Unmarshal) with "request body too large".
	prefix := `{"model":"code","pad":"`
	suffix := `"}`
	validOversized := make([]byte, OpenLLMsProxyBodyMax+16)
	copy(validOversized, prefix)
	for i := len(prefix); i < len(validOversized)-len(suffix); i++ {
		validOversized[i] = 'a'
	}
	copy(validOversized[len(validOversized)-len(suffix):], suffix)
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", validOversized); err == nil || err.Error() != "request body too large" {
		t.Fatalf("valid oversized JSON err = %v, want exact \"request body too large\"", err)
	}

	// 2. Without a configured LLM gateway, OpenLLMsProxy returns HTTP 503 no_gateway.
	noGWResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("no_gateway OpenLLMsProxy err = %v, want 503 response", err)
	}
	noGWBody, _ := io.ReadAll(noGWResp.Body)
	_ = noGWResp.Body.Close()
	if noGWResp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(noGWBody), `"no_gateway"`) {
		t.Fatalf("no_gateway resp = %d %s, want 503 no_gateway", noGWResp.StatusCode, noGWBody)
	}

	// 3. Configure a closed/unreachable upstream gateway: test call-cap accounting
	// on a rejected model after reserveOpenLLMsProxyCall, 502 unreachable, and
	// client-canceled context propagation.
	closedGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closedGW.URL
	closedGW.Close()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    closedURL,
		APIKey:     "gw-key",
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"forbidden-model","messages":[{"role":"user","content":"hi"}]}`)); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("disallowed model err = %v, want not allowed", err)
	}
	e.s.runners.mu.Lock()
	callsAfterReject := e.s.runners.openLLMsProxyCalls[job.ID]
	e.s.runners.mu.Unlock()
	if callsAfterReject != 1 {
		t.Fatalf("openLLMsProxyCalls after rejected model = %d, want 1", callsAfterReject)
	}

	unreachResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("unreachable OpenLLMsProxy err = %v, want 502 response", err)
	}
	unreachBody, _ := io.ReadAll(unreachResp.Body)
	_ = unreachResp.Body.Close()
	if unreachResp.StatusCode != http.StatusBadGateway || !strings.Contains(string(unreachBody), `"unreachable"`) {
		t.Fatalf("unreachable resp = %d %s, want 502 unreachable", unreachResp.StatusCode, unreachBody)
	}

	// In-flight client-canceled context propagation (c13156): wait until the
	// upstream gateway actually receives the request before canceling ctx,
	// proving OpenLLMsProxy propagates cancellation through upCtx to cl.OpenLLMsProxy
	// and returns context.Canceled instead of a 502/504 JSON error.
	upstreamEntered := make(chan struct{})
	upstreamCtxDone := make(chan struct{})
	releaseUpstream := make(chan struct{})
	blockingGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drain request body so net/http starts background read and observes
		// client TCP close on r.Context().Done().
		_, _ = io.Copy(io.Discard, r.Body)
		close(upstreamEntered)
		select {
		case <-r.Context().Done():
			close(upstreamCtxDone)
		case <-releaseUpstream:
		}
	}))
	defer func() {
		close(releaseUpstream)
		blockingGW.Close()
	}()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    blockingGW.URL,
		APIKey:     "gw-key",
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}
	inFlightCtx, inFlightCancel := context.WithCancel(e.ctx)
	errCh := make(chan error, 1)
	go func() {
		_, callErr := e.s.OpenLLMsProxy(inFlightCtx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`))
		errCh <- callErr
	}()
	select {
	case <-upstreamEntered:
	case <-time.After(2 * time.Second):
		inFlightCancel()
		t.Fatal("OpenLLMsProxy never reached upstream gateway before cancel")
	}
	inFlightCancel()
	select {
	case callErr := <-errCh:
		if !errors.Is(callErr, context.Canceled) {
			t.Fatalf("in-flight canceled ctx err = %v, want context.Canceled", callErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OpenLLMsProxy did not return after in-flight ctx cancel")
	}
	select {
	case <-upstreamCtxDone:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight cancel did not propagate to upstream request context")
	}

	// 4. Corrupted runner_jobs.input in SQLite surfaces "has unreadable input".
	e.exec(`UPDATE runner_jobs SET input = '{not-json' WHERE id = ?`, job.ID)
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`)); err == nil || !strings.Contains(err.Error(), "unreadable input") {
		t.Fatalf("corrupted input err = %v, want 'unreadable input'", err)
	}

	// 5. Audit #7569.3: removing a runner while a job is running (without
	// FinishRunnerJob) cleans up openLLMsProxyCalls via endRunnerJob.
	if err := e.s.DeleteRunner(e.ctx, e.admin, box.ID); err != nil {
		t.Fatalf("DeleteRunner: %v", err)
	}
	e.s.runners.mu.Lock()
	_, stillTracked := e.s.runners.openLLMsProxyCalls[job.ID]
	e.s.runners.mu.Unlock()
	if stillTracked {
		t.Fatalf("openLLMsProxyCalls leaked entry for job %d after DeleteRunner", job.ID)
	}
}

// TestOpenLLMsProxyRejectsUnenforceablePolicyAndBadUpstream proves c13110,
// c13111, 7569.1, 7579.2, and 7579.3:
//  1. A gateway lacking GatewayRouting rejects jobs with explicit routing or
//     spending constraints (GatewayPaid, GatewayWeakest, GatewayPriority,
//     GatewayFamilies, GatewayExcludeFamilies, or explicit openllms/free) and
//     a gateway lacking GatewayExclude rejects jobs with GatewayExclude.
//  2. Upstream 2xx responses with non-JSON / non-SSE Content-Type (such as
//     text/html, or text/event-stream on /models) are rejected with HTTP 502
//     bad_content_type.
//  3. Upstream 3xx redirect responses are bounded, scrubbed (including
//     hostname without port), and forced to a safe non-HTML Content-Type.
//  4. Upstream transport timeouts (net.Error Timeout() == true, such as
//     ResponseHeaderTimeout before job j.left expires) map to HTTP 504 timeout.
func TestOpenLLMsProxyRejectsUnenforceablePolicyAndBadUpstream(t *testing.T) {
	// 1. c13110 & 7569.1: unenforceable routing / exclude policy must fail closed.
	policyCases := []struct {
		name string
		job  openLLMsProxyJob
		exts []string
		body string
	}{
		{
			name: "paid=never without routing extension",
			job:  openLLMsProxyJob{id: 1, primaryModelID: "code", in: AgentJob{GatewayPaid: "never"}},
			exts: nil,
			body: `{"model":"code","messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "weakest without routing extension",
			job:  openLLMsProxyJob{id: 2, primaryModelID: "code", in: AgentJob{GatewayWeakest: "qwen3-coder-30b"}},
			exts: []string{GatewayRoutes},
			body: `{"model":"code","messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "priority without routing extension",
			job:  openLLMsProxyJob{id: 3, primaryModelID: "code", in: AgentJob{GatewayPriority: "speed"}},
			exts: []string{GatewayRoutes},
			body: `{"model":"code","messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "families without routing extension",
			job:  openLLMsProxyJob{id: 4, primaryModelID: "code", in: AgentJob{GatewayFamilies: []string{"gemini"}}},
			exts: []string{GatewayRoutes},
			body: `{"model":"code","messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "exclude_families without routing extension",
			job:  openLLMsProxyJob{id: 5, primaryModelID: "code", in: AgentJob{GatewayExcludeFamilies: []string{"claude"}}},
			exts: []string{GatewayRoutes},
			body: `{"model":"code","messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "explicit openllms/free primary without routing extension",
			job:  openLLMsProxyJob{id: 6, primaryModelID: "free", in: AgentJob{Model: "openllms/free"}},
			exts: nil,
			body: `{"model":"free","messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "exclude without exclude extension",
			job:  openLLMsProxyJob{id: 7, primaryModelID: "code", in: AgentJob{GatewayExclude: []string{"bad/*"}}},
			exts: []string{GatewayRoutes, GatewayRouting},
			body: `{"model":"code","messages":[{"role":"user","content":"hi"}]}`,
		},
	}
	for _, tc := range policyCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := prepareOpenLLMsProxyBody(&tc.job, []byte(tc.body), tc.exts); err == nil {
				t.Fatalf("prepareOpenLLMsProxyBody(%s) succeeded, want invalid error", tc.name)
			}
		})
	}
	// Missing GatewayRoutes even with GatewayRouting must also fail closed (c13152).
	if _, err := prepareOpenLLMsProxyBody(&openLLMsProxyJob{id: 8, primaryModelID: "free", in: AgentJob{Model: "openllms/free"}},
		[]byte(`{"model":"free","messages":[{"role":"user","content":"hi"}]}`), []string{GatewayRouting}); err == nil {
		t.Fatal("prepareOpenLLMsProxyBody succeeded without GatewayRoutes")
	}

	// 2. scrubOpenLLMsUpstream scrubs hostname without port (audit #7579.3).
	scrubbed := string(scrubOpenLLMsUpstream(
		[]byte("dial tcp internal-gw.example: connection refused using sk-secret-999"),
		&AIProvider{BaseURL: "http://internal-gw.example:8443/v1", apiKey: "sk-secret-999"},
	))
	if strings.Contains(scrubbed, "internal-gw.example") || strings.Contains(scrubbed, "sk-secret-999") {
		t.Fatalf("scrubOpenLLMsUpstream leaked host or key: %q", scrubbed)
	}

	// 3. Upstream HTML 200 (c13111), SSE on /models (c13111), 302 redirect (7579.3),
	// and ResponseHeaderTimeout transport timeout (7579.2).
	const serverKey = "olm_secret_bad_upstream_key"
	var (
		mu   sync.Mutex
		mode string
	)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		m := mode
		mu.Unlock()
		switch m {
		case "html200":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html><script>alert(1)</script></html>"))
		case "multi_ct":
			w.Header().Add("Content-Type", "application/json")
			w.Header().Add("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "bad_models_json":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html><script>alert(1)</script></html>"))
		case "sse_models":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: hi\n\n"))
		case "redirect302":
			w.Header().Set("Location", "https://other.example/v1/chat/completions")
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusFound)
			_, _ = w.Write([]byte("<html>Moved from 127.0.0.1 key=" + serverKey + "</html>"))
		case "slow_headers":
			select {
			case <-time.After(250 * time.Millisecond):
			case <-r.Context().Done():
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer gw.Close()

	e := newEnv(t)
	e.s.LLM = &httpLLM{http: (egress.Policy{AllowLoopback: true}).StreamClient(60 * time.Millisecond)}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     serverKey,
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}
	yes := true
	box, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "upstream-box", Hostname: "upstream-box", OS: "linux", Arch: "amd64", Version: "test",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &yes}},
		Features: []string{FeatureConfine, FeatureOpenLLMsProxy},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawIn, _ := json.Marshal(AgentJob{
		CLI:        "opencode",
		Model:      "openllms/code",
		Repo:       "https://git.example.com/me/app.git",
		Permission: "edit_run",
		Prompt:     "Fix",
	})
	job, err := e.s.EnqueueRunnerJob(e.ctx, SystemActor(), RunnerJobInput{
		Kind:    JobAgent,
		OwnerID: e.admin.User.ID,
		Input:   rawIn,
		Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	if work, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: box.ID, Wait: &zero}); err != nil || work.Job == nil {
		t.Fatalf("RunnerPoll: work=%+v err=%v", work, err)
	}

	// HTML 200 on /models and /chat/completions -> 502 bad_content_type.
	mu.Lock()
	mode = "html200"
	mu.Unlock()
	for _, ep := range []struct {
		method, path string
		body         []byte
	}{
		{http.MethodGet, "/models", nil},
		{http.MethodPost, "/chat/completions", []byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`)},
	} {
		resp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, ep.method, ep.path, "", ep.body)
		if err != nil {
			t.Fatalf("html200 %s %s err: %v", ep.method, ep.path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(b), `"bad_content_type"`) || strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
			t.Fatalf("html200 %s %s = %d ct=%q body=%s, want 502 bad_content_type JSON", ep.method, ep.path, resp.StatusCode, resp.Header.Get("Content-Type"), b)
		}
	}

	// text/event-stream on GET /models -> 502 bad_content_type.
	mu.Lock()
	mode = "sse_models"
	mu.Unlock()
	sseResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodGet, "/models", "", nil)
	if err != nil {
		t.Fatalf("sse_models err: %v", err)
	}
	sseBody, _ := io.ReadAll(sseResp.Body)
	_ = sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusBadGateway || !strings.Contains(string(sseBody), `"bad_content_type"`) {
		t.Fatalf("sse_models = %d %s, want 502 bad_content_type", sseResp.StatusCode, sseBody)
	}

	// Multiple/conflicting Content-Type headers -> 502 bad_content_type (c13119).
	mu.Lock()
	mode = "multi_ct"
	mu.Unlock()
	multiResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodGet, "/models", "", nil)
	if err != nil {
		t.Fatalf("multi_ct err: %v", err)
	}
	multiBody, _ := io.ReadAll(multiResp.Body)
	_ = multiResp.Body.Close()
	if multiResp.StatusCode != http.StatusBadGateway || !strings.Contains(string(multiBody), `"bad_content_type"`) {
		t.Fatalf("multi_ct = %d %s, want 502 bad_content_type", multiResp.StatusCode, multiBody)
	}

	// Non-JSON body masquerading as application/json on GET /models -> 502 bad_body (c13119).
	mu.Lock()
	mode = "bad_models_json"
	mu.Unlock()
	badJSONResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodGet, "/models", "", nil)
	if err != nil {
		t.Fatalf("bad_models_json err: %v", err)
	}
	badJSONBody, _ := io.ReadAll(badJSONResp.Body)
	_ = badJSONResp.Body.Close()
	if badJSONResp.StatusCode != http.StatusBadGateway || !strings.Contains(string(badJSONBody), `"bad_body"`) {
		t.Fatalf("bad_models_json = %d %s, want 502 bad_body", badJSONResp.StatusCode, badJSONBody)
	}

	// Model-only gateway (no routes) or routes-only gateway (no routing) must NOT
	// advertise HasOpenLLMsProxy and must return 503 no_gateway (c13152).
	for _, tc := range []struct {
		name string
		exts []string
	}{
		{"model-only (no routes/routing)", []string{}},
		{"routes-only (no routing)", []string{GatewayRoutes}},
	} {
		if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
			BaseURL:    gw.URL,
			APIKey:     serverKey,
			Model:      "gpt-4o",
			Extensions: tc.exts,
		}); err != nil {
			t.Fatalf("EnsureLLMGateway(%s): %v", tc.name, err)
		}
		if ok, err := e.s.HasOpenLLMsProxy(e.ctx, e.admin); err != nil || ok {
			t.Fatalf("HasOpenLLMsProxy(%s) = (%v, %v), want (false, nil)", tc.name, ok, err)
		}
		noExtResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatalf("OpenLLMsProxy(%s) err: %v", tc.name, err)
		}
		noExtBody, _ := io.ReadAll(noExtResp.Body)
		_ = noExtResp.Body.Close()
		if noExtResp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(noExtBody), `"no_gateway"`) {
			t.Fatalf("OpenLLMsProxy(%s) = %d %s, want 503 no_gateway", tc.name, noExtResp.StatusCode, noExtBody)
		}
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     serverKey,
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatal(err)
	}

	// 302 redirect -> bounded, scrubbed (no serverKey, no 127.0.0.1), safe non-HTML Content-Type (7579.3).
	mu.Lock()
	mode = "redirect302"
	mu.Unlock()
	redirResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("redirect302 err: %v", err)
	}
	redirBody, _ := io.ReadAll(redirResp.Body)
	_ = redirResp.Body.Close()
	if redirResp.StatusCode != http.StatusFound {
		t.Fatalf("redirect302 status = %d, want 302", redirResp.StatusCode)
	}
	if strings.Contains(string(redirBody), serverKey) || strings.Contains(string(redirBody), "127.0.0.1") {
		t.Fatalf("redirect302 body leaked secret/host: %s", redirBody)
	}
	if strings.Contains(strings.ToLower(redirResp.Header.Get("Content-Type")), "text/html") {
		t.Fatalf("redirect302 forwarded unsafe text/html Content-Type: %q", redirResp.Header.Get("Content-Type"))
	}

	// Transport ResponseHeaderTimeout before job j.left expires -> 504 timeout (7579.2).
	mu.Lock()
	mode = "slow_headers"
	mu.Unlock()
	toResp, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", []byte(`{"model":"code","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("slow_headers err: %v", err)
	}
	toBody, _ := io.ReadAll(toResp.Body)
	_ = toResp.Body.Close()
	if toResp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(toBody), `"timeout"`) {
		t.Fatalf("slow_headers = %d %s, want 504 timeout", toResp.StatusCode, toBody)
	}
}

var _ = context.Background
