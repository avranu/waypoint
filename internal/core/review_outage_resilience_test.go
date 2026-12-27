package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestNoModelAtBarRetriesAndRecoversWithoutDroppingReview proves WP-2889:
// a transient OpenLLMs 503 no_model_at_bar (e.g. candidate models cooling down)
// requeues the review bot_run on attempt 1 instead of failing immediately with
// 😕, then completes and posts review findings once models recover on attempt 2.
func TestNoModelAtBarRetriesAndRecoversWithoutDroppingReview(t *testing.T) {
	pe := newPREnv(t, "forgejo")
	g := &fakeGateway{answer: oneFinding, noBar: 1}
	gw := httptest.NewServer(g)
	t.Cleanup(gw.Close)
	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := pe.s.gatewayID(pe.ctx)
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pid, gatewayReviewRoute, []ChainModel{{ProviderID: pid, Model: gatewayFreeRoute}}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "verify_review", 0, "", nil); err != nil {
		t.Fatal(err)
	}

	start := pe.clockNow()
	pe.pullHook("opened", ForgePR{Number: 91, Title: "Fix", Author: "sam", HeadRef: "fix", HeadSHA: "aaaaaaa1111", State: "open"})

	// Attempt 1 hits no_model_at_bar -> must requeue, not fail or react 😕.
	done := pe.drain()
	if len(done) != 1 || done[0].Status != "queued" || done[0].Attempts != 1 {
		t.Fatalf("attempt 1 after no_model_at_bar = %+v, want queued retry with attempts=1", done)
	}
	wantNotBefore := start.Add(botRetryAfter)
	if got := done[0].notBefore; got != wantNotBefore.UnixMilli() {
		t.Fatalf("not_before = %d, want %d (%v)", got, wantNotBefore.UnixMilli(), wantNotBefore)
	}
	if slices.Contains(pe.fg.reactions, "+confused@pr") {
		t.Fatalf("reactions = %v, must not post confused reaction while retrying", pe.fg.reactions)
	}
	if !strings.Contains(done[0].Error, "trying again at") {
		t.Errorf("queued retry error = %q, want retry time notice", done[0].Error)
	}

	// Once botRetryAfter elapses and models answer again, attempt 2 succeeds.
	pe.setClock(wantNotBefore.Add(time.Second))
	done = pe.drain()
	if len(done) != 1 || done[0].Status != "done" || done[0].Attempts != 2 {
		t.Fatalf("attempt 2 after recovery = %+v, want done on attempt 2", done)
	}
	if len(pe.fg.reviews) != 1 {
		t.Fatalf("posted reviews = %d, want 1", len(pe.fg.reviews))
	}
}

// TestProviderRecoveryAutoRequeuesFailedReviews proves WP-215 / WP-2889:
// when an outage lasts past botMaxAttempts and leaves an open PR's review run
// failed with every review model unavailable, a later successful review in the
// project automatically re-queues the stranded PR once (never looping if the
// recovery retry also fails).
func TestProviderRecoveryAutoRequeuesFailedReviews(t *testing.T) {
	pe := newPREnv(t, "forgejo")
	g := &fakeGateway{answer: oneFinding, noBar: 1000}
	gw := httptest.NewServer(g)
	t.Cleanup(gw.Close)
	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := pe.s.gatewayID(pe.ctx)
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pid, gatewayReviewRoute, nil); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "verify_review", 0, "", nil); err != nil {
		t.Fatal(err)
	}

	// PR #101 exhausts all retries while gateway returns no_model_at_bar.
	pe.pullHook("opened", ForgePR{Number: 101, Title: "Stranded PR", Author: "sam", HeadRef: "fix101", HeadSHA: "101101101aa", State: "open"})
	done := pe.drainDown()
	if len(done) != 1 || done[0].Status != "failed" || done[0].Attempts != botMaxAttempts {
		t.Fatalf("PR #101 after outage = %+v, want failed after %d attempts", done, botMaxAttempts)
	}

	// Gateway recovers and PR #102 succeeds -> PR #101 is automatically re-queued.
	g.mu.Lock()
	g.noBar = 0
	g.mu.Unlock()
	pe.pullHook("opened", ForgePR{Number: 102, Title: "Healthy PR", Author: "sam", HeadRef: "fix102", HeadSHA: "102102102bb", State: "open"})
	// Claim and finish PR #102; endBotRunCoverage should enqueue recovery run for PR #101.
	r102, err := pe.s.claimRun(pe.ctx)
	if err != nil || r102 == nil || r102.PR.Number != 102 {
		t.Fatalf("claim PR #102 = %+v %v", r102, err)
	}
	pe.s.carryOut(pe.ctx, r102)

	var queued101 int
	if err := pe.s.db.R.QueryRow(`SELECT count(*) FROM bot_runs b JOIN pull_requests p ON p.id = b.pr_id
		WHERE p.number = 101 AND b.status = 'queued' AND b.reason = ?`, recoveryRetryReason).Scan(&queued101); err != nil {
		t.Fatal(err)
	}
	if queued101 != 1 {
		t.Fatalf("recovery-requeued runs for PR #101 = %d, want 1", queued101)
	}

	// Drain executes the recovery run and reviews PR #101.
	recovered := pe.drain()
	if len(recovered) != 1 || recovered[0].PR.Number != 101 || recovered[0].Status != "done" {
		t.Fatalf("PR #101 recovery run = %+v, want done", recovered)
	}

	// Idempotency: if PR #103 fails again even on its recovery run, a subsequent
	// healthy review on PR #104 must NOT re-queue PR #103 a second time.
	g.mu.Lock()
	g.noBar = 1000
	g.mu.Unlock()
	pe.pullHook("opened", ForgePR{Number: 103, Title: "Retry once", Author: "sam", HeadRef: "fix103", HeadSHA: "103103103cc", State: "open"})
	pe.drainDown()

	// Recover just for PR #104, then fail again before PR #103's recovery runs.
	g.mu.Lock()
	g.noBar = 0
	g.mu.Unlock()
	pe.pullHook("opened", ForgePR{Number: 104, Title: "Trigger 1", Author: "sam", HeadRef: "fix104", HeadSHA: "104104104dd", State: "open"})
	r104, err := pe.s.claimRun(pe.ctx)
	if err != nil || r104 == nil || r104.PR.Number != 104 {
		t.Fatalf("claim PR #104 = %+v %v", r104, err)
	}
	pe.s.carryOut(pe.ctx, r104)

	g.mu.Lock()
	g.noBar = 1000
	g.mu.Unlock()
	pe.drainDown() // PR #103's single recovery run fails

	g.mu.Lock()
	g.noBar = 0
	g.mu.Unlock()
	pe.pullHook("opened", ForgePR{Number: 105, Title: "Trigger 2", Author: "sam", HeadRef: "fix105", HeadSHA: "105105105ee", State: "open"})
	r105, err := pe.s.claimRun(pe.ctx)
	if err != nil || r105 == nil || r105.PR.Number != 105 {
		t.Fatalf("claim PR #105 = %+v %v", r105, err)
	}
	pe.s.carryOut(pe.ctx, r105)

	var total103Recovery int
	if err := pe.s.db.R.QueryRow(`SELECT count(*) FROM bot_runs b JOIN pull_requests p ON p.id = b.pr_id
		WHERE p.number = 103 AND b.reason = ?`, recoveryRetryReason).Scan(&total103Recovery); err != nil {
		t.Fatal(err)
	}
	if total103Recovery != 1 {
		t.Fatalf("total recovery runs for PR #103 = %d, want 1 (no infinite loop)", total103Recovery)
	}
}

// TestMergeHoldDoesNotSilentlyExpireWhileWaypointReviewActive proves WP-2889:
// on a repo with ReviewWaitMinutes = 30 and review_gate off,
// passing the 30m ReviewWaitMinutes deadline must NOT silently clear the merge
// hold while Waypoint's own review bot_run for that head is still queued,
// retrying, or running. Babysitter round settling (WP-2841) still unblocks,
// and once the review completes, auto-merge proceeds.
func TestMergeHoldDoesNotSilentlyExpireWhileWaypointReviewActive(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	se.policy(MergePolicyInput{AutoMerge: ptr(true), ReviewWaitMinutes: ptr(30), QuietMinutes: ptr(0)})
	se.sg.setChecks(testPR.HeadSHA, CommitCheck{Name: ciBackendPR, State: CheckSuccess})

	start := se.clockNow()
	se.pullHook("opened", testPR)
	se.s.Wait()
	se.poll()

	// Advance past the 30-minute ReviewWaitMinutes window while the bot_run is
	// still queued (simulating worker queue backlog).
	se.setClock(start.Add(31 * time.Minute))
	se.s.CheckArmedMerges(se.ctx)
	se.s.Wait()
	if len(se.sg.merged()) != 0 {
		t.Fatalf("PR merged unreviewed after 30m while review bot_run was still queued: %+v", se.sg.merged())
	}
	r := se.reasons(5)
	if !strings.Contains(r, "waiting for Waypoint's “Review pull requests” on 1111111 (review queued)") {
		t.Fatalf("reasons past 30m while queued = %q, want active review queued hold", r)
	}

	// Babysitter round settling (settleForRound) still releases past 30m (WP-2841).
	if _, hold, ok := se.s.reviewsSettled(se.ctx, se.pr(5)); !ok || hold.why != "" {
		t.Fatalf("reviewsSettled past 30m while queued = %+v (ok=%v), want released for babysit", hold, ok)
	}

	// Simulate retrying state (attempts=1, error!=''): still holds merge past 30m.
	if _, err := se.s.db.W.Exec(`UPDATE bot_runs SET attempts = 1, error = 'every review model was unavailable; trying again' WHERE pr_id = ?`, se.pr(5).ID); err != nil {
		t.Fatal(err)
	}
	se.s.CheckArmedMerges(se.ctx)
	se.s.Wait()
	if len(se.sg.merged()) != 0 {
		t.Fatalf("PR merged unreviewed while review bot_run was retrying")
	}
	if r := se.reasons(5); !strings.Contains(r, "(review retrying)") {
		t.Fatalf("reasons while retrying = %q, want (review retrying)", r)
	}

	// Once the review finishes cleanly, the hold clears and auto-merge succeeds.
	if _, err := se.s.db.W.Exec(`UPDATE bot_runs SET not_before = 0 WHERE pr_id = ?`, se.pr(5).ID); err != nil {
		t.Fatal(err)
	}
	done := se.drain()
	if len(done) != 1 || done[0].Status != "done" {
		t.Fatalf("review drain = %+v, want done", done)
	}
	se.s.Wait()
	if m := se.sg.merged(); len(m) != 1 || m[0].HeadSHA != testPR.HeadSHA {
		t.Fatalf("merges after review completed = %+v, want 1 merge of %s", m, testPR.HeadSHA)
	}
}

// TestRepeatedReviewModelFailuresCoolDownModel proves WP-2889:
// a 100%-failing review model (like zai/glm-4.6v-flash failing with error/server
// rather than timeout) is cooled off the review route after modelFailCooldownAfter
// consecutive failures, while a single transient error or an error followed by ok
// does not cool a healthy model.
func TestRepeatedReviewModelFailuresCoolDownModel(t *testing.T) {
	const broken = "zai/glm-4.6v-flash"
	const healthy = "numes/deepseek/deepseek-v4.1-flash:free"

	var mu sync.Mutex
	brokenHits := 0
	re, _, chain, ctx := newHookEnv(t, func(ex []string, _ string, _ int) (string, error) {
		if !slices.Contains(ex, broken) {
			mu.Lock()
			brokenHits++
			mu.Unlock()
			return broken, errors.New("stream closed unexpectedly")
		}
		return healthy, nil
	})
	pid := re.s.gatewayWith(ctx, GatewayExclude)

	// Run 1: broken fails once -> mid-stream retry excludes it for this call,
	// but 1 failure alone does NOT arm a 30m cooldown.
	a1 := re.s.reviewOnce(ctx, chain, "chunk 1")
	if a1.err != nil {
		t.Fatalf("run 1 failed: %+v", a1)
	}
	if m, _ := re.s.coolingModels(pid, gatewayReviewRoute); len(m) != 0 {
		t.Fatalf("cooling after 1 error = %v, want empty", m)
	}

	// Run 2: broken fails a 2nd consecutive time -> now cooled for 30m.
	a2 := re.s.reviewOnce(ctx, chain, "chunk 2")
	if a2.err != nil {
		t.Fatalf("run 2 failed: %+v", a2)
	}
	if m, _ := re.s.coolingModels(pid, gatewayReviewRoute); !slices.Contains(m, broken) {
		t.Fatalf("cooling after %d consecutive errors = %v, want %s cooled", modelFailCooldownAfter, m, broken)
	}

	// Run 3: broken is already excluded on the first request — zero wasted hits.
	mu.Lock()
	before := brokenHits
	mu.Unlock()
	a3 := re.s.reviewOnce(ctx, chain, "chunk 3")
	if a3.err != nil {
		t.Fatalf("run 3 failed: %+v", a3)
	}
	mu.Lock()
	after := brokenHits
	mu.Unlock()
	if after != before {
		t.Fatalf("broken model hit again while cooled: %d -> %d", before, after)
	}

	// Verify an ok response resets a model's failure streak (1 error -> 1 ok -> 1 error does not cool).
	const flaky = "zai/glm-4.7-flash"
	re.s.coolStalls(ctx, pid, gatewayReviewRoute, chain, []ModelAttempt{{Model: flaky, Outcome: "error", providerID: pid}})
	re.s.coolStalls(ctx, pid, gatewayReviewRoute, chain, []ModelAttempt{{Model: flaky, Outcome: "ok", providerID: pid}})
	re.s.coolStalls(ctx, pid, gatewayReviewRoute, chain, []ModelAttempt{{Model: flaky, Outcome: "error", providerID: pid}})
	if m, _ := re.s.coolingModels(pid, gatewayReviewRoute); slices.Contains(m, flaky) {
		t.Fatalf("flaky model cooled despite ok resetting streak: %v", m)
	}
}

// TestJevOutageEscalatesCooldownAndFailsOverDecisionRoutes proves WP-2889:
// (1) persistent 5xx server errors on /v1/systemone (jev-latest) escalate the
// cooldown 10m -> 30m -> 1h -> 2h -> 6h instead of burning 3 requests every 10m;
// (2) review_again fails over to fast OpenLLMs extract/judge when jev-latest
// returns 5xx (without requiring a separate non-gateway provider);
// (3) decision free-reasoning prefers extract/judge over generic free and cools
// models that time out on decision calls.
func TestJevOutageEscalatesCooldownAndFailsOverDecisionRoutes(t *testing.T) {
	t.Run("persistent 5xx escalates jev-latest cooldown after initial trip", func(t *testing.T) {
		e := newEnv(t)
		var mu sync.Mutex
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/systemone" {
				http.NotFound(w, r)
				return
			}
			mu.Lock()
			hits++
			mu.Unlock()
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream jev-latest 502","type":"server_error"}}`))
		}))
		t.Cleanup(srv.Close)
		e.s.LLM = gatewayClient()
		if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		qs := map[string]jevQuestion{"q": {Type: "noul", Instructions: "Risky?"}}

		// Initial trip requires jevFailThreshold (3) consecutive outages -> 10m cooldown.
		var wait *aiWaitError
		for i := range jevFailThreshold - 1 {
			_, _, err := e.s.decide(e.ctx, "task_safety", "state", qs)
			if err == nil || errors.As(err, &wait) {
				t.Fatalf("failure %d tripped early: %v", i+1, err)
			}
		}
		start := e.clockNow()
		_, _, err := e.s.decide(e.ctx, "task_safety", "state", qs)
		if !errors.As(err, &wait) || wait.until.Sub(start) != jevFailCooldown {
			t.Fatalf("trip 1: err=%v wait=%v, want %v", err, wait, jevFailCooldown)
		}

		// Subsequent probes after each cooldown expire fail on a SINGLE probe
		// and escalate 30m -> 1h -> 2h -> 6h.
		for idx, wantDur := range []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour, jevUnavailableMaxWait} {
			e.setClock(wait.until.Add(time.Second))
			mu.Lock()
			before := hits
			mu.Unlock()
			probeStart := e.clockNow()
			_, _, err = e.s.decide(e.ctx, "review_again", "state", qs)
			if !errors.As(err, &wait) {
				t.Fatalf("escalation %d: err=%v, want *aiWaitError", idx+2, err)
			}
			if got := wait.until.Sub(probeStart); got != wantDur {
				t.Fatalf("escalation %d: cooldown=%v, want %v", idx+2, got, wantDur)
			}
			mu.Lock()
			after := hits
			mu.Unlock()
			if after-before != 1 {
				t.Fatalf("escalation %d: /v1/systemone hit %d times, want 1", idx+2, after-before)
			}
		}
	})

	t.Run("review_again fails over to gateway extract/judge when jev-latest returns 5xx", func(t *testing.T) {
		e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
		// Model Watch audits session stops over the gateway's free route, which
		// would be counted among this server's chat calls.
		auditing := false
		if _, err := e.s.UpdateModelWatchSettings(e.ctx, e.admin, ModelWatchSettingsPatch{AuditingEnabled: &auditing}); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		var requestedModels []string
		var paidValues []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/systemone":
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":{"message":"jev-latest dead","type":"server_error"}}`))
				return
			case "/v1/chat/completions":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				requestedModels = append(requestedModels, fmt.Sprint(body["model"]))
				if rt, ok := body["routing"].(map[string]any); ok {
					paidValues = append(paidValues, fmt.Sprint(rt["paid"]))
				}
				mu.Unlock()
				payload, _ := json.Marshal(map[string]any{
					"fixes": "complete",
					"findings": []map[string]any{
						{"finding": 1, "severity": "minor", "repeat_of": 2},
					},
				})
				w.Header().Set(servedModelHeader, "gemini/gemini-3.5-flash-lite")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model": "gemini/gemini-3.5-flash-lite",
					"choices": []map[string]any{{
						"message": map[string]any{"role": "assistant", "content": string(payload)},
					}},
				})
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)

		// Point the existing gateway provider at our HTTP test server (OpenLLMs-only install).
		gid := e.s.gatewayID(e.ctx)
		base := srv.URL + "/v1"
		if _, err := e.s.UpdateAIProvider(e.ctx, e.admin, gid, AIProviderInput{BaseURL: &base}); err != nil {
			t.Fatal(err)
		}
		e.s.LLM = gatewayClient()

		// Round 1 with one fixed and one verified rejection.
		r1 := e.review("Merge loses an update", "Intentional legacy behavior")
		e.mark(r1, "fixed", "rejected")
		if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
			t.Fatalf("round 1 ship = %+v %v", res, err)
		}

		// Round 2 re-raises a paraphrased repeat of Round 1's verified rejection;
		// jev-latest returns 502, so decideAgainChatFallback must route through
		// OpenLLMs extract/judge (paid=never) and score cleanly instead of failing.
		e.setClock(e.clockNow().Add(time.Minute))
		r2 := e.review("Legacy path deliberately preserves old semantics")
		e.mark(r2, "rejected")
		res, err := e.ship(e.task.Key, ShipPR)
		if err != nil || !e.heldForCheck(res) {
			t.Fatalf("round 2 ship = %+v %v", res, err)
		}
		e.stopWith("Waiting for check.")
		e.endCheck(e.box, "failed")
		e.s.Wait()
		res, err = e.ship(e.task.Key, ShipPR)
		if err != nil {
			t.Fatal(err)
		}
		if res.Pull == nil || res.Held != "" {
			t.Fatalf("round 2 ship = %+v, want PR opened via gateway extract/judge fallback", res)
		}
		mu.Lock()
		models := slices.Clone(requestedModels)
		paids := slices.Clone(paidValues)
		mu.Unlock()
		if len(models) < chatFallbackSamples {
			t.Fatalf("chat fallback calls = %d (%v), want >= %d", len(models), models, chatFallbackSamples)
		}
		for i, m := range models {
			if m != gatewayJudgePurpose {
				t.Errorf("chat fallback call %d requested model %q, want %q", i, m, gatewayJudgePurpose)
			}
		}
		for i, p := range paids {
			if p != "never" {
				t.Errorf("chat fallback call %d routing.paid = %q, want never", i, p)
			}
		}
		var model string
		if err := e.s.db.R.QueryRow(`SELECT model FROM review_again_decisions WHERE round_id = ?`, r2).Scan(&model); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(model, "gemini/gemini-3.5-flash-lite") {
			t.Errorf("recorded decision model = %q, want gemini/gemini-3.5-flash-lite", model)
		}
	})

	t.Run("decision free-reasoning prefers extract/judge and cools timed-out slow models", func(t *testing.T) {
		e := newEnv(t)
		const slow397B = "sealion/aisingapore/Qwen-SEA-LION-v5-397B-A17B-Plus-NVFP4"
		var mu sync.Mutex
		var models []string
		var excludes [][]string
		slowOnce := true
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/systemone":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"model \"jev-latest\" does not support chat","type":"invalid_request_error"}}`))
				return
			case "/v1/chat/completions":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				var ex []string
				if rawEx, ok := body["exclude"].([]any); ok {
					for _, x := range rawEx {
						ex = append(ex, fmt.Sprint(x))
					}
				}
				mu.Lock()
				models = append(models, fmt.Sprint(body["model"]))
				excludes = append(excludes, ex)
				doSlow := slowOnce
				if doSlow {
					slowOnce = false
				}
				mu.Unlock()
				if doSlow {
					w.Header().Set(servedModelHeader, slow397B)
					w.WriteHeader(http.StatusRequestTimeout)
					_, _ = w.Write([]byte(`{"error":{"message":"timed out"}}`))
					return
				}
				payload, _ := json.Marshal(map[string]any{
					"answers": []map[string]any{{
						"key":         "c1",
						"verdict":     "no",
						"probability": 0.95,
						"choice":      "low",
						"score":       1,
					}},
				})
				w.Header().Set(servedModelHeader, "gemini/gemini-3.1-flash-lite")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model": "gemini/gemini-3.1-flash-lite",
					"choices": []map[string]any{{
						"message": map[string]any{"role": "assistant", "content": string(payload)},
					}},
				})
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)
		e.s.LLM = gatewayClient()
		if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}

		qs := map[string]jevQuestion{"c1": {Type: "noul", Instructions: "Severe?"}}
		// Call 1: extract/judge times out on slow397B -> cools slow397B on extract/judge.
		if _, _, err := e.s.decide(e.ctx, "nitpicks", "Minor nit.", qs); err == nil {
			t.Fatal("call 1 unexpectedly succeeded on 408")
		}
		// Call 2: next decision request goes to extract/judge AND excludes slow397B.
		ans, model, err := e.s.decide(e.ctx, "nitpicks", "Minor nit.", qs)
		if err != nil {
			t.Fatalf("call 2 failed: %v", err)
		}
		if model != "free-reasoning · gemini/gemini-3.1-flash-lite" || ans["c1"].Noul == 0 {
			t.Fatalf("call 2 = ans:%+v model:%q", ans, model)
		}
		mu.Lock()
		gotModels := slices.Clone(models)
		gotExcludes := slices.Clone(excludes)
		mu.Unlock()
		if len(gotModels) < 2 || gotModels[0] != gatewayJudgePurpose || gotModels[1] != gatewayJudgePurpose {
			t.Fatalf("requested models = %v, want %q first", gotModels, gatewayJudgePurpose)
		}
		if !slices.Contains(gotExcludes[1], slow397B) {
			t.Fatalf("call 2 exclude = %v, want %q cooled after timeout", gotExcludes[1], slow397B)
		}
	})
}

// TestToolReviewHTTPFailuresPropagateServedModelAndCoolDown proves the real
// httpLLM CompleteWithTools -> openaiChatTools path (used by production PR
// reviews with repo tools) preserves X-OpenLLMs-Model on non-2xx errors and
// cools down repeatedly failing models on the review route.
func TestToolReviewHTTPFailuresPropagateServedModelAndCoolDown(t *testing.T) {
	const broken = "zai/glm-4.6v-flash"
	var mu sync.Mutex
	var excludes [][]string
	brokenHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		var ex []string
		if rawEx, ok := body["exclude"].([]any); ok {
			for _, x := range rawEx {
				ex = append(ex, fmt.Sprint(x))
			}
		}
		mu.Lock()
		excludes = append(excludes, ex)
		excludedBroken := slices.Contains(ex, broken)
		if !excludedBroken {
			brokenHits++
		}
		mu.Unlock()
		if !excludedBroken {
			w.Header().Set(servedModelHeader, broken)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream provider failure","type":"server_error"}}`))
			return
		}
		w.Header().Set(servedModelHeader, "numes/deepseek/deepseek-v4.1-flash:free")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "numes/deepseek/deepseek-v4.1-flash:free",
			"choices": []map[string]any{{
				"message": map[string]any{"role": "assistant", "content": `{"findings":[]}`},
			}},
		})
	}))
	t.Cleanup(srv.Close)

	e := newEnv(t)
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayID(e.ctx)
	chain := []ChainModel{{ProviderID: pid, Model: gatewayReviewRoute}}
	toolCfg := &llmToolConfig{
		tools: []ToolDef{{
			Name:        "read_file",
			Description: "Read a file",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}},
		}},
		exec:       func(context.Context, string, json.RawMessage) string { return "" },
		toolSystem: reviewSystemWithTools,
	}
	ctx := withLLMTools(withGatewayRouting(aiContext(e.ctx, "review"), reviewRouting(1)), toolCfg)

	// Two consecutive 502s with X-OpenLLMs-Model: zai/glm-4.6v-flash through CompleteWithTools
	// must attribute the failure to broken and cool it down after modelFailCooldownAfter (2).
	for i := range modelFailCooldownAfter {
		a := e.s.reviewOnce(ctx, chain, "diff chunk")
		if a.err == nil {
			t.Fatalf("call %d unexpectedly succeeded: %+v", i+1, a)
		}
		if len(a.log) == 0 || a.log[0].Model != broken {
			t.Fatalf("call %d attempt model = %+v, want %q", i+1, a.log, broken)
		}
	}
	if cooled, _ := e.s.coolingModels(pid, gatewayReviewRoute); !slices.Contains(cooled, broken) {
		t.Fatalf("cooling models = %v, want %q cooled after %d tool-call 502s", cooled, broken, modelFailCooldownAfter)
	}

	// Next call excludes broken immediately and succeeds with healthy model on 1st try.
	mu.Lock()
	hitsBefore := brokenHits
	mu.Unlock()
	a := e.s.reviewOnce(ctx, chain, "diff chunk")
	if a.err != nil {
		t.Fatalf("post-cooldown tool review failed: %+v", a)
	}
	mu.Lock()
	hitsAfter := brokenHits
	lastEx := excludes[len(excludes)-1]
	mu.Unlock()
	if hitsAfter != hitsBefore {
		t.Fatalf("broken model hit again while cooled: %d -> %d", hitsBefore, hitsAfter)
	}
	if !slices.Contains(lastEx, broken) {
		t.Fatalf("post-cooldown exclude = %v, want %q", lastEx, broken)
	}

	// Verify an unattributed turn 1+ failure (no X-OpenLLMs-Model on turn 1) does
	// NOT blame or cool turn 0's healthy model.
	t.Run("unattributed turn 1 failure does not cool turn 0 model", func(t *testing.T) {
		const turn0Healthy = "numes/deepseek/deepseek-v4.1-flash:free"
		var tmu sync.Mutex
		turn := 0
		tsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			tmu.Lock()
			n := turn
			turn++
			tmu.Unlock()
			if n%2 == 0 {
				w.Header().Set(servedModelHeader, turn0Healthy)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model": turn0Healthy,
					"choices": []map[string]any{{
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{{
								"id":   "call_1",
								"type": "function",
								"function": map[string]any{
									"name":      "read_file",
									"arguments": `{"path":"a.go"}`,
								},
							}},
						},
					}},
				})
				return
			}
			// Turn 1 fails with 502 and NO X-OpenLLMs-Model header.
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"gateway upstream error","type":"server_error"}}`))
		}))
		t.Cleanup(tsrv.Close)

		e2 := newEnv(t)
		e2.s.LLM = gatewayClient()
		if err := e2.s.EnsureLLMGateway(e2.ctx, GatewaySetup{BaseURL: tsrv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid2 := e2.s.gatewayID(e2.ctx)
		ch2 := []ChainModel{{ProviderID: pid2, Model: gatewayReviewRoute}}
		ctx2 := withLLMTools(withGatewayRouting(aiContext(e2.ctx, "review"), reviewRouting(2)), toolCfg)

		for range modelFailCooldownAfter {
			ans := e2.s.reviewOnce(ctx2, ch2, "diff chunk")
			if ans.err == nil {
				t.Fatal("expected turn 1 502 failure")
			}
			if len(ans.log) > 0 && ans.log[0].Model == turn0Healthy {
				t.Fatalf("unattributed turn 1 error misattributed to turn 0 model %q: %+v", turn0Healthy, ans.log)
			}
		}
		if cooled, _ := e2.s.coolingModels(pid2, gatewayReviewRoute); slices.Contains(cooled, turn0Healthy) {
			t.Fatalf("turn 0 healthy model %q was wrongly cooled: %v", turn0Healthy, cooled)
		}
	})

	// Verify unattributed turn 1 HTTP 200 empty/bad-output responses do not blame
	// or cool turn 0's healthy model, and SSE error chunks preserve error.code.
	t.Run("unattributed turn 1 HTTP 200 bad output and SSE error code", func(t *testing.T) {
		const turn0Healthy = "numes/deepseek/deepseek-v4.1-flash:free"
		var tmu sync.Mutex
		turn := 0
		tsrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			tmu.Lock()
			n := turn
			turn++
			tmu.Unlock()
			if n%2 == 0 {
				w.Header().Set(servedModelHeader, turn0Healthy)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model": turn0Healthy,
					"choices": []map[string]any{{
						"message": map[string]any{
							"role": "assistant",
							"tool_calls": []map[string]any{{
								"id":   "call_1",
								"type": "function",
								"function": map[string]any{
									"name":      "read_file",
									"arguments": `{"path":"a.go"}`,
								},
							}},
						},
					}},
				})
				return
			}
			// Turn 1 returns HTTP 200 with no model attribution and schema-invalid JSON.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]any{"role": "assistant", "content": `{}`},
				}},
			})
		}))
		t.Cleanup(tsrv.Close)

		e2 := newEnv(t)
		e2.s.LLM = gatewayClient()
		if err := e2.s.EnsureLLMGateway(e2.ctx, GatewaySetup{BaseURL: tsrv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		pid2 := e2.s.gatewayID(e2.ctx)
		ch2 := []ChainModel{{ProviderID: pid2, Model: gatewayReviewRoute}}
		ctx2 := withLLMTools(withGatewayRouting(aiContext(e2.ctx, "review"), reviewRouting(3)), toolCfg)

		for range modelFailCooldownAfter {
			ans := e2.s.reviewOnce(ctx2, ch2, "diff chunk")
			if ans.err == nil {
				t.Fatal("expected turn 1 bad_output failure")
			}
			if len(ans.log) > 0 && ans.log[0].Model == turn0Healthy {
				t.Fatalf("unattributed turn 1 200 bad_output misattributed to turn 0 model %q: %+v", turn0Healthy, ans.log)
			}
		}
		if cooled, _ := e2.s.coolingModels(pid2, gatewayReviewRoute); slices.Contains(cooled, turn0Healthy) {
			t.Fatalf("turn 0 healthy model %q was wrongly cooled on unattributed turn 1 200 bad_output: %v", turn0Healthy, cooled)
		}

		// Verify SSE error chunk preserves code="no_model_at_bar" in openaiChatTools.
		sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintln(w, `data: {"error":{"type":"api_error","code":"no_model_at_bar","message":"candidates unavailable"}}`)
			_, _ = fmt.Fprintln(w, `data: [DONE]`)
		}))
		t.Cleanup(sseSrv.Close)
		llm := &httpLLM{http: sseSrv.Client()}
		_, _, err := llm.CompleteWithTools(e2.ctx, &AIProvider{Kind: "openai", BaseURL: sseSrv.URL}, "review", nil, reviewSystemWithTools, "diff", reviewSchema, toolCfg.tools, toolCfg.exec)
		if got := classifyModelError(err); got != "no_model_at_bar" {
			t.Fatalf("SSE error chunk classified as %q (err=%v), want no_model_at_bar", got, err)
		}
	})
}

// TestRecoveryRequeueSkipsDisabledAutomationAndPreservesForce proves that
// requeueProviderDownReviews skips disabled automations and keeps opts.Force
// (e.g. @waypoint full review) intact.
func TestRecoveryRequeueSkipsDisabledAutomationAndPreservesForce(t *testing.T) {
	pe := newPREnv(t, "forgejo")
	g := &fakeGateway{answer: oneFinding, noBar: 1000}
	gw := httptest.NewServer(g)
	t.Cleanup(gw.Close)
	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := pe.s.gatewayID(pe.ctx)
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pid, gatewayReviewRoute, nil); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "verify_review", 0, "", nil); err != nil {
		t.Fatal(err)
	}

	// PR #201 fails during outage under the review automation, then automation is disabled.
	pe.pullHook("opened", ForgePR{Number: 201, Title: "Disabled rule PR", Author: "sam", HeadRef: "fix201", HeadSHA: "201201201aa", State: "open"})
	done := pe.drainDown()
	if len(done) != 1 || done[0].Status != "failed" || done[0].AutomationID == nil {
		t.Fatalf("PR #201 failed run = %+v", done)
	}
	disabledAutoID := *done[0].AutomationID
	if _, err := pe.s.db.W.Exec(`UPDATE automations SET enabled = 0 WHERE id = ?`, disabledAutoID); err != nil {
		t.Fatal(err)
	}

	// PR #202 has a manual forced review (automation_id IS NULL, Force: true) that failed.
	pe.pullHook("opened", ForgePR{Number: 202, Title: "Forced review PR", Author: "sam", HeadRef: "fix202", HeadSHA: "202202202bb", State: "open"})
	pr202, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 202)
	if err != nil || pr202 == nil {
		t.Fatalf("prByNumber(202) = %+v %v", pr202, err)
	}
	if _, err := pe.s.enqueueBotRun(pe.ctx, pe.p.ID, nil, pr202, "review", reviewOptions{Force: true}, "full review", ""); err != nil {
		t.Fatal(err)
	}
	pe.drainDown()

	// Trigger recovery directly.
	pe.s.requeueProviderDownReviews(pe.ctx, pe.p.ID)

	var requeued201 int
	if err := pe.s.db.R.QueryRow(`SELECT count(*) FROM bot_runs b JOIN pull_requests p ON p.id = b.pr_id
		WHERE p.number = 201 AND b.reason = ?`, recoveryRetryReason).Scan(&requeued201); err != nil {
		t.Fatal(err)
	}
	if requeued201 != 0 {
		t.Fatalf("disabled automation PR #201 was re-queued (%d times), want 0", requeued201)
	}

	var rawOpts202 string
	if err := pe.s.db.R.QueryRow(`SELECT b.options FROM bot_runs b JOIN pull_requests p ON p.id = b.pr_id
		WHERE p.number = 202 AND b.reason = ? AND b.status = 'queued'`, recoveryRetryReason).Scan(&rawOpts202); err != nil {
		t.Fatalf("forced review PR #202 was not re-queued: %v", err)
	}
	var opts202 reviewOptions
	if err := json.Unmarshal([]byte(rawOpts202), &opts202); err != nil || !opts202.Force {
		t.Fatalf("PR #202 re-queued options = %q (Force=%v), want Force=true preserved", rawOpts202, opts202.Force)
	}
}

// TestMergeHoldWaitsForRetriedReviewBeforeReviewWaitExpires proves audit #6709.1:
// when a PR's first review run fails before ReviewWaitMinutes expires and a
// recovery or retried review run is queued or running on the same head while
// still before ReviewWaitMinutes, an armed PR must NOT auto-merge unreviewed.
func TestMergeHoldWaitsForRetriedReviewBeforeReviewWaitExpires(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.llm.answers["opencode/muse-spark-1.3-contributor-free"] = noFindings
	se.policy(MergePolicyInput{AutoMerge: ptr(true), ReviewWaitMinutes: ptr(60), QuietMinutes: ptr(0)})
	se.sg.setChecks(testPR.HeadSHA, CommitCheck{Name: ciBackendPR, State: CheckSuccess})

	start := se.clockNow()
	se.pullHook("opened", testPR)
	se.s.Wait()
	se.poll()

	// Simulate run #1 failing 20m in (still well before the 60m ReviewWaitMinutes deadline).
	se.setClock(start.Add(20 * time.Minute))
	pr := se.pr(5)
	var run1ID int64
	if err := se.s.db.R.QueryRow(`SELECT id FROM bot_runs WHERE pr_id = ? AND kind = 'review' ORDER BY id ASC LIMIT 1`, pr.ID).Scan(&run1ID); err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.db.W.Exec(`UPDATE bot_runs SET status = 'failed', attempts = ?, error = ?, finished_at = ? WHERE id = ?`,
		botMaxAttempts, providersDownText+"all models unavailable", se.s.nowMS(), run1ID); err != nil {
		t.Fatal(err)
	}

	// Recovery re-queues run #2 on the same head while still before the 60m deadline.
	se.s.requeueProviderDownReviews(se.ctx, se.p.ID)
	se.s.Wait()
	var queued int
	if err := se.s.db.R.QueryRow(`SELECT count(*) FROM bot_runs WHERE pr_id = ? AND kind = 'review' AND head_sha = ? AND status = 'queued'`, pr.ID, testPR.HeadSHA).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Fatalf("queued recovery runs = %d, want 1", queued)
	}

	// Armed merge check while still before ReviewWaitMinutes must hold for queued run #2.
	se.s.maybeAutoMerge(se.ctx, pr.ID)
	se.s.CheckArmedMerges(se.ctx)
	se.s.Wait()
	if len(se.sg.merged()) != 0 {
		t.Fatalf("PR merged unreviewed before ReviewWaitMinutes while recovery review was queued: %+v", se.sg.merged())
	}
	if r := se.reasons(5); !strings.Contains(r, "(review queued)") {
		t.Fatalf("reasons before deadline with queued recovery run = %q, want (review queued)", r)
	}

	// Transition run #2 to running while still before ReviewWaitMinutes: must still hold.
	if _, err := se.s.db.W.Exec(`UPDATE bot_runs SET status = 'running', started_at = ? WHERE pr_id = ? AND status = 'queued'`, se.s.nowMS(), pr.ID); err != nil {
		t.Fatal(err)
	}
	se.s.CheckArmedMerges(se.ctx)
	se.s.Wait()
	if len(se.sg.merged()) != 0 {
		t.Fatalf("PR merged unreviewed before ReviewWaitMinutes while recovery review was running: %+v", se.sg.merged())
	}
	if r := se.reasons(5); !strings.Contains(r, "(review running)") {
		t.Fatalf("reasons before deadline with running recovery run = %q, want (review running)", r)
	}

	// Return run #2 to queued so drain executes it; once it finishes, auto-merge succeeds.
	if _, err := se.s.db.W.Exec(`UPDATE bot_runs SET status = 'queued', started_at = NULL WHERE pr_id = ? AND status = 'running'`, pr.ID); err != nil {
		t.Fatal(err)
	}
	done := se.drain()
	if len(done) != 1 || done[0].Status != "done" {
		t.Fatalf("recovery review drain = %+v, want done", done)
	}
	se.s.Wait()
	if m := se.sg.merged(); len(m) != 1 || m[0].HeadSHA != testPR.HeadSHA {
		t.Fatalf("merges after recovery review completed = %+v, want 1 merge of %s", m, testPR.HeadSHA)
	}
}

// TestRecoveryRequeueRechecksPausedHeadAndSingleRecoveryAtomically proves audit #6709.2:
// changes that happen between requeueProviderDownReviews' read query and its
// write transaction (pausing bots on a PR, pushing a new head SHA, or a
// concurrent recovery run already completing/failing) must prevent enqueuing
// stale, paused, or duplicate recovery runs.
func TestRecoveryRequeueRechecksPausedHeadAndSingleRecoveryAtomically(t *testing.T) {
	pe := newPREnv(t, "forgejo")
	g := &fakeGateway{answer: oneFinding, noBar: 1000}
	gw := httptest.NewServer(g)
	t.Cleanup(gw.Close)
	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := pe.s.gatewayID(pe.ctx)
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pid, gatewayReviewRoute, nil); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "verify_review", 0, "", nil); err != nil {
		t.Fatal(err)
	}

	pe.pullHook("opened", ForgePR{Number: 301, Title: "Pause race", Author: "sam", HeadRef: "fix301", HeadSHA: "301301301aa", State: "open"})
	pe.pullHook("opened", ForgePR{Number: 302, Title: "Push race", Author: "sam", HeadRef: "fix302", HeadSHA: "302302302aa", State: "open"})
	pe.pullHook("opened", ForgePR{Number: 303, Title: "Concurrent recovery race", Author: "sam", HeadRef: "fix303", HeadSHA: "303303303aa", State: "open"})
	pe.drainDown()

	pr301, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 301)
	if err != nil || pr301 == nil {
		t.Fatalf("prByNumber(301) = %+v %v", pr301, err)
	}
	pr302, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 302)
	if err != nil || pr302 == nil {
		t.Fatalf("prByNumber(302) = %+v %v", pr302, err)
	}
	pr303, err := pe.s.prByNumber(pe.ctx, pe.s.db.R, pe.f.ID, "me/app", 303)
	if err != nil || pr303 == nil {
		t.Fatalf("prByNumber(303) = %+v %v", pr303, err)
	}
	var auto303 int64
	if err := pe.s.db.R.QueryRow(`SELECT automation_id FROM bot_runs WHERE pr_id = ? LIMIT 1`, pr303.ID).Scan(&auto303); err != nil {
		t.Fatal(err)
	}

	// Hold the single SQLite writer connection so requeueProviderDownReviews
	// completes its s.db.R query (seeing all 3 PRs eligible) and then blocks
	// waiting to enter its first write transaction.
	tx, err := pe.s.db.W.Begin()
	if err != nil {
		t.Fatal(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	baseWaits := pe.s.db.W.Stats().WaitCount
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		pe.s.requeueProviderDownReviews(pe.ctx, pe.p.ID)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for pe.s.db.W.Stats().WaitCount == baseWaits {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for requeueProviderDownReviews to reach writer lock")
		}
		time.Sleep(time.Millisecond)
	}

	// Mutate all 3 PRs while requeueProviderDownReviews is poised to enqueue:
	// 1) pause bots on PR #301
	if _, err := tx.Exec(`UPDATE pull_requests SET bots_paused = 1 WHERE id = ?`, pr301.ID); err != nil {
		t.Fatal(err)
	}
	// 2) push a new head SHA on PR #302
	if _, err := tx.Exec(`UPDATE pull_requests SET head_sha = '302302302bb' WHERE id = ?`, pr302.ID); err != nil {
		t.Fatal(err)
	}
	// 3) record a concurrent worker's recovery run on PR #303 that already failed
	if _, err := tx.Exec(`INSERT INTO bot_runs(project_id, automation_id, pr_id, kind, head_sha, status, reason, created_at, finished_at)
		VALUES (?, ?, ?, 'review', ?, 'failed', ?, ?, ?)`,
		pe.p.ID, auto303, pr303.ID, pr303.HeadSHA, recoveryRetryReason, pe.s.nowMS(), pe.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	committed = true
	<-doneCh

	var count301, count302, count303 int
	if err := pe.s.db.R.QueryRow(`SELECT count(*) FROM bot_runs WHERE pr_id = ? AND reason = ?`, pr301.ID, recoveryRetryReason).Scan(&count301); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.db.R.QueryRow(`SELECT count(*) FROM bot_runs WHERE pr_id = ? AND reason = ?`, pr302.ID, recoveryRetryReason).Scan(&count302); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.db.R.QueryRow(`SELECT count(*) FROM bot_runs WHERE pr_id = ? AND reason = ?`, pr303.ID, recoveryRetryReason).Scan(&count303); err != nil {
		t.Fatal(err)
	}
	if count301 != 0 {
		t.Errorf("paused PR #301 recovery runs = %d, want 0", count301)
	}
	if count302 != 0 {
		t.Errorf("moved-head PR #302 recovery runs = %d, want 0", count302)
	}
	if count303 != 1 {
		t.Errorf("concurrent-recovery PR #303 recovery runs = %d, want 1", count303)
	}
}

// TestDecideAgainChatFallbackSkipsPaidGatewayModelsWithoutRoutes proves audit #6709.3:
// when the gateway supports GatewayDecide without GatewayRoutes (and without
// GatewayRouting), decideAgainChatFallback must skip Paid: true entries from
// the gateway's task chains instead of invoking paid models.
func TestDecideAgainChatFallbackSkipsPaidGatewayModelsWithoutRoutes(t *testing.T) {
	e := newLoopEnv(t, map[string]string{"": "critical", "fixes": "complete"})
	var mu sync.Mutex
	var requestedModels []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/systemone":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":{"message":"jev-latest dead","type":"server_error"}}`))
			return
		case "/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			model := fmt.Sprint(body["model"])
			mu.Lock()
			requestedModels = append(requestedModels, model)
			mu.Unlock()
			if model == "free-broken" {
				w.Header().Set(servedModelHeader, model)
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":{"message":"free primary down","type":"server_error"}}`))
				return
			}
			payload, _ := json.Marshal(map[string]any{
				"fixes": "complete",
				"findings": []map[string]any{
					{"finding": 1, "severity": "minor", "repeat_of": 2},
				},
			})
			w.Header().Set(servedModelHeader, model)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": model,
				"choices": []map[string]any{{
					"message": map[string]any{"role": "assistant", "content": string(payload)},
				}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	gid := e.s.gatewayID(e.ctx)
	base := srv.URL + "/v1"
	if _, err := e.s.UpdateAIProvider(e.ctx, e.admin, gid, AIProviderInput{BaseURL: &base}); err != nil {
		t.Fatal(err)
	}
	e.s.LLM = gatewayClient()
	// Configure review with a failing free primary, a Paid: true Haiku fallback,
	// and a healthy free fallback: decideAgainChatFallback must skip paid-haiku
	// and fall through to free-flash.
	if err := e.s.SetAITask(e.ctx, e.admin, "task_safety", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "review", gid, "free-broken", []ChainModel{
		{ProviderID: gid, Model: "paid-haiku", Paid: true},
		{ProviderID: gid, Model: "free-flash"},
	}); err != nil {
		t.Fatal(err)
	}

	r1 := e.review("Merge loses an update", "Intentional legacy behavior")
	e.mark(r1, "fixed", "rejected")
	if res, err := e.shipChecked(e.box, e.task.Key); err != nil || res.Held == "" {
		t.Fatalf("round 1 ship = %+v %v", res, err)
	}

	e.setClock(e.clockNow().Add(time.Minute))
	r2 := e.review("Legacy path deliberately preserves old semantics")
	e.mark(r2, "rejected")
	res, err := e.ship(e.task.Key, ShipPR)
	if err != nil || !e.heldForCheck(res) {
		t.Fatalf("round 2 ship = %+v %v", res, err)
	}
	e.stopWith("Waiting for check.")
	// Strip GatewayRoutes and GatewayRouting so only GatewayDecide remains when
	// decideAgainChatFallback constructs its gateway fallback chain on round 2.
	if err := e.s.setGatewayExtensions(e.ctx, []string{GatewayDecide}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	requestedModels = nil
	mu.Unlock()
	e.endCheck(e.box, "failed")
	e.s.Wait()
	res, err = e.ship(e.task.Key, ShipPR)
	if err != nil {
		t.Fatal(err)
	}
	if res.Pull == nil || res.Held != "" {
		t.Fatalf("round 2 ship = %+v, want PR opened via free-flash fallback", res)
	}
	mu.Lock()
	got := slices.Clone(requestedModels)
	mu.Unlock()
	if len(got) < chatFallbackSamples {
		t.Fatalf("chat fallback calls = %d (%v), want >= %d", len(got), got, chatFallbackSamples)
	}
	freeHits := 0
	for i, m := range got {
		if m == "paid-haiku" {
			t.Fatalf("chat fallback call %d invoked Paid: true model %q (all calls: %v)", i, m, got)
		}
		if m == "free-flash" {
			freeHits++
		}
	}
	if freeHits < chatFallbackSamples {
		t.Fatalf("free-flash hits = %d (all calls: %v), want >= %d", freeHits, got, chatFallbackSamples)
	}
}
