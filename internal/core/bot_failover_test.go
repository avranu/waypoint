package core

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// clearModelLists resets the process-wide modelLists cache before and after a
// test that configures a custom fake gateway, so other tests in the package
// (such as TestEnsureLLMGateway) never see stale model lists.
func clearModelLists(t *testing.T) {
	t.Helper()
	wipe := func() {
		modelLists.Lock()
		clear(modelLists.m)
		modelLists.Unlock()
	}
	wipe()
	t.Cleanup(wipe)
}

// TestUpstreamQuota429DoesNotParkGatewayKeyWhenKeyHasRoom proves WP-2137:
// (1) an upstream provider error mentioning insufficient_quota inside a gateway
// error message (even with a >300-char body or numeric code) is not treated as
// the gateway key's daily quota, (2) a quota 429 is not parked until midnight
// when GET /v1/key confirms the key still has daily room (records outcome
// "rate_limit" and caps any Retry-After at stockQuotaWait), and (3) a >300-char
// 503 with code "no_model_at_bar" after the message still classifies cleanly.
func TestUpstreamQuota429DoesNotParkGatewayKeyWhenKeyHasRoom(t *testing.T) {
	t.Run("upstream insufficient_quota in message with api_error type does not park", func(t *testing.T) {
		clearModelLists(t)
		e, g := newBudgetEnv(t)
		longMsg := "You exceeded your current quota (insufficient_quota): " + strings.Repeat("candidate failed; ", 25)
		errBody, _ := json.Marshal(map[string]any{
			"error": map[string]any{
				"message": longMsg,
				"type":    "api_error",
				"code":    "rate_limit",
			},
		})
		var mu sync.Mutex
		failOnce := true
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/chat/completions" {
				mu.Lock()
				shouldFail := failOnce
				failOnce = false
				mu.Unlock()
				if shouldFail {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write(errBody)
					return
				}
			}
			g.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		g.inner.chat.answer = `{"points": 3, "confidence": "high", "reason": "ok"}`
		pid := e.s.gatewayID(e.ctx)
		out := estimateAnswer()
		if _, err := e.s.runAI(e.ctx, "estimate", estimateSystem, "x", estimateSchema, &out); err == nil {
			t.Fatal("first call should fail on 429")
		}
		if w := e.s.gatewayParked(e.ctx, pid); w != nil {
			t.Fatalf("gateway was falsely parked on upstream api_error 429: %v", w)
		}
		if _, err := e.s.runAI(e.ctx, "estimate", estimateSystem, "x", estimateSchema, &out); err != nil {
			t.Fatalf("second call after non-key 429 should succeed: %v", err)
		}
	})

	t.Run("numeric error code still parses as structured envelope without parking", func(t *testing.T) {
		body := `{"error":{"message":"upstream insufficient_quota","type":"api_error","code":429}}`
		if typ, code, ok := gatewayErrorFields(body); !ok || typ != "api_error" || code != "" {
			t.Fatalf("gatewayErrorFields = (%q, %q, %v), want (api_error, \"\", true)", typ, code, ok)
		}
		if (&llmError{status: 429, body: body}).dailyQuota() {
			t.Fatal("numeric code envelope with insufficient_quota in message must not match dailyQuota")
		}
	})

	t.Run("quota 429 while GET /v1/key reports remaining room does not park key and classifies as rate_limit", func(t *testing.T) {
		clearModelLists(t)
		e, g := newBudgetEnv(t)
		g.set(func(g *budgetGateway) {
			g.quota = true
			g.rpd = 20000
			g.day = 1139
			g.retryIn = ""
		})
		g.inner.chat.answer = `{"points": 3, "confidence": "high", "reason": "ok"}`
		pid := e.s.gatewayID(e.ctx)
		chain, err := e.s.taskChain(e.ctx, "estimate")
		if err != nil {
			t.Fatal(err)
		}
		out := estimateAnswer()
		_, attempts, err := e.s.runChain(aiContext(e.ctx, "estimate"), chain, estimateSystem, "x", estimateSchema, &out, time.Minute)
		if err == nil {
			t.Fatal("expected error from quota 429")
		}
		if len(attempts) == 0 || attempts[0].Outcome != "rate_limit" {
			t.Fatalf("attempt outcome = %+v, want rate_limit when key still has room", attempts)
		}
		if w := e.s.gatewayParked(e.ctx, pid); w != nil {
			t.Fatalf("gateway key was parked despite 18860/20000 requests left: %v", w)
		}
		g.set(func(g *budgetGateway) { g.quota = false })
		if _, err := e.s.runAI(e.ctx, "estimate", estimateSystem, "x", estimateSchema, &out); err != nil {
			t.Fatalf("follow-up request should not be parked: %v", err)
		}
	})

	t.Run("quota 429 with room and huge Retry-After caps ask wait at stockQuotaWait", func(t *testing.T) {
		clearModelLists(t)
		e, g := newBudgetEnv(t)
		g.set(func(g *budgetGateway) {
			g.quota = true
			g.rpd = 20000
			g.day = 100
			g.retryIn = "47000" // ~13 hours
		})
		pid := e.s.gatewayID(e.ctx)
		out := estimateAnswer()
		_, err := e.s.runAI(e.ctx, "estimate", estimateSystem, "x", estimateSchema, &out)
		var wait *aiWaitError
		if !errors.As(err, &wait) || wait.why != "busy" {
			t.Fatalf("expected capped busy wait, got %v", err)
		}
		if maxUntil := e.clockNow().Add(stockQuotaWait); wait.until.After(maxUntil) {
			t.Fatalf("wait.until = %v, want at or before %v (stockQuotaWait)", wait.until, maxUntil)
		}
		if w := e.s.gatewayParked(e.ctx, pid); w != nil {
			t.Fatalf("gateway key must not be parked when key has room: %v", w)
		}
	})

	t.Run("long 503 preserves no_model_at_bar code past 300-char excerpt", func(t *testing.T) {
		longMsg := strings.Repeat("all 12 candidate models failed while cooling down; ", 10)
		errBody, _ := json.Marshal(map[string]any{
			"error": map[string]any{
				"message": longMsg,
				"type":    "api_error",
				"code":    gatewayNoModelAtBar,
			},
		})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write(errBody)
		}))
		t.Cleanup(srv.Close)
		cl := gatewayClient()
		p := &AIProvider{Kind: "openai", BaseURL: srv.URL, apiKey: "k"}
		_, _, err := cl.Complete(t.Context(), p, "review", "s", "p", map[string]any{"type": "object"})
		if got := classifyModelError(err); got != "no_model_at_bar" {
			t.Fatalf("classifyModelError = %q (err=%v), want no_model_at_bar", got, err)
		}
	})
}

// TestReviewRunBusyWaitDoesNotBurnAttempts proves WP-2137 and WP-2159:
// (1) a gateway Retry-After > botRetryAfter requeues the bot run without
// consuming attempts and holds the review gate and reviewGoing past
// ReviewWaitMinutes, (2) short Retry-After values floor not_before at
// now + botRetryAfter so runs never hot-loop, and (3) once elapsed time nears
// botBusyWaitMax (6h), a 1h busy wait is clamped at CreatedAt + botBusyWaitMax
// and persistently busy runs fail cleanly once botBusyWaitMax has elapsed.
func TestReviewRunBusyWaitDoesNotBurnAttempts(t *testing.T) {
	clearModelLists(t)
	pe := newShipEnv(t, "forgejo")
	pe.gate("P2")
	pe.policy(MergePolicyInput{AutoMerge: ptr(false), ReviewWaitMinutes: ptr(30), QuietMinutes: ptr(0)})

	var mu sync.Mutex
	busy := true
	retryHeader := "3000" // 50 minutes
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "review", "free": true}, {"id": "free", "free": true}}})
		case "/v1/key":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k", "policy": map[string]any{"limits": map[string]any{"rpd": 20000}}, "usage": map[string]any{"day_requests": 100}})
		case "/v1/chat/completions":
			mu.Lock()
			isBusy, rh := busy, retryHeader
			mu.Unlock()
			if isBusy {
				w.Header().Set("Retry-After", rh)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"all 12 candidate models cooling down","type":"api_error","code":"unavailable"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"model\":\"gw-review\",\"choices\":[{\"delta\":{\"content\":\"{\\\"findings\\\":[]}\"}}]}\n\ndata: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pe.s.gatewayID(pe.ctx), "review", []ChainModel{{ProviderID: pe.s.gatewayID(pe.ctx), Model: "free"}}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "verify_review", 0, "", nil); err != nil {
		t.Fatal(err)
	}

	start := pe.clockNow()
	pe.pullHook("opened", ForgePR{Number: 42, Title: "Fix", Author: "sam", HeadRef: "fix", HeadSHA: "aaaaaaa1111", State: "open"})
	done := pe.drain()
	if len(done) != 1 || done[0].Status != "queued" {
		t.Fatalf("after 50m Retry-After: %+v", done)
	}
	if done[0].Attempts != 0 {
		t.Fatalf("busy wait burned an attempt: attempts = %d, want 0", done[0].Attempts)
	}
	wantAt := start.Add(50 * time.Minute)
	if gotAt := time.UnixMilli(done[0].notBefore); gotAt.Before(wantAt) {
		t.Fatalf("not_before = %v, want at or after %v (50m Retry-After)", gotAt, wantAt)
	}

	// Advancing past ReviewWaitMinutes (30m) must NOT wake early AND must keep
	// both computeGate (GatePending) and reviewGoing (true) holding the PR.
	for _, mins := range []time.Duration{10, 20, 31} {
		pe.setClock(start.Add(mins * time.Minute))
		if ran := pe.drain(); len(ran) != 0 {
			t.Fatalf("ran early at +%v: %+v", mins*time.Minute, ran)
		}
	}
	pr42 := pe.pr(42)
	if state, note, _, _, err := pe.s.computeGate(pe.ctx, pr42, "high"); err != nil || state != GatePending {
		t.Fatalf("busy-waiting review past ReviewWaitMinutes: gate = %q %q (err=%v), want pending", state, note, err)
	}
	if going, why := pe.s.reviewGoing(pe.ctx, pr42); !going {
		t.Fatalf("reviewGoing past ReviewWaitMinutes while busy-waiting = false (%q), want true", why)
	}

	// Once past Retry-After + jitter and gateway recovers, the review succeeds.
	mu.Lock()
	busy = false
	mu.Unlock()
	pe.setClock(wantAt.Add(15 * time.Minute))
	done = pe.drain()
	if len(done) != 1 || done[0].Status != "done" {
		t.Fatalf("after Retry-After recovery: %+v", done)
	}

	// Short Retry-After (5s) floors not_before at now + botRetryAfter (10m)
	// so runs cannot hot-loop.
	mu.Lock()
	busy = true
	retryHeader = "5"
	mu.Unlock()
	shortStart := pe.clockNow()
	pe.pullHook("opened", ForgePR{Number: 43, Title: "Short retry", Author: "sam", HeadRef: "short", HeadSHA: "bbbbbbb2222", State: "open"})
	shortDone := pe.drain()
	if len(shortDone) != 1 || shortDone[0].Status != "queued" || shortDone[0].Attempts != 0 {
		t.Fatalf("short Retry-After defer: %+v", shortDone)
	}
	if gotAt := time.UnixMilli(shortDone[0].notBefore); gotAt.Before(shortStart.Add(botRetryAfter)) {
		t.Fatalf("short Retry-After not_before = %v, want floored at >= %v", gotAt, shortStart.Add(botRetryAfter))
	}

	// Near CreatedAt + botBusyWaitMax (5h30m elapsed), a 1h Retry-After would
	// push not_before to 6h30m, so carryOut clamps it at CreatedAt + botBusyWaitMax
	// (6h) and then fails cleanly once botBusyWaitMax has elapsed.
	mu.Lock()
	retryHeader = "3600" // 1h; at +5h30m elapsed, now+1h = 6h30m > botBusyWaitMax (6h)
	mu.Unlock()
	pe.setClock(shortStart.Add(botBusyWaitMax - 30*time.Minute))
	clampedDone := pe.drain()
	if len(clampedDone) != 1 || clampedDone[0].Status != "queued" {
		t.Fatalf("clamped defer: %+v", clampedDone)
	}
	wantClamp := shortStart.Add(botBusyWaitMax)
	if gotAt := time.UnixMilli(clampedDone[0].notBefore); !gotAt.Equal(wantClamp) {
		t.Fatalf("near-limit Retry-After not_before = %v, want clamped exactly to %v", gotAt, wantClamp)
	}
	pe.setClock(shortStart.Add(botBusyWaitMax + time.Second))
	var finalRun *BotRun
	for range botMaxAttempts {
		if d := pe.drain(); len(d) == 1 {
			finalRun = d[0]
			if finalRun.Status == "queued" && strings.Contains(finalRun.Error, "not retrying") {
				t.Fatalf("queued retry error = %q, must not say 'not retrying' while requeued", finalRun.Error)
			}
		}
		pe.setClock(pe.clockNow().Add(botRetryAfter + time.Second))
	}
	if finalRun == nil || finalRun.Status != "failed" {
		t.Fatalf("after botBusyWaitMax a permanently busy run should fail, got %+v", finalRun)
	}
	if !strings.HasPrefix(finalRun.Error, providersDownText) {
		t.Fatalf("permanently busy run error = %q, want prefix %q so reviews-down streak counts it", finalRun.Error, providersDownText)
	}
	if strings.Contains(finalRun.Error, "asked again at") || strings.Contains(finalRun.Error, "retrying at") {
		t.Fatalf("permanently failed run error = %q, must not promise another retry", finalRun.Error)
	}
}

// TestReviewPRFallsBackToLocalConfinedRunnerWhenGatewayFails proves WP-2137:
// (1) when OpenLLMs fails on the seeded "Review pull requests" automation,
// Waypoint fails over to an online confined claude/sonnet runner and delivers
// inline PR review comments, (2) if claude fails, it falls through to an online
// confined opencode runner, and (3) D14 security boundaries hold: fork PRs,
// PR-body author spoofing, agent-authored rules, and rules saved by another
// owner never queue fallback jobs on an unintended person's runner.
func TestReviewPRFallsBackToLocalConfinedRunnerWhenGatewayFails(t *testing.T) {
	clearModelLists(t)
	oldPoll := runnerPollEvery
	runnerPollEvery = 5 * time.Millisecond
	t.Cleanup(func() { runnerPollEvery = oldPoll })

	pe := newPREnv(t, "forgejo")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "review", "free": true}, {"id": "free", "free": true}}})
		case "/v1/key":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k", "policy": map[string]any{"limits": map[string]any{"rpd": 20000}}, "usage": map[string]any{"day_requests": 100}})
		default:
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"all 12 candidate models cooling down","type":"api_error","code":"unavailable"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pe.s.gatewayID(pe.ctx), "review", []ChainModel{{ProviderID: pe.s.gatewayID(pe.ctx), Model: "free"}}); err != nil {
		t.Fatal(err)
	}

	// Register an online confined runner with both claude and opencode for admin.
	box, err := pe.s.RegisterRunner(pe.ctx, pe.admin, RunnerRegistration{
		Name:     "local-runner",
		CLIs:     []RunnerCLI{{Name: "claude"}, {Name: "opencode"}},
		Features: []string{FeatureConfine},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Helper to handle queued runner jobs in a background goroutine without
	// calling t.Fatal off the main test goroutine.
	handleJobs := func(handler func(*RunnerClaim) RunnerFinish) (stop func() []*RunnerClaim) {
		done := make(chan struct{})
		claimsCh := make(chan []*RunnerClaim, 1)
		go func() {
			var claims []*RunnerClaim
			defer func() { claimsCh <- claims }()
			for {
				select {
				case <-done:
					return
				default:
				}
				zero := 0.0
				w, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{Runner: box.ID, Wait: &zero})
				if err == nil && w != nil && w.Job != nil {
					claims = append(claims, w.Job)
					fin := handler(w.Job)
					_, _ = pe.s.FinishRunnerJob(pe.ctx, pe.admin, w.Job.ID, fin)
					continue
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		return func() []*RunnerClaim {
			close(done)
			return <-claimsCh
		}
	}

	// 1. Failover to claude/sonnet delivers an inline PR review comment.
	resJSON, _ := json.Marshal(map[string]any{
		"structured": map[string]any{
			"findings": []any{
				map[string]any{
					"file":       "app/login.go",
					"line":       11,
					"severity":   "high",
					"claim":      "The nil check is inverted, returning errNoUser when user is non-nil.",
					"suggestion": "Change `user != nil` back to `user == nil`.",
				},
			},
		},
	})
	stop := handleJobs(func(c *RunnerClaim) RunnerFinish {
		return RunnerFinish{State: "done", Result: resJSON}
	})
	pe.pullHook("opened", ForgePR{
		Number:   55,
		Title:    "Refactor handler",
		Author:   pe.admin.User.Username,
		HeadRef:  "refactor",
		HeadRepo: "me/app",
		HeadSHA:  "aaaaaaa1111",
		State:    "open",
	})
	done := pe.drain()
	claims := stop()
	if len(done) != 1 || done[0].Status != "done" {
		t.Fatalf("fallback review run = %+v, want status=done", done)
	}
	if len(claims) != 1 {
		t.Fatalf("expected 1 fallback runner job, got %d", len(claims))
	}
	var aj AgentJob
	if err := json.Unmarshal(claims[0].Input, &aj); err != nil {
		t.Fatal(err)
	}
	if claims[0].Kind != JobReview || aj.CLI != "claude" || aj.Model != "sonnet" || !aj.ReadOnly || aj.Permission != AgentRead {
		t.Fatalf("fallback job = %v %+v", claims[0].Kind, aj)
	}
	reviews := pe.fg.reviewsOn(pe.f, "me/app", 55)
	if len(reviews) != 1 || !strings.Contains(reviews[0], "claude sonnet (runner)") {
		t.Fatalf("expected 1 PR review crediting claude sonnet (runner), got %+v", reviews)
	}
	if len(pe.fg.lines) != 1 || len(pe.fg.lines[0]) != 1 || pe.fg.lines[0][0].Path != "app/login.go" || pe.fg.lines[0][0].Line != 11 {
		t.Fatalf("expected 1 inline comment on app/login.go:11, got %+v", pe.fg.lines)
	}

	// 2. Multi-candidate failover: if claude/sonnet fails, falls through to opencode.
	stop2 := handleJobs(func(c *RunnerClaim) RunnerFinish {
		var in AgentJob
		_ = json.Unmarshal(c.Input, &in)
		if in.CLI == "claude" {
			return RunnerFinish{State: "failed", Error: "claude rate limited"}
		}
		empty, _ := json.Marshal(map[string]any{"structured": map[string]any{"findings": []any{}}})
		return RunnerFinish{State: "done", Result: empty}
	})
	pe.pullHook("opened", ForgePR{
		Number:   58,
		Title:    "Second candidate",
		Author:   pe.admin.User.Username,
		HeadRef:  "second",
		HeadRepo: "me/app",
		HeadSHA:  "ddddddd4444",
		State:    "open",
	})
	done2 := pe.drain()
	claims2 := stop2()
	if len(done2) != 1 || done2[0].Status != "done" {
		t.Fatalf("opencode fallback run = %+v, want status=done", done2)
	}
	if len(claims2) != 2 {
		t.Fatalf("expected 2 fallback runner jobs (claude then opencode), got %d", len(claims2))
	}
	var secondJob AgentJob
	_ = json.Unmarshal(claims2[1].Input, &secondJob)
	if secondJob.CLI != "opencode" {
		t.Fatalf("second candidate CLI = %q, want opencode", secondJob.CLI)
	}

	// 3. Fork PR must still be refused by the runner gate (never sent to local runner).
	pe.pullHook("opened", ForgePR{
		Number:   56,
		Title:    "Fork PR",
		Author:   pe.admin.User.Username,
		HeadRef:  "fork-branch",
		HeadRepo: "stranger/app",
		HeadSHA:  "bbbbbbb2222",
		State:    "open",
	})
	forkDone := pe.drain()
	if len(forkDone) != 1 || forkDone[0].Status != "queued" {
		t.Fatalf("fork PR should stay queued waiting for gateway (never sent to runner), got %+v", forkDone)
	}
	if w := pe.poll(pe.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("fork PR must never queue a runner job, got %+v", w.Job)
	}

	// 4. D14: PR body spoofing another user's username must NEVER choose that
	// user's runner (only forge-reported fp.Author counts).
	eve := pe.user("eve", false)
	if err := pe.s.SetMember(pe.ctx, pe.admin, pe.p.Key, "eve", "editor"); err != nil {
		t.Fatal(err)
	}
	pe.forgePeople(pe.f, pe.admin.User.Username, eve.User.Username)
	gh := pe.forge("github", "https://github.example.com", false)
	pe.forgePeople(gh, pe.admin.User.Username)
	pe.pullHook("opened", ForgePR{
		Number:   59,
		Title:    "Spoofed body PR",
		Body:     "_Opened on GitHub by **" + pe.admin.User.Username + "** as #59._",
		Author:   eve.User.Username,
		HeadRef:  "spoof",
		HeadRepo: "me/app",
		HeadSHA:  "eeeeeee5555",
		State:    "open",
	})
	spoofDone := pe.drain()
	if len(spoofDone) != 1 || spoofDone[0].Status != "queued" {
		t.Fatalf("spoofed PR authored by eve (no runner) must stay queued, got %+v", spoofDone)
	}
	if w := pe.poll(pe.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("admin's runner must never take eve's PR via spoofed pr.Author, got %+v", w.Job)
	}

	// 5. D14: Agent-authored rule (saved_by NULL, rule_agent != '') must NEVER
	// fail over to any person's runner.
	autos, err := pe.s.ListAutomations(pe.ctx, pe.admin, pe.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var reviewAuto *Automation
	for _, a := range autos {
		if a.Name == "Review pull requests" {
			reviewAuto = a
			break
		}
	}
	if reviewAuto == nil {
		t.Fatal("expected seeded Review pull requests automation")
	}
	if _, err := pe.s.db.W.Exec(`UPDATE automations SET saved_by = NULL, rule_agent = 'claude' WHERE id = ?`, reviewAuto.ID); err != nil {
		t.Fatal(err)
	}
	pe.pullHook("opened", ForgePR{
		Number:   60,
		Title:    "Agent rule PR",
		Author:   pe.admin.User.Username,
		HeadRef:  "agent-rule",
		HeadRepo: "me/app",
		HeadSHA:  "fffffff6666",
		State:    "open",
	})
	agentRuleDone := pe.drain()
	if len(agentRuleDone) != 1 || agentRuleDone[0].Status != "queued" {
		t.Fatalf("agent-authored rule must never fail over to admin's runner, got %+v", agentRuleDone)
	}
	if w := pe.poll(pe.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("agent-authored rule must never queue a runner job, got %+v", w.Job)
	}

	// 6. Explicit automation owner isolation: a review rule saved by bob (who
	// has no runner) must never fall back to admin's runner.
	bob := pe.user("bob", false)
	if err := pe.s.SetMember(pe.ctx, pe.admin, pe.p.Key, "bob", "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := pe.s.UpdateAutomation(pe.ctx, bob, reviewAuto.ID, AutomationInput{Name: ptr("Bob's review rule")}); err != nil {
		t.Fatal(err)
	}
	pe.pullHook("opened", ForgePR{
		Number:   57,
		Title:    "Owned rule PR",
		Author:   pe.admin.User.Username,
		HeadRef:  "owned",
		HeadRepo: "me/app",
		HeadSHA:  "ccccccc3333",
		State:    "open",
	})
	ownedDone := pe.drain()
	if len(ownedDone) != 1 || ownedDone[0].Status != "queued" {
		t.Fatalf("rule saved by bob should not fail over to admin's runner, got %+v", ownedDone)
	}
	if w := pe.poll(pe.admin, box, RunnerPoll{}); w.Job != nil {
		t.Fatalf("admin's runner must never take a fallback job for bob's rule, got %+v", w.Job)
	}
}

// TestLongGatewayBusyWaitIsCappedAtMaxBusyWait proves WP-2159:
// (1) a 503 no_model_at_bar with a 5h+ Retry-After (as OpenLLMs sends when
// persisted escalated cooldowns cover every review candidate) is capped at 1h
// rather than parking asks and bot_runs blindly for 5+ hours, so recovery
// succeeds on the next hourly probe, and (2) surplus refusals with multi-hour
// Retry-After are bounded the same way.
func TestLongGatewayBusyWaitIsCappedAtMaxBusyWait(t *testing.T) {
	clearModelLists(t)
	pe := newShipEnv(t, "forgejo")
	pe.gate("P2")
	pe.policy(MergePolicyInput{AutoMerge: ptr(false), ReviewWaitMinutes: ptr(30), QuietMinutes: ptr(0)})

	var mu sync.Mutex
	busy := true
	code := "no_model_at_bar"
	reqs := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "review", "free": true}, {"id": "free", "free": true}, {"id": "prep", "free": true}}})
		case "/v1/key":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k", "policy": map[string]any{"limits": map[string]any{"rpd": 20000}}, "usage": map[string]any{"day_requests": 100}})
		case "/v1/chat/completions":
			mu.Lock()
			reqs++
			isBusy, errCode := busy, code
			mu.Unlock()
			if isBusy {
				w.Header().Set("Retry-After", "19015") // 5h16m55s (18:32Z -> 23:49Z)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"message":"nothing at the quality bar (weakest=deepseek-v4.1-flash) could answer; all 12 candidate models failed (0 tried, 12 skipped while cooling down or at a limit)","type":"api_error","code":"` + errCode + `"}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"model\":\"gw-review\",\"choices\":[{\"delta\":{\"content\":\"{\\\"findings\\\":[]}\"}}]}\n\ndata: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pe.s.gatewayID(pe.ctx), "review", []ChainModel{{ProviderID: pe.s.gatewayID(pe.ctx), Model: "free"}}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "verify_review", 0, "", nil); err != nil {
		t.Fatal(err)
	}

	start := pe.clockNow()
	pe.pullHook("opened", ForgePR{Number: 71, Title: "Long 503 cap", Author: "sam", HeadRef: "cap", HeadSHA: "aaaaaaa1111", State: "open"})
	done := pe.drain()
	if len(done) != 1 || done[0].Status != "queued" || done[0].Attempts != 0 {
		t.Fatalf("after 5h+ 503: %+v", done)
	}
	maxExpected := start.Add(time.Hour + 10*time.Minute) // 1h busy cap + <=9.5m jitter
	if gotAt := time.UnixMilli(done[0].notBefore); gotAt.After(maxExpected) {
		t.Fatalf("not_before = %v (wait %v), want capped near 1h (<= %v), not 5h+", gotAt, gotAt.Sub(start), maxExpected)
	}

	// Gateway recovers well before 5h17m (after 1h15m); the review must wake and succeed.
	mu.Lock()
	busy = false
	mu.Unlock()
	pe.setClock(start.Add(75 * time.Minute))
	done = pe.drain()
	if len(done) != 1 || done[0].Status != "done" {
		t.Fatalf("after 1h busy-wait cap elapsed and gateway recovered: %+v", done)
	}

	// no_model_at_bar under surplus is about that request's bar and excludes:
	// its own wait is capped at 1h, and other surplus work isn't held.
	mu.Lock()
	busy = true
	mu.Unlock()
	surplusAsk := func() *aiWaitError {
		t.Helper()
		var out map[string]any
		chain := []ChainModel{{ProviderID: pe.s.gatewayID(pe.ctx), Model: "prep"}}
		_, _, err := pe.s.runChain(withGatewayRouting(aiContext(pe.ctx, "prep"), surplusRouting("prep-")), chain, "s", "p", map[string]any{"type": "object"}, &out, time.Minute)
		var wait *aiWaitError
		if !errors.As(err, &wait) {
			t.Fatalf("surplus ask = %v, want aiWaitError", err)
		}
		if got := wait.until.Sub(pe.clockNow()); got > time.Hour {
			t.Fatalf("surplus %s wait = %v, want <= 1h", wait.why, got)
		}
		return wait
	}
	if wait := surplusAsk(); wait.why != "busy" {
		t.Fatalf("surplus no_model_at_bar wait = %q, want busy", wait.why)
	}
	if w := pe.s.askParked(pe.s.gatewayID(pe.ctx), "", prioritySurplus); w != nil {
		t.Fatalf("no_model_at_bar held all surplus work: %+v", w)
	}

	// A surplus refusal with a 5h+ Retry-After holds surplus work, also capped
	// at 1h.
	mu.Lock()
	code = "no_surplus"
	mu.Unlock()
	pe.setClock(pe.clockNow().Add(2 * time.Hour)) // past the wait above
	if wait := surplusAsk(); wait.why != "surplus" {
		t.Fatalf("surplus refusal wait = %q, want surplus", wait.why)
	}
	if w := pe.s.askParked(pe.s.gatewayID(pe.ctx), "", prioritySurplus); w == nil || w.until.Sub(pe.clockNow()) > time.Hour {
		t.Fatalf("surplus refusal hold = %+v, want held <= 1h", w)
	}

	// Non-quota 429 at exact maxGatewayWait (24h) is capped at 1h; 24h+1s is
	// treated as a fault (parks nothing).
	pid := pe.s.gatewayID(pe.ctx)
	if w := pe.s.noteWait(pe.ctx, pid, "rate-429-exact", &llmError{
		status:     http.StatusTooManyRequests,
		body:       `{"error":{"message":"slow down","type":"rate_limit_error","code":"rate_limit"}}`,
		retryAfter: maxGatewayWait,
	}); w == nil || w.why != "busy" || w.until.Sub(pe.clockNow()) != maxBusyWait {
		t.Fatalf("non-quota 429 at 24h boundary = %+v, want 1h busy wait", w)
	}
	if w := pe.s.noteWait(pe.ctx, pid, "rate-429-over", &llmError{
		status:     http.StatusTooManyRequests,
		body:       `{"error":{"message":"slow down","type":"rate_limit_error","code":"rate_limit"}}`,
		retryAfter: maxGatewayWait + time.Second,
	}); w != nil {
		t.Fatalf("non-quota 429 at 24h+1s = %+v, want nil (fault)", w)
	}
}

// TestDecisionModelBusyWaitDoesNotBlockSurplusChatWork proves WP-2159:
// when jev-latest (/v1/systemone) returns a long Retry-After (e.g. 15.5h),
// its wait is capped at 1h and never blocks surplus chat work (surplusAllowed)
// while chat models are healthy; a normal chat busy wait still holds surplus.
func TestDecisionModelBusyWaitDoesNotBlockSurplusChatWork(t *testing.T) {
	clearModelLists(t)
	e, g := newBudgetEnv(t)
	g.set(func(g *budgetGateway) {
		g.busy = "55800" // 15h30m
		g.jevBusy = true
	})

	start := e.clockNow()
	_, _, err := e.s.decide(e.ctx, "task_safety", "{}", map[string]jevQuestion{"q": {Type: "noul"}})
	var wait *aiWaitError
	if !errors.As(err, &wait) || wait.why != "busy" {
		t.Fatalf("decide with 15.5h Retry-After = %v, want busy wait", err)
	}
	if got := wait.until.Sub(start); got > time.Hour {
		t.Fatalf("jev-latest busy wait = %v, want capped at <= 1h", got)
	}
	if !e.s.surplusAllowed(e.ctx) {
		t.Fatal("surplusAllowed = false when only decision model (jev-latest) is waiting; chat capacity is healthy")
	}
	// Once a normal chat ask hits a busy 503, surplusAllowed must turn false.
	out := estimateAnswer()
	if _, err := e.s.runAI(e.ctx, "estimate", estimateSystem, "x", estimateSchema, &out); !errors.As(err, &wait) {
		t.Fatalf("chat ask with 503 = %v, want busy wait", err)
	}
	if e.s.surplusAllowed(e.ctx) {
		t.Fatal("surplusAllowed = true while a normal chat ask is waiting; want false")
	}
}

// TestReviewFallbackSkipsDrainingRunnersAndRecoversAfterDrain proves WP-2159:
// (1) when all eligible local confined runners are draining (taking no new
// jobs), review failover does not enqueue doomed runner jobs that block workers
// for 15-30m; instead it defers the bot run for ~botRetryAfter (10m) even when
// the gateway returned a multi-hour 503, (2) once the runner finishes draining,
// the deferred run immediately fails over without re-hitting the parked gateway
// and delivers the inline PR review, and (3) if one runner is draining while
// another matching runner is ready, failover immediately uses the ready runner.
func TestReviewFallbackSkipsDrainingRunnersAndRecoversAfterDrain(t *testing.T) {
	clearModelLists(t)
	oldPoll := runnerPollEvery
	runnerPollEvery = 5 * time.Millisecond
	t.Cleanup(func() { runnerPollEvery = oldPoll })

	pe := newPREnv(t, "forgejo")
	var mu sync.Mutex
	gwReqs := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "review", "free": true}, {"id": "free", "free": true}}})
		case "/v1/key":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k", "policy": map[string]any{"limits": map[string]any{"rpd": 20000}}, "usage": map[string]any{"day_requests": 100}})
		default:
			mu.Lock()
			gwReqs++
			mu.Unlock()
			w.Header().Set("Retry-After", "19015")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"nothing at the quality bar","type":"api_error","code":"no_model_at_bar"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pe.s.gatewayID(pe.ctx), "review", []ChainModel{{ProviderID: pe.s.gatewayID(pe.ctx), Model: "free"}}); err != nil {
		t.Fatal(err)
	}

	box1, err := pe.s.RegisterRunner(pe.ctx, pe.admin, RunnerRegistration{
		Name:     "draining-box",
		CLIs:     []RunnerCLI{{Name: "claude"}, {Name: "opencode"}},
		Features: []string{FeatureConfine},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Mark box1 draining via real RunnerPoll heartbeat.
	if _, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{
		Runner:   box1.ID,
		Free:     ptr(0),
		Wait:     ptr(0.0),
		Capacity: &RunnerCapacity{Level: "calm", DrainingFor: "v0.166.2"},
	}); err != nil {
		t.Fatal(err)
	}

	start := pe.clockNow()
	pe.pullHook("opened", ForgePR{
		Number:   81,
		Title:    "Drain deferral",
		Author:   pe.admin.User.Username,
		HeadRef:  "drain",
		HeadRepo: "me/app",
		HeadSHA:  "aaaaaaa1111",
		State:    "open",
	})
	done := pe.drain()
	if len(done) != 1 || done[0].Status != "queued" || done[0].Attempts != 0 {
		t.Fatalf("while runner is draining: %+v, want queued with attempts=0", done)
	}
	var jobCount int
	if err := pe.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source = 'bot_run' AND source_id = ?`, done[0].ID).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if jobCount != 0 {
		t.Fatalf("enqueued %d runner_jobs on a draining runner, want 0", jobCount)
	}
	if gotAt := time.UnixMilli(done[0].notBefore); gotAt.After(start.Add(botRetryAfter + 10*time.Minute)) {
		t.Fatalf("draining runner deferral not_before = %v (+%v), want ~botRetryAfter (10m + jitter)", gotAt, gotAt.Sub(start))
	}
	if !strings.Contains(done[0].Error, "draining") {
		t.Fatalf("draining deferral error = %q, want draining reason (not generic gateway cool-down)", done[0].Error)
	}
	mu.Lock()
	reqsBeforeWake := gwReqs
	mu.Unlock()

	// box1 finishes draining and comes back online; advance past botRetryAfter + jitter
	// (still inside the gateway's 1h busy park) and let box1 take the review job.
	pe.setClock(start.Add(botRetryAfter + 10*time.Minute))
	if _, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{
		Runner:   box1.ID,
		Free:     ptr(1),
		Wait:     ptr(0.0),
		Capacity: &RunnerCapacity{Level: "calm"},
	}); err != nil {
		t.Fatal(err)
	}
	resJSON, _ := json.Marshal(map[string]any{
		"structured": map[string]any{
			"findings": []any{
				map[string]any{
					"file":       "app/login.go",
					"line":       11,
					"severity":   "high",
					"claim":      "The nil check is inverted.",
					"suggestion": "Check user == nil.",
				},
			},
		},
	})
	stop := make(chan struct{})
	claimsCh := make(chan []*RunnerClaim, 1)
	go func() {
		var claims []*RunnerClaim
		defer func() { claimsCh <- claims }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			w, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{
				Runner:   box1.ID,
				Wait:     ptr(0.0),
				Capacity: &RunnerCapacity{Level: "calm"},
			})
			if err == nil && w != nil && w.Job != nil {
				claims = append(claims, w.Job)
				_, _ = pe.s.FinishRunnerJob(pe.ctx, pe.admin, w.Job.ID, RunnerFinish{State: "done", Result: resJSON})
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	done = pe.drain()
	close(stop)
	claims := <-claimsCh
	if len(done) != 1 || done[0].Status != "done" {
		t.Fatalf("after runner stopped draining: %+v, want done", done)
	}
	if len(claims) != 1 {
		t.Fatalf("expected 1 runner claim after drain ended, got %d", len(claims))
	}
	mu.Lock()
	reqsAfterWake := gwReqs
	mu.Unlock()
	if reqsAfterWake != reqsBeforeWake {
		t.Fatalf("gateway was re-hit during its 1h park: %d -> %d requests", reqsBeforeWake, reqsAfterWake)
	}
	if reviews := pe.fg.reviewsOn(pe.f, "me/app", 81); len(reviews) != 1 || !strings.Contains(reviews[0], "claude sonnet (runner)") {
		t.Fatalf("expected inline review from claude sonnet (runner), got %+v", reviews)
	}

	// Partial drain: box1 draining (claude+opencode), box2 ready (claude only)
	// -> immediately fails over to box2 on claude without waiting on box1.
	if _, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{
		Runner:   box1.ID,
		Free:     ptr(0),
		Wait:     ptr(0.0),
		Capacity: &RunnerCapacity{Level: "calm", DrainingFor: "v0.166.3"},
	}); err != nil {
		t.Fatal(err)
	}
	box2, err := pe.s.RegisterRunner(pe.ctx, pe.admin, RunnerRegistration{
		Name:     "ready-box",
		CLIs:     []RunnerCLI{{Name: "claude"}},
		Features: []string{FeatureConfine},
	})
	if err != nil {
		t.Fatal(err)
	}
	stop2 := make(chan struct{})
	claims2Ch := make(chan []*RunnerClaim, 1)
	go func() {
		var claims []*RunnerClaim
		defer func() { claims2Ch <- claims }()
		for {
			select {
			case <-stop2:
				return
			default:
			}
			w, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{Runner: box2.ID, Wait: ptr(0.0)})
			if err == nil && w != nil && w.Job != nil {
				claims = append(claims, w.Job)
				empty, _ := json.Marshal(map[string]any{"structured": map[string]any{"findings": []any{}}})
				_, _ = pe.s.FinishRunnerJob(pe.ctx, pe.admin, w.Job.ID, RunnerFinish{State: "done", Result: empty})
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	pe.pullHook("opened", ForgePR{
		Number:   82,
		Title:    "Partial drain",
		Author:   pe.admin.User.Username,
		HeadRef:  "partial",
		HeadRepo: "me/app",
		HeadSHA:  "bbbbbbb2222",
		State:    "open",
	})
	done2 := pe.drain()
	close(stop2)
	claims2 := <-claims2Ch
	if len(done2) != 1 || done2[0].Status != "done" || len(claims2) != 1 {
		t.Fatalf("partial drain failover: done=%+v claims=%d, want done with 1 claim on ready-box", done2, len(claims2))
	}

	// Negative branch: on a run older than botBusyWaitMax (6h) with a daily-quota
	// wait and a draining runner, the quota wait is preserved unchanged (parks to
	// reset, never rewritten to draining/busy).
	if err := pe.s.DeleteRunner(pe.ctx, pe.admin, box2.ID); err != nil {
		t.Fatal(err)
	}
	pe.pullHook("opened", ForgePR{
		Number:   83,
		Title:    "Old run quota wait with draining runner",
		Author:   pe.admin.User.Username,
		HeadRef:  "old-quota",
		HeadRepo: "me/app",
		HeadSHA:  "ccccccc3333",
		State:    "open",
	})
	pe.setClock(pe.clockNow().Add(botBusyWaitMax + time.Minute))
	if _, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{
		Runner:   box1.ID,
		Free:     ptr(0),
		Wait:     ptr(0.0),
		Capacity: &RunnerCapacity{Level: "calm", DrainingFor: "v0.166.3"},
	}); err != nil {
		t.Fatal(err)
	}
	pe.s.parkAI(pe.s.gatewayID(pe.ctx), nextUTCMidnight(pe.clockNow()))
	quotaDone := pe.drain()
	if len(quotaDone) != 1 || quotaDone[0].Status != "queued" {
		t.Fatalf("old run quota wait with draining runner = %+v, want queued", quotaDone)
	}
	if !strings.HasPrefix(quotaDone[0].Error, dailyLimitWaitText) {
		t.Fatalf("old run quota error = %q, want daily-quota wait preserved (%q)", quotaDone[0].Error, dailyLimitWaitText)
	}

	// A young run keeps its quota wait too: the draining deferral is for busy
	// waits only, so the cause stays visible and the run sleeps to the reset.
	pe.pullHook("opened", ForgePR{
		Number:   84,
		Title:    "Young run quota wait with draining runner",
		Author:   pe.admin.User.Username,
		HeadRef:  "young-quota",
		HeadRepo: "me/app",
		HeadSHA:  "ddddddd4444",
		State:    "open",
	})
	if _, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{
		Runner:   box1.ID,
		Free:     ptr(0),
		Wait:     ptr(0.0),
		Capacity: &RunnerCapacity{Level: "calm", DrainingFor: "v0.166.3"},
	}); err != nil {
		t.Fatal(err)
	}
	pe.s.parkAI(pe.s.gatewayID(pe.ctx), nextUTCMidnight(pe.clockNow()))
	youngDone := pe.drain()
	if len(youngDone) == 0 || youngDone[len(youngDone)-1].Status != "queued" ||
		!strings.HasPrefix(youngDone[len(youngDone)-1].Error, dailyLimitWaitText) {
		t.Fatalf("young run quota wait with draining runner = %+v, want daily-quota wait preserved", youngDone)
	}
}

// TestReplyFallbackSkipsDrainingRunners proves WP-2159 (Audit #2655.6):
// when all eligible local confined runners are draining, replyRun defers with
// why="draining" without enqueueing a doomed runner job.
func TestReplyFallbackSkipsDrainingRunners(t *testing.T) {
	clearModelLists(t)
	se := newShipEnv(t, "github")
	se.gate("P2")
	pr5 := ForgePR{
		Number:   5,
		Title:    "Reply drain",
		Author:   se.admin.User.Username,
		HeadRef:  "reply-drain",
		HeadRepo: "me/app",
		HeadSHA:  "aaaaaaa1111",
		State:    "open",
	}
	se.pullHook("opened", pr5)
	se.drain()
	fs := se.findings(5)
	if len(fs) == 0 {
		t.Fatal("expected initial review finding to reply to")
	}
	se.sg.reply(0, se.admin.User.Username, "Is this nil check still needed?")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "review", "free": true}, {"id": "free", "free": true}}})
		case "/v1/key":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k", "policy": map[string]any{"limits": map[string]any{"rpd": 20000}}, "usage": map[string]any{"day_requests": 100}})
		default:
			w.Header().Set("Retry-After", "19015")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"nothing at the quality bar","type":"api_error","code":"no_model_at_bar"}}`))
		}
	}))
	t.Cleanup(srv.Close)

	se.s.LLM = gatewayClient()
	if err := se.s.EnsureLLMGateway(se.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := se.s.gatewayID(se.ctx)
	chain := []ChainModel{{ProviderID: pid, Model: "review"}, {ProviderID: pid, Model: "free"}}

	box, err := se.s.RegisterRunner(se.ctx, se.admin, RunnerRegistration{
		Name:     "draining-reply-box",
		CLIs:     []RunnerCLI{{Name: "claude"}, {Name: "opencode"}},
		Features: []string{FeatureConfine},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := se.s.RunnerPoll(se.ctx, se.admin, RunnerPoll{
		Runner:   box.ID,
		Free:     ptr(0),
		Wait:     ptr(0.0),
		Capacity: &RunnerCapacity{Level: "calm", DrainingFor: "v0.166.2"},
	}); err != nil {
		t.Fatal(err)
	}

	// Ensure automation exists and is system-seeded so localReviewFallback picks admin's runner.
	autos, err := se.s.ListAutomations(se.ctx, se.admin, se.p.Key)
	if err != nil {
		t.Fatal(err)
	}
	var autoID *int64
	for _, a := range autos {
		if a.Name == "Review pull requests" {
			id := a.ID
			autoID = &id
			break
		}
	}
	opts, _ := json.Marshal(reviewOptions{FindingID: fs[0].ID, Models: chain})
	rrun := &BotRun{
		ID:           9001,
		ProjectID:    se.p.ID,
		AutomationID: autoID,
		PR:           se.pr(5),
		Kind:         "reply",
		HeadSHA:      pr5.HeadSHA,
		CreatedAt:    se.clockNow(),
		options:      string(opts),
	}
	_, rerr := se.s.replyRun(se.ctx, rrun)
	var rwait *aiWaitError
	if !errors.As(rerr, &rwait) || rwait.why != "draining" {
		t.Fatalf("replyRun with draining runner = %v, want draining aiWaitError", rerr)
	}
	if got := rwait.until.Sub(se.clockNow()); got != botRetryAfter {
		t.Fatalf("replyRun draining wait = %v, want %v", got, botRetryAfter)
	}
	var replyJobs int
	if err := se.s.db.R.QueryRow(`SELECT count(*) FROM runner_jobs WHERE source = 'bot_run' AND source_id = ?`, rrun.ID).Scan(&replyJobs); err != nil {
		t.Fatal(err)
	}
	if replyJobs != 0 {
		t.Fatalf("replyRun enqueued %d runner_jobs on a draining runner, want 0", replyJobs)
	}
}

// WP-2415: a runner draining for a routine update while waiting on long agent
// jobs keeps LaneLight open (DrainingLight=true), so localReviewFallback still
// dispatches inline PR reviews to it instead of deferring them.
func TestReviewFallbackUsesDrainingRunnerWithLightLaneOpen(t *testing.T) {
	clearModelLists(t)
	oldPoll := runnerPollEvery
	runnerPollEvery = 5 * time.Millisecond
	t.Cleanup(func() { runnerPollEvery = oldPoll })

	pe := newPREnv(t, "forgejo")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"id": "review", "free": true}, {"id": "free", "free": true}}})
		case "/v1/key":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "k", "policy": map[string]any{"limits": map[string]any{"rpd": 20000}}, "usage": map[string]any{"day_requests": 100}})
		default:
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"message":"nothing at the quality bar","type":"api_error","code":"no_model_at_bar"}}`))
		}
	}))
	t.Cleanup(srv.Close)
	pe.s.LLM = gatewayClient()
	if err := pe.s.EnsureLLMGateway(pe.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if err := pe.s.SetAITask(pe.ctx, pe.admin, "review", pe.s.gatewayID(pe.ctx), "review", []ChainModel{{ProviderID: pe.s.gatewayID(pe.ctx), Model: "free"}}); err != nil {
		t.Fatal(err)
	}

	box, err := pe.s.RegisterRunner(pe.ctx, pe.admin, RunnerRegistration{
		Name:     "light-drain",
		CLIs:     []RunnerCLI{{Name: "claude"}},
		Features: []string{FeatureConfine, FeatureLightLane, FeatureAgentLane},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Mark box draining while keeping LaneLight open (agent job running).
	if _, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{
		Runner: box.ID,
		Free:   ptr(3),
		Lanes:  []string{LaneLight},
		Wait:   ptr(0.0),
		Capacity: &RunnerCapacity{
			Level:       "calm",
			MaxLight:    3,
			MaxAgents:   3,
			Agents:      1,
			DrainingFor: "v0.189.0", DrainingLight: true,
		},
	}); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	claimsCh := make(chan []*RunnerClaim, 1)
	go func() {
		var claims []*RunnerClaim
		defer func() { claimsCh <- claims }()
		for {
			select {
			case <-stop:
				return
			default:
			}
			w, err := pe.s.RunnerPoll(pe.ctx, pe.admin, RunnerPoll{
				Runner: box.ID,
				Free:   ptr(3),
				Lanes:  []string{LaneLight},
				Wait:   ptr(0.0),
				Capacity: &RunnerCapacity{
					Level:       "calm",
					MaxLight:    3,
					MaxAgents:   3,
					Agents:      1,
					DrainingFor: "v0.189.0", DrainingLight: true,
				},
			})
			if err == nil && w != nil && w.Job != nil {
				claims = append(claims, w.Job)
				empty, _ := json.Marshal(map[string]any{"structured": map[string]any{"findings": []any{}}})
				_, _ = pe.s.FinishRunnerJob(pe.ctx, pe.admin, w.Job.ID, RunnerFinish{State: "done", Result: empty})
				continue
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	pe.pullHook("opened", ForgePR{
		Number:   91,
		Title:    "Light-open drain review",
		Author:   pe.admin.User.Username,
		HeadRef:  "light-drain",
		HeadRepo: "me/app",
		HeadSHA:  "ddddddd4444",
		State:    "open",
	})
	done := pe.drain()
	close(stop)
	claims := <-claimsCh
	if len(done) != 1 || done[0].Status != "done" || len(claims) != 1 {
		t.Fatalf("light-open drain review: done=%+v claims=%d, want done with 1 claim", done, len(claims))
	}
}
