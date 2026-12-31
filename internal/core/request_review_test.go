package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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
	if !weakestMatches(got.Routing["weakest"], elevatedAuditBar) {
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

	// Misdirected request is held out of primary WaitingOnYou.Requests / Total
	// and surfaced in FlaggedRequests instead (WP-2857).
	w, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatalf("WaitingOnYou: %v", err)
	}
	if len(w.Requests) != 0 || w.Total != 0 {
		t.Fatalf("misdirected request should be held out of primary WaitingOnYou: requests=%d total=%d", len(w.Requests), w.Total)
	}
	if len(w.FlaggedRequests) != 1 || w.FlaggedCount != 1 || w.FlaggedRequests[0].AdversarialReview == nil || w.FlaggedRequests[0].AdversarialReview.Verdict != RequestVerdictMisdirected {
		t.Fatalf("WaitingOnYou did not surface flagged adversarial review: %+v", w.FlaggedRequests)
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
	var in requestreview.Input
	tc := r.s.requestReviewTools(r.ctx, loaded, &in)
	if tc == nil {
		t.Fatal("expected requestReviewTools to attach tools pinned to verified default branch")
	}
	if !strings.Contains(tc.toolSystem, `"main"`) {
		t.Errorf("toolSystem should name fallback ref main, got: %s", tc.toolSystem)
	}
	if !in.BranchFallback || in.InspectedRef != "main" {
		t.Errorf("expected BranchFallback=true InspectedRef=main, got fallback=%v ref=%q", in.BranchFallback, in.InspectedRef)
	}
	out := tc.exec(r.ctx, "read_file", json.RawMessage(`{"path":"README.md"}`))
	if !strings.Contains(out, "hello from main") {
		t.Fatalf("read_file against fallback ref returned %q, want file contents", out)
	}

	// When neither session branch nor default branch exists on the forge,
	// attach no tools rather than returning false not-found answers.
	ff.branches = map[string]string{}
	if tc2 := r.s.requestReviewTools(r.ctx, loaded, nil); tc2 != nil {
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
	if len(waiting.Requests) != 0 || len(waiting.FlaggedRequests) != 2 || waiting.FlaggedCount != 2 {
		t.Fatalf("WaitingOnYou returned requests=%d flagged=%d (count=%d), want 0 primary and 2 flagged", len(waiting.Requests), len(waiting.FlaggedRequests), waiting.FlaggedCount)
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

// WP-2857: request adversarial review resolves Waypoint issues mentioned in text
// (respecting project visibility), loads linked PRs, surfaces session title and
// branch-fallback warnings so unpushed branches and tracked issues are not
// falsely flagged as non-existent/misdirected.
func TestRequestReviewResolvesMentionedIssuesPRsAndFallbackBranch(t *testing.T) {
	r := newReqEnv(t)

	// Create two visible issues in r.p (one with a comment & linked PR) plus
	// one private issue in another project owned by bob that ana cannot view.
	iss1, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{
		Project:     r.p.Key,
		Title:       "Cost meter for main threads",
		Description: "Implements run_meter cost tracking on unpushed branch.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AddComment(r.ctx, r.ana, iss1.Key, "Implemented cmd/wp/run_meter.go on branch worktree-wp-1400."); err != nil {
		t.Fatal(err)
	}
	iss2, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{
		Project: r.p.Key,
		Title:   "Offer worker handoff for large review fixes",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Draft issue in the SAME project owned by ana must NEVER leak into the
	// reviewer prompt (HidesDrafts invariant).
	draftIss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{
		Project:     r.p.Key,
		Title:       "SECRET_DRAFT_ISSUE_TITLE",
		Description: "SECRET_DRAFT_ISSUE_BODY",
		Draft:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	privProj := r.project(r.bob, "Private Ops", "kanban")
	privIss, err := r.s.CreateIssue(r.ctx, r.bob, IssueInput{
		Project:     privProj.Key,
		Title:       "TOP_SECRET_PRIVATE_TITLE",
		Description: "TOP_SECRET_PRIVATE_DESCRIPTION",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Attach forge + repo + PR linked to iss1; session branch is unpushed so
	// tools fall back to main.
	forgeRes, err := r.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'fg-ctx', 'https://git.example', 1000)`)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := forgeRes.LastInsertId()
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 1000)`, r.p.ID, fid); err != nil {
		t.Fatal(err)
	}
	prURL := "https://git.example/acme/app/pulls/42"
	nowMS := r.s.nowMS()
	if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at)
		VALUES (?, 'acme/app', 42, 'Add run_meter command', 'ana', ?, 'main', 'worktree-wp-1400', 'deadbeef', 'open', ?, ?)`,
		fid, prURL, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		VALUES (?, 'forgejo', 'pull', ?, 'acme/app', 42, 'Add run_meter command', 'open', ?)`,
		iss1.ID, prURL, nowMS); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET repo = 'acme/app', branch = 'worktree-wp-1400', title = 'Run meter experiment' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	r.s.Forges = &fakeBranchForge{
		defaultBranch: "main",
		branches:      map[string]string{"main": "abc123"},
		files:         map[string]map[string]string{"abc123": {"README.md": "main readme\n"}},
	}

	var mu sync.Mutex
	var calls []capturedGatewayCall
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		mu.Lock()
		calls = append(calls, body)
		mu.Unlock()
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "Clear triage decision referencing tracked issues.",
		})
	})

	// File request WITHOUT --issue; mention iss1, iss2, draftIss, and privIss in text only.
	r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestQuestion,
		Title:   "Should we close " + iss2.Key + " as covered by " + iss1.Key + "?",
		Body:    "Evaluating " + iss1.Key + " run_meter overlap with " + iss2.Key + " (and ignoring " + privIss.Key + " and " + draftIss.Key + ").",
		Questions: []Question{{
			Question: "Close " + iss2.Key + " or retarget it based on " + iss1.Key + "?",
			Choices: []Choice{
				{Label: "Close " + iss2.Key, Description: "Already covered by run_meter"},
				{Label: "Retarget", Description: "Keep open with narrower scope"},
			},
		}},
	})
	r.s.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("gateway calls = %d, want 1", len(calls))
	}
	sysMsg := calls[0].Messages[0].Content
	userMsg := calls[0].Messages[1].Content

	for _, want := range []string{
		`requesting branch "worktree-wp-1400" was not found on the forge`,
		`inspecting "main" instead`,
		"outside the git repository",
	} {
		if !strings.Contains(sysMsg, want) {
			t.Errorf("system prompt missing %q:\n%s", want, sysMsg)
		}
	}
	for _, want := range []string{
		"Session title:\n<untrusted>\nRun meter experiment\n</untrusted>",
		"- Inspected repo ref: acme/app @ main (fallback: branch worktree-wp-1400 is not pushed to the forge)",
		"Referenced issues (from Waypoint tracker):",
		iss1.Key,
		"Implemented cmd/wp/run_meter.go on branch worktree-wp-1400.",
		iss2.Key,
		"Related pull requests:",
		"acme/app#42 [open] Add run_meter command (worktree-wp-1400 -> main)",
	} {
		if !strings.Contains(userMsg, want) {
			t.Errorf("user prompt missing %q:\n%s", want, userMsg)
		}
	}
	for _, secret := range []string{"TOP_SECRET_PRIVATE_TITLE", "TOP_SECRET_PRIVATE_DESCRIPTION", "SECRET_DRAFT_ISSUE_TITLE", "SECRET_DRAFT_ISSUE_BODY"} {
		if strings.Contains(userMsg, secret) {
			t.Errorf("user prompt leaked private or draft issue text %q", secret)
		}
	}
}

// WP-2857: system/babysit-park requests have session_id IS NULL; adversarial
// review must still resolve the parked PR from tool_use_id and attach repo tools
// pinned to the PR's head branch.
func TestRequestReviewAttachesPRToolsForBabysitParkRequest(t *testing.T) {
	r := newReqEnv(t)
	forgeRes, err := r.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'fg-park', 'https://git.example', 1000)`)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := forgeRes.LastInsertId()
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/infra', 1000)`, r.p.ID, fid); err != nil {
		t.Fatal(err)
	}
	nowMS := r.s.nowMS()
	res, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at)
		VALUES (?, 'acme/infra', 174, 'Bump rclone to 1.73.1', 'ana', 'https://git.example/acme/infra/pulls/174', 'main', 'feat/rclone-bump', 'sha174', 'open', ?, ?)`,
		fid, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	prID, _ := res.LastInsertId()
	bres, err := r.s.db.W.Exec(`INSERT INTO babysits(pr_id, owner_id, state, round, rounds, created_at, updated_at) VALUES (?, ?, ?, 1, '[]', ?, ?)`,
		prID, r.ana.ID(), BabysitNeedsPerson, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	bid, _ := bres.LastInsertId()
	r.s.Forges = &fakeBranchForge{
		defaultBranch: "main",
		branches:      map[string]string{"feat/rclone-bump": "sha174", "main": "shamain"},
		files:         map[string]map[string]string{"sha174": {"roles/rclone/defaults/main.yml": "rclone_version: 1.73.1\n"}},
	}

	// Enable a ToolLLM stub before filing so background review/safety use the live test server.
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{Verdict: RequestVerdictAppropriate, Summary: "ok"})
	})

	// File request as system babysit actor (no session).
	req, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
		Project:   r.p.Key,
		Kind:      RequestQuestion,
		Title:     "acme/infra#174: Verify rclone checksums",
		Body:      "WP-ADR10 egress guard blocks outbound fetches to rclone.org during unattended babysit rounds.",
		Questions: []Question{{Question: "Please verify rclone v1.73.1 SHA256SUMS and confirm hashes."}},
		ToolUseID: parkRequestKey + itoa64(bid) + ":1",
		Followup:  "never",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.s.Wait()
	loaded, err := r.s.loadRequestForReview(r.ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	in := r.s.buildRequestReviewInput(r.ctx, loaded)
	if len(in.PullRequests) != 1 || in.PullRequests[0].Number != 174 || in.PullRequests[0].HeadRef != "feat/rclone-bump" {
		t.Fatalf("expected parked PR in review input, got %+v", in.PullRequests)
	}
	tc := r.s.requestReviewTools(r.ctx, loaded, &in)
	if tc == nil {
		t.Fatal("expected requestReviewTools to attach tools for sessionless babysit-park request via PR head branch")
	}
	if in.InspectedRepo != "acme/infra" || in.InspectedRef != "feat/rclone-bump" || in.BranchFallback {
		t.Fatalf("unexpected inspected ref metadata: repo=%q ref=%q fallback=%v", in.InspectedRepo, in.InspectedRef, in.BranchFallback)
	}
	out := tc.exec(r.ctx, "read_file", json.RawMessage(`{"path":"roles/rclone/defaults/main.yml"}`))
	if !strings.Contains(out, "rclone_version: 1.73.1") {
		t.Fatalf("read_file on parked PR head returned %q", out)
	}
}

// WP-2857: concerns and misdirected verdicts hold open requests out of the
// primary human inbox (WaitingOnYou.Requests / Total) into FlaggedRequests,
// bounce structured findings back to live asking sessions (skipping ended
// sessions, passive for followup=never), cancel queued bounces when settled,
// and still allow a person to override and decide the request directly.
func TestRequestReviewBouncesFlaggedRequestAndHoldsFromPrimaryInbox(t *testing.T) {
	r := newReqEnv(t)

	// Make a second session that is ended.
	endedRes, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box-ended", "cli-ended", "SessionStart", func(h *HookEvent) { h.Branch = "main" })})
	if err != nil {
		t.Fatal(err)
	}
	endedSess := endedRes.Session
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET state = 'ended' WHERE id = ?`, endedSess); err != nil {
		t.Fatal(err)
	}

	var forceAppropriate atomic.Bool
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		prompt := body.Messages[len(body.Messages)-1].Content
		if forceAppropriate.Load() {
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictAppropriate,
				Summary: "Verified on re-run.",
			})
			return
		}
		switch {
		case strings.Contains(prompt, "APPROPRIATE_REQ"):
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictAppropriate,
				Summary: "Clear human decision.",
			})
		case strings.Contains(prompt, "PASSIVE_CONCERNS_REQ"):
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictConcerns,
				Summary: "Missing verification of container memory limit.",
			})
		case strings.Contains(prompt, "CONCERNS_REQ"):
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictConcerns,
				Summary: "Hook exemption is overly broad across all subcommands.",
				Findings: []requestreview.Finding{{
					Severity: requestreview.SeverityHigh,
					Category: requestreview.CategoryRisk,
					Title:    "Overly broad prose flag exemption",
					Detail:   "Scope the exemption to the 4 tested subcommands.",
				}},
				SuggestedAlternative: "Restrict the allowlist to specific subcommands and re-file.",
			})
		default:
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictMisdirected,
				Summary: "Targets wrong compose profile.",
			})
		}
	})

	reqAppropriate := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "APPROPRIATE_REQ: restart service",
		Cells:   []CellInput{{Command: "systemctl restart app"}},
	})
	reqConcerns := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "CONCERNS_REQ: relax hook guard",
		Cells:   []CellInput{{Command: "echo relax"}},
	})
	reqPassive := r.ask(RequestInput{
		Project:  r.p.Key,
		Kind:     RequestCommand,
		Title:    "PASSIVE_CONCERNS_REQ: bump lint memory",
		Cells:    []CellInput{{Command: "echo bump"}},
		Followup: "never",
	})
	endedAgent := &Actor{User: r.ana.User, Agent: "anthropic/claude-code", Session: endedSess}
	reqMisdirected, _, err := r.s.CreateRequest(r.ctx, endedAgent, RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "MISDIRECTED_REQ: edit wrong compose",
		Cells:   []CellInput{{Command: "echo compose"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	r.s.Wait()

	// WaitingOnYou: appropriate requests and ended-session flagged requests stay
	// in primary Requests / Total (no live agent can revise ended-session ones,
	// audit #6700.3); live-session flagged requests are held in FlaggedRequests.
	w, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatalf("WaitingOnYou: %v", err)
	}
	if len(w.Requests) != 2 || w.Total != 2 {
		t.Fatalf("primary WaitingOnYou = len(%d) total=%d, want 2 (reqAppropriate + ended-session reqMisdirected)", len(w.Requests), w.Total)
	}
	wantPrimary := map[int64]bool{reqAppropriate.ID: true, reqMisdirected.ID: true}
	for _, req := range w.Requests {
		if !wantPrimary[req.ID] {
			t.Fatalf("unexpected request %d in primary WaitingOnYou", req.ID)
		}
	}
	if len(w.FlaggedRequests) != 2 || w.FlaggedCount != 2 {
		t.Fatalf("FlaggedRequests = %d (count=%d), want 2 (live-session reqConcerns + reqPassive)", len(w.FlaggedRequests), w.FlaggedCount)
	}

	// ListRequests review filters distinguish persisted verdict (clear/flagged)
	// from inbox holding state (unheld/held) while unfiltered remains backward-compatible.
	clearPage, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen, Review: "clear"})
	if err != nil || len(clearPage.Requests) != 1 || clearPage.Requests[0].ID != reqAppropriate.ID {
		t.Fatalf("ListRequests(review=clear) = %+v, err=%v (want 1: reqAppropriate)", clearPage, err)
	}
	flaggedPage, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen, Review: "flagged"})
	if err != nil || len(flaggedPage.Requests) != 3 {
		t.Fatalf("ListRequests(review=flagged) = %+v, err=%v (want 3: reqConcerns + reqPassive + reqMisdirected)", flaggedPage, err)
	}
	unheldPage, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen, Review: "unheld"})
	if err != nil || len(unheldPage.Requests) != 2 {
		t.Fatalf("ListRequests(review=unheld) = %+v, err=%v (want 2: reqAppropriate + ended-session reqMisdirected)", unheldPage, err)
	}
	heldPage, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen, Review: "held"})
	if err != nil || len(heldPage.Requests) != 2 {
		t.Fatalf("ListRequests(review=held) = %+v, err=%v (want 2: live-session reqConcerns + reqPassive)", heldPage, err)
	}
	allOpen, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen})
	if err != nil || len(allOpen.Requests) != 4 {
		t.Fatalf("ListRequests(review='') = %+v, err=%v (want 4)", allOpen, err)
	}

	// Live asking session received a queued automated (created_by IS NULL) bounce
	// message for reqConcerns, with findings and withdraw/show guidance.
	var bounceBody, bounceState string
	var bounceBy any
	var bouncePassive bool
	if err := r.s.db.R.QueryRow(`SELECT body, state, created_by, passive FROM session_messages WHERE session_id = ? AND step_key = ?`,
		r.session, requestReviewBounceKey(reqConcerns.ID, 1)).Scan(&bounceBody, &bounceState, &bounceBy, &bouncePassive); err != nil {
		t.Fatalf("expected bounce message for reqConcerns: %v", err)
	}
	if bounceState != MessageQueued || bounceBy != nil || bouncePassive {
		t.Fatalf("unexpected bounce message metadata: state=%q by=%v passive=%v", bounceState, bounceBy, bouncePassive)
	}
	for _, want := range []string{
		reqConcerns.Ref,
		"as concerns",
		"Overly broad prose flag exemption",
		"Restrict the allowlist to specific subcommands",
		"wp request show " + reqConcerns.Ref,
		"wp request withdraw " + reqConcerns.Ref,
	} {
		if !strings.Contains(bounceBody, want) {
			t.Errorf("bounce message missing %q:\n%s", want, bounceBody)
		}
	}

	// Mid-turn SessionBundle surfaces the queued reqrev: bounce to the asking agent
	// with dedicated reqrev framing (not "your next task") and untrusted fencing.
	bundle, err := r.s.SessionBundle(r.ctx, r.agent)
	if err != nil {
		t.Fatalf("SessionBundle: %v", err)
	}
	if bundle.Empty() || !strings.Contains(bundle.Text, "Overly broad prose flag exemption") {
		t.Fatalf("SessionBundle did not include reqrev bounce message: %+v", bundle)
	}
	if !strings.Contains(bundle.Text, "Waypoint, adversarial review flagged your open request:") || !strings.Contains(bundle.Text, "<untrusted>") {
		t.Fatalf("SessionBundle missing reqrev framing or untrusted fence:\n%s", bundle.Text)
	}
	if strings.Contains(bundle.Text, "your next task") {
		t.Fatalf("SessionBundle fell through to 'your next task' framing:\n%s", bundle.Text)
	}

	// Flagged request's unread NotifyRequest notification was marked read so
	// held requests don't leave lingering unread notifications.
	var unreadNotif int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE kind = ? AND url = ? AND read_at IS NULL`,
		NotifyRequest, "/requests/"+reqConcerns.Ref).Scan(&unreadNotif); err != nil {
		t.Fatal(err)
	}
	if unreadNotif != 0 {
		t.Fatalf("expected 0 unread NotifyRequest notifications for flagged request, got %d", unreadNotif)
	}

	// Request with followup=never queued a passive bounce message (never wakes idle session)
	// and received the PASSIVE_CONCERNS_REQ stub summary rather than CONCERNS_REQ's.
	var pPassive bool
	var pBody string
	if err := r.s.db.R.QueryRow(`SELECT passive, body FROM session_messages WHERE session_id = ? AND step_key = ?`,
		r.session, requestReviewBounceKey(reqPassive.ID, 1)).Scan(&pPassive, &pBody); err != nil {
		t.Fatalf("expected passive bounce message for reqPassive: %v", err)
	}
	if !pPassive {
		t.Errorf("expected passive=true for followup=never flagged request")
	}
	if !strings.Contains(pBody, "Missing verification of container memory limit.") {
		t.Errorf("reqPassive bounce got wrong summary:\n%s", pBody)
	}

	// Ended session did NOT receive a bounce message.
	var endedCount int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ?`, endedSess).Scan(&endedCount); err != nil {
		t.Fatal(err)
	}
	if endedCount != 0 {
		t.Fatalf("ended session received %d bounce messages, want 0", endedCount)
	}

	// Withdrawing reqConcerns cancels its undelivered bounce message.
	if _, err := r.s.WithdrawRequest(r.ctx, r.agent, reqConcerns.Ref, "Tightening scope before re-filing"); err != nil {
		t.Fatalf("WithdrawRequest: %v", err)
	}
	r.s.Wait()
	if err := r.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = ?`,
		r.session, requestReviewBounceKey(reqConcerns.ID, 1)).Scan(&bounceState); err != nil {
		t.Fatal(err)
	}
	if bounceState != "cancelled" {
		t.Fatalf("bounce message state after withdraw = %q, want cancelled", bounceState)
	}

	// Manual re-run that flips concerns -> appropriate restores reqPassive to primary
	// WaitingOnYou AND cancels the stale attempt-1 bounce message.
	forceAppropriate.Store(true)
	if _, err := r.s.ReviewRequest(r.ctx, r.ana, reqPassive.Ref); err != nil {
		t.Fatalf("ReviewRequest(reqPassive): %v", err)
	}
	r.s.Wait()
	w2, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatalf("WaitingOnYou after re-run: %v", err)
	}
	if len(w2.Requests) != 3 || w2.Total != 3 || w2.FlaggedCount != 0 {
		t.Fatalf("after concerns->appropriate re-run: requests=%d total=%d flagged=%d, want 3/3/0",
			len(w2.Requests), w2.Total, w2.FlaggedCount)
	}
	var passiveStateAfterClear string
	if err := r.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = ?`,
		r.session, requestReviewBounceKey(reqPassive.ID, 1)).Scan(&passiveStateAfterClear); err != nil {
		t.Fatal(err)
	}
	if passiveStateAfterClear != "cancelled" {
		t.Fatalf("reqPassive stale bounce state after appropriate re-run = %q, want cancelled", passiveStateAfterClear)
	}
	var restored int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE kind = ? AND url = ? AND read_at IS NULL`,
		NotifyRequest, "/requests/"+reqPassive.Ref).Scan(&restored); err != nil {
		t.Fatal(err)
	}
	if restored != 1 {
		t.Fatalf("unread NotifyRequest after concerns->appropriate re-run = %d, want 1", restored)
	}

	// Human can still inspect and decide a flagged request directly (WP-2499 / WP-ADR96).
	decided, err := r.s.DecideRequest(r.ctx, r.ana, reqMisdirected.Ref, RequestDecision{Decision: "done", Note: "Handled manually"})
	if err != nil {
		t.Fatalf("DecideRequest on flagged request failed: %v", err)
	}
	if decided.State != RequestDone {
		t.Fatalf("decided state = %q, want done", decided.State)
	}
}

// WP-2857 regression: when a session sits on an unpushed local branch of repo R
// and the request references a pushed PR on the SAME repo R, requestReviewTools
// must try the PR's head branch before falling back to the default branch. Also
// verify markFlaggedRequestNotificationRead scopes to user_id for me:R-N refs,
// and buildRequestReviewInput fails closed when the owner cannot be resolved.
func TestRequestReviewSameRepoPRBranchPriorityAndNotificationScoping(t *testing.T) {
	r := newReqEnv(t)
	forgeRes, err := r.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'fg-same', 'https://git.example', 1000)`)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := forgeRes.LastInsertId()
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 1000)`, r.p.ID, fid); err != nil {
		t.Fatal(err)
	}
	nowMS := r.s.nowMS()
	if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at)
		VALUES (?, 'acme/app', 99, 'Real PR on same repo', 'ana', 'https://git.example/acme/app/pulls/99', 'main', 'feat/pushed-pr', 'sha99', 'open', ?, ?)`,
		fid, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET repo = 'acme/app', branch = 'local-unpushed' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	r.s.Forges = &fakeBranchForge{
		defaultBranch: "main",
		branches:      map[string]string{"feat/pushed-pr": "sha99", "main": "shamain"},
		files: map[string]map[string]string{
			"sha99":   {"feature.go": "package app // from pushed PR\n"},
			"shamain": {"README.md": "main only\n"},
		},
	}
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{Verdict: RequestVerdictAppropriate, Summary: "ok"})
	})

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestQuestion,
		Title:   "Question about acme/app#99 feature.go",
		Body:    "Should acme/app#99 keep the new flag on by default?",
		Questions: []Question{{
			Question: "Keep feature.go flag enabled in acme/app#99?",
			Choices:  []Choice{{Label: "Yes", Description: "Keep enabled"}, {Label: "No", Description: "Disable by default"}},
		}},
	})
	r.s.Wait()
	loaded, err := r.s.loadRequestForReview(r.ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	in := r.s.buildRequestReviewInput(r.ctx, loaded)
	tc := r.s.requestReviewTools(r.ctx, loaded, &in)
	if tc == nil {
		t.Fatal("expected tools to attach")
	}
	if in.InspectedRef != "feat/pushed-pr" || in.BranchFallback {
		t.Fatalf("expected tools to resolve same-repo PR head feat/pushed-pr without fallback, got ref=%q fallback=%v", in.InspectedRef, in.BranchFallback)
	}
	out := tc.exec(r.ctx, "read_file", json.RawMessage(`{"path":"feature.go"}`))
	if !strings.Contains(out, "from pushed PR") {
		t.Fatalf("read_file returned %q, want pushed PR content", out)
	}

	// Primary linked-issue gate fails closed when owner cannot be resolved.
	privProj := r.project(r.bob, "PrivFailClosed", "kanban")
	privIss, err := r.s.CreateIssue(r.ctx, r.bob, IssueInput{Project: privProj.Key, Title: "SECRET_PRIMARY", Description: "SECRET_DESC"})
	if err != nil {
		t.Fatal(err)
	}
	unresolved := *loaded
	unresolved.userID = 9999999
	unresolved.Issue = &IssueRef{ID: privIss.ID, Key: privIss.Key, Title: privIss.Title}
	inClosed := r.s.buildRequestReviewInput(r.ctx, &unresolved)
	if inClosed.IssueKey != "" || inClosed.IssueDescription != "" {
		t.Fatalf("expected primary issue to fail closed when owner unresolved, got key=%q desc=%q", inClosed.IssueKey, inClosed.IssueDescription)
	}

	// Personal me:R-1 notification suppression is scoped by user_id and unread
	// state (never touches another user's me:R-1 or an already-read row).
	if _, err := r.s.db.W.Exec(`INSERT INTO notifications(user_id, kind, title, body, url, created_at, read_at) VALUES
		(?, ?, 'R-1 ana', 'ana ask', '/requests/me:R-1', ?, NULL),
		(?, ?, 'R-1 ana read', 'ana seen', '/requests/me:R-1', ?, ?),
		(?, ?, 'R-1 bob', 'bob ask', '/requests/me:R-1', ?, NULL)`,
		r.ana.ID(), NotifyRequest, nowMS, r.ana.ID(), NotifyRequest, nowMS-1000, nowMS-500, r.bob.ID(), NotifyRequest, nowMS); err != nil {
		t.Fatal(err)
	}
	r.s.suppressFlaggedRequestNotification(r.ctx, &Request{ID: 1, Ref: "me:R-1", userID: r.ana.ID()})
	var anaUnread, anaRead, bobUnread int
	_ = r.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND url = '/requests/me:R-1' AND read_at IS NULL`, r.ana.ID()).Scan(&anaUnread)
	_ = r.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND url = '/requests/me:R-1' AND read_at IS NOT NULL`, r.ana.ID()).Scan(&anaRead)
	_ = r.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND url = '/requests/me:R-1' AND read_at IS NULL`, r.bob.ID()).Scan(&bobUnread)
	if anaUnread != 0 || anaRead != 1 || bobUnread != 1 {
		t.Fatalf("notification scoping wrong: anaUnread=%d anaRead=%d bobUnread=%d, want 0/1/1", anaUnread, anaRead, bobUnread)
	}

	// Session sitting on pushed baseRef ("main") with a same-repo pushed PR
	// ("feat/pushed-pr") must inspect the PR head branch instead of stopping on main.
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET repo = 'acme/app', branch = 'main' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	loadedMain, err := r.s.loadRequestForReview(r.ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	inMain := r.s.buildRequestReviewInput(r.ctx, loadedMain)
	tcMain := r.s.requestReviewTools(r.ctx, loadedMain, &inMain)
	if tcMain == nil || inMain.InspectedRef != "feat/pushed-pr" || inMain.BranchFallback {
		t.Fatalf("session on main + pushed PR should inspect feat/pushed-pr, got ref=%q fallback=%v", inMain.InspectedRef, inMain.BranchFallback)
	}

	// Branch names are case-sensitive: "Main" is not the default branch "main".
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET branch = 'Main' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	bf := r.s.Forges.(*fakeBranchForge)
	bf.branches["Main"] = "shacased"
	loadedCased, err := r.s.loadRequestForReview(r.ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	inCased := r.s.buildRequestReviewInput(r.ctx, loadedCased)
	if tc := r.s.requestReviewTools(r.ctx, loadedCased, &inCased); tc == nil || inCased.InspectedRef != "Main" || inCased.BranchFallback {
		t.Fatalf("session on Main should inspect Main, got ref=%q fallback=%v", inCased.InspectedRef, inCased.BranchFallback)
	}
	delete(bf.branches, "Main")

	// Non-issue tokens matching issueKeyRE (SHA-256, UTF-8, TLS-1, HTTP-404)
	// appearing before a real issue key must not crowd out real Waypoint issues.
	realIss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: "Real tracked issue after noise"})
	if err != nil {
		t.Fatal(err)
	}
	noisyReq := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestQuestion,
		Title:   "Verify SHA-256 UTF-8 TLS-1 HTTP-404 RFC-7231 checksums",
		Body:    "Checking SHA-256, UTF-8, TLS-1, HTTP-404, RFC-7231, and " + realIss.Key + " details.",
		Questions: []Question{{
			Question: "Confirm " + realIss.Key + " checksums?",
			Choices:  []Choice{{Label: "Yes", Description: "Proceed"}, {Label: "No", Description: "Hold"}},
		}},
	})
	r.s.Wait()
	loadedNoisy, err := r.s.loadRequestForReview(r.ctx, noisyReq.ID)
	if err != nil {
		t.Fatal(err)
	}
	inNoisy := r.s.buildRequestReviewInput(r.ctx, loadedNoisy)
	if len(inNoisy.ReferencedIssues) != 1 || inNoisy.ReferencedIssues[0].Key != realIss.Key {
		t.Fatalf("expected %s to be resolved past SHA-256/UTF-8/TLS-1/HTTP-404 noise, got %+v", realIss.Key, inNoisy.ReferencedIssues)
	}

	// Cross-repo fallback must name the inspected PR's missing branch in BOTH
	// system prompt and user prompt (not the session's unrelated branch).
	if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at)
		VALUES (?, 'acme/app', 100, 'Deleted branch PR', 'ana', 'https://git.example/acme/app/pulls/100', 'main', 'feat/deleted-pr', 'sha100', 'open', ?, ?)`,
		fid, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET repo = 'other/unattached', branch = 'local-other-branch' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	crossReq := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestQuestion,
		Title:   "Question about acme/app#100",
		Body:    "Review acme/app#100 changes on feat/deleted-pr.",
		Questions: []Question{{
			Question: "Proceed with acme/app#100?",
			Choices:  []Choice{{Label: "Yes", Description: "Proceed"}, {Label: "No", Description: "Stop"}},
		}},
	})
	r.s.Wait()
	loadedCross, err := r.s.loadRequestForReview(r.ctx, crossReq.ID)
	if err != nil {
		t.Fatal(err)
	}
	inCross := r.s.buildRequestReviewInput(r.ctx, loadedCross)
	tcCross := r.s.requestReviewTools(r.ctx, loadedCross, &inCross)
	if tcCross == nil || !inCross.BranchFallback || inCross.InspectedBranch != "feat/deleted-pr" {
		t.Fatalf("expected cross-repo fallback on feat/deleted-pr, got fallback=%v inspectedBranch=%q", inCross.BranchFallback, inCross.InspectedBranch)
	}
	promptCross, _ := requestreview.BuildPrompt(inCross)
	if !strings.Contains(tcCross.toolSystem, `"feat/deleted-pr"`) || !strings.Contains(promptCross, "fallback: branch feat/deleted-pr is not pushed") {
		t.Fatalf("cross-repo fallback prompt/system mismatch:\nsys=%s\nprompt=%s", tcCross.toolSystem, promptCross)
	}
}

// WP-2857 regression:
//  1. A reqrev: bounce in state='sending' when its request settles or clears via
//     re-review must be cancelled on unsendBatch and blocked by roundNewsEnded
//     so a failed push batch never resurrects stale bounce feedback.
//  2. requestReviewTools must fail closed when the request recipient was removed
//     from the request's project (no repo tools attached to private repo).
//  3. waitingOnYou narrowed by project filters in SQL before LIMIT 50.
func TestRequestReviewUnsendBatchCancellationRevokedProjectAndProjectFilter(t *testing.T) {
	r := newReqEnv(t)
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictConcerns,
			Summary: "Needs tightening.",
		})
	})

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Bounce resurrection check",
		Cells:   []CellInput{{Command: "echo check"}},
	})
	r.s.Wait()

	// Simulate an in-flight / failed manual re-run (attempts=2, status='running'
	// or 'error', preserving attempt 1's 'concerns' verdict): reqrev:<id>:1 must
	// stay LIVE (roundNewsEnded == false) until a newer review actually completes.
	for _, stVal := range []string{RequestReviewRunning, RequestReviewError} {
		if _, err := r.s.db.W.Exec(`UPDATE request_reviews SET status = ?, attempts = 2 WHERE request_id = ?`, stVal, req.ID); err != nil {
			t.Fatal(err)
		}
		if ended, err := roundNewsEnded(r.ctx, r.s.db.R, requestReviewBounceKey(req.ID, 1)); err != nil || ended {
			t.Fatalf("roundNewsEnded during %s re-run = %v, %v; want false, nil", stVal, ended, err)
		}
	}
	// Once attempt 2 has queued its own bounce, a third run in flight leaves
	// attempt 1's superseded and attempt 2's live.
	later := requestReviewBounceKey(req.ID, 2)
	if _, err := r.s.db.W.Exec(`INSERT INTO session_messages(session_id, body, step_key, state, created_at) VALUES (?, 'x', ?, 'cancelled', ?)`,
		r.session, later, r.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE request_reviews SET status = ?, attempts = 3 WHERE request_id = ?`, RequestReviewRunning, req.ID); err != nil {
		t.Fatal(err)
	}
	for attempt, want := range map[int]bool{1: true, 2: false} {
		if ended, err := roundNewsEnded(r.ctx, r.s.db.R, requestReviewBounceKey(req.ID, attempt)); err != nil || ended != want {
			t.Fatalf("roundNewsEnded(attempt %d) during third run = %v, %v; want %v, nil", attempt, ended, err, want)
		}
	}
	if _, err := r.s.db.W.Exec(`DELETE FROM session_messages WHERE step_key = ?`, later); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE request_reviews SET status = 'done', attempts = 1 WHERE request_id = ?`, req.ID); err != nil {
		t.Fatal(err)
	}

	// Simulate postToSession moving the reqrev: bounce and a sibling message into 'sending' on a batch.
	bRes, err := r.s.db.W.Exec(`INSERT INTO message_batches(session_id, created_at) VALUES (?, ?)`, r.session, r.s.nowMS())
	if err != nil {
		t.Fatal(err)
	}
	batchID, _ := bRes.LastInsertId()
	key := requestReviewBounceKey(req.ID, 1)
	if _, err := r.s.db.W.Exec(`UPDATE session_messages SET state = 'sending', sent_with = ? WHERE session_id = ? AND step_key = ?`, batchID, r.session, key); err != nil {
		t.Fatal(err)
	}
	sibKey := "sibling:keep-queued"
	if _, err := r.s.db.W.Exec(`INSERT INTO session_messages(session_id, body, step_key, state, sent_with, created_at) VALUES (?, 'sibling note', ?, 'sending', ?, ?)`,
		r.session, sibKey, batchID, r.s.nowMS()); err != nil {
		t.Fatal(err)
	}

	// While the batch job is in flight, a person decides the request.
	if _, err := r.s.DecideRequest(r.ctx, r.ana, req.Ref, RequestDecision{Decision: "done"}); err != nil {
		t.Fatal(err)
	}
	r.s.Wait()

	// Runner job fails and unsendBatch puts batch back: stale reqrev: stays
	// cancelled while the sibling sending message is cleanly requeued.
	r.s.unsendBatch(r.ctx, batchID)
	var st, sibSt string
	if err := r.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = ?`, r.session, key).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != "cancelled" {
		t.Fatalf("stale reqrev bounce state after unsendBatch = %q, want cancelled", st)
	}
	if err := r.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = ?`, r.session, sibKey).Scan(&sibSt); err != nil {
		t.Fatal(err)
	}
	if sibSt != MessageQueued {
		t.Fatalf("sibling message state after unsendBatch = %q, want %q", sibSt, MessageQueued)
	}
	if _, err := r.s.db.W.Exec(`DELETE FROM session_messages WHERE session_id = ? AND step_key = ?`, r.session, sibKey); err != nil {
		t.Fatal(err)
	}
	if ended, err := roundNewsEnded(r.ctx, r.s.db.R, key); err != nil || !ended {
		t.Fatalf("roundNewsEnded(%q) = %v, %v; want true, nil", key, ended, err)
	}

	// Even if a stale reqrev: row (active or passive) somehow remained queued
	// (e.g. transient DB error during cancelRequestReviewBounce), live delivery
	// paths (SessionBundle and takeMessages) must reject and cancel it.
	if _, err := r.s.db.W.Exec(`UPDATE session_messages SET state = 'queued', passive = 1 WHERE session_id = ? AND step_key = ?`, r.session, key); err != nil {
		t.Fatal(err)
	}
	staleBundle, err := r.s.SessionBundle(r.ctx, r.agent)
	if err != nil {
		t.Fatalf("SessionBundle(stale reqrev): %v", err)
	}
	if len(staleBundle.MessageIDs) > 0 || strings.Contains(staleBundle.Text, "Adversarial review") {
		t.Fatalf("SessionBundle delivered stale reqrev bounce: %+v", staleBundle)
	}
	if err := r.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = ?`, r.session, key).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != "cancelled" {
		t.Fatalf("stale reqrev state after SessionBundle = %q, want cancelled", st)
	}
	if _, err := r.s.db.W.Exec(`UPDATE session_messages SET state = 'queued', passive = 0 WHERE session_id = ? AND step_key = ?`, r.session, key); err != nil {
		t.Fatal(err)
	}
	stopRes := r.stop()
	if stopRes != nil && (len(stopRes.Messages) > 0 || strings.Contains(stopRes.Text, "Adversarial review")) {
		t.Fatalf("Stop hook takeMessages delivered stale reqrev bounce: %+v", stopRes)
	}
	if err := r.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = ?`, r.session, key).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != "cancelled" {
		t.Fatalf("stale reqrev state after Stop hook = %q, want cancelled", st)
	}

	// takeBatched (wp pr babysit --status) must also reject and cancel stale batched reqrev: rows.
	if _, err := r.s.db.W.Exec(`UPDATE session_messages SET state = 'queued', batch_until = ? WHERE session_id = ? AND step_key = ?`, r.s.nowMS()+60_000, r.session, key); err != nil {
		t.Fatal(err)
	}
	if batchedTxt := r.s.takeBatched(r.ctx, r.session); strings.Contains(batchedTxt, "Adversarial review") {
		t.Fatalf("takeBatched delivered stale reqrev bounce: %q", batchedTxt)
	}
	if err := r.s.db.R.QueryRow(`SELECT state FROM session_messages WHERE session_id = ? AND step_key = ?`, r.session, key).Scan(&st); err != nil {
		t.Fatal(err)
	}
	if st != "cancelled" {
		t.Fatalf("stale reqrev state after takeBatched = %q, want cancelled", st)
	}

	// Revoking ana's membership from project r.p must stop requestReviewTools
	// from attaching repo tools to r.p's private repo.
	forgeRes, err := r.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'fg-revoked', 'https://git.example', 1000)`)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := forgeRes.LastInsertId()
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/secret', 1000)`, r.p.ID, fid); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET repo = 'acme/secret', branch = 'main' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	r.s.Forges = &fakeBranchForge{
		defaultBranch: "main",
		branches:      map[string]string{"main": "sha1"},
		files:         map[string]map[string]string{"sha1": {"secret.txt": "classified\n"}},
	}
	reqSecret := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Check secret repo",
		Cells:   []CellInput{{Command: "cat secret.txt"}},
	})
	r.s.Wait()
	if _, err := r.s.db.W.Exec(`DELETE FROM project_members WHERE project_id = ? AND user_id = ?`, r.p.ID, r.ana.ID()); err != nil {
		t.Fatal(err)
	}
	loadedSecret, err := r.s.loadRequestForReview(r.ctx, reqSecret.ID)
	if err != nil {
		t.Fatal(err)
	}
	inSecret := r.s.buildRequestReviewInput(r.ctx, loadedSecret)
	if tc := r.s.requestReviewTools(r.ctx, loadedSecret, &inSecret); tc != nil {
		t.Fatalf("requestReviewTools attached repo tools after recipient lost project access: %+v", tc)
	}

	// waitingOnYou narrowed by project filters in SQL before LIMIT 50.
	otherProj := r.project(r.ana, "OtherBusy", "kanban")
	nowMS := r.s.nowMS()
	for i := 1; i <= 55; i++ {
		res, err := r.s.db.W.Exec(`INSERT INTO requests(project_id, number, user_id, session_id, kind, title, state, payload, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'command', ?, 'open', '{}', ?, ?)`,
			otherProj.ID, i, r.ana.ID(), r.session, "other "+itoa64(int64(i)), nowMS+int64(i), nowMS+int64(i))
		if err != nil {
			t.Fatal(err)
		}
		rid, _ := res.LastInsertId()
		if _, err := r.s.db.W.Exec(`INSERT INTO request_reviews(request_id, status, verdict, summary, created_at, updated_at)
			VALUES (?, 'done', 'concerns', 'flagged', ?, ?)`, rid, nowMS, nowMS); err != nil {
			t.Fatal(err)
		}
	}
	// Restore ana on r.p so waitingOnYou(r.p.Key) finds reqSecret despite 55 newer flagged requests in otherProj.
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "ana", "editor"); err != nil {
		t.Fatal(err)
	}
	wProj, err := r.s.waitingOnYou(r.ctx, r.ana, r.p.Key, "")
	if err != nil {
		t.Fatalf("waitingOnYou(project): %v", err)
	}
	if len(wProj.FlaggedRequests) != 1 || wProj.FlaggedRequests[0].ID != reqSecret.ID || wProj.FlaggedCount != 1 {
		t.Fatalf("waitingOnYou(%s) lost older flagged request behind 55 other-project rows: len=%d count=%d", r.p.Key, len(wProj.FlaggedRequests), wProj.FlaggedCount)
	}
}

// Audit #6700.1 regression: a project-scoped runner job (even when owned by an
// admin) must not leak cross-project issues, PR metadata, or private repo tools
// via request adversarial review.
func TestRequestReviewScopedRunnerJobCannotReadCrossProject(t *testing.T) {
	r := newReqEnv(t)
	pubProj := r.project(r.admin, "PublicScope", "kanban")
	privProj := r.project(r.admin, "PrivateScope", "kanban")

	pubIss, err := r.s.CreateIssue(r.ctx, r.admin, IssueInput{
		Project:     pubProj.Key,
		Title:       "PUB_ISSUE_TITLE",
		Description: "PUB_ISSUE_DESC",
	})
	if err != nil {
		t.Fatal(err)
	}
	privIss, err := r.s.CreateIssue(r.ctx, r.admin, IssueInput{
		Project:     privProj.Key,
		Title:       "PRIV_SECRET_TITLE",
		Description: "PRIV_SECRET_DESCRIPTION_XYZ",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AddComment(r.ctx, r.admin, privIss.Key, "PRIV_SECRET_COMMENT_XYZ"); err != nil {
		t.Fatal(err)
	}

	forgeRes, err := r.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'fg-scope', 'https://git.example', 1000)`)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := forgeRes.LastInsertId()
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'org/pub', 1000), (?, ?, 'org/priv', 1000)`,
		pubProj.ID, fid, privProj.ID, fid); err != nil {
		t.Fatal(err)
	}
	nowMS := r.s.nowMS()
	if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at) VALUES
		(?, 'org/priv', 1, 'PRIV_SECRET_PR_TITLE', 'admin', 'https://git.example/org/priv/pulls/1', 'main', 'feat/priv-secret', 'shapriv', 'open', ?, ?)`,
		fid, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	r.s.Forges = &fakeBranchForge{
		defaultBranch: "main",
		branches:      map[string]string{"feat/priv-secret": "shapriv", "main": "shamain"},
		files: map[string]map[string]string{
			"shapriv": {"secret.txt": "TOP_SECRET_REPO_FILE\n"},
			"shamain": {"README.md": "readme\n"},
		},
	}

	// Create a runner job scoped strictly to pubProj and a session bound to it.
	jobRes, err := r.s.db.W.Exec(`INSERT INTO runner_jobs(owner_id, created_by, project_id, kind, title, state, input, timeout, created_at)
		VALUES (?, ?, ?, 'agent', 'scoped pub job', 'running', '{}', 600, ?)`,
		r.admin.ID(), r.admin.ID(), pubProj.ID, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	jobID, _ := jobRes.LastInsertId()
	sessRes, err := r.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, project_id, cli, cli_id, machine, repo, branch, state, runner_job, started_at, last_seen_at)
		VALUES (?, ?, 'claude', 'scoped-cli-1', 'box', '', '', 'active', ?, ?, ?)`,
		r.admin.ID(), pubProj.ID, jobID, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	jobSessID, _ := sessRes.LastInsertId()

	var mu sync.Mutex
	var calls []capturedGatewayCall
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, body capturedGatewayCall) {
		mu.Lock()
		calls = append(calls, body)
		mu.Unlock()
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictAppropriate,
			Summary: "ok",
		})
	})

	scopedActor := &Actor{
		User:      r.admin.User,
		RunnerJob: jobID,
		Scope:     map[int64]int{pubProj.ID: RoleEditor},
		Agent:     "anthropic/claude-code",
		Session:   jobSessID,
	}
	req, _, err := r.s.CreateRequest(r.ctx, scopedActor, RequestInput{
		Project: pubProj.Key,
		Kind:    RequestQuestion,
		Title:   "Check " + pubIss.Key + " vs " + privIss.Key + " and org/priv#1",
		Body:    "Should we inspect " + privIss.Key + " and org/priv#1 while working on " + pubIss.Key + "?",
		Questions: []Question{{
			Question: "Clarify scope between " + pubIss.Key + " and " + privIss.Key + "?",
			Choices:  []Choice{{Label: "Stay in pub"}, {Label: "Stop"}},
		}},
	})
	if err != nil {
		t.Fatalf("CreateRequest(scopedActor): %v", err)
	}
	r.s.Wait()

	mu.Lock()
	if len(calls) != 1 {
		mu.Unlock()
		t.Fatalf("gateway calls = %d, want 1", len(calls))
	}
	userMsg := calls[0].Messages[len(calls[0].Messages)-1].Content
	toolsCount := len(calls[0].Tools)
	mu.Unlock()

	if !strings.Contains(userMsg, "PUB_ISSUE_DESC") {
		t.Errorf("expected allowed project issue PUB_ISSUE_DESC in prompt:\n%s", userMsg)
	}
	for _, secret := range []string{"PRIV_SECRET_TITLE", "PRIV_SECRET_DESCRIPTION_XYZ", "PRIV_SECRET_COMMENT_XYZ", "PRIV_SECRET_PR_TITLE", "feat/priv-secret", "org/priv @"} {
		if strings.Contains(userMsg, secret) {
			t.Errorf("scoped runner job review prompt leaked cross-project secret %q:\n%s", secret, userMsg)
		}
	}
	if toolsCount != 0 {
		t.Errorf("expected no repo tools attached for out-of-scope org/priv, got %d tools", toolsCount)
	}
	gotReq, err := r.s.GetRequest(r.ctx, scopedActor, req.Ref, 0)
	if err != nil {
		t.Fatalf("GetRequest(scopedActor): %v", err)
	}
	if gotReq.AdversarialReview == nil || gotReq.AdversarialReview.Status != RequestReviewDone {
		t.Fatalf("expected completed review on scoped request, got %+v", gotReq.AdversarialReview)
	}

	// Also verify sessionless scoped actor (no Session header) fails closed for PRIV.
	sessionlessScoped := &Actor{
		User:      r.admin.User,
		RunnerJob: jobID,
		Scope:     map[int64]int{pubProj.ID: RoleEditor},
		Agent:     "anthropic/claude-code",
	}
	req2, _, err := r.s.CreateRequest(r.ctx, sessionlessScoped, RequestInput{
		Project: pubProj.Key,
		Kind:    RequestQuestion,
		Title:   "Sessionless scoped check " + privIss.Key + " org/priv#1",
		Body:    "Mentions " + privIss.Key + " and org/priv#1.",
		Questions: []Question{{
			Question: "Proceed?",
			Choices:  []Choice{{Label: "Yes"}, {Label: "No"}},
		}},
	})
	if err != nil {
		t.Fatalf("CreateRequest(sessionlessScoped): %v", err)
	}
	r.s.Wait()
	loaded2, err := r.s.loadRequestForReview(r.ctx, req2.ID)
	if err != nil {
		t.Fatal(err)
	}
	in2 := r.s.buildRequestReviewInput(r.ctx, loaded2)
	if len(in2.ReferencedIssues) != 0 || len(in2.PullRequests) != 0 || len(in2.WorkspaceProjects) != 0 {
		t.Fatalf("sessionless scoped actor leaked cross-project context: issues=%+v prs=%+v workspace=%+v", in2.ReferencedIssues, in2.PullRequests, in2.WorkspaceProjects)
	}
	// Pass an explicit out-of-scope PR candidate so requestReviewTools has a real
	// candidate and must reject org/priv via the scoped-project visibility check.
	in2WithPrivPR := in2
	in2WithPrivPR.PullRequests = []requestreview.PullRequestContext{{
		Repo:    "org/priv",
		Number:  1,
		HeadRef: "feat/priv-secret",
	}}
	if tc2 := r.s.requestReviewTools(r.ctx, loaded2, &in2WithPrivPR); tc2 != nil {
		t.Fatalf("sessionless scoped actor attached tools for out-of-scope repo: %+v", tc2)
	}
}

// Audit #6700.2 regression: loadRequestReviewPRs and requestReviewTools must
// never load metadata or read branches from unapproved outside PRs (outside=1),
// enforcing WP-281 across all four PR-resolution paths.
func TestRequestReviewSkipsUnapprovedOutsidePRs(t *testing.T) {
	r := newReqEnv(t)
	forgeRes, err := r.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'fg-outside', 'https://git.example', 1000)`)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := forgeRes.LastInsertId()
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/app', 1000)`, r.p.ID, fid); err != nil {
		t.Fatal(err)
	}
	nowMS := r.s.nowMS()
	outURL := "https://git.example/acme/app/pulls/77"
	prRes, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, outside, created_at, updated_at)
		VALUES (?, 'acme/app', 77, 'UNAPPROVED_OUTSIDE_PR_TITLE', 'stranger', ?, 'main', 'outside-branch', 'shaout77', 'open', 1, ?, ?)`,
		fid, outURL, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	outPRID, _ := prRes.LastInsertId()

	iss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: "Linked to outside PR"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`INSERT INTO external_links(issue_id, provider, kind, url, repo, number, title, state, created_at)
		VALUES (?, 'forgejo', 'pull', ?, 'acme/app', 77, 'UNAPPROVED_OUTSIDE_PR_TITLE', 'open', ?)`,
		iss.ID, outURL, nowMS); err != nil {
		t.Fatal(err)
	}
	bRes, err := r.s.db.W.Exec(`INSERT INTO babysits(pr_id, owner_id, state, round, rounds, created_at, updated_at) VALUES (?, ?, ?, 1, '[]', ?, ?)`,
		outPRID, r.ana.ID(), BabysitNeedsPerson, nowMS, nowMS)
	if err != nil {
		t.Fatal(err)
	}
	bid, _ := bRes.LastInsertId()

	r.s.Forges = &fakeBranchForge{
		defaultBranch: "main",
		branches:      map[string]string{"outside-branch": "shaout77", "main": "shamain"},
		files: map[string]map[string]string{
			"shaout77": {"evil.txt": "PROMPT_INJECTION_FROM_OUTSIDE_PR\n"},
			"shamain":  {"README.md": "clean main\n"},
		},
	}
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{Verdict: RequestVerdictAppropriate, Summary: "ok"})
	})

	// 1. Mention + external_links + session branch all pointing at outside=1 PR.
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET repo = 'acme/app', branch = 'outside-branch' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	req := r.ask(RequestInput{
		Project: r.p.Key,
		Issue:   iss.Key,
		Kind:    RequestQuestion,
		Title:   "Check acme/app#77 for " + iss.Key,
		Body:    "Should we merge acme/app#77?",
		Questions: []Question{{
			Question: "Merge acme/app#77?",
			Choices:  []Choice{{Label: "Yes"}, {Label: "No"}},
		}},
	})
	r.s.Wait()
	loaded, err := r.s.loadRequestForReview(r.ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	in := r.s.buildRequestReviewInput(r.ctx, loaded)
	if len(in.PullRequests) != 0 {
		t.Fatalf("expected outside=1 PR to be excluded from PullRequests, got %+v", in.PullRequests)
	}
	tc := r.s.requestReviewTools(r.ctx, loaded, &in)
	if tc != nil && in.InspectedRef == "outside-branch" {
		t.Fatalf("requestReviewTools pinned to unapproved outside-branch (ref=%q)", in.InspectedRef)
	}
	if tc != nil {
		if out := tc.exec(r.ctx, "read_file", json.RawMessage(`{"path":"evil.txt"}`)); strings.Contains(out, "PROMPT_INJECTION_FROM_OUTSIDE_PR") {
			t.Fatalf("requestReviewTools read file from unapproved outside-branch: %q", out)
		}
	}

	// 2. Babysit-park request pointing at outside=1 PR.
	parkReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
		Project:   r.p.Key,
		Kind:      RequestQuestion,
		Title:     "acme/app#77: Outside park check",
		Body:      "Outside PR park test",
		Questions: []Question{{Question: "Proceed?"}},
		ToolUseID: parkRequestKey + itoa64(bid) + ":1",
		Followup:  "never",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.s.Wait()
	loadedPark, err := r.s.loadRequestForReview(r.ctx, parkReq.ID)
	if err != nil {
		t.Fatal(err)
	}
	inPark := r.s.buildRequestReviewInput(r.ctx, loadedPark)
	if len(inPark.PullRequests) != 0 {
		t.Fatalf("expected outside=1 babysit-park PR to be excluded, got %+v", inPark.PullRequests)
	}
	// Also pass an explicit outside=1 PR candidate directly into requestReviewTools
	// to exercise the isOutsidePRBranch guard (must fall back to main, never read evil.txt).
	inParkWithOutside := inPark
	inParkWithOutside.PullRequests = []requestreview.PullRequestContext{{
		Repo:    "acme/app",
		Number:  77,
		HeadRef: "outside-branch",
	}}
	tcPark := r.s.requestReviewTools(r.ctx, loadedPark, &inParkWithOutside)
	if tcPark == nil {
		t.Fatalf("expected requestReviewTools to fall back to default branch main for acme/app, got nil")
	}
	if inParkWithOutside.InspectedRef == "outside-branch" {
		t.Fatalf("requestReviewTools pinned babysit-park request to unapproved outside-branch (ref=%q)", inParkWithOutside.InspectedRef)
	}
	if out := tcPark.exec(r.ctx, "read_file", json.RawMessage(`{"path":"evil.txt"}`)); strings.Contains(out, "PROMPT_INJECTION_FROM_OUTSIDE_PR") {
		t.Fatalf("requestReviewTools read file from unapproved outside-branch on babysit-park request: %q", out)
	}
}

// Audit #6700.3 regression: flagged sessionless (babysit-park) and ended-session
// requests have no active agent to bounce to, so they must NOT be hidden from
// WaitingOnYou.Requests/Total or have their NotifyRequest notification marked
// read. Also, when a live asking session holding a flagged request later ends,
// the request automatically surfaces back into the primary human inbox.
func TestRequestReviewDoesNotHideSessionlessOrEndedFlaggedRequests(t *testing.T) {
	r := newReqEnv(t)
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictConcerns,
			Summary: "Needs human verification.",
			Findings: []requestreview.Finding{{
				Severity: requestreview.SeverityHigh,
				Category: requestreview.CategoryCompleteness,
				Title:    "Missing checksum proof",
				Detail:   "Confirm checksum before merging.",
			}},
		})
	})

	// 1. Babysit-park request (session_id IS NULL) flagged as concerns.
	parkReq, _, err := r.s.CreateRequest(r.ctx, &Actor{User: r.ana.User, Agent: "waypoint/babysit"}, RequestInput{
		Project:   r.p.Key,
		Kind:      RequestQuestion,
		Title:     "acme/infra#174: Verify rclone checksums",
		Body:      "acme/infra#174 (\"Bump rclone to 1.73.1\") can't merge until you answer this.\n\nWP-ADR10 egress guard blocks outbound fetches to rclone.org during unattended babysit rounds.\n\nhttps://git.example/acme/infra/pulls/174",
		Questions: []Question{{Question: "Please verify rclone v1.73.1 SHA256SUMS and confirm hashes before we merge acme/infra#174."}},
		ToolUseID: parkRequestKey + "99:1",
		Followup:  "never",
	})
	if err != nil {
		t.Fatal(err)
	}
	r.s.Wait()

	w, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatal(err)
	}
	if w.Total != 1 || len(w.Requests) != 1 || w.Requests[0].ID != parkReq.ID {
		t.Fatalf("flagged babysit-park request was hidden from primary inbox: total=%d requests=%d flagged=%d", w.Total, len(w.Requests), w.FlaggedCount)
	}
	if w.FlaggedCount != 0 || len(w.FlaggedRequests) != 0 {
		t.Fatalf("flagged babysit-park request placed in held FlaggedRequests: count=%d len=%d", w.FlaggedCount, len(w.FlaggedRequests))
	}
	if w.Requests[0].AdversarialReview == nil || w.Requests[0].AdversarialReview.Verdict != RequestVerdictConcerns {
		t.Fatalf("babysit-park request missing concerns review metadata: %+v", w.Requests[0].AdversarialReview)
	}
	var unreadNotif int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ? AND url = ? AND read_at IS NULL`,
		r.ana.ID(), NotifyRequest, "/requests/"+parkReq.Ref).Scan(&unreadNotif); err != nil {
		t.Fatal(err)
	}
	if unreadNotif != 1 {
		t.Fatalf("flagged babysit-park unread NotifyRequest count = %d, want 1", unreadNotif)
	}
	var bounceCount int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE step_key LIKE ?`, "reqrev:"+itoa64(parkReq.ID)+":%").Scan(&bounceCount); err != nil {
		t.Fatal(err)
	}
	if bounceCount != 0 {
		t.Fatalf("babysit-park bounce rows = %d, want 0", bounceCount)
	}
	clearPage, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen, Review: "clear"})
	if err != nil || len(clearPage.Requests) != 0 {
		t.Fatalf("ListRequests(review=clear) misclassified sessionless concerns request as clear: %+v, err=%v", clearPage, err)
	}
	flaggedPage, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen, Review: "flagged"})
	if err != nil || len(flaggedPage.Requests) != 1 || flaggedPage.Requests[0].ID != parkReq.ID {
		t.Fatalf("ListRequests(review=flagged) missed sessionless concerns request: %+v, err=%v", flaggedPage, err)
	}
	unheldPage, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen, Review: "unheld"})
	if err != nil || len(unheldPage.Requests) != 1 || unheldPage.Requests[0].ID != parkReq.ID {
		t.Fatalf("ListRequests(review=unheld) dropped sessionless flagged request: %+v, err=%v", unheldPage, err)
	}
	heldPage, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen, Review: "held"})
	if err != nil || len(heldPage.Requests) != 0 {
		t.Fatalf("ListRequests(review=held) held sessionless request: %+v, err=%v", heldPage, err)
	}
	concernsPage, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen, Review: RequestVerdictConcerns})
	if err != nil || len(concernsPage.Requests) != 1 || concernsPage.Requests[0].ID != parkReq.ID {
		t.Fatalf("ListRequests(review=concerns) missed sessionless concerns request: %+v, err=%v", concernsPage, err)
	}

	// 2. Live-session flagged request IS held initially, then surfaces back into
	// primary WaitingOnYou automatically when its asking session ends.
	liveReq := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Live session flagged command",
		Cells:   []CellInput{{Command: "echo live"}},
	})
	r.s.Wait()
	wLive, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatal(err)
	}
	if wLive.Total != 1 || len(wLive.Requests) != 1 || wLive.FlaggedCount != 1 || len(wLive.FlaggedRequests) != 1 || wLive.FlaggedRequests[0].ID != liveReq.ID {
		t.Fatalf("expected liveReq held while session active: total=%d reqs=%d flagged=%d", wLive.Total, len(wLive.Requests), wLive.FlaggedCount)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET state = 'ended', ended_at = ? WHERE id = ?`, r.s.nowMS(), r.session); err != nil {
		t.Fatal(err)
	}
	wAfterEnd, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatal(err)
	}
	if wAfterEnd.Total != 2 || len(wAfterEnd.Requests) != 2 || wAfterEnd.FlaggedCount != 0 || len(wAfterEnd.FlaggedRequests) != 0 {
		t.Fatalf("expected liveReq to surface to primary inbox once asking session ended: total=%d reqs=%d flagged=%d", wAfterEnd.Total, len(wAfterEnd.Requests), wAfterEnd.FlaggedCount)
	}
}

// Audit #6700.4 regression: requestReviewOwnerActor must reject disabled users
// so disabled recipients (including disabled admins) cannot leak private
// issues, PR metadata, or repo tools into external review calls.
func TestRequestReviewRejectsDisabledRecipient(t *testing.T) {
	r := newReqEnv(t)
	privIss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{
		Project:     r.p.Key,
		Title:       "DISABLED_USER_PRIVATE_ISSUE",
		Description: "DISABLED_USER_SECRET_DESC",
	})
	if err != nil {
		t.Fatal(err)
	}
	forgeRes, err := r.s.db.W.Exec(`INSERT INTO forges(kind, name, base_url, created_at) VALUES ('forgejo', 'fg-disabled', 'https://git.example', 1000)`)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := forgeRes.LastInsertId()
	if _, err := r.s.db.W.Exec(`INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?, ?, 'acme/private', 1000)`, r.p.ID, fid); err != nil {
		t.Fatal(err)
	}
	nowMS := r.s.nowMS()
	if _, err := r.s.db.W.Exec(`INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, created_at, updated_at)
		VALUES (?, 'acme/private', 12, 'Private PR', 'ana', 'https://git.example/acme/private/pulls/12', 'main', 'feat/private', 'sha12', 'open', ?, ?)`,
		fid, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET repo = 'acme/private', branch = 'feat/private' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	r.s.Forges = &fakeBranchForge{
		defaultBranch: "main",
		branches:      map[string]string{"feat/private": "sha12", "main": "shamain"},
		files:         map[string]map[string]string{"sha12": {"secret.go": "package secret\n"}},
	}
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{Verdict: RequestVerdictAppropriate, Summary: "ok"})
	})

	req := r.ask(RequestInput{
		Project: r.p.Key,
		Issue:   privIss.Key,
		Kind:    RequestQuestion,
		Title:   "Question on " + privIss.Key + " and acme/private#12",
		Body:    "Checking " + privIss.Key + " and acme/private#12.",
		Questions: []Question{{
			Question: "Proceed?",
			Choices:  []Choice{{Label: "Yes"}, {Label: "No"}},
		}},
	})
	r.s.Wait()

	// Disable ana after the request is open.
	if _, err := r.s.db.W.Exec(`UPDATE users SET disabled = 1 WHERE id = ?`, r.ana.ID()); err != nil {
		t.Fatal(err)
	}
	loaded, err := r.s.loadRequestForReview(r.ctx, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	in := r.s.buildRequestReviewInput(r.ctx, loaded)
	if in.IssueKey != "" || in.IssueDescription != "" || len(in.ReferencedIssues) != 0 || len(in.PullRequests) != 0 || len(in.WorkspaceProjects) != 0 {
		t.Fatalf("disabled recipient leaked private context: key=%q desc=%q refs=%+v prs=%+v workspace=%+v", in.IssueKey, in.IssueDescription, in.ReferencedIssues, in.PullRequests, in.WorkspaceProjects)
	}
	if tc := r.s.requestReviewTools(r.ctx, loaded, &in); tc != nil {
		t.Fatalf("disabled recipient attached repo tools: %+v", tc)
	}
}

// Audit #6753.1 regression: a session stopped with /wp stop (left_alone_at set)
// suppresses automated bounce delivery, so flagged requests from a left-alone
// session must NOT be held out of WaitingOnYou, must NOT queue a bounce, and
// must NOT mark the human's unread notification read. Likewise, when a live
// session holding a flagged request is later /wp stop'd, the request surfaces
// back into the primary human inbox immediately.
func TestRequestReviewDoesNotHoldLeftAloneSessionRequests(t *testing.T) {
	r := newReqEnv(t)
	reviewStarted := make(chan struct{}, 2)
	releaseReview := make(chan struct{})
	var blockFirst atomic.Bool
	blockFirst.Store(true)
	setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
		if blockFirst.CompareAndSwap(true, false) {
			reviewStarted <- struct{}{}
			<-releaseReview
		}
		writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
			Verdict: RequestVerdictConcerns,
			Summary: "Needs human check.",
		})
	})

	// 1. Live session files a review-eligible question, then person runs /wp stop BEFORE review finishes.
	reqStopped := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestQuestion,
		Title:   "Stopped session migration decision",
		Body:    "We propose running the schema migration directly against the primary sqlite database during low traffic and skipping the read-replica drain.",
		Questions: []Question{{
			Question: "Proceed with direct primary migration?",
			Choices:  []Choice{{Label: "Yes", Description: "Run directly"}, {Label: "No", Description: "Drain replica first"}},
		}},
	})
	select {
	case <-reviewStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("review worker did not start")
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, r.s.nowMS(), r.session); err != nil {
		t.Fatal(err)
	}
	close(releaseReview)
	r.s.Wait()

	w, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatal(err)
	}
	if w.Total != 1 || len(w.Requests) != 1 || w.Requests[0].ID != reqStopped.ID {
		t.Fatalf("left-alone flagged request was hidden from primary inbox: total=%d reqs=%d flagged=%d", w.Total, len(w.Requests), w.FlaggedCount)
	}
	if w.FlaggedCount != 0 || len(w.FlaggedRequests) != 0 {
		t.Fatalf("left-alone flagged request held in FlaggedRequests: count=%d len=%d", w.FlaggedCount, len(w.FlaggedRequests))
	}
	var unreadNotif int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ? AND url = ? AND read_at IS NULL`,
		r.ana.ID(), NotifyRequest, "/requests/"+reqStopped.Ref).Scan(&unreadNotif); err != nil {
		t.Fatal(err)
	}
	if unreadNotif != 1 {
		t.Fatalf("left-alone flagged request unread NotifyRequest = %d, want 1", unreadNotif)
	}
	var bounceCount int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE step_key LIKE ?`, "reqrev:"+itoa64(reqStopped.ID)+":%").Scan(&bounceCount); err != nil {
		t.Fatal(err)
	}
	if bounceCount != 0 {
		t.Fatalf("left-alone session received %d bounce rows, want 0", bounceCount)
	}

	// 2. Resume session (/wp continue clears left_alone_at): a new flagged request
	// IS held while active, then immediately surfaces to primary inbox on /wp stop.
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = NULL WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	reqLive := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestCommand,
		Title:   "Live session command later stopped",
		Cells:   []CellInput{{Command: "echo hi"}},
	})
	r.s.Wait()
	wLive, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatal(err)
	}
	if wLive.FlaggedCount != 2 || len(wLive.FlaggedRequests) != 2 {
		t.Fatalf("expected both live-session flagged requests held after left_alone_at cleared: flagged=%d len=%d", wLive.FlaggedCount, len(wLive.FlaggedRequests))
	}
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, r.s.nowMS(), r.session); err != nil {
		t.Fatal(err)
	}
	wAfterStop, err := r.s.WaitingOnYou(r.ctx, r.ana)
	if err != nil {
		t.Fatal(err)
	}
	if wAfterStop.Total != 2 || len(wAfterStop.Requests) != 2 || wAfterStop.FlaggedCount != 0 || len(wAfterStop.FlaggedRequests) != 0 {
		t.Fatalf("expected flagged requests to surface to primary inbox after /wp stop: total=%d reqs=%d flagged=%d (reqLive=%d)", wAfterStop.Total, len(wAfterStop.Requests), wAfterStop.FlaggedCount, reqLive.ID)
	}
}

// Audit #6753.2 regression: ListRequests review=flagged and review=clear must
// classify strictly by persisted verdict across all states (open, decided, all)
// and regardless of session liveness, while review=held and review=unheld
// classify by active inbox holding state.
func TestListRequestsClearAndFlaggedClassifyNonOpenAndSessionlessByVerdict(t *testing.T) {
	r := newReqEnv(t)
	nowMS := r.s.nowMS()
	insertReq := func(num int, state string, sessID any, verdict string) int64 {
		res, err := r.s.db.W.Exec(`INSERT INTO requests(project_id, number, user_id, session_id, kind, title, state, payload, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'question', ?, ?, '{}', ?, ?)`,
			r.p.ID, num, r.ana.ID(), sessID, "req "+itoa64(int64(num)), state, nowMS+int64(num), nowMS+int64(num))
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		if verdict != "" {
			if _, err := r.s.db.W.Exec(`INSERT INTO request_reviews(request_id, status, verdict, summary, created_at, updated_at)
				VALUES (?, 'done', ?, 'summary', ?, ?)`, id, verdict, nowMS, nowMS); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	endedRes, err := r.s.db.W.Exec(`INSERT INTO agent_sessions(user_id, project_id, cli, cli_id, machine, state, started_at, last_seen_at, ended_at)
		VALUES (?, ?, 'claude', 'ended-cls', 'box', 'ended', ?, ?, ?)`, r.ana.ID(), r.p.ID, nowMS-5000, nowMS-4000, nowMS-3000)
	if err != nil {
		t.Fatal(err)
	}
	endedSess, _ := endedRes.LastInsertId()

	liveHeldID := insertReq(1, RequestOpen, r.session, RequestVerdictConcerns)
	sessionlessFlaggedID := insertReq(2, RequestOpen, nil, RequestVerdictConcerns)
	endedFlaggedID := insertReq(3, RequestOpen, endedSess, RequestVerdictMisdirected)
	decidedFlaggedID := insertReq(4, RequestAnswered, r.session, RequestVerdictConcerns)
	openAppropriateID := insertReq(5, RequestOpen, r.session, RequestVerdictAppropriate)
	decidedClearID := insertReq(6, RequestAnswered, nil, RequestVerdictAppropriate)

	ids := func(p *RequestPage) []int64 {
		var out []int64
		for _, req := range p.Requests {
			out = append(out, req.ID)
		}
		slices.Sort(out)
		return out
	}

	// state=all: review=flagged includes all 4 flagged requests (including decided,
	// sessionless, and ended-session); review=clear includes only the 2 non-flagged.
	allFlagged, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: "all", Review: "flagged"})
	if err != nil {
		t.Fatal(err)
	}
	wantAllFlagged := []int64{liveHeldID, sessionlessFlaggedID, endedFlaggedID, decidedFlaggedID}
	slices.Sort(wantAllFlagged)
	if !slices.Equal(ids(allFlagged), wantAllFlagged) {
		t.Fatalf("state=all&review=flagged = %v, want %v", ids(allFlagged), wantAllFlagged)
	}
	allClear, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: "all", Review: "clear"})
	if err != nil {
		t.Fatal(err)
	}
	wantAllClear := []int64{openAppropriateID, decidedClearID}
	slices.Sort(wantAllClear)
	if !slices.Equal(ids(allClear), wantAllClear) {
		t.Fatalf("state=all&review=clear = %v, want %v", ids(allClear), wantAllClear)
	}

	// state=decided: review=flagged returns decidedFlaggedID; review=clear returns decidedClearID.
	decFlagged, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: "decided", Review: "flagged"})
	if err != nil || !slices.Equal(ids(decFlagged), []int64{decidedFlaggedID}) {
		t.Fatalf("state=decided&review=flagged = %v (err=%v), want [%d]", ids(decFlagged), err, decidedFlaggedID)
	}
	decClear, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: "decided", Review: "clear"})
	if err != nil || !slices.Equal(ids(decClear), []int64{decidedClearID}) {
		t.Fatalf("state=decided&review=clear = %v (err=%v), want [%d]", ids(decClear), err, decidedClearID)
	}

	// review=held matches ONLY open flagged requests with a live non-stopped session
	// (never decided, sessionless, or ended-session requests).
	allHeld, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: "all", Review: "held"})
	if err != nil || !slices.Equal(ids(allHeld), []int64{liveHeldID}) {
		t.Fatalf("state=all&review=held = %v (err=%v), want [%d]", ids(allHeld), err, liveHeldID)
	}
	openUnheld, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: RequestOpen, Review: "unheld"})
	if err != nil {
		t.Fatal(err)
	}
	wantOpenUnheld := []int64{sessionlessFlaggedID, endedFlaggedID, openAppropriateID}
	slices.Sort(wantOpenUnheld)
	if !slices.Equal(ids(openUnheld), wantOpenUnheld) {
		t.Fatalf("state=open&review=unheld = %v, want %v", ids(openUnheld), wantOpenUnheld)
	}
}

// Audit #6753.3 regression: waitingOnYou (and Overview) must apply agent
// filtering in SQL before LIMIT 50 and recount matching totals in SQL for both
// primary and flagged requests, matching AgentMatches semantics exactly.
func TestWaitingOnYouAgentFilterBeforeLimit50AndExactCounts(t *testing.T) {
	r := newReqEnv(t)
	nowMS := r.s.nowMS()

	// Seed 52 older matching open requests (clear) and 52 older matching flagged
	// requests, followed by 55 newer non-matching open requests (clear) and 55
	// newer non-matching flagged requests.
	num := 1
	seed := func(agent string, flagged bool) int64 {
		res, err := r.s.db.W.Exec(`INSERT INTO requests(project_id, number, user_id, session_id, kind, title, agent, state, payload, created_at, updated_at)
			VALUES (?, ?, ?, ?, 'command', ?, ?, 'open', '{}', ?, ?)`,
			r.p.ID, num, r.ana.ID(), r.session, "req "+itoa64(int64(num)), agent, nowMS+int64(num), nowMS+int64(num))
		if err != nil {
			t.Fatal(err)
		}
		num++
		id, _ := res.LastInsertId()
		if flagged {
			if _, err := r.s.db.W.Exec(`INSERT INTO request_reviews(request_id, status, verdict, summary, created_at, updated_at)
				VALUES (?, 'done', 'concerns', 'flagged', ?, ?)`, id, nowMS, nowMS); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}

	for range 52 {
		seed("anthropic/claude-haiku-5-5", false)
		seed("anthropic/claude-haiku-5-5", true)
	}
	for range 55 {
		seed("openai/gpt-5", false)
		seed("openai/gpt-5", true)
	}

	w, err := r.s.waitingOnYou(r.ctx, r.ana, "", "haiku 5.5")
	if err != nil {
		t.Fatalf("waitingOnYou(agent): %v", err)
	}
	if len(w.Requests) != 50 || w.Total != 52 {
		t.Fatalf("primary Requests len=%d total=%d, want 50 / 52", len(w.Requests), w.Total)
	}
	if len(w.FlaggedRequests) != 50 || w.FlaggedCount != 52 {
		t.Fatalf("FlaggedRequests len=%d count=%d, want 50 / 52", len(w.FlaggedRequests), w.FlaggedCount)
	}
	for _, req := range w.Requests {
		if !AgentMatches("haiku 5.5", req.Agent) {
			t.Fatalf("unexpected non-matching agent %q in primary Requests", req.Agent)
		}
	}
	for _, req := range w.FlaggedRequests {
		if !AgentMatches("haiku 5.5", req.Agent) {
			t.Fatalf("unexpected non-matching agent %q in FlaggedRequests", req.Agent)
		}
	}

	// Verify via AgentOverview (the real caller passing q.Agent).
	ov, err := r.s.AgentOverview(r.ctx, r.ana, OverviewQuery{Agent: "haiku 5.5"})
	if err != nil {
		t.Fatalf("AgentOverview(agent): %v", err)
	}
	if ov.Waiting == nil || ov.Waiting.Total != 52 || ov.Waiting.FlaggedCount != 52 || len(ov.Waiting.Requests) != 50 {
		t.Fatalf("AgentOverview waiting mismatch: %+v", ov.Waiting)
	}

	// Verify agentMatchSQL parity with AgentMatches across edge cases.
	specs := []string{"", "none", "any", "haiku 5.5", "anthropic/claude-haiku", "  ---  ", "gpt 5"}
	identities := []string{"", " ", " / - . _ ", "anthropic/claude-haiku-5-5", "openai/gpt-5", "antigravity/gemini-4-neon", "\tanthropic/claude_haiku.5.5\n"}
	for _, spec := range specs {
		expr, args := agentMatchSQL("a", spec)
		for _, id := range identities {
			var got bool
			qArgs := append([]any{id}, args...)
			// #nosec G202 -- test query checking fixed agentMatchSQL expression
			if err := r.s.db.R.QueryRow(`WITH t(a) AS (SELECT ?) SELECT `+expr+` FROM t`, qArgs...).Scan(&got); err != nil {
				t.Fatalf("agentMatchSQL(%q, %q) query failed: %v", spec, id, err)
			}
			if want := AgentMatches(spec, id); got != want {
				t.Errorf("agentMatchSQL(%q, %q) = %v, want AgentMatches=%v", spec, id, got, want)
			}
		}
	}
}

// WP-2857 / WP-2938 regression: when a held flagged request leaves the hold for
// any reason (SessionEnd, /wp stop, quota-guard stop, stale session past
// sessionEndedAfter, or appropriate re-review after pre-insert skip), its
// recipient gets exactly one unread NotifyRequest notification, and once the
// person marks it read it is never re-created or re-unread.
func TestRequestReviewNotificationRestoredOnEveryUnholdTransition(t *testing.T) {
	unreadCount := func(t *testing.T, r *reqEnv, ref string) (unread, total int) {
		t.Helper()
		url := "/requests/" + ref
		if err := r.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ? AND url = ? AND read_at IS NULL`,
			r.ana.ID(), NotifyRequest, url).Scan(&unread); err != nil {
			t.Fatal(err)
		}
		if err := r.s.db.R.QueryRow(`SELECT count(*) FROM notifications WHERE user_id = ? AND kind = ? AND url = ?`,
			r.ana.ID(), NotifyRequest, url).Scan(&total); err != nil {
			t.Fatal(err)
		}
		return unread, total
	}

	setupFlagged := func(t *testing.T) (*reqEnv, *Request) {
		t.Helper()
		r := newReqEnv(t)
		setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictConcerns,
				Summary: "Needs tightening.",
			})
		})
		req := r.ask(RequestInput{
			Project: r.p.Key,
			Kind:    RequestAction,
			Title:   "Verify manual release step",
		})
		r.s.Wait()
		unread, total := unreadCount(t, r, req.Ref)
		if unread != 0 || total != 0 {
			t.Fatalf("held flagged request notifications = %d unread / %d total, want 0/0", unread, total)
		}
		return r, req
	}

	t.Run("session_end", func(t *testing.T) {
		r, req := setupFlagged(t)
		if _, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-1", "SessionEnd", nil)}); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		unread, total := unreadCount(t, r, req.Ref)
		if unread != 1 || total != 1 {
			t.Fatalf("after SessionEnd notifications = %d unread / %d total, want 1/1", unread, total)
		}
	})

	t.Run("wp_stop", func(t *testing.T) {
		r, req := setupFlagged(t)
		if _, err := r.s.SessionHook(r.ctx, agentActor(r.ana, "anthropic/claude-code"), []HookEvent{hook("box", "cli-1", "UserPromptSubmit", func(h *HookEvent) {
			h.Prompt = "/wp stop"
		})}); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		unread, total := unreadCount(t, r, req.Ref)
		if unread != 1 || total != 1 {
			t.Fatalf("after /wp stop notifications = %d unread / %d total, want 1/1", unread, total)
		}
	})

	t.Run("quota_guard_stop", func(t *testing.T) {
		r, req := setupFlagged(t)
		if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET left_alone_at = ? WHERE id = ?`, r.s.nowMS(), r.session); err != nil {
			t.Fatal(err)
		}
		r.s.afterDispatch(r.ctx, SystemActor(), []*Event{{
			Kind:   EvQuotaGuardStop,
			UserID: r.ana.ID(),
			Data:   map[string]any{"session": r.session},
		}})
		r.s.Wait()
		unread, total := unreadCount(t, r, req.Ref)
		if unread != 1 || total != 1 {
			t.Fatalf("after EvQuotaGuardStop notifications = %d unread / %d total, want 1/1", unread, total)
		}
	})

	t.Run("stale_session_sweep_and_human_mark_read_respected", func(t *testing.T) {
		r, req := setupFlagged(t)
		staleAt := r.s.nowMS() - sessionEndedAfter.Milliseconds() - time.Minute.Milliseconds()
		if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET last_seen_at = ? WHERE id = ?`, staleAt, r.session); err != nil {
			t.Fatal(err)
		}
		r.s.sweepRequestReviews(r.ctx)
		r.s.Wait()
		unread, total := unreadCount(t, r, req.Ref)
		if unread != 1 || total != 1 {
			t.Fatalf("after stale-session sweep notifications = %d unread / %d total, want 1/1", unread, total)
		}
		// Once the human marks the notification read, subsequent sweeps must not
		// re-unread or duplicate it.
		if err := r.s.MarkNotificationsRead(r.ctx, r.ana, nil); err != nil {
			t.Fatal(err)
		}
		r.s.sweepRequestReviews(r.ctx)
		r.s.Wait()
		unread, total = unreadCount(t, r, req.Ref)
		if unread != 0 || total != 1 {
			t.Fatalf("after human mark-read + resweep notifications = %d unread / %d total, want 0/1", unread, total)
		}
	})

	t.Run("pre_insert_skip_then_appropriate_rereview_and_settled_guard", func(t *testing.T) {
		r := newReqEnv(t)
		verdict := RequestVerdictConcerns
		setupRequestReviewGateway(t, r, func(w http.ResponseWriter, _ capturedGatewayCall) {
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: verdict,
				Summary: "Check verdict.",
			})
		})
		req := r.ask(RequestInput{
			Project: r.p.Key,
			Kind:    RequestAction,
			Title:   "Pre-insert skip recovery",
		})
		r.s.Wait()
		// Re-triggering notifyRequestEvent while held must still leave 0 rows.
		r.s.notifyRequestEvent(r.ctx, requestEvent(EvRequestCreated, req.ID, req.Ref, req.Number, req.Kind, RequestOpen, r.ana.ID(), sql.NullInt64{Int64: r.p.ID, Valid: true}, sql.NullInt64{Int64: r.session, Valid: true}, req.Title, req.Agent))
		unread, total := unreadCount(t, r, req.Ref)
		if unread != 0 || total != 0 {
			t.Fatalf("while held notifications = %d unread / %d total, want 0/0", unread, total)
		}

		// Re-review returns appropriate -> creates exactly 1 unread notification.
		verdict = RequestVerdictAppropriate
		if _, err := r.s.ReviewRequest(r.ctx, r.ana, req.Ref); err != nil {
			t.Fatalf("ReviewRequest: %v", err)
		}
		r.s.Wait()
		unread, total = unreadCount(t, r, req.Ref)
		if unread != 1 || total != 1 {
			t.Fatalf("after appropriate re-review notifications = %d unread / %d total, want 1/1", unread, total)
		}

		// Deciding the request marks it read; ensureRequestNotification must not
		// resurrect a notification for a settled request.
		if _, err := r.s.DecideRequest(r.ctx, r.ana, req.Ref, RequestDecision{Decision: "done"}); err != nil {
			t.Fatal(err)
		}
		r.s.Wait()
		if _, err := r.s.db.W.Exec(`DELETE FROM notifications WHERE user_id = ? AND kind = ? AND url = ?`, r.ana.ID(), NotifyRequest, "/requests/"+req.Ref); err != nil {
			t.Fatal(err)
		}
		r.s.ensureRequestNotification(r.ctx, req.ID)
		unread, total = unreadCount(t, r, req.Ref)
		if unread != 0 || total != 0 {
			t.Fatalf("settled request resurrected notifications = %d unread / %d total, want 0/0", unread, total)
		}
	})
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
	if !weakestMatches(got.Routing["weakest"], elevatedAuditBar) {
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

	// 4. Guardrail-escalated concerns verdict flows into WP-2857's flagged-request
	//    hold & bounce lifecycle automatically.
	waiting, err := r.s.waitingOnYou(r.ctx, r.ana, r.p.Key, "")
	if err != nil {
		t.Fatalf("waitingOnYou: %v", err)
	}
	if len(waiting.Requests) != 0 || waiting.Total != 0 {
		t.Fatalf("guardrail-escalated request should be held out of primary WaitingOnYou: requests=%d total=%d", len(waiting.Requests), waiting.Total)
	}
	if len(waiting.FlaggedRequests) != 1 || waiting.FlaggedCount != 1 || waiting.FlaggedRequests[0].Ref != req.Ref {
		t.Fatalf("WaitingOnYou did not surface guardrail-escalated request in FlaggedRequests: %+v", waiting.FlaggedRequests)
	}
	var bounceCount int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM session_messages WHERE session_id = ? AND step_key LIKE ? AND state = 'queued'`,
		r.session, fmt.Sprintf("reqrev:%d:%%", req.ID)).Scan(&bounceCount); err != nil {
		t.Fatal(err)
	}
	if bounceCount != 1 {
		t.Fatalf("queued reqrev bounce messages = %d, want 1", bounceCount)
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
	chain, err := r.s.requestReviewChain(r.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if w := r.s.requestReviewAIWait(r.ctx, chain); w == nil {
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
