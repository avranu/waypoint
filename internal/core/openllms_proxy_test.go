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
		gotPaths = append(gotPaths, r.Method+" "+r.URL.Path)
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

	// Without a server LLM gateway, a runner advertising FeatureOpenLLMsProxy
	// must NOT receive effective FeatureOpenLLMs.
	if e.s.HasOpenLLMsProxy(e.ctx) {
		t.Fatal("HasOpenLLMsProxy = true before EnsureLLMGateway")
	}
	signedOut := false
	opencodeBox, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "chiron", Hostname: "chiron", OS: "linux", Arch: "amd64", Version: "test",
		CLIs:     []RunnerCLI{{Name: "opencode", SignedIn: &signedOut}},
		Features: []string{FeatureConfine, FeatureAudit, FeatureOpenLLMsProxy},
	})
	if err != nil {
		t.Fatalf("RegisterRunner(chiron): %v", err)
	}
	if slices.Contains(opencodeBox.Features, FeatureOpenLLMs) {
		t.Fatalf("chiron got %q without server gateway: %v", FeatureOpenLLMs, opencodeBox.Features)
	}
	claudeOnlyBox, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "claude-only", Hostname: "claude-only", OS: "linux", Arch: "amd64", Version: "test",
		CLIs:     []RunnerCLI{{Name: "claude"}},
		Features: []string{FeatureConfine, FeatureAudit, FeatureOpenLLMsProxy},
	})
	if err != nil {
		t.Fatalf("RegisterRunner(claude-only): %v", err)
	}

	// Configure Waypoint server's OpenLLMs gateway: chiron (with opencode +
	// FeatureOpenLLMsProxy) immediately gains effective FeatureOpenLLMs even
	// without re-registering, while claude-only (no opencode) does not.
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     serverKey,
		Extensions: GatewayExtensions,
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}
	if !e.s.HasOpenLLMsProxy(e.ctx) {
		t.Fatal("HasOpenLLMsProxy = false after EnsureLLMGateway")
	}
	listed, err := e.s.ListRunners(e.ctx, e.admin, false)
	if err != nil {
		t.Fatalf("ListRunners: %v", err)
	}
	byName := map[string]*Runner{}
	for _, r := range listed {
		byName[r.Name] = r
	}
	if !slices.Contains(byName["chiron"].Features, FeatureOpenLLMs) {
		t.Fatalf("chiron missing effective %q with server gateway: %v", FeatureOpenLLMs, byName["chiron"].Features)
	}
	if !opencodeOpenLLMsReady(byName["chiron"]) {
		t.Fatalf("opencodeOpenLLMsReady(chiron) = false, want true")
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

	// chiron claims the openllms/code job without any local openllms key!
	zero := 0.0
	work, err := e.s.RunnerPoll(e.ctx, e.admin, RunnerPoll{Runner: opencodeBox.ID, Wait: &zero})
	if err != nil || work.Job == nil || work.Job.ID != job.ID {
		t.Fatalf("chiron failed to claim openllms/code job: err=%v work=%+v", err, work)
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

	// Verify server-side routing enforcement and server API key sent upstream.
	mu.Lock()
	if gotAuth != "Bearer "+serverKey {
		t.Fatalf("upstream auth = %q, want Bearer <serverKey>", gotAuth)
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

	// Finished job fails closed.
	if _, err := e.s.FinishRunnerJob(e.ctx, e.admin, job.ID, RunnerFinish{State: "done"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.OpenLLMsProxy(e.ctx, e.admin, job.ID, http.MethodPost, "/chat/completions", "", chatReq); err == nil {
		t.Fatal("finished job allowed OpenLLMsProxy")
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
		Name: "legba", Hostname: "legba", OS: "linux", Arch: "amd64", Version: "test",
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
	if f1 == nil || f1.Level != "warn" || !strings.Contains(f1.Title, "legba") {
		t.Fatalf("want warn runner_missing_openllms for legba, got %+v (all findings: %+v)", f1, doc1.Findings)
	}

	// Configure server LLM gateway -> legba now gets FeatureOpenLLMs via proxy,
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

var _ = context.Background
