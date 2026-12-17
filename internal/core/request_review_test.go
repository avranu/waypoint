package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/requestreview"
	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

type capturedGatewayCall struct {
	Model     string         `json:"model"`
	Fallbacks []string       `json:"fallbacks"`
	Exclude   []string       `json:"exclude"`
	Routing   map[string]any `json:"routing"`
	Messages  []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	Tools []any `json:"tools"`
}

func setupRequestReviewGateway(t *testing.T, r *reqEnv, handler func(w http.ResponseWriter, body capturedGatewayCall)) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, req)
			return
		}
		var body capturedGatewayCall
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		handler(w, body)
	}))
	t.Cleanup(ts.Close)
	if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{
		BaseURL:    ts.URL,
		APIKey:     "test-key",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}
	return ts
}

func writeChatJSON(w http.ResponseWriter, servedModel string, payload any) {
	b, _ := json.Marshal(payload)
	w.Header().Set("Content-Type", "application/json")
	if servedModel != "" {
		w.Header().Set(servedModelHeader, servedModel)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model": servedModel,
		"choices": []map[string]any{
			{"message": map[string]any{"role": "assistant", "content": string(b)}},
		},
	})
}

func TestRequestReviewDispatchesViaOpenLLMsAndExcludesFilingFamily(t *testing.T) {
	r := newReqEnv(t)
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-fable-5-2', cwd = '/home/claude/.cache/waypoint/runner/work/job22121' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var calls []capturedGatewayCall
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		mu.Lock()
		calls = append(calls, body)
		mu.Unlock()
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictMisdirected,
			Summary: "Patch targets an ephemeral runner workdir and guesses a memory limit without checking host logs.",
			Findings: []RequestAdversarialFinding{
				{Severity: "high", Category: "target", Title: "Ephemeral runner worktree", Detail: "No runner allows applying changes inside the temporary runner work directory."},
				{Severity: "medium", Category: "calibration", Title: "Unproven OOM root cause", Detail: "2GiB limit may still fail or slow CI without confirming the kernel OOM log."},
			},
			SuggestedAlternative: "Open a clean PR against main after confirming OOM in CI runner logs.",
		})
	})

	baseContent := "run: golangci-lint run\n"
	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestChange,
		Title:   "WP-2490: bound golangci-lint memory in CI",
		Body:    "CI lint job keeps hitting exit 137.",
		Files: []RequestFileInput{{
			Path:    ".forgejo/workflows/ci.yml",
			BaseSHA: udiff.GitBlobSHA(baseContent),
			Base:    baseContent,
			Content: "run: GOMEMLIMIT=2GiB golangci-lint run --concurrency=2\n",
		}},
	})
	if req.State != RequestOpen {
		t.Fatalf("filing returned state %q, want open", req.State)
	}
	r.s.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("gateway calls = %d, want 1", len(calls))
	}
	got := calls[0]
	if got.Model != gatewayReviewRoute {
		t.Errorf("model = %q, want %q", got.Model, gatewayReviewRoute)
	}
	if !slices.Equal(got.Fallbacks, []string{gatewayFreeRoute}) {
		t.Errorf("fallbacks = %v, want [%s]", got.Fallbacks, gatewayFreeRoute)
	}
	if !slices.Contains(got.Exclude, "*claude*") {
		t.Errorf("exclude = %v, want *claude* to enforce cross-family independence", got.Exclude)
	}
	if got.Routing["paid"] != "fallback" {
		t.Errorf("routing.paid = %v, want fallback", got.Routing["paid"])
	}
	if got.Routing["weakest"] != reviewFloorBar {
		t.Errorf("routing.weakest = %v, want %q", got.Routing["weakest"], reviewFloorBar)
	}
	if len(got.Messages) < 2 || !strings.Contains(got.Messages[1].Content, "GOMEMLIMIT=2GiB") {
		t.Errorf("prompt missing change diff: %+v", got.Messages)
	}

	// Exposed via PeekRequest, ListRequests, and WaitingOnYou.
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatalf("PeekRequest: %v", err)
	}
	rv := peeked.AdversarialReview
	if rv == nil || rv.Status != RequestReviewDone || rv.Verdict != RequestVerdictMisdirected {
		t.Fatalf("AdversarialReview = %+v, want done/misdirected", rv)
	}
	if len(rv.Findings) != 2 || rv.Findings[0].Severity != "high" {
		t.Fatalf("Findings = %+v, want 2 sorted findings", rv.Findings)
	}
	if rv.Model != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("Model = %q, want deepseek/deepseek-v4.1-flash", rv.Model)
	}
	if rv.SuggestedAlternative == "" {
		t.Fatalf("SuggestedAlternative should be populated")
	}

	w, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatalf("WaitingOnYou: %v", err)
	}
	if len(w.Requests) != 1 || w.Requests[0].AdversarialReview == nil || w.Requests[0].AdversarialReview.Verdict != RequestVerdictMisdirected {
		t.Fatalf("WaitingOnYou did not hydrate adversarial review: %+v", w.Requests)
	}
}

func TestRequestReviewSkipsAndCancelsWhenDecidedBeforeCompletion(t *testing.T) {
	r := newReqEnv(t)
	started := make(chan struct{}, 1)
	unblock := make(chan struct{})
	var cancelled atomic.Bool

	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-unblock:
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictAppropriate,
				Summary: "Looks good.",
			})
		case <-time.After(5 * time.Second):
		}
	})

	// Wrap LLM to observe context cancellation cleanly.
	origLLM := r.s.LLM
	r.s.LLM = &cancelObserveLLM{inner: origLLM, onCancel: func() { cancelled.Store(true) }}

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Run database vacuum",
		Cells:   []CellInput{{Command: "sqlite3 wp.db 'VACUUM;'", Dir: "/srv/waypoint"}},
	})

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("review worker did not start in time")
	}

	// Human dismisses the request while the review is still in flight — must never block.
	decided, err := r.s.DecideRequest(r.ctx, r.ana, req.Ref, RequestDecision{Decision: "dismiss", Note: "Not needed"})
	if err != nil {
		t.Fatalf("DecideRequest: %v", err)
	}
	if decided.State != RequestDismissed {
		t.Fatalf("state = %q, want dismissed", decided.State)
	}
	close(unblock)
	r.s.Wait()

	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatalf("PeekRequest: %v", err)
	}
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewSkipped {
		t.Fatalf("AdversarialReview = %+v, want status=skipped after dismissal", peeked.AdversarialReview)
	}
	if !cancelled.Load() {
		t.Errorf("expected in-flight review context to be cancelled when request settled")
	}
}

type cancelObserveLLM struct {
	inner    LLM
	onCancel func()
}

func (c *cancelObserveLLM) Models(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	return c.inner.Models(ctx, p)
}

func (c *cancelObserveLLM) Complete(ctx context.Context, p *AIProvider, model, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	raw, served, err := c.inner.Complete(ctx, p, model, system, prompt, schema)
	if ctx.Err() != nil && c.onCancel != nil {
		c.onCancel()
	}
	return raw, served, err
}

func (c *cancelObserveLLM) CompleteWithFallbacks(ctx context.Context, p *AIProvider, model string, fallbacks []string, system, prompt string, schema map[string]any) (json.RawMessage, string, error) {
	raw, served, err := c.inner.(gatewayLLM).CompleteWithFallbacks(ctx, p, model, fallbacks, system, prompt, schema)
	if ctx.Err() != nil && c.onCancel != nil {
		c.onCancel()
	}
	return raw, served, err
}

func TestRequestReviewDegradesGracefullyOnGatewayError(t *testing.T) {
	r := newReqEnv(t)
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		http.Error(w, `{"error":{"message":"upstream unavailable"}}`, http.StatusBadGateway)
	})

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Restart worker",
		Cells:   []CellInput{{Command: "systemctl restart waypoint-runner"}},
	})
	r.s.Wait()

	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatalf("PeekRequest: %v", err)
	}
	if peeked.State != RequestOpen {
		t.Fatalf("request state = %q, want open despite gateway error", peeked.State)
	}
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewError || peeked.AdversarialReview.Error == "" {
		t.Fatalf("AdversarialReview = %+v, want status=error with public message", peeked.AdversarialReview)
	}

	// Human can still decide normally even when review errored.
	decided, err := r.s.DecideRequest(r.ctx, r.ana, req.Ref, RequestDecision{Decision: "done"})
	if err != nil {
		t.Fatalf("DecideRequest after review error: %v", err)
	}
	if decided.State != RequestDone {
		t.Fatalf("state = %q, want done", decided.State)
	}
}

func TestRequestReviewNeverUsesDirectOpenCode(t *testing.T) {
	r := newReqEnv(t)
	var called atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(ts.Close)

	name, kind, base := "opencode-zen", "opencode", ts.URL
	p, err := r.s.CreateAIProvider(r.ctx, r.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetAITask(r.ctx, r.admin, requestReviewAITask, p.ID, "opencode/deepseek-v4.1-flash-free", nil); err != nil {
		t.Fatal(err)
	}

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Run script",
		Cells:   []CellInput{{Command: "echo hi"}},
	})
	r.s.Wait()

	if called.Load() != 0 {
		t.Fatalf("direct opencode provider was called %d times, want 0", called.Load())
	}
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if peeked.AdversarialReview != nil {
		t.Fatalf("expected no review when only direct opencode is configured, got %+v", peeked.AdversarialReview)
	}
}

func TestRequestReviewFallsBackWithoutExcludeWhenNeeded(t *testing.T) {
	r := newReqEnv(t)
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-sonnet-5-5' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var excludes [][]string
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		mu.Lock()
		excludes = append(excludes, body.Exclude)
		mu.Unlock()
		if len(body.Exclude) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"no cross-family model available"}}`))
			return
		}
		writeChatJSON(w, "anthropic/claude-sonnet-5-5", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "Command is properly scoped and reversible.",
		})
	})

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Clear cache dir",
		Cells:   []CellInput{{Command: "rm -rf /tmp/test-cache"}},
	})
	r.s.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(excludes) < 2 {
		t.Fatalf("expected at least 2 gateway attempts (excluded then fallback), got %d", len(excludes))
	}
	if !slices.Contains(excludes[0], "*claude*") {
		t.Errorf("first attempt exclude = %v, want *claude*", excludes[0])
	}
	if len(excludes[len(excludes)-1]) != 0 {
		t.Errorf("fallback attempt exclude = %v, want empty", excludes[len(excludes)-1])
	}
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewDone || peeked.AdversarialReview.Verdict != RequestVerdictAppropriate {
		t.Fatalf("AdversarialReview = %+v, want done/appropriate", peeked.AdversarialReview)
	}
}

func TestRequestReviewSkipsBriefQuestion(t *testing.T) {
	r := newReqEnv(t)
	var called atomic.Int32
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		called.Add(1)
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "ok",
		})
	})

	req := r.ask(RequestInput{
		Project:   r.p.Key,
		Kind:      RequestQuestion,
		Title:     "Continue?",
		Questions: []Question{{Question: "Continue?", Choices: []Choice{{Label: "Yes"}, {Label: "No"}}}},
	})
	r.s.Wait()

	if called.Load() != 0 {
		t.Fatalf("brief question should not invoke reviewer, got %d calls", called.Load())
	}
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if peeked.AdversarialReview != nil {
		t.Fatalf("brief question should have nil AdversarialReview, got %+v", peeked.AdversarialReview)
	}
}
