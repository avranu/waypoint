package core

import (
	"bytes"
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

		// Sweeps during the cooldown window must back off cleanly with 0 upstream hits.
		for range 3 {
			now = now.Add(time.Minute)
			r.s.sweepRequestReviews(r.ctx)
			r.s.Wait()
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("gateway hits during cooldown sweeps = %d, want 1", got)
		}
		if err := r.s.db.R.QueryRow(`SELECT status, attempts FROM request_reviews WHERE request_id = ?`, req.ID).Scan(&status, &attempts); err != nil {
			t.Fatalf("read request_reviews during cooldown: %v", err)
		}
		if status != RequestReviewPending || attempts != 0 {
			t.Fatalf("during cooldown request_reviews = (status=%q, attempts=%d), want (pending, 0)", status, attempts)
		}

		// Once cooldown expires and the gateway recovers, the sweep completes the review.
		cooling.Store(false)
		now = now.Add(6 * time.Minute)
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
		now := r.s.now()
		r.s.SetClock(func() time.Time { return now })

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
			if out1.checked != 0 || out1.skipped != 1 {
				t.Fatalf("first verifyFindings outcome = %+v, want checked=0 skipped=1", out1)
			}
			// Shared review,free park and normalWaits must stay clean so paid-allowed reviews are never blocked.
			if w := se.s.askParkedTask(pid, gatewayReviewRoute+","+gatewayFreeRoute, "", "review"); w != nil {
				t.Fatalf("fix_check cooldown poisoned shared review,free askPark: %+v", w)
			}
			if se.s.normalWaits(pid) {
				t.Fatal("fix_check cooldown flipped normalWaits(pid) to true")
			}

			// A second sweep/push during cooldown makes 0 gateway calls and emits 0 "verify a finding" WARN logs.
			now = now.Add(time.Minute)
			se.setClock(now)
			out2 := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
			if got := hits.Load(); got != 1 {
				t.Fatalf("second verifyFindings during cooldown hit gateway %d times total, want 1", got)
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

			// After cooldown expires and gateway recovers, verifyFindings verifies all 5 changed findings.
			cooling.Store(false)
			now = now.Add(6 * time.Minute)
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
	if out.checked != 0 || len(out.log) == 0 || out.log[0].Outcome != "no_model_at_bar" {
		t.Fatalf("outcome = %+v, want checked=0 with no_model_at_bar attempt", out)
	}
	// Permanent no_model_at_bar without cooldown signal must not park fix_check or shared routes.
	if w := se.s.taskChainWait(se.ctx, "fix_check", chain); w != nil {
		t.Fatalf("permanent no_model_at_bar parked fix_check: %+v", w)
	}
	if se.s.normalWaits(pid) {
		t.Fatal("permanent no_model_at_bar flipped normalWaits")
	}
}
