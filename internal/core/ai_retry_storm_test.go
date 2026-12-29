package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestJevRetryAfterEscalatesAndSerializesProbes verifies:
// (1) persistent /v1/systemone 503 responses with multi-hour Retry-After cap
// the first wait at maxBusyWait (1h), then escalate consecutive waits up to
// jevUnavailableMaxWait (6h) instead of probing every hour forever;
// (2) concurrent callers (e.g. decideAgain's parallel samples) serialize behind
// a single probe when jev-latest is recovering from an outage/park, so a still-
// broken endpoint takes 1 probe request instead of a 3x burst;
// (3) HTTP 403 permission_error denying jev-latest parks jev-latest with
// escalating cooldown instead of failing 100% of calls without backoff.
func TestJevRetryAfterEscalatesAndSerializesProbes(t *testing.T) {
	t.Run("503 Retry-After escalates and serializes concurrent probes", func(t *testing.T) {
		e := newEnv(t)
		var hits atomic.Int32
		var mu sync.Mutex
		retryAfterSec := "10800" // 3h
		failing := true

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/systemone" {
				http.NotFound(w, r)
				return
			}
			hits.Add(1)
			mu.Lock()
			isFail := failing
			ra := retryAfterSec
			mu.Unlock()
			if isFail {
				w.Header().Set("Retry-After", ra)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"jev-latest cooling down","type":"api_error","code":"unavailable"}}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			qs, _ := body["questions"].(map[string]any)
			answers := map[string]any{}
			for name := range qs {
				answers[name] = map[string]any{
					"type":          "choice",
					"choice":        "pass",
					"confidence":    0.9,
					"probabilities": map[string]float64{"pass": 0.9, "fail": 0.1},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-1.14.0", "answers": answers})
		}))
		t.Cleanup(srv.Close)
		e.s.LLM = gatewayClient()
		if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		qs := map[string]jevQuestion{"q": {Type: "noul", Instructions: "Risky?"}}

		// Probe 1: 503 with Retry-After 3h -> first wait capped at 1h (maxBusyWait).
		t0 := e.clockNow()
		_, _, err := e.s.decide(e.ctx, "task_safety", "state", qs)
		var wait *aiWaitError
		if !errors.As(err, &wait) || wait.why != "busy" {
			t.Fatalf("probe 1 err = %v, want busy *aiWaitError", err)
		}
		if got := wait.until.Sub(t0); got != maxBusyWait {
			t.Fatalf("probe 1 wait = %v, want %v", got, maxBusyWait)
		}
		if hits.Load() != 1 {
			t.Fatalf("probe 1 hits = %d, want 1", hits.Load())
		}
		// Surplus priority must also be parked while jev-latest is down.
		surplusCtx := withGatewayRouting(e.ctx, &gatewayRouting{priority: prioritySurplus})
		if _, _, err := e.s.decide(surplusCtx, "task_safety", "state", qs); !errors.As(err, &wait) {
			t.Fatalf("surplus call while parked err = %v, want *aiWaitError", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("surplus call bypassed jev park: hits = %d, want 1", hits.Load())
		}

		// Probe 2: after 1h expires, decideAgain (which normally fires
		// againSamplesMin=3 parallel samples) must send ONLY ONE probe request
		// while jev-latest is degraded, and escalate cooldown to 2h.
		e.setClock(wait.until.Add(time.Second))
		t1 := e.clockNow()
		var d againDecision
		_, _, err = e.s.decideAgain(e.ctx, &d, "state", qs, 0, func(map[string]jevAnswer) string { return "pass" })
		if got := hits.Load(); got != 2 {
			t.Fatalf("decideAgain probe on degraded jev hit /v1/systemone %d times total, want 2 (1 single probe)", got)
		}
		if !errors.As(err, &wait) || wait.why != "busy" {
			t.Fatalf("probe 2 err = %v, want busy *aiWaitError", err)
		}
		if dur := wait.until.Sub(t1); dur != 2*time.Hour {
			t.Fatalf("probe 2 wait = %v, want 2h", dur)
		}

		// Probe 3: after 2h expires, 503 with Retry-After 3h honors 3h (cap now 6h).
		e.setClock(wait.until.Add(time.Second))
		t2 := e.clockNow()
		_, _, err = e.s.decide(e.ctx, "task_safety", "state", qs)
		if !errors.As(err, &wait) {
			t.Fatalf("probe 3 err = %v, want *aiWaitError", err)
		}
		if dur := wait.until.Sub(t2); dur != 3*time.Hour {
			t.Fatalf("probe 3 wait = %v, want 3h (gateway Retry-After honored under 6h cap)", dur)
		}

		// Probe 4: after 3h expires, 503 with Retry-After 5h -> escalates to 5h;
		// Probe 5: 503 with tiny Retry-After 60s -> escalates to 6h floor!
		e.setClock(wait.until.Add(time.Second))
		mu.Lock()
		retryAfterSec = "18000" // 5h
		mu.Unlock()
		t3 := e.clockNow()
		_, _, err = e.s.decide(e.ctx, "task_safety", "state", qs)
		if !errors.As(err, &wait) || wait.until.Sub(t3) != 5*time.Hour {
			t.Fatalf("probe 4 err=%v wait=%v, want 5h", err, wait)
		}

		e.setClock(wait.until.Add(time.Second))
		mu.Lock()
		retryAfterSec = "60"
		mu.Unlock()
		t4 := e.clockNow()
		_, _, err = e.s.decide(e.ctx, "task_safety", "state", qs)
		if !errors.As(err, &wait) || wait.until.Sub(t4) != jevUnavailableMaxWait {
			t.Fatalf("probe 5 err=%v wait=%v, want %v", err, wait, jevUnavailableMaxWait)
		}

		// Recovery: after cooldown expires and /v1/systemone answers 200 OK,
		// decideAgain probes once, recovers, and completes all againSamplesMin samples.
		e.setClock(wait.until.Add(time.Second))
		mu.Lock()
		failing = false
		mu.Unlock()
		beforeRec := hits.Load()
		d = againDecision{}
		ans, _, err := e.s.decideAgain(e.ctx, &d, "state", qs, 0, func(map[string]jevAnswer) string { return "pass" })
		if err != nil || len(ans) != 1 || d.samples != againSamplesMin {
			t.Fatalf("decideAgain recovery = ans:%+v samples:%d err:%v, want %d samples", ans, d.samples, err, againSamplesMin)
		}
		if got := hits.Load() - beforeRec; got != int32(againSamplesMin) {
			t.Fatalf("decideAgain recovery hits = %d, want %d", got, againSamplesMin)
		}
		if streak := e.s.modelUnavailableStreak(e.s.gatewayID(e.ctx), jevModel); streak != 0 {
			t.Fatalf("streak after recovery = %d, want 0", streak)
		}
	})

	t.Run("403 permission_error denying jev-latest parks with escalating cooldown", func(t *testing.T) {
		e := newEnv(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/systemone" {
				http.NotFound(w, r)
				return
			}
			hits.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"this API key may not use \"jev-latest\"","type":"permission_error","param":null,"code":"permission"}}`))
		}))
		t.Cleanup(srv.Close)
		e.s.LLM = gatewayClient()
		if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		qs := map[string]jevQuestion{"q": {Type: "noul", Instructions: "Risky?"}}

		t0 := e.clockNow()
		_, _, err := e.s.decide(e.ctx, "task_safety", "state", qs)
		var wait *aiWaitError
		if !errors.As(err, &wait) || wait.until.Sub(t0) != stockQuotaWait {
			t.Fatalf("403 jev-latest call 1: err=%v wait=%v, want %v", err, wait, stockQuotaWait)
		}
		// Immediate 2nd call and surplus call must NOT hit /v1/systemone.
		if _, _, err := e.s.decide(e.ctx, "task_safety", "state", qs); !errors.As(err, &wait) {
			t.Fatalf("403 jev-latest call 2: err=%v, want *aiWaitError", err)
		}
		surplusCtx := withGatewayRouting(e.ctx, &gatewayRouting{priority: prioritySurplus})
		if _, _, err := e.s.decide(surplusCtx, "task_safety", "state", qs); !errors.As(err, &wait) {
			t.Fatalf("403 jev-latest surplus call: err=%v, want *aiWaitError", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("403 jev-latest hits during park = %d, want 1", hits.Load())
		}
		// Next probe after 15m escalates to 1h.
		e.setClock(wait.until.Add(time.Second))
		t1 := e.clockNow()
		_, _, err = e.s.decide(e.ctx, "task_safety", "state", qs)
		if !errors.As(err, &wait) || wait.until.Sub(t1) != time.Hour {
			t.Fatalf("403 jev-latest probe 2: err=%v wait=%v, want 1h", err, wait)
		}
	})

	t.Run("403 envelope permission check avoids loose jev substring false positives", func(t *testing.T) {
		e := newEnv(t)
		var mu sync.Mutex
		body := `{"error":{"message":"project jev-ops forbidden","type":"auth_error","code":"forbidden"}}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/systemone" {
				http.NotFound(w, r)
				return
			}
			mu.Lock()
			b := body
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(b))
		}))
		t.Cleanup(srv.Close)
		e.s.LLM = gatewayClient()
		if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		qs := map[string]jevQuestion{"q": {Type: "noul", Instructions: "Risky?"}}

		// Unrelated auth_error 403 whose message happens to contain "jev" must NOT park jev-latest.
		_, _, err := e.s.decide(e.ctx, "task_safety", "state", qs)
		var wait *aiWaitError
		if errors.As(err, &wait) {
			t.Fatalf("unrelated 403 with 'jev' substring parked jev-latest: %v", wait)
		}

		// Structured permission_error mentioning "model" MUST park jev-latest.
		mu.Lock()
		body = `{"error":{"message":"model access denied for this key","type":"permission_error","code":"permission"}}`
		mu.Unlock()
		t0 := e.clockNow()
		_, _, err = e.s.decide(e.ctx, "task_safety", "state", qs)
		if !errors.As(err, &wait) || wait.until.Sub(t0) != stockQuotaWait {
			t.Fatalf("permission_error model 403: err=%v wait=%v, want %v", err, wait, stockQuotaWait)
		}
	})
}

// TestSurplusRefusalEnforcesFloorAndEscalatesBackoff verifies that a gateway
// 503 surplus refusal with a tiny Retry-After (such as 1s, observed 134x/24h
// on extract/safety) never leaves surplus unparked 10m later: it enforces the
// surplusRetry floor (15m), escalates consecutive refusals (15m -> 30m -> 1h),
// and resets on the first successful surplus call.
func TestSurplusRefusalEnforcesFloorAndEscalatesBackoff(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	refuse := true
	retryHeader := "1"
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		hits++
		doRefuse := refuse
		ra := retryHeader
		mu.Unlock()
		if doRefuse {
			w.Header().Set("Retry-After", ra)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"no spare capacity for surplus work","type":"api_error","code":"no_surplus"}}`))
			return
		}
		w.Header().Set(servedModelHeader, "zai/glm-4.5-flash")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "zai/glm-4.5-flash",
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": `{"flags":[],"reason":""}`}}},
		})
	}))
	t.Cleanup(srv.Close)
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}

	callSurplus := func() error {
		var out screenAnswer
		ctx := withGatewayRouting(e.ctx, safetySurplusRouting("xcheck"))
		_, _, err := e.s.runSafetyAI(ctx, "xcheck", screenSystem, "safe task", screenSchema, &out)
		return err
	}

	// Refusal 1 (Retry-After: 1s) -> must park for at least surplusRetry (15m),
	// so 10 minutes later (next safety cross-check tick) surplusAllowed is STILL false.
	t0 := e.clockNow()
	err := callSurplus()
	var wait *aiWaitError
	if !errors.As(err, &wait) || wait.why != "surplus" {
		t.Fatalf("refusal 1 err = %v, want surplus *aiWaitError", err)
	}
	if d := wait.until.Sub(t0); d != surplusRetry {
		t.Fatalf("refusal 1 wait = %v, want %v (must not trust 1s Retry-After)", d, surplusRetry)
	}
	e.setClock(t0.Add(10 * time.Minute))
	if e.s.surplusAllowed(e.ctx) {
		t.Fatal("surplusAllowed = true 10m after Retry-After:1 refusal; want false")
	}

	// Refusal 2 (after 15m) -> escalates to 30m.
	e.setClock(wait.until.Add(time.Second))
	t1 := e.clockNow()
	err = callSurplus()
	if !errors.As(err, &wait) || wait.why != "surplus" || wait.until.Sub(t1) != 30*time.Minute {
		t.Fatalf("refusal 2 err=%v wait=%v, want 30m", err, wait)
	}

	// Refusal 3 (after 30m) -> escalates to 1h (maxBusyWait).
	e.setClock(wait.until.Add(time.Second))
	t2 := e.clockNow()
	err = callSurplus()
	if !errors.As(err, &wait) || wait.why != "surplus" || wait.until.Sub(t2) != maxBusyWait {
		t.Fatalf("refusal 3 err=%v wait=%v, want %v", err, wait, maxBusyWait)
	}

	// Refusal 4 (after 1h) -> stays capped at maxBusyWait (1h).
	e.setClock(wait.until.Add(time.Second))
	t3 := e.clockNow()
	err = callSurplus()
	if !errors.As(err, &wait) || wait.why != "surplus" || wait.until.Sub(t3) != maxBusyWait {
		t.Fatalf("refusal 4 err=%v wait=%v, want %v", err, wait, maxBusyWait)
	}

	// Success resets the consecutive refusal streak back to surplusRetry (15m).
	e.setClock(wait.until.Add(time.Second))
	mu.Lock()
	refuse = false
	mu.Unlock()
	if err := callSurplus(); err != nil {
		t.Fatalf("surplus recovery call failed: %v", err)
	}
	mu.Lock()
	refuse = true
	mu.Unlock()
	// Post-recovery refusal with Retry-After=1s resets to surplusRetry (15m).
	t4 := e.clockNow()
	err = callSurplus()
	if !errors.As(err, &wait) || wait.why != "surplus" || wait.until.Sub(t4) != surplusRetry {
		t.Fatalf("post-recovery refusal err=%v wait=%v, want reset to %v", err, wait, surplusRetry)
	}

	// Concurrent refusal while already parked must not double-count the streak
	// (next refusal after the park expires must still see streak 2 = 30m, not 1h).
	pid := e.s.gatewayID(e.ctx)
	wConcurrent := e.s.noteSurplusRefusal(pid, &llmError{status: http.StatusServiceUnavailable, retryAfter: time.Second})
	if wConcurrent.until.Sub(t4) != surplusRetry {
		t.Fatalf("concurrent active-park refusal wait = %v, want %v (no double-count)", wConcurrent.until.Sub(t4), surplusRetry)
	}

	// Longer gateway Retry-After (45m) is honored over the 30m streak-2 floor,
	// and Retry-After > 1h (2h) is capped at maxBusyWait (1h).
	e.setClock(wait.until.Add(time.Second))
	mu.Lock()
	retryHeader = "2700" // 45m
	mu.Unlock()
	t5 := e.clockNow()
	err = callSurplus()
	if !errors.As(err, &wait) || wait.why != "surplus" || wait.until.Sub(t5) != 45*time.Minute {
		t.Fatalf("longer Retry-After 45m: err=%v wait=%v, want 45m", err, wait)
	}

	e.setClock(wait.until.Add(time.Second))
	mu.Lock()
	retryHeader = "7200" // 2h -> capped at 1h
	mu.Unlock()
	t6 := e.clockNow()
	err = callSurplus()
	if !errors.As(err, &wait) || wait.why != "surplus" || wait.until.Sub(t6) != maxBusyWait {
		t.Fatalf("long Retry-After 2h cap: err=%v wait=%v, want %v", err, wait, maxBusyWait)
	}
}

// TestStreamedSurplusNoModelAtBarUsesSurplusFloor verifies that an HTTP 200
// SSE in-stream no_model_at_bar on a non-safety surplus caller is treated as a
// surplus refusal (15m -> 30m escalating floor, why="surplus", surplusAllowed=false)
// rather than falling back to the 5m busy park in noteWait.
func TestStreamedSurplusNoModelAtBarUsesSurplusFloor(t *testing.T) {
	e := newEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"error\":{\"type\":\"api_error\",\"code\":\"no_model_at_bar\",\"message\":\"nothing at the quality bar could answer\"}}\n\n"))
	}))
	t.Cleanup(srv.Close)
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayID(e.ctx)
	chain := []ChainModel{{ProviderID: pid, Model: gatewayFreeRoute}}
	ctx := withGatewayRouting(aiContext(e.ctx, "prep"), surplusRouting("wp-prep-"))
	var out struct {
		Points int `json:"points"`
	}

	t0 := e.clockNow()
	_, _, err := e.s.runChain(ctx, chain, estimateSystem, "x", estimateSchema, &out, time.Minute)
	var wait *aiWaitError
	if !errors.As(err, &wait) || wait.why != "surplus" {
		t.Fatalf("streamed surplus refusal 1 err = %v, want surplus *aiWaitError", err)
	}
	if d := wait.until.Sub(t0); d != surplusRetry {
		t.Fatalf("streamed surplus refusal 1 wait = %v, want %v", d, surplusRetry)
	}
	if e.s.surplusAllowed(e.ctx) {
		t.Fatal("surplusAllowed = true after streamed surplus no_model_at_bar; want false")
	}

	e.setClock(wait.until.Add(time.Second))
	t1 := e.clockNow()
	_, _, err = e.s.runChain(ctx, chain, estimateSystem, "x", estimateSchema, &out, time.Minute)
	if !errors.As(err, &wait) || wait.why != "surplus" || wait.until.Sub(t1) != 30*time.Minute {
		t.Fatalf("streamed surplus refusal 2 err=%v wait=%v, want 30m", err, wait)
	}
}

// TestStreamedNoModelAtBarParksAndStopsVerifyFindingsLoop verifies:
// (1) when OpenLLMs returns no_model_at_bar inside an HTTP 200 SSE stream
// (where no HTTP Retry-After header can be sent), noteWait parks the asked
// route so subsequent calls back off cleanly instead of hammering;
// (2) free-only non-safety callers (request_review) park only their isolated
// free-bar key without poisoning shared review,free or normalWaits;
// (3) verifyFindings (fix_check) breaks out of its multi-finding loop on the
// first no_model_at_bar / aiWaitError instead of looping through all remaining
// open findings.
func TestStreamedNoModelAtBarParksAndStopsVerifyFindingsLoop(t *testing.T) {
	t.Run("streamed HTTP 200 SSE no_model_at_bar parks review and isolates request_review", func(t *testing.T) {
		e := newEnv(t)
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"error\":{\"type\":\"api_error\",\"code\":\"no_model_at_bar\",\"message\":\"nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 47 candidate models failed (0 tried, 47 skipped while cooling down or at a limit)\"}}\n\n"))
		}))
		t.Cleanup(srv.Close)
		e.s.LLM = gatewayClient()
		if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid := e.s.gatewayID(e.ctx)
		chain := []ChainModel{{ProviderID: pid, Model: gatewayReviewRoute}, {ProviderID: pid, Model: gatewayFreeRoute}}
		var out struct {
			Points int `json:"points"`
		}

		// 1. Free-only request_review hitting streamed no_model_at_bar must park
		// ONLY its isolated free-bar key, leaving review,free and normalWaits unpoisoned.
		rrCtx := withGatewayRouting(aiContext(e.ctx, requestReviewAITask), &gatewayRouting{prefix: "wp-reqrev-1-", paid: "never", weakest: reviewFloorBar})
		_, _, err := e.s.runChain(rrCtx, chain, estimateSystem, "x", estimateSchema, &out, time.Minute)
		var wait *aiWaitError
		if !errors.As(err, &wait) || wait.why != "busy" {
			t.Fatalf("request_review streamed no_model_at_bar err = %v, want busy *aiWaitError", err)
		}
		if e.s.normalWaits(pid) {
			t.Fatal("request_review free-only streamed no_model_at_bar poisoned normalWaits")
		}
		if w := e.s.askParkedTask(pid, gatewayReviewRoute+","+gatewayFreeRoute, "", "review"); w != nil {
			t.Fatalf("request_review free-only streamed no_model_at_bar poisoned shared review,free park: %v", w)
		}
		// Immediate 2nd request_review call backs off without hitting upstream.
		before := hits.Load()
		_, _, err = e.s.runChain(rrCtx, chain, estimateSystem, "x", estimateSchema, &out, time.Minute)
		if !errors.As(err, &wait) || hits.Load() != before {
			t.Fatalf("2nd request_review call during park: err=%v hits %d->%d, want 0 new hits", err, before, hits.Load())
		}

		// 2. Normal review hitting streamed no_model_at_bar parks review,free and
		// sets normalWaits(pid) = true so follow-up review calls and surplus pause.
		revCtx := withGatewayRouting(aiContext(e.ctx, "review"), reviewRouting(9))
		before = hits.Load()
		_, _, err = e.s.runChain(revCtx, chain, estimateSystem, "x", estimateSchema, &out, time.Minute)
		if !errors.As(err, &wait) || wait.why != "busy" {
			t.Fatalf("review streamed no_model_at_bar err = %v, want busy *aiWaitError", err)
		}
		if hits.Load() != before+1 {
			t.Fatalf("review call 1 hits = %d, want %d", hits.Load(), before+1)
		}
		if !e.s.normalWaits(pid) {
			t.Fatal("normalWaits(pid) = false after review streamed no_model_at_bar; want true")
		}
		// Immediate 2nd review call backs off with 0 HTTP requests.
		before = hits.Load()
		_, _, err = e.s.runChain(revCtx, chain, estimateSystem, "x", estimateSchema, &out, time.Minute)
		if !errors.As(err, &wait) || hits.Load() != before {
			t.Fatalf("2nd review call during park: err=%v hits %d->%d, want 0 new hits", err, before, hits.Load())
		}
		// 3. Safety-floor routing hitting streamed no_model_at_bar parks with
		// floorMiss=true (so normalWaits is NOT set for surplus/other callers),
		// and with perRequestExclude=true runAIAnswer returns *noModelAtBarError.
		e2 := newEnv(t)
		e2.s.LLM = gatewayClient()
		if err := e2.s.EnsureLLMGateway(e2.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid2 := e2.s.gatewayID(e2.ctx)
		chain2 := []ChainModel{{ProviderID: pid2, Model: gatewayFreeRoute}}
		sfCtx := withGatewayRouting(aiContext(e2.ctx, "safety"), &gatewayRouting{prefix: "wp-sf-", paid: "never", weakest: reviewFloorBar, safetyFloor: true})
		_, _, err = e2.s.runChain(sfCtx, chain2, estimateSystem, "x", estimateSchema, &out, time.Minute)
		if !errors.As(err, &wait) || wait.why != "busy" {
			t.Fatalf("safetyFloor streamed no_model_at_bar err = %v, want busy *aiWaitError", err)
		}
		if e2.s.normalWaits(pid2) {
			t.Fatal("safetyFloor streamed no_model_at_bar set normalWaits; want floorMiss=true isolation")
		}
		if w := e2.s.askParkedTask(pid2, gatewayFreeRoute, "", "safety"); w == nil {
			t.Fatal("safetyFloor streamed no_model_at_bar did not park its own route")
		}
		e2.setClock(wait.until.Add(time.Second))
		exCtx := withGatewayRouting(aiContext(e2.ctx, "safety"), &gatewayRouting{prefix: "wp-sf-ex-", paid: "never", weakest: reviewFloorBar, safetyFloor: true, perRequestExclude: true})
		_, _, err = e2.s.runAIAnswer(exCtx, "safety", chain2, estimateSystem, "x", estimateSchema, &out)
		var nb *noModelAtBarError
		if !errors.As(err, &nb) {
			t.Fatalf("perRequestExclude streamed no_model_at_bar runAIAnswer err = %v, want *noModelAtBarError", err)
		}
	})

	t.Run("verifyFindings stops immediately on first no_model_at_bar or busy aiWaitError instead of looping all findings", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			wantOutcome string
			respond     func(w http.ResponseWriter)
		}{
			{
				name:        "streamed no_model_at_bar",
				wantOutcome: "no_model_at_bar",
				respond: func(w http.ResponseWriter) {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("data: {\"error\":{\"type\":\"api_error\",\"code\":\"no_model_at_bar\",\"message\":\"nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer\"}}\n\n"))
				},
			},
			{
				name:        "busy 503 with Retry-After",
				wantOutcome: "server",
				respond: func(w http.ResponseWriter) {
					w.Header().Set("Retry-After", "300")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":{"type":"api_error","code":"unavailable","message":"gateway overloaded"}}`))
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/chat/completions" {
						http.NotFound(w, r)
						return
					}
					hits.Add(1)
					tc.respond(w)
				}))
				t.Cleanup(srv.Close)

				se := newShipEnv(t, "github")
				se.s.LLM = gatewayClient()
				if err := se.s.EnsureLLMGateway(se.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
					t.Fatal(err)
				}
				pid := se.s.gatewayID(se.ctx)
				chain := []ChainModel{{ProviderID: pid, Model: gatewayReviewRoute}, {ProviderID: pid, Model: gatewayFreeRoute}}

				var rows []*findingRow
				for i := 1; i <= 4; i++ {
					path := fmt.Sprintf("f%d.go", i)
					se.sg.fileAt["1111111aaaa:"+path] = "before\n"
					se.sg.fileAt["2222222bbbb:"+path] = "after\n"
					rows = append(rows, &findingRow{
						BotFinding: BotFinding{ID: int64(i), Path: path, State: FindingOpen, Severity: "high", Claim: "bug"},
						headSHA:    "1111111aaaa",
					})
				}
				run := &BotRun{ID: 77, PR: &PullRequest{Repo: "me/app", ForgeID: se.f.ID}}
				out := se.s.verifyFindings(se.ctx, run, se.f, se.sg, &ForgePR{HeadSHA: "2222222bbbb"}, &syncResult{findings: rows}, chain)
				if got := hits.Load(); got != 1 {
					t.Fatalf("verifyFindings made %d LLM requests across 4 findings after %s, want 1", got, tc.name)
				}
				if len(out.log) != 1 || out.log[0].Outcome != tc.wantOutcome {
					t.Fatalf("verifyFindings log = %+v, want 1 %s attempt", out.log, tc.wantOutcome)
				}
			})
		}
	})
}
