package core

import (
	"bytes"
	"context"
	"encoding/json"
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

func TestRequestReviewStreamingNoModelAtBarCooldownDefersWithoutBurningAttempts(t *testing.T) {
	const cooldownMsg = "nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 46 candidate models failed (0 tried, 46 skipped while cooling down or at a limit: 26 cooling down, 14 at limit, 6 unavailable); last: provider:orcarouter reached its daily request limit (50)"

	t.Run("sse_http_200_cooldown_defers_and_recovers", func(t *testing.T) {
		r := newReqEnv(t)
		if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = ?`, r.session); err != nil {
			t.Fatal(err)
		}
		now := r.s.now()
		r.s.SetClock(func() time.Time { return now })
		var logBuf bytes.Buffer
		var logMu sync.Mutex
		r.s.log = slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo}))

		var cooling atomic.Bool
		cooling.Store(true)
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
			if cooling.Load() {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"error":{"type":"api_error","code":"no_model_at_bar","message":"`+cooldownMsg+`"}}`)
				return
			}
			writeChatJSON(w, "anthropic/claude-sonnet-4-6", requestreview.Answer{
				Verdict: RequestVerdictAppropriate,
				Summary: "Recovered cleanly after gateway cooldown.",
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
			Title:   "WP-2951: SSE no_model_at_bar cooldown deferral",
			Body:    "Verify streaming no_model_at_bar defers cleanly without burning attempts.",
			Files: []RequestFileInput{{
				Path:    ".forgejo/workflows/ci.yml",
				BaseSHA: udiff.GitBlobSHA(baseContent),
				Base:    baseContent,
				Content: "run: GOMEMLIMIT=2GiB golangci-lint run\n",
			}},
		})
		r.s.Wait()

		if got := hits.Load(); got != 1 {
			t.Fatalf("initial gateway hits = %d, want 1 (must not drop cross-family exclude on transient cooldown)", got)
		}
		var status string
		var attempts int
		if err := r.s.db.R.QueryRow(`SELECT status, attempts FROM request_reviews WHERE request_id = ?`, req.ID).Scan(&status, &attempts); err != nil {
			t.Fatalf("read request_reviews: %v", err)
		}
		if status != RequestReviewPending || attempts != 0 {
			t.Fatalf("request_reviews = (status=%q, attempts=%d), want (pending, 0)", status, attempts)
		}
		if w := r.s.askParkedTask(pid, gatewayReviewRoute+","+gatewayFreeRoute, "", "review"); w != nil {
			t.Fatalf("request_review SSE cooldown poisoned shared review,free askPark: %+v", w)
		}
		if r.s.normalWaits(pid) {
			t.Fatal("request_review SSE cooldown flipped normalWaits(pid) to true")
		}

		// Sweeps during the cooldown window (including 1s before expiry) must back off cleanly with 0 upstream hits.
		for _, step := range []time.Duration{time.Minute, time.Minute, 2*time.Minute + 59*time.Second} {
			now = now.Add(step)
			r.s.sweepRequestReviews(r.ctx)
			r.s.Wait()
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("gateway hits during cooldown sweeps (up to 4m59s) = %d, want 1", got)
		}
		if err := r.s.db.R.QueryRow(`SELECT status, attempts FROM request_reviews WHERE request_id = ?`, req.ID).Scan(&status, &attempts); err != nil {
			t.Fatalf("read request_reviews during cooldown: %v", err)
		}
		if status != RequestReviewPending || attempts != 0 {
			t.Fatalf("during cooldown request_reviews = (status=%q, attempts=%d), want (pending, 0)", status, attempts)
		}
		logMu.Lock()
		reqLogs := logBuf.String()
		logMu.Unlock()
		if !strings.Contains(reqLogs, `msg="request review deferred while gateway cools down"`) {
			t.Fatalf("expected request review deferral log line, got:\n%s", reqLogs)
		}

		// At the exact 5m expiry edge (!now.Before(until)) and with gateway recovered, the sweep completes the review.
		cooling.Store(false)
		now = now.Add(time.Second)
		r.s.sweepRequestReviews(r.ctx)
		r.s.Wait()

		peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
		if err != nil {
			t.Fatalf("PeekRequest: %v", err)
		}
		if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewDone || peeked.AdversarialReview.Verdict != RequestVerdictAppropriate {
			t.Fatalf("after cooldown recovery AdversarialReview = %+v, want done/appropriate", peeked.AdversarialReview)
		}
	})

	t.Run("http_503_without_retry_after_cooldown_defers_and_manual_retry_works", func(t *testing.T) {
		r := newReqEnv(t)
		if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET model = 'gemini-4-neon' WHERE id = ?`, r.session); err != nil {
			t.Fatal(err)
		}
		now := r.s.now()
		r.s.SetClock(func() time.Time { return now })
		var logBuf bytes.Buffer
		var logMu sync.Mutex
		r.s.log = slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo}))

		var cooling atomic.Bool
		cooling.Store(true)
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
			if cooling.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"type":"api_error","code":"no_model_at_bar","message":"` + cooldownMsg + `"}}`))
				return
			}
			writeChatJSON(w, "deepseek/deepseek-v4.1-flash", requestreview.Answer{
				Verdict: RequestVerdictAppropriate,
				Summary: "Manual retry succeeded immediately.",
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
			Title:   "WP-2951: HTTP 503 no_model_at_bar without Retry-After",
			Body:    "Verify 503 no_model_at_bar cooldown without Retry-After defers cleanly and preserves manual retry.",
			Files: []RequestFileInput{{
				Path:    ".forgejo/workflows/ci.yml",
				BaseSHA: udiff.GitBlobSHA(baseContent),
				Base:    baseContent,
				Content: "run: GOMEMLIMIT=2GiB golangci-lint run\n",
			}},
		})
		r.s.Wait()

		if got := hits.Load(); got != 1 {
			t.Fatalf("initial 503 cooldown gateway hits = %d, want 1 (must preserve cross-family exclude)", got)
		}
		var status string
		var attempts int
		if err := r.s.db.R.QueryRow(`SELECT status, attempts FROM request_reviews WHERE request_id = ?`, req.ID).Scan(&status, &attempts); err != nil {
			t.Fatalf("read request_reviews: %v", err)
		}
		if status != RequestReviewPending || attempts != 0 {
			t.Fatalf("after 503 cooldown request_reviews = (status=%q, attempts=%d), want (pending, 0)", status, attempts)
		}
		if w := r.s.askParkedTask(pid, gatewayReviewRoute+","+gatewayFreeRoute, "", "review"); w != nil {
			t.Fatalf("503 cooldown poisoned shared review,free askPark: %+v", w)
		}
		if r.s.normalWaits(pid) {
			t.Fatal("503 cooldown flipped normalWaits(pid) to true")
		}

		// Background sweep stays backed off during cooldown.
		now = now.Add(time.Minute)
		r.s.sweepRequestReviews(r.ctx)
		r.s.Wait()
		if got := hits.Load(); got != 1 {
			t.Fatalf("sweep during cooldown hit gateway %d times, want 1", got)
		}

		// Manual human retry works immediately even while the background cooldown window has not elapsed.
		cooling.Store(false)
		if _, err := r.s.ReviewRequest(r.ctx, r.ana, req.Ref); err != nil {
			t.Fatalf("ReviewRequest manual retry: %v", err)
		}
		r.s.Wait()

		peeked, err := r.s.PeekRequest(r.ctx, r.ana, req.Ref)
		if err != nil {
			t.Fatalf("PeekRequest after manual retry: %v", err)
		}
		if peeked.AdversarialReview == nil || peeked.AdversarialReview.Status != RequestReviewDone || peeked.AdversarialReview.Verdict != RequestVerdictAppropriate {
			t.Fatalf("after manual retry AdversarialReview = %+v, want done/appropriate", peeked.AdversarialReview)
		}
	})
}

func TestVerifyFindingsNoModelAtBarCooldownBacksOffAcrossSweepAndRuns(t *testing.T) {
	const cooldownMsg = "nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 46 candidate models failed (0 tried, 46 skipped while cooling down or at a limit: 26 cooling down, 14 at limit, 6 unavailable); last: provider:orcarouter reached its daily request limit (50)"

	for _, mode := range []string{"sse_200", "http_503_no_retry_after"} {
		t.Run(mode, func(t *testing.T) {
			se := newShipEnv(t, "github")
			now := se.clockNow()
			se.setClock(now)

			var logBuf bytes.Buffer
			var logMu sync.Mutex
			se.s.log = slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo}))

			var cooling atomic.Bool
			cooling.Store(true)
			var hits atomic.Int32
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"review","free":true},{"id":"free","free":true}]}`))
					return
				case "/v1/chat/completions":
				default:
					http.NotFound(w, r)
					return
				}
				hits.Add(1)
				if cooling.Load() {
					if mode == "sse_200" {
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"error":{"type":"api_error","code":"no_model_at_bar","message":"`+cooldownMsg+`"}}`)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":{"type":"api_error","code":"no_model_at_bar","message":"` + cooldownMsg + `"}}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(servedModelHeader, "deepseek/deepseek-v4.1-flash")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model": "deepseek/deepseek-v4.1-flash",
					"choices": []map[string]any{{
						"message": map[string]any{
							"role":    "assistant",
							"content": `{"verdict":"fixed","reason":"The bug is gone in the updated file."}`,
						},
					}},
				})
			}))
			defer gw.Close()

			// Seed a PR and real bot_findings rows before swapping LLM to gatewayClient
			// (matching TestFixCheckAndReplyCallersCarryTheirRouting so se.drain uses stub LLM).
			se.pullHook("opened", testPR)
			se.drain()
			pr := se.pr(5)

			se.s.LLM = gatewayClient()
			if err := se.s.EnsureLLMGateway(se.ctx, GatewaySetup{
				BaseURL:    gw.URL,
				APIKey:     "olm_test",
				Extensions: slices.Clone(GatewayExtensions),
			}); err != nil {
				t.Fatalf("EnsureLLMGateway: %v", err)
			}
			pid := se.s.gatewayID(se.ctx)
			chain := []ChainModel{{ProviderID: pid, Model: gatewayReviewRoute}, {ProviderID: pid, Model: gatewayFreeRoute}}
			var runID int64
			if err := se.s.db.R.QueryRow(`SELECT id FROM bot_runs WHERE pr_id = ? ORDER BY id DESC LIMIT 1`, pr.ID).Scan(&runID); err != nil {
				t.Fatalf("read bot_run: %v", err)
			}
			if _, err := se.s.db.W.Exec(`DELETE FROM bot_findings WHERE pr_id = ?`, pr.ID); err != nil {
				t.Fatal(err)
			}
			var rows []*findingRow
			for i := 1; i <= 5; i++ {
				res, err := se.s.db.W.Exec(`INSERT INTO bot_findings(pr_id, run_id, path, line, severity, claim, state, head_sha, created_at)
					VALUES (?, ?, 'a.go', ?, 'high', ?, ?, '1111111aaaa', ?)`,
					pr.ID, runID, i*10, fmt.Sprintf("issue %d", i), FindingOpen, se.s.nowMS())
				if err != nil {
					t.Fatal(err)
				}
				id, _ := res.LastInsertId()
				rows = append(rows, &findingRow{
					BotFinding: BotFinding{ID: id, Path: "a.go", State: FindingOpen, Severity: "high", Claim: fmt.Sprintf("issue %d", i)},
					headSHA:    "1111111aaaa",
				})
			}
			res, err := se.s.db.W.Exec(`INSERT INTO bot_findings(pr_id, run_id, path, line, severity, claim, state, head_sha, created_at)
				VALUES (?, ?, 'unchanged.go', 5, 'medium', 'unchanged issue', ?, '1111111aaaa', ?)`,
				pr.ID, runID, FindingOpen, se.s.nowMS())
			if err != nil {
				t.Fatal(err)
			}
			unchangedID, _ := res.LastInsertId()
			rows = append(rows, &findingRow{
				BotFinding: BotFinding{ID: unchangedID, Path: "unchanged.go", State: FindingOpen, Severity: "medium", Claim: "unchanged issue"},
				headSHA:    "1111111aaaa",
			})

			se.sg.fileAt["1111111aaaa:a.go"] = "before\n"
			se.sg.fileAt["2222222bbbb:a.go"] = "after\n"
			se.sg.fileAt["1111111aaaa:unchanged.go"] = "same\n"
			se.sg.fileAt["2222222bbbb:unchanged.go"] = "same\n"

			run := &BotRun{ID: runID, PR: pr}
			out1 := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
			if got := hits.Load(); got != 1 {
				t.Fatalf("first verifyFindings hit gateway %d times across 5 findings, want 1", got)
			}
			if out1.checked != 0 || out1.skipped != 1 || out1.deferred != 5 {
				t.Fatalf("first verifyFindings outcome = %+v, want checked=0 skipped=1 deferred=5", out1)
			}
			// Shared review,free park and normalWaits must stay clean so paid-allowed reviews are never blocked.
			if w := se.s.askParkedTask(pid, gatewayReviewRoute+","+gatewayFreeRoute, "", "review"); w != nil {
				t.Fatalf("fix_check cooldown poisoned shared review,free askPark: %+v", w)
			}
			if se.s.normalWaits(pid) {
				t.Fatal("fix_check cooldown flipped normalWaits(pid) to true")
			}

			// A second sweep/push during cooldown (including 1s before expiry) makes 0 gateway calls and emits 0 WARN logs.
			now = now.Add(noBarCooldownWait - time.Second)
			se.setClock(now)
			out2 := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
			if got := hits.Load(); got != 1 {
				t.Fatalf("second verifyFindings during cooldown (at 4m59s) hit gateway %d times total, want 1", got)
			}
			if out2.checked != 0 {
				t.Fatalf("second verifyFindings outcome = %+v, want checked=0", out2)
			}

			logMu.Lock()
			logs := logBuf.String()
			logMu.Unlock()
			if strings.Contains(logs, "level=WARN") && strings.Contains(logs, `msg="verify a finding"`) {
				t.Fatalf("expected 0 WARN 'verify a finding' logs during gateway cooldown, got:\n%s", logs)
			}
			if !strings.Contains(logs, `msg="verify findings deferred while gateway cools down"`) || !strings.Contains(logs, "deferred=5") {
				t.Fatalf("expected Info deferral log with deferred=5, got:\n%s", logs)
			}

			// At exact cooldown expiry (!now.Before(until)) and gateway recovery, verifyFindings verifies all 5 changed findings.
			cooling.Store(false)
			now = now.Add(time.Second)
			se.setClock(now)
			out3 := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
			if out3.checked != 5 || out3.fixed != 5 {
				t.Fatalf("after cooldown recovery verifyFindings = %+v, want checked=5 fixed=5", out3)
			}
		})
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestVerifyFindingsPermanentNoModelAtBarShortCircuitsPushWithoutParkingNextPush(t *testing.T) {
	se := newShipEnv(t, "github")
	se.pullHook("opened", testPR)
	se.drain()
	pr := se.pr(5)
	var runID int64
	if err := se.s.db.R.QueryRow(`SELECT id FROM bot_runs WHERE pr_id = ? ORDER BY id DESC LIMIT 1`, pr.ID).Scan(&runID); err != nil {
		t.Fatalf("read bot_run: %v", err)
	}

	g := &fakeGateway{answer: `{"verdict":"fixed","reason":"ok"}`, noBar: 50}
	gw := httptest.NewServer(g)
	defer gw.Close()
	se.s.LLM = gatewayClient()
	if err := se.s.EnsureLLMGateway(se.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "olm_test",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}
	pid := se.s.gatewayID(se.ctx)
	chain := []ChainModel{{ProviderID: pid, Model: gatewayReviewRoute}, {ProviderID: pid, Model: gatewayFreeRoute}}

	se.sg.fileAt["1111111aaaa:a.go"] = "before\n"
	se.sg.fileAt["2222222bbbb:a.go"] = "after\n"
	var rows []*findingRow
	for i := 1; i <= 5; i++ {
		rows = append(rows, &findingRow{
			BotFinding: BotFinding{ID: int64(i), Path: "a.go", State: FindingOpen, Severity: "high", Claim: fmt.Sprintf("c%d", i)},
			headSHA:    "1111111aaaa",
		})
	}
	run := &BotRun{ID: runID, PR: pr}
	out := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
	g.mu.Lock()
	firstHits := len(g.bodies)
	g.mu.Unlock()
	if firstHits != 1 {
		t.Fatalf("permanent no_model_at_bar hit gateway %d times across 5 findings, want 1", firstHits)
	}
	if out.checked != 0 || out.deferred != 5 || len(out.log) == 0 || out.log[0].Outcome != "no_model_at_bar" {
		t.Fatalf("outcome = %+v, want checked=0 deferred=5 with no_model_at_bar attempt", out)
	}
	// Permanent no_model_at_bar without cooldown signal must not park fix_check or shared routes,
	// and a subsequent push must still reach the gateway.
	if w := se.s.taskChainWait(se.ctx, fixCheckAITask, chain); w != nil {
		t.Fatalf("permanent no_model_at_bar parked fix_check: %+v", w)
	}
	if se.s.normalWaits(pid) {
		t.Fatal("permanent no_model_at_bar flipped normalWaits")
	}
	_ = se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
	g.mu.Lock()
	secondHits := len(g.bodies)
	g.mu.Unlock()
	if secondHits != 2 {
		t.Fatalf("second push after permanent no_model_at_bar hit gateway %d times total, want 2", secondHits)
	}
}

// Audit #6944.3: an unparked Paid entry on the same gateway must still run for
// every remaining finding after the free batch cools down.
func TestVerifyFindingsPaidFallbackAnswersAllFindingsDespiteFreeBarCooldown(t *testing.T) {
	const cooldownMsg = "nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 46 candidate models failed (0 tried, 46 skipped while cooling down or at a limit: 26 cooling down, 14 at limit, 6 unavailable)"
	se := newShipEnv(t, "github")
	se.pullHook("opened", testPR)
	se.drain()
	pr := se.pr(5)
	var runID int64
	if err := se.s.db.R.QueryRow(`SELECT id FROM bot_runs WHERE pr_id = ? ORDER BY id DESC LIMIT 1`, pr.ID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`DELETE FROM bot_findings WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}

	var freeHits, paidHits atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == "paid/x" {
			paidHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(servedModelHeader, "paid/x")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "paid/x",
				"choices": []map[string]any{{
					"message": map[string]any{
						"role":    "assistant",
						"content": `{"verdict":"fixed","reason":"Fixed by paid fallback."}`,
					},
				}},
			})
			return
		}
		freeHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"api_error","code":"no_model_at_bar","message":"` + cooldownMsg + `"}}`))
	}))
	defer gw.Close()

	se.s.LLM = gatewayClient()
	if err := se.s.EnsureLLMGateway(se.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "olm_test",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}
	pid := se.s.gatewayID(se.ctx)
	chain := []ChainModel{
		{ProviderID: pid, Model: gatewayReviewRoute},
		{ProviderID: pid, Model: gatewayFreeRoute},
		{ProviderID: pid, Model: "paid/x", Paid: true},
	}

	var rows []*findingRow
	for i := 1; i <= 5; i++ {
		res, err := se.s.db.W.Exec(`INSERT INTO bot_findings(pr_id, run_id, path, line, severity, claim, state, head_sha, created_at)
			VALUES (?, ?, 'a.go', ?, 'high', ?, ?, '1111111aaaa', ?)`,
			pr.ID, runID, i*10, fmt.Sprintf("issue %d", i), FindingOpen, se.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		rows = append(rows, &findingRow{
			BotFinding: BotFinding{ID: id, Path: "a.go", State: FindingOpen, Severity: "high", Claim: fmt.Sprintf("issue %d", i)},
			headSHA:    "1111111aaaa",
		})
	}
	se.sg.fileAt["1111111aaaa:a.go"] = "before\n"
	se.sg.fileAt["2222222bbbb:a.go"] = "after\n"

	run := &BotRun{ID: runID, PR: pr}
	out := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
	if out.checked != 5 || out.fixed != 5 {
		t.Fatalf("with paid fallback verifyFindings = %+v, want checked=5 fixed=5 (freeHits=%d paidHits=%d)", out, freeHits.Load(), paidHits.Load())
	}
	if freeHits.Load() != 1 || paidHits.Load() != 5 {
		t.Fatalf("hits = (free=%d, paid=%d), want (1, 5)", freeHits.Load(), paidHits.Load())
	}
}

// Audit #6944.4: when a gateway is cooling down and a working direct fallback
// fails on one finding (e.g. bad output), verifyFindings must still check the
// remaining findings with the unparked fallback.
func TestVerifyFindingsDirectFallbackFailureDoesNotDeferRemainingFindings(t *testing.T) {
	const cooldownMsg = "nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 46 candidate models failed (0 tried, 46 skipped while cooling down or at a limit: 26 cooling down, 14 at limit, 6 unavailable)"
	se := newShipEnv(t, "github")
	se.pullHook("opened", testPR)
	se.drain()
	pr := se.pr(5)
	var runID int64
	if err := se.s.db.R.QueryRow(`SELECT id FROM bot_runs WHERE pr_id = ? ORDER BY id DESC LIMIT 1`, pr.ID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`DELETE FROM bot_findings WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"api_error","code":"no_model_at_bar","message":"` + cooldownMsg + `"}}`))
	}))
	defer gw.Close()

	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var raw bytes.Buffer
		_, _ = raw.ReadFrom(r.Body)
		w.Header().Set("Content-Type", "application/json")
		// Finding #1 fails with invalid JSON; findings #2..#5 succeed.
		content := `{"verdict":"fixed","reason":"Fixed on direct fallback."}`
		if strings.Contains(raw.String(), `issue 1\n`) {
			content = `{"wrong":"shape"}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "direct-model",
			"choices": []map[string]any{{
				"message": map[string]any{
					"role":    "assistant",
					"content": content,
				},
			}},
		})
	}))
	defer direct.Close()

	se.s.LLM = gatewayClient()
	if err := se.s.EnsureLLMGateway(se.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "olm_test",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}
	gwID := se.s.gatewayID(se.ctx)
	kind, name, base, key := "openai", "direct-provider", direct.URL+"/v1", "test-key"
	dp, err := se.s.CreateAIProvider(se.ctx, se.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base, APIKey: &key})
	if err != nil {
		t.Fatal(err)
	}
	chain := []ChainModel{
		{ProviderID: gwID, Model: gatewayReviewRoute},
		{ProviderID: dp.ID, Model: "direct-model"},
	}

	var rows []*findingRow
	for i := 1; i <= 5; i++ {
		res, err := se.s.db.W.Exec(`INSERT INTO bot_findings(pr_id, run_id, path, line, severity, claim, state, head_sha, created_at)
			VALUES (?, ?, 'a.go', ?, 'high', ?, ?, '1111111aaaa', ?)`,
			pr.ID, runID, i*10, fmt.Sprintf("issue %d", i), FindingOpen, se.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		rows = append(rows, &findingRow{
			BotFinding: BotFinding{ID: id, Path: "a.go", State: FindingOpen, Severity: "high", Claim: fmt.Sprintf("issue %d", i)},
			headSHA:    "1111111aaaa",
		})
	}
	se.sg.fileAt["1111111aaaa:a.go"] = "before\n"
	se.sg.fileAt["2222222bbbb:a.go"] = "after\n"

	run := &BotRun{ID: runID, PR: pr}
	out := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
	if out.checked != 4 || out.fixed != 4 {
		t.Fatalf("direct fallback after 1 bad-output finding: verifyFindings = %+v, want checked=4 fixed=4", out)
	}
}

// Audit #6944.7 & #6944.30: taskChainWait honors busy parks on non-gateway
// providers and shared route parks from other tasks, while ignoring unrelated
// task-scoped free-bar parks.
func TestTaskChainWaitHonorsNonGatewayAndSharedParks(t *testing.T) {
	e := newEnv(t)
	now := e.clockNow()
	e.setClock(now)
	gw := httptest.NewServer(&fakeGateway{answer: `{"ok":true}`})
	defer gw.Close()
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "olm_test",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}
	gwID := e.s.gatewayID(e.ctx)
	kind, name, base, key := "ollama", "local-ollama", "http://127.0.0.1:11434", ""
	other, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base, APIKey: &key})
	if err != nil {
		t.Fatal(err)
	}

	// Non-gateway provider with a busy park must be treated as parked.
	otherChain := []ChainModel{{ProviderID: other.ID, Model: "qwen3"}}
	e.s.parkAsk(other.ID, "qwen3", "", requestReviewAITask, now.Add(5*time.Minute))
	if w := e.s.requestReviewAIWait(e.ctx, otherChain); w == nil {
		t.Fatal("requestReviewAIWait ignored busy park on non-gateway provider, want non-nil wait")
	}

	// An unrelated task's isolated free-bar park must NOT defer request_review.
	gwChain := []ChainModel{{ProviderID: gwID, Model: gatewayReviewRoute}, {ProviderID: gwID, Model: gatewayFreeRoute}}
	e.s.park(gwID, freeBarParkNames("fix_check", gatewayReviewRoute+","+gatewayFreeRoute), "", "fix_check", now.Add(5*time.Minute), true)
	if w := e.s.requestReviewAIWait(e.ctx, gwChain); w != nil {
		t.Fatalf("fix_check isolated park deferred request_review: %+v", w)
	}

	// A shared route park set by review on review,free DOES defer request_review.
	e.s.parkAsk(gwID, gatewayReviewRoute+","+gatewayFreeRoute, "", "review", now.Add(5*time.Minute))
	if w := e.s.requestReviewAIWait(e.ctx, gwChain); w == nil {
		t.Fatal("shared review,free park did not defer requestReviewAIWait")
	}
}

// Audit #6944.6, #6944.9, #6944.11, #6944.31, #6944.33: isolated free-bar
// parking applies only to paid="never" and explicit isolatedBarPark callers,
// never to paid="allowed", general paid="" callers, or safetyFloor+exclude
// callers; clearTaskFreeBarPark clears only that task's free-bar keys.
func TestIsolatedFreeBarParkScopingAndNegativeSpace(t *testing.T) {
	const cooldownMsg = "nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 46 candidate models failed (0 tried, 46 skipped while cooling down or at a limit: 26 cooling down, 14 at limit, 6 unavailable)"
	e := newEnv(t)
	now := e.clockNow()
	e.setClock(now)
	gw := httptest.NewServer(&fakeGateway{answer: `{"ok":true}`})
	defer gw.Close()
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "olm_test",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayID(e.ctx)
	names := gatewayReviewRoute + "," + gatewayFreeRoute

	sseErr := &modelError{name: "api_error", code: gatewayNoModelAtBar, msg: cooldownMsg}
	httpErr := &llmError{status: http.StatusServiceUnavailable, errType: "api_error", errCode: gatewayNoModelAtBar, hasEnvelope: true, body: `{"error":{"type":"api_error","code":"no_model_at_bar","message":"` + cooldownMsg + `"}}`}

	// 1. Paid-allowed (reviewRouting) and general paid="" (meaningRouting) must NOT park on no-Retry-After cooldown.
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
	}{
		{"review_paid_allowed_sse", withGatewayRouting(aiContext(e.ctx, "review"), reviewRouting(1)), sseErr},
		{"review_paid_allowed_503", withGatewayRouting(aiContext(e.ctx, "review"), reviewRouting(1)), httpErr},
		{"meaning_paid_empty_sse", withGatewayRouting(aiContext(e.ctx, gatewayJudgePurpose), meaningRouting("test")), sseErr},
		{"meaning_paid_empty_503", withGatewayRouting(aiContext(e.ctx, gatewayJudgePurpose), meaningRouting("test")), httpErr},
		{"safety_floor_sse", withGatewayRouting(aiContext(e.ctx, "rejection_verify"), &gatewayRouting{prefix: "wp-reject", paid: "allowed", weakest: reviewFloorBar, safetyFloor: true, perRequestExclude: true}), sseErr},
	} {
		if w := e.s.noteWait(tc.ctx, pid, names, tc.err); w != nil {
			t.Fatalf("%s: noteWait = %+v, want nil", tc.name, w)
		}
	}
	if w := e.s.askParkedTask(pid, names, "", "review"); w != nil {
		t.Fatalf("negative-space callers poisoned shared askPark: %+v", w)
	}
	if e.s.normalWaits(pid) {
		t.Fatal("negative-space callers flipped normalWaits")
	}

	// 1b. Isolated callers receiving Retry-After no_model_at_bar park their isolated key for Retry-After without poisoning shared routes (Audit #7002.8).
	retryErr := &llmError{status: http.StatusServiceUnavailable, retryAfter: 10 * time.Minute, errType: "api_error", errCode: gatewayNoModelAtBar, hasEnvelope: true, body: `{"error":{"type":"api_error","code":"no_model_at_bar","message":"busy"}}`}
	wReqRetry := e.s.noteWait(withGatewayRouting(aiContext(e.ctx, requestReviewAITask), requestReviewRouting(1)), pid, names, retryErr)
	wFixRetry := e.s.noteWait(withGatewayRouting(aiContext(e.ctx, fixCheckAITask), fixCheckRouting(1)), pid, names, retryErr)
	wantRetryUntil := now.Add(10 * time.Minute)
	if wReqRetry == nil || !wReqRetry.until.Equal(wantRetryUntil) || wFixRetry == nil || !wFixRetry.until.Equal(wantRetryUntil) {
		t.Fatalf("Retry-After isolated parks = (req=%+v, fix=%+v), want both until %v", wReqRetry, wFixRetry, wantRetryUntil)
	}
	if w := e.s.askParkedTask(pid, names, "", "review"); w != nil {
		t.Fatalf("Retry-After isolated park poisoned shared review,free: %+v", w)
	}
	if e.s.normalWaits(pid) {
		t.Fatal("Retry-After isolated park flipped normalWaits")
	}
	e.s.clearTaskFreeBarPark(requestReviewAITask)
	e.s.clearTaskFreeBarPark(fixCheckAITask)

	// 2. Both request_review and fix_check park via the same helper under distinct isolated keys and identical TTL.
	wReq := e.s.noteWait(withGatewayRouting(aiContext(e.ctx, requestReviewAITask), requestReviewRouting(1)), pid, names, sseErr)
	wFix := e.s.noteWait(withGatewayRouting(aiContext(e.ctx, "fix_check"), fixCheckRouting(1)), pid, names, httpErr)
	if wReq == nil || wFix == nil || !wReq.until.Equal(now.Add(noBarCooldownWait)) || !wFix.until.Equal(now.Add(noBarCooldownWait)) {
		t.Fatalf("isolated parks = (req=%+v, fix=%+v), want both until %v", wReq, wFix, now.Add(noBarCooldownWait))
	}

	// 3. clearTaskFreeBarPark removes only request_review's free-bar key, preserving quota, shared route, and fix_check.
	e.s.parkAI(pid, now.Add(time.Hour))
	e.s.parkAsk(pid, names, "", "review", now.Add(15*time.Minute))
	e.s.clearTaskFreeBarPark(requestReviewAITask)

	if w := e.s.askParkedTask(pid, freeBarParkNames(requestReviewAITask, names), "", requestReviewAITask); w != nil {
		t.Fatalf("request_review free-bar park survived clearTaskFreeBarPark: %+v", w)
	}
	if w := e.s.askParkedTask(pid, freeBarParkNames("fix_check", names), "", "fix_check"); w == nil {
		t.Fatal("clearTaskFreeBarPark(request_review) cleared fix_check free-bar park")
	}
	if w := e.s.askParkedTask(pid, names, "", "review"); w == nil {
		t.Fatal("clearTaskFreeBarPark(request_review) cleared shared review,free park")
	}
	if w := e.s.gatewayParked(e.ctx, pid); w == nil {
		t.Fatal("clearTaskFreeBarPark(request_review) cleared daily quota park")
	}
}

// Audit #6944.10, #6944.28, #6944.29: verbatim production payloads, >300-char
// truncation boundary, negative cases for isTransientBarCooldown, and
// shouldFallbackWithoutExclude SSE/cooldown table coverage.
func TestIsTransientBarCooldownAndShouldFallbackTable(t *testing.T) {
	verbatimMsg := "nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 46 candidate models failed (0 tried, 46 skipped while cooling down or at a limit: 26 cooling down, 14 at limit, 6 unavailable); last: provider:orcarouter reached its daily request limit (50)"
	verbatim503 := `{"error":{"message":"` + verbatimMsg + `","type":"api_error","code":"no_model_at_bar"}}`

	// Verify HTTP transport preserves cooldown detection even when a long prefix
	// pushes "cooling down" past the 300-char llmError.body excerpt boundary.
	longPrefix := strings.Repeat("candidate-detail-", 22) // >350 chars before cooldown signal
	long503 := `{"error":{"message":"nothing at the quality bar (` + longPrefix + `); all 46 candidate models failed (0 tried, 46 skipped while cooling down or at a limit)","type":"api_error","code":"no_model_at_bar"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(long503))
	}))
	defer srv.Close()
	cl := gatewayClient()
	_, _, transportErr := cl.Complete(t.Context(), &AIProvider{Kind: "openai", BaseURL: srv.URL + "/v1", apiKey: "k"}, "review", "sys", "prompt", map[string]any{"type": "object"})
	if !isTransientBarCooldown(transportErr) {
		t.Fatalf("isTransientBarCooldown(>300-char truncated 503) = false (err=%v), want true", transportErr)
	}

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"verbatim_503_cooldown_no_retry_after", &llmError{status: 503, errType: "api_error", errCode: gatewayNoModelAtBar, hasEnvelope: true, body: verbatim503}, true},
		{"verbatim_sse_cooldown", &modelError{name: "api_error", code: gatewayNoModelAtBar, msg: verbatimMsg}, true},
		{"503_no_bar_retry_after", &llmError{status: 503, retryAfter: 10 * time.Minute, errCode: gatewayNoModelAtBar, hasEnvelope: true, body: `{"error":{"code":"no_model_at_bar","message":"busy"}}`}, true},
		{"503_no_bar_retry_after_over_max_falls_back_to_body", &llmError{status: 503, retryAfter: 48 * time.Hour, errCode: gatewayNoModelAtBar, hasEnvelope: true, body: verbatim503}, true},
		{"503_unavailable_all_candidates_cooling", &llmError{status: 503, errCode: "unavailable", hasEnvelope: true, body: `{"error":{"code":"unavailable","message":"all 12 candidate models cooling down"}}`}, true},
		{"429_candidates_at_limit", &llmError{status: 429, body: `{"error":{"message":"all 12 candidate models at a limit"}}`}, true},
		{"sse_candidates_cooling_without_no_bar_code", &modelError{name: "api_error", code: "unavailable", msg: "all 12 candidate models cooling down"}, true},
		{"permanent_503_no_bar_no_signal", &llmError{status: 503, errCode: gatewayNoModelAtBar, hasEnvelope: true, body: `{"error":{"code":"no_model_at_bar","message":"no cross-family model exists at bar"}}`}, false},
		{"permanent_503_candidate_without_cooldown", &llmError{status: 503, errCode: "unavailable", hasEnvelope: true, body: `{"error":{"code":"unavailable","message":"candidate model misconfigured"}}`}, false},
		{"permanent_sse_no_bar_no_signal", &modelError{name: "api_error", code: gatewayNoModelAtBar, msg: "no cross-family model exists at bar"}, false},
		{"generic_500", &llmError{status: 500, body: "internal error"}, false},
	} {
		if got := isTransientBarCooldown(tc.err); got != tc.want {
			t.Errorf("isTransientBarCooldown(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"503_cooldown_no_retry_after_waits", &llmError{status: 503, errType: "api_error", errCode: gatewayNoModelAtBar, hasEnvelope: true, body: verbatim503}, false},
		{"sse_cooldown_waits", &modelError{name: "api_error", code: gatewayNoModelAtBar, msg: verbatimMsg}, false},
		{"permanent_sse_no_bar_falls_back", &modelError{name: "api_error", code: gatewayNoModelAtBar, msg: "no cross-family model exists at bar"}, true},
		{"permanent_503_no_bar_falls_back", &llmError{status: 503, errCode: gatewayNoModelAtBar, hasEnvelope: true, body: `{"error":{"code":"no_model_at_bar","message":"no cross-family model exists at bar"}}`}, true},
	} {
		if got := shouldFallbackWithoutExclude(tc.err); got != tc.want {
			t.Errorf("shouldFallbackWithoutExclude(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Audit #7002.1: a wildcard Paid fallback on the same gateway must not be
// treated as parked by the free batch's isolated free-bar cooldown.
func TestVerifyFindingsWildcardPaidFallbackAnswersAllFindings(t *testing.T) {
	const cooldownMsg = "nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 46 candidate models failed (0 tried, 46 skipped while cooling down or at a limit: 26 cooling down, 14 at limit, 6 unavailable)"
	se := newShipEnv(t, "github")
	se.pullHook("opened", testPR)
	se.drain()
	pr := se.pr(5)
	var runID int64
	if err := se.s.db.R.QueryRow(`SELECT id FROM bot_runs WHERE pr_id = ? ORDER BY id DESC LIMIT 1`, pr.ID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`DELETE FROM bot_findings WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}

	var freeHits, paidHits atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"review","free":true},{"id":"free","free":true},{"id":"paid/x","free":false}]}`))
			return
		case "/v1/chat/completions":
		default:
			http.NotFound(w, r)
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Model == "paid/x" {
			paidHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(servedModelHeader, "paid/x")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "paid/x",
				"choices": []map[string]any{{
					"message": map[string]any{
						"role":    "assistant",
						"content": `{"verdict":"fixed","reason":"Fixed by wildcard paid fallback."}`,
					},
				}},
			})
			return
		}
		freeHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"api_error","code":"no_model_at_bar","message":"` + cooldownMsg + `"}}`))
	}))
	defer gw.Close()

	se.s.LLM = gatewayClient()
	if err := se.s.EnsureLLMGateway(se.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "olm_test",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}
	pid := se.s.gatewayID(se.ctx)
	chain := []ChainModel{
		{ProviderID: pid, Model: gatewayReviewRoute},
		{ProviderID: pid, Model: gatewayFreeRoute},
		{ProviderID: pid, Model: "paid/*", Paid: true},
	}

	var rows []*findingRow
	for i := 1; i <= 5; i++ {
		res, err := se.s.db.W.Exec(`INSERT INTO bot_findings(pr_id, run_id, path, line, severity, claim, state, head_sha, created_at)
			VALUES (?, ?, 'a.go', ?, 'high', ?, ?, '1111111aaaa', ?)`,
			pr.ID, runID, i*10, fmt.Sprintf("issue %d", i), FindingOpen, se.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		rows = append(rows, &findingRow{
			BotFinding: BotFinding{ID: id, Path: "a.go", State: FindingOpen, Severity: "high", Claim: fmt.Sprintf("issue %d", i)},
			headSHA:    "1111111aaaa",
		})
	}
	se.sg.fileAt["1111111aaaa:a.go"] = "before\n"
	se.sg.fileAt["2222222bbbb:a.go"] = "after\n"

	run := &BotRun{ID: runID, PR: pr}
	out := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
	if out.checked != 5 || out.fixed != 5 {
		t.Fatalf("with wildcard paid fallback verifyFindings = %+v, want checked=5 fixed=5 (freeHits=%d paidHits=%d)", out, freeHits.Load(), paidHits.Load())
	}
	if freeHits.Load() != 1 || paidHits.Load() != 5 {
		t.Fatalf("hits = (free=%d, paid=%d), want (1, 5)", freeHits.Load(), paidHits.Load())
	}
}

// Audit #7002.2: taskChainWait exercises OpenAI fallback batching, non-OpenAI
// non-batching, and wildcard pattern matching without cross-model false matches.
func TestTaskChainWaitBatchingAndWildcardMatching(t *testing.T) {
	e := newEnv(t)
	now := e.clockNow()
	e.setClock(now)
	gw := httptest.NewServer(&fakeGateway{answer: `{"ok":true}`})
	defer gw.Close()
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "olm_test",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}
	gwID := e.s.gatewayID(e.ctx)

	// OpenAI gateway batches consecutive unpaid entries into "review,free".
	batchedChain := []ChainModel{{ProviderID: gwID, Model: gatewayReviewRoute}, {ProviderID: gwID, Model: gatewayFreeRoute}}
	e.s.park(gwID, freeBarParkNames(fixCheckAITask, gatewayReviewRoute+","+gatewayFreeRoute), "", fixCheckAITask, now.Add(5*time.Minute), true)
	if w := e.s.taskChainWait(e.ctx, fixCheckAITask, batchedChain); w == nil {
		t.Fatal("OpenAI batched chain did not match batched free-bar park")
	}

	// Wildcard paid entry on the same gateway must NOT match free-bar:fix_check:review,free.
	paidWildcardChain := append(slices.Clone(batchedChain), ChainModel{ProviderID: gwID, Model: "paid/*", Paid: true})
	if w := e.s.taskChainWait(e.ctx, fixCheckAITask, paidWildcardChain); w != nil {
		t.Fatalf("wildcard paid entry falsely matched free-bar park: %+v", w)
	}
	// Parking a concrete paid model matching paid/* DOES match the wildcard paid entry.
	e.s.parkAsk(gwID, "paid/x", "", fixCheckAITask, now.Add(5*time.Minute))
	if w := e.s.taskChainWait(e.ctx, fixCheckAITask, paidWildcardChain); w == nil {
		t.Fatal("wildcard paid entry did not match concrete paid/x park")
	}

	// Wildcard unpaid batch matches its own resolved park key but not an unrelated model's park.
	wildUnpaid := []ChainModel{{ProviderID: gwID, Model: "opencode/muse-spark-*"}, {ProviderID: gwID, Model: gatewayFreeRoute}}
	if w := e.s.taskChainWait(e.ctx, fixCheckAITask, wildUnpaid); w != nil {
		t.Fatalf("wildcard unpaid batch falsely matched unrelated review,free park: %+v", w)
	}
	e.s.park(gwID, freeBarParkNames(fixCheckAITask, "opencode/muse-spark-1.3,free"), "", fixCheckAITask, now.Add(5*time.Minute), true)
	if w := e.s.taskChainWait(e.ctx, fixCheckAITask, wildUnpaid); w == nil {
		t.Fatal("wildcard unpaid batch did not match its resolved free-bar park")
	}
}

// Audit #7002.4: when an explicit mixed-family gateway chain is filtered by
// filterCrossFamilyChain, runRequestReview checks the filtered callChain before
// MarkRunning so subsequent sweeps do not churn MarkRunning/RequeueWait.
func TestRequestReviewFilteredChainParkSkipsBeforeMarkRunning(t *testing.T) {
	const cooldownMsg = "nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 35 candidate models failed (0 tried, 35 skipped while cooling down or at a limit: 24 cooling down, 7 at limit, 4 unavailable)"
	r := newReqEnv(t)
	if _, err := r.s.db.W.Exec(`UPDATE agent_sessions SET model = 'claude-sonnet-4-6' WHERE id = ?`, r.session); err != nil {
		t.Fatal(err)
	}
	now := r.s.now()
	r.s.SetClock(func() time.Time { return now })
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	r.s.log = slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo}))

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
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", `{"error":{"type":"api_error","code":"no_model_at_bar","message":"`+cooldownMsg+`"}}`)
	}))
	defer ts.Close()
	if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{
		BaseURL:    ts.URL,
		APIKey:     "test-key",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}
	pid := r.s.gatewayID(r.ctx)
	if err := r.s.SetAITask(r.ctx, r.admin, requestReviewAITask, pid, "deepseek/deepseek-v4.1-flash", []ChainModel{{ProviderID: pid, Model: "anthropic/claude-sonnet-4-6"}}); err != nil {
		t.Fatal(err)
	}

	baseContent := "run: golangci-lint run\n"
	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestChange,
		Title:   "WP-2951: filtered chain park check before MarkRunning",
		Body:    "Ensure sweeps do not churn MarkRunning/RequeueWait.",
		Files: []RequestFileInput{{
			Path:    ".forgejo/workflows/ci.yml",
			BaseSHA: udiff.GitBlobSHA(baseContent),
			Base:    baseContent,
			Content: "run: GOMEMLIMIT=2GiB golangci-lint run\n",
		}},
	})
	r.s.Wait()
	if hits.Load() != 1 {
		t.Fatalf("initial hits = %d, want 1", hits.Load())
	}

	var beforeUpdated int64
	if err := r.s.db.R.QueryRow(`SELECT updated_at FROM request_reviews WHERE request_id = ?`, req.ID).Scan(&beforeUpdated); err != nil {
		t.Fatal(err)
	}
	logMu.Lock()
	beforeDeferLogs := strings.Count(logBuf.String(), `msg="request review deferred while gateway cools down"`)
	logMu.Unlock()

	now = now.Add(time.Minute)
	r.s.sweepRequestReviews(r.ctx)
	r.s.Wait()

	var afterUpdated int64
	if err := r.s.db.R.QueryRow(`SELECT updated_at FROM request_reviews WHERE request_id = ?`, req.ID).Scan(&afterUpdated); err != nil {
		t.Fatal(err)
	}
	logMu.Lock()
	afterDeferLogs := strings.Count(logBuf.String(), `msg="request review deferred while gateway cools down"`)
	logMu.Unlock()
	if afterUpdated != beforeUpdated || afterDeferLogs != beforeDeferLogs {
		t.Fatalf("sweep during filtered-chain park churned MarkRunning/RequeueWait: updated (%d->%d), deferLogs (%d->%d)", beforeUpdated, afterUpdated, beforeDeferLogs, afterDeferLogs)
	}
}

// Audit #7002.5: a real HTTP 429 from an unparked direct fallback on finding #1
// must NOT be treated as a bar-blocked sweep deferral.
func TestVerifyFindingsDirectFallback429DoesNotDeferRemainingFindings(t *testing.T) {
	se := newShipEnv(t, "github")
	se.pullHook("opened", testPR)
	se.drain()
	pr := se.pr(5)
	var runID int64
	if err := se.s.db.R.QueryRow(`SELECT id FROM bot_runs WHERE pr_id = ? ORDER BY id DESC LIMIT 1`, pr.ID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`DELETE FROM bot_findings WHERE pr_id = ?`, pr.ID); err != nil {
		t.Fatal(err)
	}

	// Gateway returns permanent no_model_at_bar (not parked).
	gw := httptest.NewServer(&fakeGateway{answer: `{"verdict":"fixed","reason":"ok"}`, noBar: 50})
	defer gw.Close()

	// Direct fallback returns a real HTTP 429 on issue 1, then succeeds on issues 2..5.
	direct := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var raw bytes.Buffer
		_, _ = raw.ReadFrom(r.Body)
		if strings.Contains(raw.String(), `issue 1\n`) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","code":"rate_limit","message":"momentary rpm limit"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "direct-model",
			"choices": []map[string]any{{
				"message": map[string]any{
					"role":    "assistant",
					"content": `{"verdict":"fixed","reason":"Fixed after transient 429."}`,
				},
			}},
		})
	}))
	defer direct.Close()

	se.s.LLM = gatewayClient()
	if err := se.s.EnsureLLMGateway(se.ctx, GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     "olm_test",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}
	gwID := se.s.gatewayID(se.ctx)
	kind, name, base, key := "openai", "direct-provider", direct.URL+"/v1", "test-key"
	dp, err := se.s.CreateAIProvider(se.ctx, se.admin, AIProviderInput{Name: &name, Kind: &kind, BaseURL: &base, APIKey: &key})
	if err != nil {
		t.Fatal(err)
	}
	chain := []ChainModel{
		{ProviderID: gwID, Model: gatewayReviewRoute},
		{ProviderID: dp.ID, Model: "direct-model"},
	}

	var rows []*findingRow
	for i := 1; i <= 5; i++ {
		res, err := se.s.db.W.Exec(`INSERT INTO bot_findings(pr_id, run_id, path, line, severity, claim, state, head_sha, created_at)
			VALUES (?, ?, 'a.go', ?, 'high', ?, ?, '1111111aaaa', ?)`,
			pr.ID, runID, i*10, fmt.Sprintf("issue %d", i), FindingOpen, se.s.nowMS())
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		rows = append(rows, &findingRow{
			BotFinding: BotFinding{ID: id, Path: "a.go", State: FindingOpen, Severity: "high", Claim: fmt.Sprintf("issue %d", i)},
			headSHA:    "1111111aaaa",
		})
	}
	se.sg.fileAt["1111111aaaa:a.go"] = "before\n"
	se.sg.fileAt["2222222bbbb:a.go"] = "after\n"

	run := &BotRun{ID: runID, PR: pr}
	out := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
	if out.checked != 4 || out.fixed != 4 {
		t.Fatalf("direct fallback after 1 HTTP 429: verifyFindings = %+v, want checked=4 fixed=4", out)
	}
}

// Audit #7002.7: a permanent structural no_model_at_bar (no Retry-After, no
// cooldown signal) failing every attempt burns up to requestReviewMaxAttempts
// and records permanent failure.
func TestRequestReviewPermanentNoModelAtBarReachesMaxAttempts(t *testing.T) {
	r := newReqEnv(t)
	now := r.s.now()
	r.s.SetClock(func() time.Time { return now })
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	r.s.log = slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelInfo}))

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
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"server_error","code":"no_model_at_bar","message":"no model exists at bar"}}`))
	}))
	defer ts.Close()
	if err := r.s.EnsureLLMGateway(r.ctx, GatewaySetup{
		BaseURL:    ts.URL,
		APIKey:     "test-key",
		Extensions: slices.Clone(GatewayExtensions),
	}); err != nil {
		t.Fatal(err)
	}

	baseContent := "run: golangci-lint run\n"
	req := r.ask(RequestInput{
		Project: r.p.Key,
		Kind:    RequestChange,
		Title:   "WP-2951: permanent no_model_at_bar reaches max attempts",
		Body:    "Verify permanent bar failure still reaches max attempts.",
		Files: []RequestFileInput{{
			Path:    ".forgejo/workflows/ci.yml",
			BaseSHA: udiff.GitBlobSHA(baseContent),
			Base:    baseContent,
			Content: "run: GOMEMLIMIT=2GiB golangci-lint run\n",
		}},
	})
	r.s.Wait()

	for range requestReviewMaxAttempts - 1 {
		now = now.Add(requestReviewRetryAfter + time.Second)
		r.s.sweepRequestReviews(r.ctx)
		r.s.Wait()
	}

	var status string
	var attempts int
	if err := r.s.db.R.QueryRow(`SELECT status, attempts FROM request_reviews WHERE request_id = ?`, req.ID).Scan(&status, &attempts); err != nil {
		t.Fatal(err)
	}
	if status != RequestReviewError || attempts != requestReviewMaxAttempts {
		t.Fatalf("permanent no_model_at_bar request_reviews = (status=%q, attempts=%d), want (error, %d)", status, attempts, requestReviewMaxAttempts)
	}
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	if !strings.Contains(logs, `msg="request review failed permanently after max attempts"`) {
		t.Fatalf("expected permanent max-attempts warn log, got:\n%s", logs)
	}
}
