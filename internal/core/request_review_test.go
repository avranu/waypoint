package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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
		reqID := req.Header.Get("X-Request-ID")
		// Background request safety screening (WP-2498) shares the test gateway
		// when a request is filed; answer its decide and task_safety calls
		// cleanly while forwarding request_review and other test calls (e.g.
		// EstimateIssue) to handler.
		if strings.HasPrefix(reqID, "wp-alignment") {
			writeChatJSON(w, "test/safety-decide", map[string]any{"answers": []any{}})
			return
		}
		if len(body.Messages) >= 2 && strings.HasPrefix(body.Messages[1].Content, "Review this human request") {
			writeChatJSON(w, "test/safety", map[string]any{"flags": []string{}, "reason": ""})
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
	if got.Routing["paid"] != "never" {
		t.Errorf("routing.paid = %v, want never", got.Routing["paid"])
	}
	if got.Routing["weakest"] != elevatedAuditBar {
		t.Errorf("routing.weakest = %v, want %q", got.Routing["weakest"], elevatedAuditBar)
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

func TestRequestReviewFreeOnlyNoModelAtBarRequeuesWithoutBurningAttemptsOrPoisoningSharedPark(t *testing.T) {
	r := newReqEnv(t)
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, req)
			return
		}
		var body capturedGatewayCall
		_ = json.NewDecoder(req.Body).Decode(&body)
		reqID := req.Header.Get("X-Request-ID")
		if strings.HasPrefix(reqID, "wp-alignment") {
			writeChatJSON(w, "test/safety-decide", map[string]any{"answers": []any{}})
			return
		}
		if len(body.Messages) >= 2 && strings.HasPrefix(body.Messages[1].Content, "Review this human request") {
			writeChatJSON(w, "test/safety", map[string]any{"flags": []string{}, "reason": ""})
			return
		}
		hits.Add(1)
		w.Header().Set("Retry-After", "600")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"no free model at review floor"}}`))
	}))
	defer ts.Close()
	if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{
		BaseURL:    ts.URL,
		APIKey:     "test-key",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}
	pid := r.s.gatewayID(r.ctx)

	baseContent := "run: golangci-lint run\n"
	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestChange,
		Title:   "WP-2870: test free-only no_model_at_bar wait",
		Body:    "Check requeue behavior.",
		Files: []RequestFileInput{{
			Path:    ".forgejo/workflows/ci.yml",
			BaseSHA: udiff.GitBlobSHA(baseContent),
			Base:    baseContent,
			Content: "run: GOMEMLIMIT=2GiB golangci-lint run\n",
		}},
	})
	r.s.Wait()

	// Review must stay pending with 0 attempts burned (not error).
	var status string
	var attempts int
	if err := r.s.db.R.QueryRow(`SELECT status, attempts FROM request_reviews WHERE request_id = ?`, req.ID).Scan(&status, &attempts); err != nil {
		t.Fatalf("read request_reviews: %v", err)
	}
	if status != RequestReviewPending || attempts != 0 {
		t.Fatalf("request_reviews = (status=%q attempts=%d), want (pending, 0)", status, attempts)
	}
	// Shared review,free askPark and normalWaits must remain completely unpoisoned.
	if w := r.s.askParkedTask(pid, gatewayReviewRoute+","+gatewayFreeRoute, "", "review"); w != nil {
		t.Fatalf("request_review free-only no_model_at_bar poisoned shared review,free askPark: %+v", w)
	}
	if r.s.normalWaits(pid) {
		t.Fatal("request_review free-only no_model_at_bar flipped normalWaits(pid) to true")
	}
	// Sweeping again during the Retry-After window must back off cleanly without hitting upstream.
	before := hits.Load()
	r.s.sweepRequestReviews(r.ctx)
	r.s.Wait()
	if after := hits.Load(); after != before {
		t.Fatalf("sweepRequestReviews hit upstream %d more times during Retry-After park, want 0", after-before)
	}
}

func TestRequestReviewExcludedTransientNoModelAtBarWaitsInsteadOfDroppingExclude(t *testing.T) {
	t.Run("transient_retry_after_keeps_exclusion_and_requeues", func(t *testing.T) {
		r := newReqEnv(t)
		if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-sonnet-4-6' WHERE id = ?`, r.session); err != nil {
			t.Fatal(err)
		}
		var excludedHits, unexcludedHits atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, req)
				return
			}
			var body capturedGatewayCall
			_ = json.NewDecoder(req.Body).Decode(&body)
			reqID := req.Header.Get("X-Request-ID")
			if strings.HasPrefix(reqID, "wp-alignment") {
				writeChatJSON(w, "test/safety-decide", map[string]any{"answers": []any{}})
				return
			}
			if len(body.Messages) >= 2 && strings.HasPrefix(body.Messages[1].Content, "Review this human request") {
				writeChatJSON(w, "test/safety", map[string]any{"flags": []string{}, "reason": ""})
				return
			}
			if slices.Contains(body.Exclude, "*claude*") {
				excludedHits.Add(1)
				w.Header().Set("Retry-After", "600")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"no free cross-family model"}}`))
				return
			}
			unexcludedHits.Add(1)
			writeChatJSON(w, "anthropic/claude-sonnet-4-6", requestreview.Answer{
				Verdict: RequestVerdictAppropriate,
				Summary: "Same-family fallback should not run on Retry-After.",
			})
		}))
		defer ts.Close()
		if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{
			BaseURL:    ts.URL,
			APIKey:     "test-key",
			Extensions: slices.Clone(GatewayExtensions),
		}); err != nil {
			t.Fatalf("EnsureLLMGateway: %v", err)
		}
		pid := r.s.gatewayID(r.ctx)

		baseContent := "run: golangci-lint run\n"
		req := r.ask(RequestInput{
			Project: r.p.Key,
			Kind:    RequestChange,
			Title:   "WP-2870: excluded request review transient Retry-After wait",
			Body:    "Verify cross-family exclusion is not dropped on Retry-After.",
			Files: []RequestFileInput{{
				Path:    ".forgejo/workflows/ci.yml",
				BaseSHA: udiff.GitBlobSHA(baseContent),
				Base:    baseContent,
				Content: "run: GOMEMLIMIT=2GiB golangci-lint run\n",
			}},
		})
		r.s.Wait()

		if excludedHits.Load() != 1 || unexcludedHits.Load() != 0 {
			t.Fatalf("gateway hits = (excluded=%d, unexcluded=%d), want (1, 0)", excludedHits.Load(), unexcludedHits.Load())
		}
		var status string
		var attempts int
		if err := r.s.db.R.QueryRow(`SELECT status, attempts FROM request_reviews WHERE request_id = ?`, req.ID).Scan(&status, &attempts); err != nil {
			t.Fatalf("read request_reviews: %v", err)
		}
		if status != RequestReviewPending || attempts != 0 {
			t.Fatalf("request_reviews = (status=%q attempts=%d), want (pending, 0)", status, attempts)
		}
		if w := r.s.askParkedTask(pid, gatewayReviewRoute+","+gatewayFreeRoute, "", "review"); w != nil {
			t.Fatalf("excluded request_review poisoned shared review,free askPark: %+v", w)
		}
		if r.s.normalWaits(pid) {
			t.Fatal("excluded request_review flipped normalWaits(pid) to true")
		}
		r.s.sweepRequestReviews(r.ctx)
		r.s.Wait()
		if excludedHits.Load() != 1 || unexcludedHits.Load() != 0 {
			t.Fatalf("sweep during Retry-After hit upstream again: excluded=%d unexcluded=%d, want (1, 0)", excludedHits.Load(), unexcludedHits.Load())
		}
	})

	t.Run("permanent_no_retry_after_still_falls_back_same_family", func(t *testing.T) {
		r := newReqEnv(t)
		if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-sonnet-4-6' WHERE id = ?`, r.session); err != nil {
			t.Fatal(err)
		}
		var excludedHits, unexcludedHits atomic.Int32
		setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
			if slices.Contains(body.Exclude, "*claude*") {
				excludedHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"no cross-family model exists at bar"}}`))
				return
			}
			unexcludedHits.Add(1)
			writeChatJSON(w, "anthropic/claude-sonnet-4-6", requestreview.Answer{
				Verdict: RequestVerdictAppropriate,
				Summary: "Fallback completed when no cross-family model exists.",
			})
		})

		baseContent := "run: golangci-lint run\n"
		req := r.ask(RequestInput{
			Project: r.p.Key,
			Kind:    RequestChange,
			Title:   "WP-2870: permanent no_model_at_bar falls back once",
			Body:    "Verify permanent no_model_at_bar without Retry-After falls back.",
			Files: []RequestFileInput{{
				Path:    ".forgejo/workflows/ci.yml",
				BaseSHA: udiff.GitBlobSHA(baseContent),
				Base:    baseContent,
				Content: "run: GOMEMLIMIT=2GiB golangci-lint run\n",
			}},
		})
		r.s.Wait()

		if excludedHits.Load() != 1 || unexcludedHits.Load() != 1 {
			t.Fatalf("gateway hits = (excluded=%d, unexcluded=%d), want (1, 1)", excludedHits.Load(), unexcludedHits.Load())
		}
		peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
		if err != nil {
			t.Fatalf("PeekRequest: %v", err)
		}
		rv := peeked.AdversarialReview
		if rv == nil || rv.Status != RequestReviewDone || !rv.SameFamily {
			t.Fatalf("AdversarialReview = %+v, want done with SameFamily=true", rv)
		}
	})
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

	var logBuf bytes.Buffer
	origLog := r.s.log
	r.s.log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	defer func() { r.s.log = origLog }()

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
	if !strings.Contains(logBuf.String(), "no OpenLLMs model configured") {
		t.Fatalf("expected skip log when no OpenLLMs model is configured, got %q", logBuf.String())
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
	if !peeked.AdversarialReview.SameFamily {
		t.Errorf("expected SameFamily=true when fallback answered with filing family model")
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
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewSkipped {
		t.Fatalf("brief question should record skipped AdversarialReview so sweep skips it, got %+v", peeked.AdversarialReview)
	}
}

type fakeBranchForge struct {
	ForgeClient
	defaultBranch string
	branches      map[string]string
	files         map[string]map[string]string // ref -> path -> content
}

func (f *fakeBranchForge) DefaultBranch(_ context.Context, _ *Forge, _ string) (string, error) {
	return f.defaultBranch, nil
}

func (f *fakeBranchForge) FileBlobSHA(_ context.Context, _ *Forge, _, _, _ string) (string, error) {
	return "", nil
}

func (f *fakeBranchForge) CommitFiles(_ context.Context, _ *Forge, _ string, _ CommitInput) (*ForgeCommit, error) {
	return nil, nil
}

func (f *fakeBranchForge) CreatePR(_ context.Context, _ *Forge, _ string, _ NewPR) (*ForgePR, error) {
	return nil, nil
}

func (f *fakeBranchForge) BranchHead(_ context.Context, _ *Forge, _, branch string) (string, error) {
	if sha, ok := f.branches[branch]; ok {
		return sha, nil
	}
	return "", ErrNotFound
}

func (f *fakeBranchForge) GetPR(_ context.Context, _ *Forge, _ string, _ int) (*ForgePR, error) {
	return nil, ErrNotFound
}

func (f *fakeBranchForge) PRDiff(_ context.Context, _ *Forge, _ string, _ *ForgePR) (string, error) {
	return "", ErrNotFound
}

func (f *fakeBranchForge) FileAt(_ context.Context, _ *Forge, _, path, ref string) (string, error) {
	if m, ok := f.files[ref]; ok {
		if body, ok := m[path]; ok {
			return body, nil
		}
	}
	return "", ErrNotFound
}

func (f *fakeBranchForge) ReviewBodies(_ context.Context, _ *Forge, _ string, _ int) ([]ForgeComment, error) {
	return nil, nil
}

func (f *fakeBranchForge) PostReview(_ context.Context, _ *Forge, _ string, _ *ForgePR, _ string, _ []LineComment) (*PostedReview, error) {
	return nil, nil
}

func (f *fakeBranchForge) React(_ context.Context, _ *Forge, _ string, _ int, _, _ string) (string, error) {
	return "", nil
}

func (f *fakeBranchForge) Unreact(_ context.Context, _ *Forge, _ string, _ int, _, _, _ string) error {
	return nil
}

func (f *fakeBranchForge) PostPRComment(_ context.Context, _ *Forge, _ string, _ int, _ string) (*ForgeComment, error) {
	return nil, nil
}

// Audit #4907.1: unpushed local session branches must fall back to the verified
// default branch instead of returning false "file not found" tool results.
func TestRequestReviewToolsFallsBackFromUnpushedBranchToDefault(t *testing.T) {
	r := newReqEnv(t)
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET branch = 'local-unpushed-branch' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	forgeRes, err := r.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'git', 'https://git.example.com', 1000)`)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := forgeRes.LastInsertId()
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 1000)`, r.p.ID, fid); err != nil {
		t.Fatal(err)
	}
	ff := &fakeBranchForge{
		defaultBranch: "main",
		branches:      map[string]string{"main": "aaaa111122223333"},
		files: map[string]map[string]string{
			"aaaa111122223333": {"README.md": "hello from main\n"},
		},
	}
	r.s.Forges = ff

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Inspect README",
		Cells:   []CellInput{{Command: "cat README.md"}},
	})
	loaded, err := r.s.loadRequestForReview(r.ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	tc := r.s.requestReviewTools(r.ctx, loaded)
	if tc == nil {
		t.Fatal("expected requestReviewTools to attach tools pinned to verified default branch")
	}
	if !strings.Contains(tc.toolSystem, `"main"`) {
		t.Errorf("toolSystem should name fallback ref main, got: %s", tc.toolSystem)
	}
	out := tc.exec(r.ctx, "read_file", json.RawMessage(`{"path":"README.md"}`))
	if !strings.Contains(out, "hello from main") {
		t.Fatalf("read_file against fallback ref returned %q, want file contents", out)
	}

	// When neither session branch nor default branch exists on the forge,
	// attach no tools rather than returning false not-found answers.
	ff.branches = map[string]string{}
	if tc2 := r.s.requestReviewTools(r.ctx, loaded); tc2 != nil {
		t.Fatalf("expected nil tools when no branch exists on forge, got %+v", tc2)
	}
}

// Audit #4907.2: a gateway quota park (*aiWaitError) must not burn attempts or
// leave the review stuck in error once the park lifts.
func TestRequestReviewQuotaWaitDoesNotBurnAttempts(t *testing.T) {
	r := newReqEnv(t)
	var called atomic.Int32
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		called.Add(1)
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "Recovered cleanly after quota reset.",
		})
	})
	gwID := r.s.gatewayID(r.ctx)
	now := r.s.now()
	r.s.SetClock(func() time.Time { return now })
	parkUntil := now.Add(2 * time.Hour)
	r.s.aib.mu.Lock()
	if r.s.aib.parked == nil {
		r.s.aib.parked = map[int64]aiPark{}
	}
	r.s.aib.parked[gwID] = aiPark{until: parkUntil, checked: now}
	r.s.aib.mu.Unlock()

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Run maintenance",
		Cells:   []CellInput{{Command: "make tidy"}},
	})
	r.s.Wait()
	if called.Load() != 0 {
		t.Fatalf("expected 0 gateway calls while parked, got %d", called.Load())
	}
	for range 3 {
		now = now.Add(10 * time.Minute)
		r.s.sweepRequestReviews(r.ctx)
		r.s.Wait()
	}
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewPending || peeked.AdversarialReview.Attempts != 0 {
		t.Fatalf("review while parked = %+v, want pending with 0 attempts", peeked.AdversarialReview)
	}

	// Advance past park -> sweep completes the review.
	now = now.Add(2 * time.Hour)
	r.s.sweepRequestReviews(r.ctx)
	r.s.Wait()
	after, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if after.AdversarialReview == nil || after.AdversarialReview.Status != RequestReviewDone || after.AdversarialReview.Verdict != RequestVerdictAppropriate {
		t.Fatalf("after park lifted AdversarialReview = %+v, want done/appropriate", after.AdversarialReview)
	}
}

// Audit #4907.3: in-flight request reviews use their own semaphore and never
// block interactive AI features on s.aiSlots.
func TestRequestReviewDoesNotBlockInteractiveAISlots(t *testing.T) {
	r := newReqEnv(t)
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		if body.Model == gatewayReviewRoute {
			started <- struct{}{}
			<-release
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictAppropriate,
				Summary: "ok",
			})
			return
		}
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", map[string]any{
			"points": 3, "confidence": "high", "reason": "straightforward",
		})
	})

	for i := range 2 {
		r.ask(RequestInput{
			Project: r.p.Key,
			Kind:    RequestCommand,
			Title:   "Slow review command",
			Cells:   []CellInput{{Command: "echo " + string(rune('a'+i))}},
		})
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("background request reviews did not start")
		}
	}

	// While both request-review slots are occupied, EstimateIssue must still run immediately.
	iss := r.issue(r.ana, IssueInput{Project: r.p.Key, Title: "Estimate me while reviews run"})
	estCtx, cancel := context.WithTimeout(r.ctx, 3*time.Second)
	defer cancel()
	est, err := r.s.EstimateIssue(estCtx, r.ana, iss.Key)
	close(release)
	r.s.Wait()
	if err != nil || est.Points != 3 {
		t.Fatalf("EstimateIssue blocked or failed while request reviews ran: est=%+v err=%v", est, err)
	}
}

// Audit #4907.6: open requests filed before the gateway was configured are
// picked up automatically once sweepRequestReviews runs.
func TestRequestReviewSweepPicksUpUnreviewedOpenRequests(t *testing.T) {
	r := newReqEnv(t)
	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Pre-gateway request",
		Cells:   []CellInput{{Command: "echo pre"}},
	})
	r.s.Wait()
	if p, _ := r.s.PeekRequest(r.ctx, r.ana, req.Ref); p.AdversarialReview != nil {
		t.Fatalf("expected nil review before gateway configured, got %+v", p.AdversarialReview)
	}

	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "Picked up by sweep.",
		})
	})
	r.s.sweepRequestReviews(r.ctx)
	r.s.Wait()

	after, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if after.AdversarialReview == nil || after.AdversarialReview.Status != RequestReviewDone {
		t.Fatalf("sweep did not review pre-existing open request: %+v", after.AdversarialReview)
	}
}

// Audit #4907.7: when an OpenLLMs gateway is configured, direct non-gateway
// providers on request_review are ignored so gateway routing/exclusion hold.
func TestRequestReviewDirectProviderDoesNotBypassGateway(t *testing.T) {
	r := newReqEnv(t)
	var directCalls atomic.Int32
	directTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directCalls.Add(1)
		http.Error(w, "direct provider should not be called", http.StatusInternalServerError)
	}))
	t.Cleanup(directTS.Close)

	var gwCalls atomic.Int32
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		gwCalls.Add(1)
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "Routed via OpenLLMs gateway.",
		})
	})

	name, kind, base := "direct-openai", "openai", directTS.URL
	dp, err := r.s.CreateAIProvider(r.ctx, r.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetAITask(r.ctx, r.admin, requestReviewAITask, dp.ID, "gpt-5", nil); err != nil {
		t.Fatal(err)
	}

	r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Check gateway enforcement",
		Cells:   []CellInput{{Command: "echo hi"}},
	})
	r.s.Wait()

	if directCalls.Load() != 0 {
		t.Fatalf("direct non-gateway provider was called %d times, want 0", directCalls.Load())
	}
	if gwCalls.Load() != 1 {
		t.Fatalf("gateway calls = %d, want 1", gwCalls.Load())
	}
}

// Audit #4907.8, #5099.4: only genuine exclusion/availability refusals trigger
// an unexcluded fallback; schema 400s, rate limits, bare 503s, timeouts, cancels,
// auth errors, and quota parks do not.
func TestRequestReviewNoFallbackOnTimeoutOrQuota(t *testing.T) {
	noFallback := []struct {
		name string
		err  error
	}{
		{"deadline", context.DeadlineExceeded},
		{"canceled", context.Canceled},
		{"quota_wait", &aiWaitError{why: "quota"}},
		{"auth_401", &llmError{status: http.StatusUnauthorized}},
		{"bare_400", &llmError{status: http.StatusBadRequest}},
		{"schema_400", &llmError{status: http.StatusBadRequest, body: `{"error":{"message":"unsupported response_format json_schema"}}`}},
		{"stream_opts_400", &llmError{status: http.StatusBadRequest, body: `{"error":{"message":"unknown parameter stream_options"}}`}},
		{"bare_503", &llmError{status: http.StatusServiceUnavailable, body: "upstream temporarily overloaded"}},
		{"no_model_at_bar_retry_after", &llmError{status: http.StatusServiceUnavailable, retryAfter: 10 * time.Minute, body: `{"error":{"code":"` + gatewayNoModelAtBar + `","message":"cross-family cooling down"}}`}},
		{"rate_limit_model_error", &modelError{name: "APIError", msg: "Rate limit exceeded"}},
		{"free_usage_model_error", &modelError{name: "APIError", msg: "Free usage exceeded"}},
		{"generic_model_error", &modelError{name: "APIError", msg: "internal failure"}},
	}
	for _, tc := range noFallback {
		if shouldFallbackWithoutExclude(tc.err) {
			t.Errorf("%s (%v): must NOT trigger unexcluded fallback", tc.name, tc.err)
		}
	}

	allowFallback := []struct {
		name string
		err  error
	}{
		{"no_model_at_bar", &llmError{status: http.StatusServiceUnavailable, body: `{"error":{"code":"` + gatewayNoModelAtBar + `","message":"no model at bar"}}`}},
		{"exclude_removes_all_400", &llmError{status: http.StatusBadRequest, body: `{"error":{"message":"exclude removes every model review could use"}}`}},
		{"not_found_404", &llmError{status: http.StatusNotFound, body: `{"error":{"message":"model not found"}}`}},
		{"unavailable_model_error", &modelError{name: "APIError", msg: "Model not found"}},
	}
	for _, tc := range allowFallback {
		if !shouldFallbackWithoutExclude(tc.err) {
			t.Errorf("%s (%v): SHOULD allow unexcluded fallback", tc.name, tc.err)
		}
	}
}

// Audit #4907.12: review completion fans out quiet EvRequestUpdated to other
// project editors, not only the request owner.
func TestRequestReviewNotifiesOtherProjectEditors(t *testing.T) {
	r := newReqEnv(t)
	cara := r.user("cara", false)
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "cara", "editor"); err != nil {
		t.Fatal(err)
	}
	sub := r.s.Hub.Subscribe(cara.ID())
	defer r.s.Hub.Unsubscribe(sub)

	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictConcerns,
			Summary: "Check permissions.",
		})
	})

	r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Editor notification check",
		Cells:   []CellInput{{Command: "echo notify"}},
	})
	r.s.Wait()

	found := false
	for {
		select {
		case ev := <-sub.C:
			if ev.Kind == EvRequestUpdated && ev.Data["review_status"] == RequestReviewDone && ev.Data["review_verdict"] == RequestVerdictConcerns {
				found = true
			}
		default:
			if !found {
				t.Fatal("other project editor did not receive live review completion event")
			}
			return
		}
	}
}

// Audit #4907.15: ReviewRequest refusal guards (non-decider, non-open, empty chain).
func TestReviewRequestGuardsAndQueueDedupe(t *testing.T) {
	r := newReqEnv(t)
	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Guard checks",
		Cells:   []CellInput{{Command: "echo guards"}},
	})
	r.s.Wait()

	// Viewer cannot trigger review.
	if _, err := r.s.ReviewRequest(r.ctx, r.bob, req.Ref); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrForbidden) {
		t.Fatalf("viewer ReviewRequest err = %v, want forbidden/not found", err)
	}
	// Empty chain returns invalid error.
	if _, err := r.s.ReviewRequest(r.ctx, r.ana, req.Ref); err == nil || !strings.Contains(err.Error(), "no OpenLLMs") {
		t.Fatalf("empty chain ReviewRequest err = %v, want no OpenLLMs invalid error", err)
	}
	// Closed request cannot be reviewed.
	if _, err := r.s.DecideRequest(r.ctx, r.ana, req.Ref, RequestDecision{Decision: "dismiss"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.ReviewRequest(r.ctx, r.ana, req.Ref); err == nil || !strings.Contains(err.Error(), "only open requests") {
		t.Fatalf("closed request ReviewRequest err = %v, want only open requests error", err)
	}
}

// Audit #5099.3: one corrupt findings JSON row must never break WaitingOnYou,
// ListRequests, or PeekRequest; the corrupt row keeps its verdict/summary with
// empty findings and healthy rows remain intact.
func TestRequestReviewCorruptFindingsDoesNotBreakInboxOrList(t *testing.T) {
	r := newReqEnv(t)
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictConcerns,
			Summary: "Double-check target host.",
			Findings: []requestreview.Finding{{
				Severity: requestreview.SeverityMedium,
				Category: requestreview.CategoryTarget,
				Title:    "Host check",
				Detail:   "Verify target machine before running.",
			}},
		})
	})

	req1 := r.ask(RequestInput{Project: r.p.Key, Kind: RequestCommand, Title: "First cmd", Cells: []CellInput{{Command: "echo 1"}}})
	req2 := r.ask(RequestInput{Project: r.p.Key, Kind: RequestCommand, Title: "Second cmd", Cells: []CellInput{{Command: "echo 2"}}})
	r.s.Wait()

	if _, err := r.s.db.W.Exec(`UPDATE request_reviews SET findings = '{not-json' WHERE request_id = ?`, req1.ID); err != nil {
		t.Fatal(err)
	}

	waiting, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatalf("WaitingOnYou failed on corrupt findings row: %v", err)
	}
	if len(waiting.Requests) != 2 {
		t.Fatalf("WaitingOnYou returned %d requests, want 2", len(waiting.Requests))
	}

	listed, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key})
	if err != nil {
		t.Fatalf("ListRequests failed on corrupt findings row: %v", err)
	}
	if len(listed.Requests) != 2 {
		t.Fatalf("ListRequests returned %d requests, want 2", len(listed.Requests))
	}

	peek1, err := r.s.PeekRequest(r.ctx, r.ana, req1.Ref)
	if err != nil {
		t.Fatalf("PeekRequest(req1) failed: %v", err)
	}
	if peek1.AdversarialReview == nil || peek1.AdversarialReview.Verdict != RequestVerdictConcerns || len(peek1.AdversarialReview.Findings) != 0 {
		t.Fatalf("corrupt req1 review = %+v, want concerns verdict with empty findings", peek1.AdversarialReview)
	}
	peek2, err := r.s.PeekRequest(r.ctx, r.ana, req2.Ref)
	if err != nil {
		t.Fatalf("PeekRequest(req2) failed: %v", err)
	}
	if peek2.AdversarialReview == nil || len(peek2.AdversarialReview.Findings) != 1 {
		t.Fatalf("healthy req2 review = %+v, want 1 finding", peek2.AdversarialReview)
	}
}

// Audit #5099.5: ReviewRequest rejects ineligible brief questions instead of
// queuing a no-op run that immediately flips back to skipped.
func TestReviewRequestRejectsIneligibleBriefQuestion(t *testing.T) {
	r := newReqEnv(t)
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		t.Errorf("gateway should not be called for brief question")
		w.WriteHeader(http.StatusInternalServerError)
	})

	req := r.ask(RequestInput{
		Project:   r.p.Key,
		Kind:      RequestQuestion,
		Title:     "Continue?",
		Questions: []Question{{Question: "Continue?"}},
	})
	r.s.Wait()

	if _, err := r.s.ReviewRequest(r.ctx, r.ana, req.Ref); err == nil || !strings.Contains(err.Error(), "not eligible") {
		t.Fatalf("ReviewRequest(brief question) err = %v, want not eligible error", err)
	}
}

// Audit #4906.7: queueRequestReview deduplicates concurrent work for the same
// request ID and enforces requestReviewMaxInFlight.
func TestRequestReviewQueueDedupeAndInFlightCap(t *testing.T) {
	r := newReqEnv(t)
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var calls atomic.Int32
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "Looks fine.",
		})
	})

	req := r.ask(RequestInput{Project: r.p.Key, Kind: RequestCommand, Title: "Dedupe test", Cells: []CellInput{{Command: "echo ok"}}})
	<-started

	// Queuing the same request again while in-flight must be a no-op.
	r.s.queueRequestReview(req.ID)
	r.s.queueRequestReview(req.ID)

	// Filling the in-flight map to requestReviewMaxInFlight must reject new IDs.
	r.s.reqReviewMu.Lock()
	var placeholders []int64
	for id := int64(900001); len(r.s.reqReviewing) < requestReviewMaxInFlight; id++ {
		r.s.reqReviewing[id] = func() {}
		placeholders = append(placeholders, id)
	}
	r.s.reqReviewMu.Unlock()

	r.s.queueRequestReview(999999)
	r.s.reqReviewMu.Lock()
	_, addedAtCap := r.s.reqReviewing[999999]
	for _, id := range placeholders {
		delete(r.s.reqReviewing, id)
	}
	r.s.reqReviewMu.Unlock()
	if addedAtCap {
		t.Fatalf("queueRequestReview accepted request beyond requestReviewMaxInFlight (%d)", requestReviewMaxInFlight)
	}

	close(release)
	r.s.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("gateway calls = %d, want 1 (deduped)", got)
	}
}

func TestRequestReviewDefenseInDepthOnUnverifiedDownload(t *testing.T) {
	r := newReqEnv(t)
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-opus-5-5' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}

	// Create visible sibling projects (with repo + production environment) and
	// a private project invisible to r.ana to verify access control.
	gd := r.project(r.ana, "GeoData", "")
	if _, err := r.s.db.W.Exec(`UPDATE projects SET description = 'Geospatial and real estate datasets' WHERE id = ?`, gd.ID); err != nil {
		t.Fatal(err)
	}
	forge := r.forge("forgejo", "https://git.example.com", false)
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'Robin/GeoData', 1000)`, gd.ID, forge.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`INSERT INTO environments(project_id, name, kind, url, ephemeral, created_at, updated_at)
		VALUES (?, 'production', 'production', 'https://user:secretpass@geodata.internal/api?token=leaked', 0, 1000, 1000)`, gd.ID); err != nil {
		t.Fatal(err)
	}
	ca := r.project(r.ana, "CityAtlas", "")
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'CityAtlas/CityAtlas', 1000)`, ca.ID, forge.ID); err != nil {
		t.Fatal(err)
	}
	// Private project owned by another non-admin user: r.ana is NOT a member and NOT admin.
	other := r.user("charlie", false)
	priv := r.project(other, "SecretProject", "")
	if _, err := r.s.db.W.Exec(`UPDATE projects SET description = 'Top secret private project' WHERE id = ?`, priv.ID); err != nil {
		t.Fatal(err)
	}
	// Guest-only project: r.ana has only a single shared issue, NOT project membership.
	guestProj := r.project(other, "GuestOnlyProj", "")
	if _, err := r.s.db.W.Exec(`UPDATE projects SET description = 'Guest-only private description' WHERE id = ?`, guestProj.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'Other/GuestSecretRepo', 1000)`, guestProj.ID, forge.ID); err != nil {
		t.Fatal(err)
	}
	guestIss := r.issue(other, IssueInput{Project: guestProj.Key, Title: "Shared issue"})
	if _, err := r.s.db.W.Exec(`INSERT INTO issue_shares(issue_id, user_id, role, created_by, created_at) VALUES (?, ?, 'viewer', ?, 1000)`, guestIss.ID, r.ana.User.ID, other.User.ID); err != nil {
		t.Fatal(err)
	}
	// Cross-editor isolation: r.bob is an editor on r.p (can view r.p's requests),
	// and r.bob is a member of GD and CA, but NOT of anaOnlyProj. So anaOnlyProj
	// MUST NOT leak into r.p's review prompt!
	if _, err := r.s.db.W.Exec(`INSERT OR REPLACE INTO project_members(project_id, user_id, role, created_at) VALUES (?, ?, 'editor', 1000), (?, ?, 'viewer', 1000), (?, ?, 'viewer', 1000)`,
		r.p.ID, r.bob.User.ID, gd.ID, r.bob.User.ID, ca.ID, r.bob.User.ID); err != nil {
		t.Fatal(err)
	}
	anaOnlyProj := r.project(r.ana, "AnaPrivateProj", "")
	if _, err := r.s.db.W.Exec(`UPDATE projects SET description = 'Ana private project unseen by bob' WHERE id = ?`, anaOnlyProj.ID); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var calls []capturedGatewayCall
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		mu.Lock()
		calls = append(calls, body)
		mu.Unlock()
		// Even if the reviewing LLM still tries to rubber-stamp an unverified zip download as "appropriate",
		// the deterministic guardrail must refuse to let "appropriate" stand.
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "The request fetches Natural Earth data needed to build Spain's border polygons.",
		})
	})

	const unverifiedZipCmd = `mkdir -p /projects/tools/MapApp/data/naturalearth && curl -sSLf -o /projects/tools/MapApp/data/naturalearth/ne_10m_admin_0_countries.zip https://naciscdn.org/naturalearth/10m/cultural/ne_10m_admin_0_countries.zip && ls -la /projects/tools/MapApp/data/naturalearth`

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Download Natural Earth zip for Spain borders",
		Body:    "MAPS-107 needs Spain's border. The guard blocks agents from fetching naciscdn.org.",
		Cells:   []CellInput{{Command: unverifiedZipCmd}},
	})
	r.s.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("gateway calls = %d, want 1", len(calls))
	}
	got := calls[0]
	// 1. Model floor bar must be elevatedAuditBar ("claude haiku"), not reviewFloorBar.
	if got.Routing["weakest"] != elevatedAuditBar {
		t.Errorf("routing.weakest = %v, want %q", got.Routing["weakest"], elevatedAuditBar)
	}
	// 2. Prompt must include visible sibling projects (GD, CA) with credentials stripped,
	//    and MUST NOT leak private projects the recipient cannot view (SECR).
	if len(got.Messages) < 2 {
		t.Fatalf("expected system + user messages, got %d", len(got.Messages))
	}
	userPrompt := got.Messages[1].Content
	for _, want := range []string{gd.Key + " (GeoData)", "Robin/GeoData", "https://geodata.internal", ca.Key + " (CityAtlas)", "CityAtlas/CityAtlas"} {
		if !strings.Contains(userPrompt, want) {
			t.Errorf("review prompt missing visible workspace context %q", want)
		}
	}
	for _, leak := range []string{"SecretProject", priv.Key, "GuestOnlyProj", "GuestSecretRepo", "AnaPrivateProj", anaOnlyProj.Key, "secretpass", "token=leaked"} {
		if strings.Contains(userPrompt, leak) {
			t.Errorf("review prompt leaked forbidden data %q", leak)
		}
	}
	// 3. Deterministic post-review guardrail escalated the rubber-stamped "appropriate"
	//    verdict to "concerns" with a high-severity supply-chain finding.
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	rv := peeked.AdversarialReview
	if rv == nil || rv.Status != RequestReviewDone || rv.Verdict != RequestVerdictConcerns {
		t.Fatalf("AdversarialReview = %+v, want done/concerns after guardrail escalation", rv)
	}
	if len(rv.Findings) == 0 || rv.Findings[0].Severity != requestreview.SeverityHigh || rv.Findings[0].Category != requestreview.CategoryRisk {
		t.Fatalf("Findings = %+v, want high/risk supply-chain finding", rv.Findings)
	}
	if rv.SuggestedAlternative == "" {
		t.Errorf("expected concrete SuggestedAlternative after guardrail escalation")
	}
}

// TestRequestReviewFloorMissDoesNotParkCodeReview proves that when
// request_review (held to elevatedAuditBar) gets a 503 no_model_at_bar with
// Retry-After on the shared "review,free" route, the floor-miss park is scoped
// to request_review and never blocks code review (which runs at reviewFloorBar).
func TestRequestReviewFloorMissDoesNotParkCodeReview(t *testing.T) {
	r := newReqEnv(t)
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1800")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"no_model_at_bar","message":"no model at claude haiku bar"}}`))
	})
	gwID := r.s.gatewayID(r.ctx)

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Run migration check",
		Cells:   []CellInput{{Command: "go test ./internal/db/..."}},
	})
	r.s.Wait()

	// request_review itself MUST be parked on its own free-bar floor-miss wait,
	// and RequeueWait left the row pending with 0 burned attempts.
	if w := r.s.askParkedTask(gwID, freeBarParkNames(requestReviewAITask, "review,free"), "", requestReviewAITask); w == nil {
		t.Fatalf("expected request_review to be parked after no_model_at_bar + Retry-After")
	}
	if w := r.s.requestReviewAIWait(r.ctx, []ChainModel{{ProviderID: gwID, Model: gatewayReviewRoute}}); w == nil {
		t.Fatalf("expected requestReviewAIWait to report the floor-miss wait")
	}
	// Code review sharing "review,free" at reviewFloorBar MUST NOT be parked!
	if w := r.s.askParkedTask(gwID, "review,free", "", "review"); w != nil {
		t.Fatalf("request_review floor-miss parked code review on shared review,free route: %v", w)
	}
	if r.s.normalWaits(gwID) {
		t.Fatalf("request_review floor-miss must not count as a normal capacity wait")
	}
	peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
	if err != nil {
		t.Fatal(err)
	}
	if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewPending || peeked.AdversarialReview.Attempts != 0 {
		t.Fatalf("AdversarialReview = %+v, want pending with 0 attempts after busy requeue", peeked.AdversarialReview)
	}
}
