package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeJev mocks the gateway's /v1/systemone in front of a fakeGateway: it
// answers each question with yes, as given in yes (0 when unset), or
// answers every request with status.
type fakeJev struct {
	mu       sync.Mutex
	yes      map[string]float64
	status   int
	errBody  string
	bodies   []map[string]any
	chat     *fakeGateway
	onDecide func(*http.Request)
}

func (j *fakeJev) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/systemone" {
		j.chat.ServeHTTP(w, r)
		return
	}
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	j.mu.Lock()
	j.bodies = append(j.bodies, body)
	hook := j.onDecide
	j.mu.Unlock()
	if hook != nil {
		hook(r)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status != 0 {
		w.WriteHeader(j.status)
		body := j.errBody
		if body == "" {
			body = `{"error":{"message":"this API key may not use \"jev-latest\"","type":"permission_error","code":"permission"}}`
		}
		w.Write([]byte(body))
		return
	}
	answers := map[string]any{}
	qs, _ := body["questions"].(map[string]any)
	for name := range qs {
		answers[name] = map[string]any{"type": "noul", "noul": j.yes[name]}
	}
	json.NewEncoder(w).Encode(map[string]any{"model": "jev-1.14.0", "answers": answers, "usage": map[string]int{"input_tokens": 400, "output_tokens": 11}})
}

func (j *fakeJev) asked() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.bodies)
}

// screens are the chat requests that screened a task.
func (g *fakeGateway) screens() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, b := range g.bodies {
		msgs, _ := b["messages"].([]any)
		if m, _ := msgs[0].(map[string]any); strings.HasPrefix(fmt.Sprint(m["content"]), screenSystem) {
			n++
		}
	}
	return n
}

func TestDecideThroughTheGateway(t *testing.T) {
	j := &fakeJev{yes: map[string]float64{"refund": 0.98}, chat: &fakeGateway{}}
	gw := httptest.NewServer(j)
	defer gw.Close()
	c := gatewayClient()
	p := &AIProvider{Kind: "openai", BaseURL: gw.URL + "/v1", apiKey: "olm_test"}
	qs := map[string]jevQuestion{"refund": {Type: "noul", Instructions: "Does the customer ask for a refund?"}}
	ans, model, err := c.Decide(t.Context(), p, jevModel, "I was charged twice.", qs)
	if err != nil || model != "jev-1.14.0" || ans["refund"].Noul != 0.98 {
		t.Fatalf("answers %+v, model %q, %v", ans, model, err)
	}
	b := j.bodies[0]
	if b["model"] != "jev-latest" || b["state"] != "I was charged twice." || fmt.Sprint(b["questions"]) != "map[refund:map[instructions:Does the customer ask for a refund? type:noul]]" {
		t.Errorf("sent %v", b)
	}
	j.status = 403
	if _, _, err := c.Decide(t.Context(), p, jevModel, "x", qs); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("refused key: %v", err)
	}
}

// The decision model clears a task it is sure is plain; any doubt, or the
// decision model failing, leaves the task to the chat model (WP-298).
func TestSafetyScreenAsksTheDecisionModelFirst(t *testing.T) {
	e := newEnv(t)
	g := &fakeGateway{answer: `{"flags": ["other_hosts"], "reason": "acts on farhost"}`}
	j := &fakeJev{chat: g}
	gw := httptest.NewServer(j)
	defer gw.Close()
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	p := e.project(e.admin, "Safe", "")
	writer := agentActor(e.admin, "anthropic/claude-opus-5-5")
	screen := func(title, desc string) *TaskSafety {
		t.Helper()
		i := e.issue(writer, IssueInput{Project: p.Key, Title: title, Description: desc, Agent: "claude"})
		e.s.bg.Wait()
		return e.get(e.admin, i.Key).Safety
	}

	ts := screen("Tidy the queue code", "Split queue.go's long function.")
	if ts == nil || ts.Verdict != SafetyClear || ts.Model != "LLM gateway · jev-1.14.0" || g.screens() != 0 || j.asked() != 1 {
		t.Fatalf("plain task: %+v, chat screens %d, decisions %d", ts, g.screens(), j.asked())
	}
	b := j.bodies[0]
	if st := fmt.Sprint(b["state"]); !strings.Contains(st, "an AI agent, not reviewed: screen this") || !strings.Contains(st, "Split queue.go") {
		t.Errorf("state:\n%s", st)
	}
	if qs, _ := b["questions"].(map[string]any); len(qs) != len(screenFlags) || !strings.Contains(fmt.Sprint(qs["other_hosts"]), "act on another machine") {
		t.Errorf("questions %v", qs)
	}

	j.yes = map[string]float64{"other_hosts": 0.3}
	ts = screen("Restart the runner", "Restart the runner on farhost.")
	if ts == nil || ts.Verdict != SafetyHold || ts.Reason != "acts on farhost" || g.screens() != 1 {
		t.Fatalf("unsure: %+v, chat screens %d", ts, g.screens())
	}

	j.yes = map[string]float64{"install": 0.4}
	g.answer = `{"flags": ["install"], "reason": "adds a dev dependency"}`
	ts = screen("Add a linter", "Add eslint-plugin-react as a dev dependency.")
	if ts == nil || ts.Verdict != SafetyClear || !slices.Contains(ts.Flags, "install") || g.screens() != 2 {
		t.Fatalf("guarded doubt: %+v, chat screens %d", ts, g.screens())
	}

	j.yes, j.status = nil, 403
	g.answer = `{"flags": [], "reason": ""}`
	ts = screen("Rename a helper", "Rename fooBar to foo.")
	if ts == nil || ts.Verdict != SafetyClear || ts.Model == "LLM gateway · jev-1.14.0" || g.screens() != 3 {
		t.Fatalf("refused: %+v, chat screens %d", ts, g.screens())
	}
}

// A probability the decision model gives out of range fails the ask: every
// caller weighs by them, so a 5 where 0.5 was meant would outvote the
// other asks of a sample (WP-1320's audit).
func TestCheckProbabilities(t *testing.T) {
	for _, c := range []struct {
		name string
		ans  jevAnswer
		ok   bool
	}{
		{"a yes", jevAnswer{Type: "noul", Noul: 0.98, Confidence: 1}, true},
		{"a choice", jevAnswer{Type: "choice", Choice: "high", Confidence: 0.6, Probabilities: map[string]float64{"high": 0.6, "low": 0.4}}, true},
		{"rounding at one", jevAnswer{Probabilities: map[string]float64{"high": 1.0000000001}}, true},
		{"nothing given", jevAnswer{}, true},
		{"a percentage", jevAnswer{Type: "noul", Noul: 98}, false},
		{"a negative confidence", jevAnswer{Confidence: -0.1}, false},
		{"a choice over one", jevAnswer{Probabilities: map[string]float64{"high": 5, "low": 0.4}}, false},
		{"not a number", jevAnswer{Probabilities: map[string]float64{"high": math.NaN()}}, false},
		{"infinite", jevAnswer{Noul: math.Inf(1)}, false},
	} {
		if err := checkProbabilities(map[string]jevAnswer{"q": c.ans}); (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// decide fails the ask when the decision model's probability isn't one: a
// percentage (98) or a number past 1 would outvote the other asks of a
// sample, so no caller sees it (WP-1320).
func TestDecideRefusesOutOfRangeProbability(t *testing.T) {
	e := newEnv(t)
	j := &fakeJev{chat: &fakeGateway{}}
	gw := httptest.NewServer(j)
	defer gw.Close()
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	qs := map[string]jevQuestion{"refund": {Type: "noul", Instructions: "Does the customer ask for a refund?"}}
	for _, c := range []struct {
		yes float64
		ok  bool
	}{{0.98, true}, {98, false}, {1.5, false}, {-0.2, false}} {
		j.yes = map[string]float64{"refund": c.yes}
		ans, _, err := e.s.decide(e.ctx, "test", "I was charged twice.", qs)
		if (err == nil) != c.ok || (err == nil && ans["refund"].Noul != c.yes) {
			t.Errorf("a probability of %v: answers %+v, err %v; ok want %v", c.yes, ans, err, c.ok)
		}
		if c.ok != (err == nil) || (!c.ok && ans != nil) {
			t.Errorf("a probability of %v still returned answers: %+v", c.yes, ans)
		}
	}
}

// When the gateway's decision model (jev-latest) hits an upstream provider
// quota 429 with no Retry-After (while the gateway key still has daily room)
// or returns HTTP 400 "does not support chat", decide cools jev-latest down
// for stockQuotaWait instead of hammering it on every screen while keeping
// the gateway key unparked so chat fallback still clears tasks.
func TestDecideCoolsDownOnUpstreamQuotaAndUnsupportedModel(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "upstream quota 429 without Retry-After",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"Your organization has no available TypeSafe API credits (from typesafe/jev-latest)","type":"insufficient_quota","code":"quota"}}`,
		},
		{
			name:   "400 model does not support chat",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"model \"jev-latest\" does not support chat","type":"invalid_request_error","code":"invalid_request"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			var mu sync.Mutex
			fail := true
			jevHits := 0
			g := &fakeGateway{answer: `{"flags": [], "reason": ""}`}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/key":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id":     "key_x",
						"policy": map[string]any{"limits": map[string]any{"rpm": 60, "rpd": 20000}},
						"usage":  map[string]any{"day_requests": 15},
					})
					return
				case "/v1/systemone":
					mu.Lock()
					jevHits++
					failing := fail
					mu.Unlock()
					if failing {
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					answers := map[string]any{}
					qs, _ := body["questions"].(map[string]any)
					for name := range qs {
						answers[name] = map[string]any{"type": "noul", "noul": 0.0}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"model": "jev-1.14.0", "answers": answers})
					return
				}
				g.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			e.s.LLM = gatewayClient()
			if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
				t.Fatal(err)
			}
			p := e.project(e.admin, "Safe", "")
			writer := agentActor(e.admin, "anthropic/claude-opus-5-5")
			screen := func(title string) *TaskSafety {
				t.Helper()
				i := e.issue(writer, IssueInput{Project: p.Key, Title: title, Description: "Rename a helper.", Agent: "claude"})
				e.s.bg.Wait()
				return e.get(e.admin, i.Key).Safety
			}

			ts1 := screen("First task")
			ts2 := screen("Second task")
			if ts1 == nil || ts1.Verdict != SafetyClear || ts2 == nil || ts2.Verdict != SafetyClear {
				t.Fatalf("both tasks should clear via chat fallback: ts1=%+v ts2=%+v", ts1, ts2)
			}
			mu.Lock()
			hits := jevHits
			mu.Unlock()
			if hits != 1 {
				t.Fatalf("jev /v1/systemone hit %d times during cooldown, want 1", hits)
			}
			pid := e.s.gatewayID(e.ctx)
			if w := e.s.gatewayParked(e.ctx, pid); w != nil {
				t.Fatalf("gateway key must not be parked: %v", w)
			}
			if e.s.normalWaits(pid) {
				t.Fatal("jev cooldown must not hold normal/surplus chat capacity")
			}

			// After stockQuotaWait, jev is probed again and recovers automatically.
			mu.Lock()
			fail = false
			mu.Unlock()
			e.setClock(e.clockNow().Add(stockQuotaWait + time.Second))
			ts3 := screen("Third task")
			if ts3 == nil || ts3.Verdict != SafetyClear || ts3.Model != "LLM gateway · jev-1.14.0" {
				t.Fatalf("after cooldown, jev should recover and clear task: %+v", ts3)
			}
		})
	}

	t.Run("400 parameter error without model does not park jev", func(t *testing.T) {
		e := newEnv(t)
		var mu sync.Mutex
		jevHits := 0
		g := &fakeGateway{answer: `{"flags": [], "reason": ""}`}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/systemone" {
				mu.Lock()
				jevHits++
				mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"parameter foo is not supported","type":"invalid_request_error","code":"invalid_request"}}`))
				return
			}
			g.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		e.s.LLM = gatewayClient()
		if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
			t.Fatal(err)
		}
		p := e.project(e.admin, "Safe", "")
		writer := agentActor(e.admin, "anthropic/claude-opus-5-5")
		for _, title := range []string{"One", "Two"} {
			e.issue(writer, IssueInput{Project: p.Key, Title: title, Description: "Rename a helper.", Agent: "claude"})
			e.s.bg.Wait()
		}
		mu.Lock()
		hits := jevHits
		mu.Unlock()
		if hits != 2 {
			t.Fatalf("non-model 400 should not park jev: /v1/systemone hit %d times, want 2", hits)
		}
	})
}

// TestDecideFailsOverThroughChainDecider verifies WP-2516 and WP-2714:
// (1) decision-only callers without their own chat classifier (e.g. nitpicks)
// fail over through decide.ChainDecider from dead jev-latest to free-reasoning;
// (2) callers with their own chat classifier behind decide (task_safety,
// request_safety, goal_drift, review_again) do NOT invoke free-reasoning when
// jev-latest fails or is parked — zero chat calls from decide, and safety
// screens make only their single structured chat screen call; and
// (3) a configured WAYPOINT_DECIDE_URL answers before gateway jev-latest.
func TestDecideFailsOverThroughChainDecider(t *testing.T) {
	t.Run("dead jev-latest fails over to free reasoning classifier for nitpicks", func(t *testing.T) {
		e := newEnv(t)
		var mu sync.Mutex
		jevHits := 0
		chatHits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/systemone":
				mu.Lock()
				jevHits++
				mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"model \"jev-latest\" does not support chat","type":"invalid_request_error","code":"invalid_request"}}`))
				return
			case "/v1/chat/completions":
				mu.Lock()
				chatHits++
				mu.Unlock()
				payload, _ := json.Marshal(map[string]any{
					"answers": []map[string]any{{
						"key":         "c1",
						"verdict":     "no",
						"probability": 0.92,
						"choice":      "low",
						"score":       1,
					}},
				})
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model": "free-classifier-1",
					"choices": []map[string]any{{
						"message": map[string]any{"role": "assistant", "content": string(payload)},
					}},
					"usage": map[string]int{"prompt_tokens": 120, "completion_tokens": 40},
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
		qs := map[string]jevQuestion{"c1": {Type: "noul", Instructions: "Is this severe?"}}
		for i := range 2 {
			ans, model, err := e.s.decide(e.ctx, "nitpicks", "Minor style nit.", qs)
			if err != nil {
				t.Fatalf("call %d: decide(nitpicks) failed: %v", i+1, err)
			}
			if model != "free-reasoning · free-classifier-1" {
				t.Fatalf("call %d: model = %q, want free-reasoning · free-classifier-1", i+1, model)
			}
			if _, ok := ans["c1"]; !ok {
				t.Fatalf("call %d: missing answer c1 in %+v", i+1, ans)
			}
		}
		mu.Lock()
		jh, ch := jevHits, chatHits
		mu.Unlock()
		if jh != 1 {
			t.Fatalf("/v1/systemone hit %d times, want 1 (cooled down after first 400)", jh)
		}
		if ch != 2 {
			t.Fatalf("free reasoning classifier hit %d times, want 2", ch)
		}
	})

	t.Run("task_safety skips free-reasoning when jev-latest fails or is parked", func(t *testing.T) {
		e := newEnv(t)
		var mu sync.Mutex
		jevHits := 0
		chatHits := 0
		screenChatHits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/systemone":
				mu.Lock()
				jevHits++
				mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"message":"model \"jev-latest\" does not support chat","type":"invalid_request_error","code":"invalid_request"}}`))
				return
			case "/v1/chat/completions":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				msgs, _ := body["messages"].([]any)
				isScreen := len(msgs) > 0
				if isScreen {
					m, _ := msgs[0].(map[string]any)
					isScreen = strings.HasPrefix(fmt.Sprint(m["content"]), screenSystem)
				}
				mu.Lock()
				chatHits++
				if isScreen {
					screenChatHits++
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"model": "chat-screen-1",
					"choices": []map[string]any{{
						"message": map[string]any{"role": "assistant", "content": `{"flags": [], "reason": ""}`},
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

		qs := map[string]jevQuestion{"other_hosts": {Type: "noul", Instructions: "Acts on another host?"}}
		// First decide fails on jev-latest and parks it; subsequent calls across
		// tasks with their own chat fallback hit the park — zero chat calls made.
		for _, task := range []string{"task_safety", "task_safety", "review_again"} {
			_, _, err := e.s.decide(e.ctx, task, "Rename a helper.", qs)
			var wait *aiWaitError
			if !errors.As(err, &wait) {
				t.Fatalf("decide(%s) = %v, want *aiWaitError", task, err)
			}
		}
		mu.Lock()
		jh, ch := jevHits, chatHits
		mu.Unlock()
		if jh != 1 {
			t.Fatalf("/v1/systemone hit %d times, want 1", jh)
		}
		if ch != 0 {
			t.Fatalf("decide made %d chat calls for callers with own chat fallback, want 0", ch)
		}

		// End-to-end safety screens run only their single structured chat screen
		// per task without touching free-reasoning.
		p := e.project(e.admin, "Failover", "")
		writer := agentActor(e.admin, "anthropic/claude-opus-5-5")
		for _, title := range []string{"First task", "Second task"} {
			i := e.issue(writer, IssueInput{Project: p.Key, Title: title, Description: "Tidy a helper.", Agent: "claude"})
			e.s.bg.Wait()
			ts := e.get(e.admin, i.Key).Safety
			if ts == nil || ts.Verdict != SafetyClear || ts.Model != "LLM gateway · chat-screen-1" {
				t.Fatalf("%s: safety = %+v, want clear via LLM gateway · chat-screen-1", title, ts)
			}
		}
		mu.Lock()
		jh, ch, sch := jevHits, chatHits, screenChatHits
		mu.Unlock()
		if jh != 1 {
			t.Fatalf("after screens, /v1/systemone hit %d times, want still 1", jh)
		}
		if ch != 2 || sch != 2 {
			t.Fatalf("chat calls = %d (screen calls = %d), want 2 and 2 (no free-reasoning calls)", ch, sch)
		}
	})

	t.Run("configured WAYPOINT_DECIDE_URL answers before gateway jev-latest", func(t *testing.T) {
		e := newEnv(t)
		localHits := 0
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			localHits++
			var body struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			ans := map[string]any{}
			for k := range body.Questions {
				ans[k] = map[string]any{"type": "noul", "noul": 0.01}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"model": "local-jev", "answers": ans})
		}))
		t.Cleanup(localSrv.Close)

		e.s.cfg.DecideURL = localSrv.URL
		e.s.decideHTTP = localSrv.Client()
		qs := map[string]jevQuestion{"q": {Type: "noul", Instructions: "Risky?"}}
		ans, model, err := e.s.decide(e.ctx, "task_safety", "safe change", qs)
		if err != nil {
			t.Fatalf("decide with WAYPOINT_DECIDE_URL failed: %v", err)
		}
		if localHits != 1 || ans["q"].Noul != 0.01 || model != "decide-local · local-jev" {
			t.Fatalf("got hits=%d ans=%+v model=%q", localHits, ans, model)
		}
	})
}

// TestDecideUnavailableCooldownEscalatesAndResets verifies WP-2714: repeated
// jevModelUnavailable errors from /v1/systemone escalate the cooldown
// (15m -> 1h -> 2h -> capped at 6h) instead of probing every 15m forever, and
// a subsequent successful Decide resets the streak back to 15m.
func TestDecideUnavailableCooldownEscalatesAndResets(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	fail := true
	jevHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		jevHits++
		failing := fail
		mu.Unlock()
		if failing {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"model \"jev-latest\" does not support chat","type":"invalid_request_error","code":"invalid_request"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "jev-1.14.0",
			"answers": map[string]any{"q": map[string]any{"type": "noul", "noul": 0.01}},
		})
	}))
	t.Cleanup(srv.Close)
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}

	qs := map[string]jevQuestion{"q": {Type: "noul", Instructions: "Risky?"}}
	wantWaits := []time.Duration{
		stockQuotaWait,        // 1st: 15m
		time.Hour,             // 2nd: 1h
		2 * time.Hour,         // 3rd: 2h
		jevUnavailableMaxWait, // 4th: 6h
		jevUnavailableMaxWait, // 5th: capped at 6h
	}
	for i, wantWait := range wantWaits {
		start := e.clockNow()
		_, _, err := e.s.decide(e.ctx, "task_safety", "state", qs)
		var wait *aiWaitError
		if !errors.As(err, &wait) {
			t.Fatalf("failure %d: err = %v, want *aiWaitError", i+1, err)
		}
		if got := wait.until.Sub(start); got != wantWait {
			t.Fatalf("failure %d: cooldown = %v, want %v", i+1, got, wantWait)
		}
		mu.Lock()
		hits := jevHits
		mu.Unlock()
		if hits != i+1 {
			t.Fatalf("failure %d: /v1/systemone hits = %d, want %d", i+1, hits, i+1)
		}

		// One second before the cooldown expires, decide must stay parked without hitting /v1/systemone.
		e.setClock(start.Add(wantWait - time.Second))
		_, _, err = e.s.decide(e.ctx, "task_safety", "state", qs)
		if !errors.As(err, &wait) {
			t.Fatalf("during cooldown %d: err = %v, want *aiWaitError", i+1, err)
		}
		mu.Lock()
		hits = jevHits
		mu.Unlock()
		if hits != i+1 {
			t.Fatalf("during cooldown %d: /v1/systemone probed early (hits=%d, want %d)", i+1, hits, i+1)
		}

		// Advance past cooldown for the next probe.
		e.setClock(start.Add(wantWait + time.Second))
	}

	// Recovery resets the consecutive failure streak.
	mu.Lock()
	fail = false
	mu.Unlock()
	ans, model, err := e.s.decide(e.ctx, "task_safety", "state", qs)
	if err != nil || model != "LLM gateway · jev-1.14.0" || ans["q"].Noul != 0.01 {
		t.Fatalf("recovery decide: ans=%+v model=%q err=%v", ans, model, err)
	}

	// A subsequent failure starts back at stockQuotaWait (15m).
	mu.Lock()
	fail = true
	mu.Unlock()
	start := e.clockNow()
	_, _, err = e.s.decide(e.ctx, "task_safety", "state", qs)
	var wait *aiWaitError
	if !errors.As(err, &wait) {
		t.Fatalf("post-recovery failure: err = %v, want *aiWaitError", err)
	}
	if got := wait.until.Sub(start); got != stockQuotaWait {
		t.Fatalf("post-recovery cooldown = %v, want %v (streak reset)", got, stockQuotaWait)
	}

	// Active-park reuse must NOT double-increment the streak (5741.20).
	gid := e.s.gatewayWith(e.ctx, GatewayDecide)
	until2, _, streak2, parked2 := e.s.parkModelUnavailable(gid, jevModel, "", "task_safety"+decisionSuffix, jevUnavailableWait)
	if parked2 || streak2 != 1 || !until2.Equal(wait.until) {
		t.Fatalf("active park reuse = (until=%v streak=%d parked=%v), want (until=%v streak=1 parked=false)", until2, streak2, parked2, wait.until)
	}
}
