package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGateway mocks the gateway: an OpenAI API under /v1 that streams, names
// the model that answered in servedModelHeader, and can be told to rate
// limit, fail or answer badly.
type fakeGateway struct {
	mu       sync.Mutex
	answer   string
	served   string
	bad      int
	limited  int
	retry    string
	status   int
	midError bool
	bar      string
	noBar    int
	bodies   []map[string]any
	at       []time.Time
	ids      []string
	feedback []map[string]any
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch r.URL.Path {
	case "/v1/models":
		w.Write([]byte(`{"object":"list","data":[{"id":"free","free":true},{"id":"opencode/muse-spark-1.2-contributor-free","free":true},` +
			`{"id":"opencode/muse-spark-1.3-contributor-free","free":true},{"id":"opencode/nemotron-3-ultra-free","free":true},` +
			`{"id":"opencode/space-bunny-free","free":true},{"id":"opencode/mimo-v2.6-flash-free","free":true}]}`))
		return
	case "/v1/feedback":
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		g.feedback = append(g.feedback, body)
		w.Write([]byte(`{"request_id":"x"}`))
		return
	case "/v1/chat/completions":
	default:
		w.WriteHeader(404)
		return
	}
	if r.Header.Get("Authorization") != "Bearer olm_test" {
		w.WriteHeader(401)
		w.Write([]byte(`{"error":{"message":"bad key","type":"authentication_error","code":"invalid_api_key"}}`))
		return
	}
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	g.bodies, g.at = append(g.bodies, body), append(g.at, time.Now())
	g.ids = append(g.ids, r.Header.Get("X-Request-ID"))
	if g.limited > 0 {
		g.limited--
		w.Header().Set("Retry-After", g.retry)
		w.WriteHeader(429)
		w.Write([]byte(`{"error":{"message":"slow down","type":"rate_limit_error","code":"rate_limit"}}`))
		return
	}
	if g.noBar > 0 {
		g.noBar--
		if g.retry != "" {
			w.Header().Set("Retry-After", g.retry)
		}
		w.WriteHeader(503)
		w.Write([]byte(`{"error":{"message":"no model at the bar","type":"server_error","code":"no_model_at_bar"}}`))
		return
	}
	if g.status != 0 {
		w.WriteHeader(g.status)
		w.Write([]byte(`{"error":{"message":"all 3 candidate models failed; last: upstream 500","type":"server_error","code":"server"}}`))
		return
	}
	served, answer := g.served, g.answer
	if served == "" {
		served = "opencode/space-bunny-free"
	}
	if g.bad > 0 && isEstimate(body) {
		g.bad--
		answer = `{"points": 3}`
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set(servedModelHeader, served)
	if g.bar != "" {
		w.Header().Set(barHeader, g.bar)
	}
	fmt.Fprint(w, ": keep-alive\n\n")
	if g.midError {
		fmt.Fprint(w, `data: {"error":{"message":"upstream went away","type":"server_error"}}`+"\n\n")
		return
	}
	half := len(answer) / 2
	for _, part := range []string{answer[:half], answer[half:]} {
		c, _ := json.Marshal(map[string]any{"model": served, "choices": []any{map[string]any{"delta": map[string]string{"content": part}}}})
		fmt.Fprintf(w, "data: %s\n\n", c)
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// estimates are the requests that asked for an estimate: an issue's other
// AI tasks run alongside.
func (g *fakeGateway) estimates() []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []map[string]any
	for _, b := range g.bodies {
		if isEstimate(b) {
			out = append(out, b)
		}
	}
	return out
}

func isEstimate(body map[string]any) bool {
	msgs, _ := body["messages"].([]any)
	m, _ := msgs[0].(map[string]any)
	return strings.HasPrefix(fmt.Sprint(m["content"]), estimateSystem)
}

// namedGatewayModels is a chain of models a gateway serves by name, the
// free route last.
var namedGatewayModels = []string{"opencode/muse-spark-*", "opencode/nemotron-*-ultra-free", "opencode/space-bunny-free", "opencode/mimo-*-flash-free", "free"}

func gatewayClient() *httpLLM {
	return &httpLLM{http: EgressPolicy{AllowLoopback: true}.Client(10 * time.Second)}
}

func TestGatewayClient(t *testing.T) {
	g := &fakeGateway{answer: `{"points": 3, "confidence": "high", "reason": "ok"}`}
	srv := httptest.NewServer(g)
	defer srv.Close()
	c := gatewayClient()
	p := &AIProvider{Kind: "openai", BaseURL: srv.URL + "/v1", apiKey: "olm_test"}
	ctx := context.Background()

	raw, served, err := c.Complete(ctx, p, "free", "sys", "prompt", estimateSchema)
	if err != nil || served != "opencode/space-bunny-free" || !strings.Contains(string(raw), `"points": 3`) {
		t.Fatalf("answer %s by %q: %v", raw, served, err)
	}
	if g.bodies[0]["stream"] != true || g.bodies[0]["model"] != "free" {
		t.Errorf("request = %v", g.bodies[0])
	}

	g.limited, g.retry = 1, "1"
	if _, _, err := c.Complete(ctx, p, "free", "sys", "prompt", estimateSchema); err != nil {
		t.Fatal(err)
	}
	n := len(g.at)
	if wait := g.at[n-1].Sub(g.at[n-2]); wait < time.Second {
		t.Errorf("retried after %v, Retry-After said 1s", wait)
	}

	g.limited, g.retry = 1, "30"
	short, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	_, _, err = c.Complete(short, p, "free", "sys", "prompt", estimateSchema)
	if classifyModelError(err) != "rate_limit" || time.Since(start) > 2*time.Second {
		t.Errorf("long Retry-After: %v after %v", err, time.Since(start))
	}
	g.limited = 0

	g.status = 502
	before := len(g.bodies)
	_, _, err = c.Complete(ctx, p, "free", "sys", "prompt", estimateSchema)
	if classifyModelError(err) != "server" || len(g.bodies) != before+1 {
		t.Errorf("502: %v after %d requests", err, len(g.bodies)-before)
	}
	g.status = 0

	g.midError = true
	_, served, err = c.Complete(ctx, p, "free", "sys", "prompt", estimateSchema)
	var me *modelError
	if !errors.As(err, &me) || !strings.Contains(me.msg, "went away") {
		t.Errorf("mid-stream error: %v", err)
	}
	if served != "opencode/space-bunny-free" {
		t.Errorf("mid-stream error served by %q, want the model in the header", served)
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	for h, want := range map[string]time.Duration{
		"3":                             3 * time.Second,
		"Wed, 21 Oct 2026 12:00:10 GMT": 10 * time.Second,
		"Wed, 21 Oct 2026 11:00:00 GMT": 0,
	} {
		if got, ok := retryAfter(h, now); !ok || got != want {
			t.Errorf("retryAfter(%q) = %v %v, want %v", h, got, ok, want)
		}
	}
	for _, h := range []string{"", "soon"} {
		if _, ok := retryAfter(h, now); ok {
			t.Errorf("retryAfter(%q) ok", h)
		}
	}
}

func TestCheckAnswer(t *testing.T) {
	for raw, want := range map[string]string{
		`{"points": 3, "confidence": "high", "reason": "ok"}`: "",
		`{"points": 4, "confidence": "huge", "reason": "ok"}`: "",
		`{"points": 3, "confidence": "high"}`:                 `lacks "reason"`,
		`{"points": "3", "confidence": "high", "reason": ""}`: `"points" should be a number`,
		`[]`: "should be an object",
	} {
		err := checkAnswer(estimateSchema, json.RawMessage(raw))
		if (want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", raw, err, want)
		}
	}
	if err := checkAnswer(breakdownSchema, json.RawMessage(`{"subtasks":[{"title":"a","points":1},{"points":2}]}`)); err == nil || !strings.Contains(err.Error(), `item 2 lacks "title"`) {
		t.Errorf("array items: %v", err)
	}
}

func TestEnsureLLMGateway(t *testing.T) {
	e := newEnv(t)
	g := &fakeGateway{answer: `{"points": 5, "confidence": "medium", "reason": "fine"}`}
	gw := httptest.NewServer(g)
	defer gw.Close()
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"model":"old-model","choices":[{"message":{"content":"{\"points\": 2, \"confidence\": \"low\", \"reason\": \"old\"}"}}]}`))
	}))
	defer old.Close()
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: "", APIKey: "olm_test", Extensions: GatewayExtensions}); err == nil || e.s.gatewayID(e.ctx) != 0 {
		t.Fatalf("a key-only first setup = %v, provider %d; want an error and none", err, e.s.gatewayID(e.ctx))
	}
	prev, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{Name: str("Old"), Kind: str("openai"), BaseURL: str(old.URL)})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "estimate", prev.ID, "old-model", nil); err != nil {
		t.Fatal(err)
	}

	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	tasks, _ := e.s.AITasks(e.ctx, e.admin)
	var gwID int64
	for _, tk := range tasks {
		want := gatewayModels(tk.Task)
		if tk.Task == "estimate" {
			want = append(want, "old-model")
			gwID = *tk.ProviderID
		}
		if got := chainModels(tk); !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", tk.Task, got, want)
		}
	}
	if m := gatewayModels("verify_review"); m[0] == gatewayModels("review")[0] {
		t.Errorf("the verifier starts with the reviewer's model: %v", m)
	}
	if r, v := gatewayModels("review"), gatewayModels("verify_review"); !slices.Equal(r, []string{"review", "free"}) || !slices.Equal(v, []string{"review-verify", "free"}) {
		t.Errorf("review = %v, verify_review = %v", r, v)
	}
	if sf := gatewayModels("task_safety"); !slices.Equal(sf, []string{gatewaySafetyPurpose, gatewayFreeRoute}) {
		t.Errorf("task_safety = %v, want [%s %s]", sf, gatewaySafetyPurpose, gatewayFreeRoute)
	}
	gp, err := e.s.aiProvider(e.ctx, gwID)
	if err != nil || gp.Name != "LLM gateway" || gp.BaseURL != gw.URL+"/v1" || gp.apiKey != "olm_test" {
		t.Fatalf("provider = %+v %v", gp, err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: "", APIKey: "olm_rotated", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if gp, err := e.s.aiProvider(e.ctx, gwID); err != nil || gp.BaseURL != gw.URL+"/v1" || gp.apiKey != "olm_rotated" {
		t.Fatalf("after a key-only start: %+v %v", gp, err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: "", APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}

	p := e.project(e.admin, "OL", "")
	i := e.issue(e.admin, IssueInput{Project: p.Key, Title: "Add dark mode"})
	est, err := e.s.EstimateIssue(e.ctx, e.admin, i.Key)
	if err != nil || est.Points != 5 || est.Model != "LLM gateway · opencode/space-bunny-free" {
		t.Fatalf("estimate = %+v %v", est, err)
	}
	asked := g.estimates()
	if body := asked[len(asked)-1]; body["model"] != "free" || body["fallbacks"] != nil {
		t.Errorf("asked for %v then %v", body["model"], body["fallbacks"])
	}

	var named []ChainModel
	for _, m := range append(namedGatewayModels[1:], "old-model") {
		named = append(named, ChainModel{ProviderID: gwID, Model: m})
	}
	named[len(named)-1].ProviderID = prev.ID
	if err := e.s.SetAITask(e.ctx, e.admin, "estimate", gwID, namedGatewayModels[0], named); err != nil {
		t.Fatal(err)
	}
	if est, err = e.s.EstimateIssue(e.ctx, e.admin, i.Key); err != nil || est.Points != 5 {
		t.Fatalf("estimate = %+v %v", est, err)
	}
	asked = g.estimates()
	if body := asked[len(asked)-1]; body["model"] != "opencode/muse-spark-1.3-contributor-free" ||
		fmt.Sprint(body["fallbacks"]) != "[opencode/nemotron-3-ultra-free opencode/space-bunny-free opencode/mimo-v2.6-flash-free free]" {
		t.Errorf("asked for %v then %v", body["model"], body["fallbacks"])
	}
	g.mu.Lock()
	g.status = 502
	g.mu.Unlock()
	before := len(g.estimates())
	est, err = e.s.EstimateIssue(e.ctx, e.admin, i.Key)
	if err != nil || est.Points != 2 || est.Model != "Old · old-model" {
		t.Fatalf("estimate after 502 = %+v %v", est, err)
	}
	for _, b := range g.estimates()[before:] {
		if b["model"] != "opencode/muse-spark-1.3-contributor-free" {
			t.Errorf("asked the gateway again, for %v", b["model"])
		}
	}
	g.mu.Lock()
	g.status, g.served, g.bad = 0, "opencode/muse-spark-1.3-contributor-free", 1
	g.mu.Unlock()
	if est, err = e.s.EstimateIssue(e.ctx, e.admin, i.Key); err != nil || est.Points != 5 {
		t.Fatalf("estimate after a bad answer = %+v %v", est, err)
	}
	asked = g.estimates()
	if body := asked[len(asked)-1]; body["model"] != "opencode/nemotron-3-ultra-free" ||
		fmt.Sprint(body["fallbacks"]) != "[opencode/space-bunny-free opencode/mimo-v2.6-flash-free free]" {
		t.Errorf("after the bad answer asked for %v then %v", body["model"], body["fallbacks"])
	}

	if err := e.s.SetAITask(e.ctx, e.admin, "breakdown", prev.ID, "old-model", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL + "/v1/", APIKey: "olm_rotated", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if gp, _ := e.s.aiProvider(e.ctx, gwID); gp.apiKey != "olm_rotated" {
		t.Errorf("key not updated: %+v", gp)
	}
	tasks, _ = e.s.AITasks(e.ctx, e.admin)
	for _, tk := range tasks {
		if tk.Task == "breakdown" && tk.Model != "old-model" {
			t.Errorf("breakdown reassigned: %+v", tk)
		}
	}
	if err := e.s.DeleteAIProvider(e.ctx, e.admin, gwID); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if ps, _ := e.s.ListAIProviders(e.ctx, e.admin); len(ps) != 1 {
		t.Errorf("providers = %+v", ps)
	}
}

// chainModels is a task's models in order.
func chainModels(tk AITask) []string {
	ms := []string{tk.Model}
	for _, f := range tk.Fallbacks {
		ms = append(ms, f.Model)
	}
	return ms
}

// A stock OpenAI-compatible gateway, with no extensions: every task asks
// for the one model setup names, and requests carry nothing but the
// standard fields (WP-1187).
func TestStockGateway(t *testing.T) {
	e := newEnv(t)
	g := &fakeGateway{answer: `{"points": 5, "confidence": "medium", "reason": "fine"}`, served: "my-model"}
	gw := httptest.NewServer(g)
	defer gw.Close()
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test"}); err == nil || e.s.gatewayID(e.ctx) != 0 {
		t.Fatalf("no model = %v, provider %d; want an error and none", err, e.s.gatewayID(e.ctx))
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Model: "my-model"}); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayID(e.ctx)
	gp, err := e.s.aiProvider(e.ctx, pid)
	if err != nil || gp.Name != "LLM gateway" {
		t.Fatalf("provider = %+v %v", gp, err)
	}
	tasks, _ := e.s.AITasks(e.ctx, e.admin)
	for _, tk := range tasks {
		if got := chainModels(tk); len(got) == 0 || got[0] != "my-model" {
			t.Errorf("%s = %v, want my-model first", tk.Task, got)
		}
	}
	for _, x := range GatewayExtensions {
		if e.s.gatewayWith(e.ctx, x) != 0 {
			t.Errorf("declares %s", x)
		}
	}
	if e.s.surplusAllowed(e.ctx) {
		t.Error("surplus work allowed without routing")
	}
	if _, _, why := e.s.gatewayTasksLLM(e.ctx); why == "" {
		t.Error("audits through a gateway without tasks")
	}
	if c := e.s.defaultAuditChain(e.ctx); c[0].CLI == GatewayCLI {
		t.Errorf("default audit chain = %v", c)
	}
	if _, _, err := e.s.decide(e.ctx, "test", "{}", nil); !errors.Is(err, errNoDecider) {
		t.Errorf("decide = %v, want errNoDecider", err)
	}

	chain := []ChainModel{{ProviderID: pid, Model: "my-model"}, {ProviderID: pid, Model: "other-model"}}
	ctx := withGatewayExclude(withGatewayRouting(e.ctx, &gatewayRouting{prefix: "wp-test-", paid: "fallback"}), []string{"anthropic/claude-sonnet-4"})
	var out map[string]any
	if _, _, _, err := e.s.runChainAt(ctx, chain, estimateSystem, "prompt", estimateSchema, &out, time.Minute); err != nil {
		t.Fatal(err)
	}
	asked := g.estimates()
	body := asked[len(asked)-1]
	if body["model"] != "my-model" || body["fallbacks"] != nil || body["routing"] != nil || body["exclude"] != nil {
		t.Errorf("asked %v", body)
	}
	if id := g.ids[len(g.ids)-1]; id != "" {
		t.Errorf("X-Request-ID %q", id)
	}

	other, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{Name: str("Other"), Kind: str("openai"), BaseURL: str(gw.URL)})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "breakdown", pid, "admin-pick", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "estimate", pid, "my-model", []ChainModel{{ProviderID: other.ID, Model: "other-model"}}); err != nil {
		t.Fatal(err)
	}
	leads := func(when string, want func(task string) []string) {
		t.Helper()
		tasks, _ := e.s.AITasks(e.ctx, e.admin)
		for _, tk := range tasks {
			w := want(tk.Task)
			switch tk.Task {
			case "breakdown":
				w = []string{"admin-pick"}
			case "estimate":
				w = append(w, "other-model")
			}
			if got := chainModels(tk); !slices.Equal(got, w) || *tk.ProviderID != pid {
				t.Errorf("%s: %s = %v, want %v", when, tk.Task, got, w)
			}
		}
	}

	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	if e.s.gatewayWith(e.ctx, GatewayExtensions...) != pid {
		t.Error("extensions not taken up")
	}
	leads("routes declared", gatewayModels)
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test"}); err != nil || e.s.gatewayWith(e.ctx, GatewayExtensions...) != pid {
		t.Errorf("unset extensions = %v, provider %d", err, e.s.gatewayWith(e.ctx, GatewayExtensions...))
	}
	leads("unset extensions", gatewayModels)
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Extensions: []string{}}); err != nil || e.s.gatewayWith(e.ctx, GatewayFallbacks) != 0 {
		t.Errorf("none = %v", err)
	}
	leads("routes dropped", func(string) []string { return []string{"my-model"} })
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Model: "new-model"}); err != nil {
		t.Fatal(err)
	}
	leads("model changed", func(string) []string { return []string{"new-model"} })
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Model: "my-model", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	leads("routes again", gatewayModels)
	if _, _, _, err := e.s.runChainAt(ctx, chain, estimateSystem, "prompt", estimateSchema, &out, time.Minute); err != nil {
		t.Fatal(err)
	}
	asked = g.estimates()
	body = asked[len(asked)-1]
	if fmt.Sprint(body["fallbacks"]) != "[other-model]" || body["routing"] == nil || body["exclude"] == nil {
		t.Errorf("with extensions asked %v", body)
	}
}

func TestParseGatewayExtensions(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "",
		"all":                    strings.Join(GatewayExtensions, ","),
		"Fallbacks, exclude key": "fallbacks,exclude,key",
		"routes,routes":          "routes",
		"none":                   "",
	} {
		got, err := ParseGatewayExtensions(in)
		if err != nil || strings.Join(got, ",") != want {
			t.Errorf("%q = %v %v, want %s", in, got, err, want)
		}
	}
	if got, _ := ParseGatewayExtensions(""); got != nil {
		t.Errorf("unset = %v, want nil (keep)", got)
	}
	if got, _ := ParseGatewayExtensions("none"); got == nil {
		t.Error("none = nil, want empty (declare none)")
	}
	if _, err := ParseGatewayExtensions("routes,warp"); err == nil || !strings.Contains(err.Error(), `"warp"`) {
		t.Errorf("unknown = %v", err)
	}
	for _, in := range []string{"all,warp", "warp,all", "none,routes", "all,none", "routes all"} {
		if got, err := ParseGatewayExtensions(in); err == nil {
			t.Errorf("%q = %v, want an error", in, got)
		}
	}
}

// A first setup that stops part way (a busy database) is finished by the
// next start: every task asks the gateway first, none twice.
func TestGatewaySetupResumes(t *testing.T) {
	e := newEnv(t)
	gw := httptest.NewServer(&fakeGateway{})
	defer gw.Close()
	e.s.LLM = gatewayClient()
	for _, q := range []string{
		`CREATE TRIGGER busy_ins BEFORE INSERT ON ai_tasks WHEN NEW.task = 'review' BEGIN SELECT RAISE(ABORT, 'database is busy'); END`,
		`CREATE TRIGGER busy_upd BEFORE UPDATE ON ai_tasks WHEN NEW.task = 'review' BEGIN SELECT RAISE(ABORT, 'database is busy'); END`,
	} {
		if _, err := e.s.db.W.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	g := GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}
	if err := e.s.EnsureLLMGateway(e.ctx, g); err == nil {
		t.Fatal("the busy setup didn't fail")
	}
	if _, err := e.s.db.W.Exec(`DROP TRIGGER busy_ins; DROP TRIGGER busy_upd`); err != nil {
		t.Fatal(err)
	}
	if e.s.gatewayWith(e.ctx, GatewayRoutes) != 0 {
		t.Error("a half-done setup declares its extensions")
	}
	if err := e.s.EnsureLLMGateway(e.ctx, g); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayWith(e.ctx, GatewayExtensions...)
	if pid == 0 {
		t.Fatal("the finished setup declares no extensions")
	}
	tasks, _ := e.s.AITasks(e.ctx, e.admin)
	for _, tk := range tasks {
		if got := chainModels(tk); !slices.Equal(got, gatewayModels(tk.Task)) || tk.ProviderID == nil || *tk.ProviderID != pid {
			t.Errorf("%s = %v", tk.Task, got)
		}
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "review", pid, "my-pick", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, g); err != nil {
		t.Fatal(err)
	}
	tasks, _ = e.s.AITasks(e.ctx, e.admin)
	for _, tk := range tasks {
		if tk.Task == "review" && !slices.Equal(chainModels(tk), []string{"my-pick"}) {
			t.Errorf("review = %v after a later start", chainModels(tk))
		}
	}
}

// A first setup from the old settings' names declares every extension, as
// those deploys had; with the new names it declares what they say.
func TestGatewaySetupLegacy(t *testing.T) {
	e := newEnv(t)
	gw := httptest.NewServer(&fakeGateway{})
	defer gw.Close()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Legacy: true}); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayWith(e.ctx, GatewayExtensions...)
	if pid == 0 {
		t.Fatal("legacy first setup without all extensions")
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Model: "my-model", Extensions: []string{GatewayKey}}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Legacy: true}); err != nil {
		t.Fatal(err)
	}
	if e.s.gatewayWith(e.ctx, GatewayKey) != pid || e.s.gatewayWith(e.ctx, GatewayRoutes) != 0 {
		t.Error("a legacy start re-declared every extension")
	}
}

// A site that ran OpenLLMs before WP-1187 goes on as it was with nothing
// for a person to do: 0164 declares every extension there is, and a start
// on the old names keeps them and the chains.
func TestOpenLLMsSiteCarriesOver(t *testing.T) {
	body, err := os.ReadFile("../db/migrations/0164_llm_gateway.sql")
	if err != nil {
		t.Fatal(err)
	}
	if all := "'" + strings.Join(GatewayExtensions, ",") + "'"; !strings.Contains(string(body), all) {
		t.Fatalf("0164 doesn't declare every extension (%s)", all)
	}
	e := newEnv(t)
	gw := httptest.NewServer(&fakeGateway{})
	defer gw.Close()
	p, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{Name: str("OpenLLMs"), Kind: str("openai"), BaseURL: str(gw.URL + "/v1")})
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range aiTasks {
		if err := e.s.SetAITask(e.ctx, e.admin, tk.Task, p.ID, gatewayModels(tk.Task)[0], []ChainModel{{ProviderID: p.ID, Model: "free"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := declareGateway(e.s, p.ID); err != nil {
		t.Fatal(err)
	}
	before, _ := e.s.AITasks(e.ctx, e.admin)
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Legacy: true}); err != nil {
		t.Fatal(err)
	}
	if e.s.gatewayWith(e.ctx, GatewayExtensions...) != p.ID {
		t.Error("an extension was lost")
	}
	same := func(when string) {
		t.Helper()
		after, _ := e.s.AITasks(e.ctx, e.admin)
		for i := range before {
			if !slices.Equal(chainModels(before[i]), chainModels(after[i])) {
				t.Errorf("%s: %s: %v became %v", when, before[i].Task, chainModels(before[i]), chainModels(after[i]))
			}
		}
	}
	same("legacy start")
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Extensions: []string{GatewayKey}}); err == nil {
		t.Error("routes dropped without a model")
	}
	if e.s.gatewayWith(e.ctx, GatewayExtensions...) != p.ID {
		t.Error("extensions changed by a start that failed")
	}
	same("routes dropped without a model")
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Model: "my-model", Extensions: []string{GatewayKey}}); err != nil {
		t.Fatal(err)
	}
	after, _ := e.s.AITasks(e.ctx, e.admin)
	for _, tk := range after {
		if got := chainModels(tk); got[0] != "my-model" || slices.Contains(got[:len(got)-1], gatewayModels(tk.Task)[0]) {
			t.Errorf("routes dropped: %s = %v", tk.Task, got)
		}
	}
}

// A removed gateway provider is no gateway: what needs one doesn't find it,
// and a later start doesn't bring it back.
func TestRemovedGateway(t *testing.T) {
	e := newEnv(t)
	gw := httptest.NewServer(&fakeGateway{})
	defer gw.Close()
	g := GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}
	if err := e.s.EnsureLLMGateway(e.ctx, g); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayID(e.ctx)
	if err := e.s.DeleteAIProvider(e.ctx, e.admin, pid); err != nil {
		t.Fatal(err)
	}
	if id, with := e.s.gatewayID(e.ctx), e.s.gatewayWith(e.ctx); id != 0 || with != 0 {
		t.Errorf("after removal gatewayID = %d, gatewayWith = %d", id, with)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, g); err != nil || e.s.gatewayID(e.ctx) != 0 {
		t.Errorf("a later start = %v, gateway %d", err, e.s.gatewayID(e.ctx))
	}
}

// Existing deployments with routes active upgrade task_safety's legacy
// (gwID, "free") lead to (gwID, "extract/safety", "free") ONCE while preserving
// non-gateway fallbacks, and after that one-time migration never overwrite an
// admin who explicitly chooses "free", a custom model, or disabled task_safety
// (WP-2716, 5751.6).
func TestEnsureLLMGatewayUpgradesLegacyTaskSafety(t *testing.T) {
	e := newEnv(t)
	gw := httptest.NewServer(&fakeGateway{})
	defer gw.Close()
	other, err := e.s.CreateAIProvider(e.ctx, e.admin, AIProviderInput{Name: str("Other"), Kind: str("openai"), BaseURL: str(gw.URL)})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	gwID := e.s.gatewayID(e.ctx)

	assertChain := func(label string, want []ChainModel) {
		t.Helper()
		got, err := e.s.taskChain(e.ctx, "task_safety")
		if err != nil {
			t.Fatalf("%s: taskChain: %v", label, err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: task_safety = %+v, want %+v", label, got, want)
		}
	}
	clearMigrationSentinel := func() {
		t.Helper()
		if _, err := e.s.db.W.Exec(`DELETE FROM server_settings WHERE key = ?`, settingGatewaySafetyMigrated); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Pre-migration legacy single-entry (gwID, "free") upgrades once to [extract/safety, free].
	clearMigrationSentinel()
	if err := e.s.SetAITask(e.ctx, e.admin, "task_safety", gwID, gatewayFreeRoute, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test"}); err != nil {
		t.Fatal(err)
	}
	wantDefault := []ChainModel{
		{ProviderID: gwID, Model: gatewaySafetyPurpose},
		{ProviderID: gwID, Model: gatewayFreeRoute},
	}
	assertChain("legacy single-entry", wantDefault)

	// Idempotent on a second start.
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test"}); err != nil {
		t.Fatal(err)
	}
	assertChain("idempotent restart", wantDefault)

	// 2. Post-migration: admin explicitly selects (gwID, "free") -> MUST be respected across restarts (5751.6).
	if err := e.s.SetAITask(e.ctx, e.admin, "task_safety", gwID, gatewayFreeRoute, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	assertChain("admin explicitly selected free", []ChainModel{{ProviderID: gwID, Model: gatewayFreeRoute}})

	// 3. Pre-migration legacy lead with a non-gateway fallback upgrades the lead and keeps the fallback.
	clearMigrationSentinel()
	if err := e.s.SetAITask(e.ctx, e.admin, "task_safety", gwID, gatewayFreeRoute, []ChainModel{{ProviderID: other.ID, Model: "old-model"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	assertChain("legacy with fallback", []ChainModel{
		{ProviderID: gwID, Model: gatewaySafetyPurpose},
		{ProviderID: gwID, Model: gatewayFreeRoute},
		{ProviderID: other.ID, Model: "old-model"},
	})

	// 3b. Pre-migration legacy lead with 10 existing fallbacks caps cleanly at 10 fallbacks (11 chain entries).
	clearMigrationSentinel()
	tenFB := make([]ChainModel, 10)
	for i := range tenFB {
		tenFB[i] = ChainModel{ProviderID: other.ID, Model: fmt.Sprintf("m%d", i)}
	}
	if err := e.s.SetAITask(e.ctx, e.admin, "task_safety", gwID, gatewayFreeRoute, tenFB); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	wantCapped := append([]ChainModel{
		{ProviderID: gwID, Model: gatewaySafetyPurpose},
		{ProviderID: gwID, Model: gatewayFreeRoute},
	}, tenFB[:9]...)
	assertChain("legacy with 10 fallbacks capped at 11 total", wantCapped)

	// 4. Admin-customized model on the gateway stays untouched even pre-migration.
	clearMigrationSentinel()
	if err := e.s.SetAITask(e.ctx, e.admin, "task_safety", gwID, "admin-pick", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	assertChain("admin custom on gateway", []ChainModel{{ProviderID: gwID, Model: "admin-pick"}})

	// 5. Admin-customized chain on another provider named "free" stays untouched.
	clearMigrationSentinel()
	if err := e.s.SetAITask(e.ctx, e.admin, "task_safety", other.ID, gatewayFreeRoute, nil); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	assertChain("admin custom on other provider", []ChainModel{{ProviderID: other.ID, Model: gatewayFreeRoute}})

	// 6. Explicitly turned-off task_safety stays off.
	clearMigrationSentinel()
	if err := e.s.SetAITask(e.ctx, e.admin, "task_safety", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	assertChain("disabled task_safety", nil)

	// 7. Default [extract/safety, free] when routes are dropped switches to the stock model.
	if err := e.s.SetAITask(e.ctx, e.admin, "task_safety", gwID, gatewaySafetyPurpose, []ChainModel{{ProviderID: gwID, Model: gatewayFreeRoute}}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{APIKey: "olm_test", Model: "stock-model", Extensions: []string{}}); err != nil {
		t.Fatal(err)
	}
	assertChain("default routes dropped", []ChainModel{{ProviderID: gwID, Model: "stock-model"}})
}

// TestGatewayLive makes one real call through a gateway with routes and
// fallbacks, when LLM_GATEWAY_API_KEY and LLM_GATEWAY_URL are set:
// go test ./internal/core -run TestGatewayLive -v
func TestGatewayLive(t *testing.T) {
	key, base := os.Getenv("LLM_GATEWAY_API_KEY"), os.Getenv("LLM_GATEWAY_URL")
	if key == "" || base == "" {
		t.Skip("LLM_GATEWAY_API_KEY or LLM_GATEWAY_URL not set")
	}
	c := &httpLLM{http: EgressPolicy{}.Client(3 * time.Minute)}
	p := &AIProvider{Kind: "openai", BaseURL: gatewayBase(base), apiKey: key}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	raw, served, err := c.CompleteWithFallbacks(ctx, p, "opencode/muse-spark-1.3-contributor-free",
		[]string{"opencode/nemotron-3-ultra-free", gatewayFreeRoute}, estimateSystem,
		"Work item to estimate (task):\nTitle: Fix a typo in the README\n", estimateSchema)
	t.Logf("served by %s; answer: %s", served, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkAnswer(estimateSchema, raw); err != nil {
		t.Fatalf("the answer doesn't fit: %v", err)
	}
}

// A paid entry is its own request, after the free ones failed, and the
// gateway being rate limited doesn't skip it (WP-243).
func TestRunChainAsksAPaidModelAlone(t *testing.T) {
	e := newEnv(t)
	g := &fakeGateway{answer: `{"points": 5, "confidence": "medium", "reason": "fine"}`, served: "anthropic/claude-haiku-5-5", limited: 1}
	gw := httptest.NewServer(g)
	defer gw.Close()
	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: gw.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayID(e.ctx)
	chain := []ChainModel{{ProviderID: pid, Model: "opencode/muse-spark-*"}, {ProviderID: pid, Model: "free"},
		{ProviderID: pid, Model: "anthropic/claude-haiku-5-5", Paid: true}, {ProviderID: pid, Model: "opencode/space-bunny-free"}}
	g.mu.Lock()
	g.bodies = nil
	g.mu.Unlock()
	var out struct {
		Points int `json:"points"`
	}
	used, attempts, err := e.s.runChain(e.ctx, chain, estimateSystem, "estimate this", estimateSchema, &out, time.Minute)
	if err != nil || used.Model != "anthropic/claude-haiku-5-5" || !used.Paid || out.Points != 5 {
		t.Fatalf("used %+v, %v, %+v", used, err, attempts)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.bodies) != 2 || g.bodies[0]["fallbacks"] == nil || g.bodies[1]["model"] != "anthropic/claude-haiku-5-5" || g.bodies[1]["fallbacks"] != nil {
		t.Errorf("asked %v", g.bodies)
	}
	if fb := fmt.Sprint(g.bodies[0]["fallbacks"]); strings.Contains(fb, "haiku") {
		t.Errorf("the free request's fallbacks name the paid model: %s", fb)
	}
}

// declareGateway makes provider pid this Waypoint's LLM gateway, with every
// extension, as a deploy with the old settings has it.
func declareGateway(s *Service, pid int64) error {
	if _, err := s.db.W.Exec(`INSERT OR REPLACE INTO server_settings(key, value) VALUES (?, ?)`, settingGatewayProvider, itoa64(pid)); err != nil {
		return err
	}
	return s.setGatewayExtensions(context.Background(), GatewayExtensions)
}

// When a gateway route picks a model that returns bad_output (such as JSON
// lacking a required key), runChain excludes that model and retries the route
// so another model behind the route can answer (WP-2243).
func TestRunChainExcludesGatewayRouteModelOnBadOutput(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var seenExclude [][]string
	type reply struct {
		served string
		body   string
	}
	var queue []reply
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		var ex []string
		if raw, ok := body["exclude"].([]any); ok {
			for _, x := range raw {
				if s, ok := x.(string); ok {
					ex = append(ex, s)
				}
			}
		}
		mu.Lock()
		seenExclude = append(seenExclude, ex)
		rep := queue[0]
		if len(queue) > 1 {
			queue = queue[1:]
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if rep.served != "" {
			w.Header().Set(servedModelHeader, rep.served)
		}
		content, _ := json.Marshal(rep.body)
		_, _ = fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"content":%s}}]}`, rep.served, content)
	}))
	defer srv.Close()

	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Extensions: GatewayExtensions}); err != nil {
		t.Fatal(err)
	}
	pid := e.s.gatewayID(e.ctx)
	chain := []ChainModel{{ProviderID: pid, Model: gatewayFreeRoute}}

	// 1. Route picks claude-subscription/claude-haiku-5-5 -> lacks "kind";
	// retry excludes it and gets anthropic-credits/claude-haiku-5-5 -> ok.
	queue = []reply{
		{served: "claude-subscription/claude-haiku-5-5", body: `{"goal":0,"reason":""}`},
		{served: "anthropic-credits/claude-haiku-5-5", body: `{"kind":"contradicts","goal":1,"reason":"Sends data off the server."}`},
	}
	var ans driftAnswer
	used, attempts, err := e.s.runChain(e.ctx, chain, driftSystem, "Check pull request", driftSchema, &ans, time.Minute)
	if err != nil {
		t.Fatalf("runChain failed: %v", err)
	}
	if used.Model != "anthropic-credits/claude-haiku-5-5" || ans.Kind != DriftContradicts || ans.Goal != 1 {
		t.Fatalf("used=%+v ans=%+v", used, ans)
	}
	if len(attempts) != 2 || attempts[0].Outcome != "bad_output" || attempts[0].Model != "claude-subscription/claude-haiku-5-5" ||
		!strings.Contains(attempts[0].Error, `got keys: goal, reason`) || attempts[1].Outcome != "ok" {
		t.Fatalf("attempts = %+v", attempts)
	}
	if len(seenExclude) != 2 || len(seenExclude[0]) != 0 || !slices.Equal(seenExclude[1], []string{"claude-subscription/claude-haiku-5-5"}) {
		t.Fatalf("seenExclude = %v", seenExclude)
	}

	// 2. Bounded retries: 3 distinct bad models fail after maxBadOutputRouteRetries+1
	// attempts, and runAI reports the schema error (not "could not reach it").
	mu.Lock()
	seenExclude = nil
	queue = []reply{
		{served: "m1", body: `{}`},
		{served: "m2", body: `{"goal":0}`},
		{served: "m3", body: `{"reason":""}`},
		{served: "m4", body: `{"kind":"none","goal":0,"reason":""}`},
	}
	mu.Unlock()
	_, err = e.s.runAI(e.ctx, "task_safety", driftSystem, "Check pull request", driftSchema, &ans)
	if err == nil || !strings.Contains(err.Error(), `answer didn't fit`) || !strings.Contains(err.Error(), `lacks "kind"`) {
		t.Fatalf("bounded failure err = %v", err)
	}
	if len(seenExclude) != maxBadOutputRouteRetries+1 {
		t.Fatalf("expected %d attempts, got %d (%v)", maxBadOutputRouteRetries+1, len(seenExclude), seenExclude)
	}

	// 3. If a gateway ignores exclude and serves the same model again, stop
	// immediately instead of retrying the same model repeatedly.
	mu.Lock()
	seenExclude = nil
	queue = []reply{
		{served: "sticky/model", body: `{}`},
		{served: "sticky/model", body: `{}`},
	}
	mu.Unlock()
	_, attempts, err = e.s.runChain(e.ctx, chain, driftSystem, "Check pull request", driftSchema, &ans, time.Minute)
	if err == nil || len(attempts) != 2 {
		t.Fatalf("sticky model: attempts=%d err=%v", len(attempts), err)
	}
}

// A single non-route model (or gateway without exclude) gets one retry with a
// schema reminder on bad_output, recovering from a transient schema slip on
// structured tasks like plan stories (WP-2243).
func TestRunChainRetriesSingleModelOnceOnBadOutput(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var systems []string
	answers := []string{
		`{"i_want":"fast builds","so_that":"people ship sooner","points":["a","b"]}`,
		`{"as_a":"project owner","i_want":"fast builds","so_that":"people ship sooner","points":["a","b"]}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role, Content string
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		for _, m := range body.Messages {
			if m.Role == "system" {
				systems = append(systems, m.Content)
			}
		}
		ans := answers[0]
		if len(answers) > 1 {
			answers = answers[1:]
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		content, _ := json.Marshal(ans)
		_, _ = fmt.Fprintf(w, `{"model":"my-model","choices":[{"message":{"content":%s}}]}`, content)
	}))
	defer srv.Close()

	e.s.LLM = gatewayClient()
	if err := e.s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: srv.URL, APIKey: "olm_test", Model: "my-model"}); err != nil {
		t.Fatal(err)
	}
	var ans storyAnswer
	_, err := e.s.runAI(e.ctx, "automation", storySystem, "Plan text", storySchema, &ans)
	if err != nil {
		t.Fatalf("single-model retry failed: %v", err)
	}
	if ans.AsA != "project owner" || len(systems) != 2 || !strings.Contains(systems[1], `lacks "as_a"`) {
		t.Fatalf("ans=%+v systems=%d retrySystem=%q", ans, len(systems), systems[len(systems)-1])
	}
}

// Single-key wrapper objects such as {"result": {...}} are unwrapped only when
// the inner object satisfies the full schema; missing required fields are never
// defaulted (WP-2243).
func TestRunChainUnwrapsSingleKeyWrapperObject(t *testing.T) {
	e := newEnv(t)
	llm := &fakeLLM{answer: `{"result":{"kind":"contradicts","goal":1,"reason":"Sends data to a third party."}}`}
	e.s.LLM = llm
	if err := e.s.EnsureDefaultAI(e.ctx, "http://opencode:4096", "", "opencode/big-pickle"); err != nil {
		t.Fatal(err)
	}
	var ans driftAnswer
	if _, err := e.s.runAI(e.ctx, "task_safety", driftSystem, "Check pull request", driftSchema, &ans); err != nil {
		t.Fatalf("wrapped drift answer rejected: %v", err)
	}
	if ans.Kind != DriftContradicts || ans.Goal != 1 {
		t.Fatalf("unwrapped drift answer = %+v", ans)
	}

	// Inner object still lacking "kind" must be rejected, never defaulted to "none".
	llm.set(`{"result":{"goal":1,"reason":"Sends data to a third party."}}`)
	ans = driftAnswer{}
	if _, err := e.s.runAI(e.ctx, "task_safety", driftSystem, "Check pull request", driftSchema, &ans); err == nil {
		t.Fatalf("wrapped answer lacking kind was accepted: %+v", ans)
	}
	// Bare object lacking "kind" must also be rejected.
	llm.set(`{"goal":0,"reason":""}`)
	if _, err := e.s.runAI(e.ctx, "task_safety", driftSystem, "Check pull request", driftSchema, &ans); err == nil {
		t.Fatalf("bare answer lacking kind was accepted: %+v", ans)
	}
}

func TestExtractJSONHandlesProseBracesAndFences(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		fail bool
	}{
		{
			name: "prose with code braces before fenced json",
			in:   "The PR updates `struct { x int }` in foo.go.\n\n```json\n{\"kind\":\"none\",\"goal\":0,\"reason\":\"\"}\n```",
			want: `{"kind":"none","goal":0,"reason":""}`,
		},
		{
			name: "prose with earlier json snippet before final object",
			in:   "The change adds `{\"debug\":true}` to tests, no drift.\n\n{\"kind\":\"none\",\"goal\":0,\"reason\":\"\"}",
			want: `{"kind":"none","goal":0,"reason":""}`,
		},
		{
			name: "json string containing triple backticks",
			in:   "Answer:\n{\"kind\":\"none\",\"goal\":0,\"reason\":\"code ``` block\"}",
			want: "{\"kind\":\"none\",\"goal\":0,\"reason\":\"code ``` block\"}",
		},
		{
			name: "truncated review json left for salvage",
			in:   `{"findings":[{"claim":"one"},{"cl`,
			fail: true,
		},
		{
			name: "plain prose without json",
			in:   "Everything looks fine.",
			fail: true,
		},
	}
	for _, tc := range cases {
		got, err := extractJSON(tc.in)
		if tc.fail {
			if err == nil {
				t.Errorf("%s: got %s, want error", tc.name, got)
			}
			continue
		}
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: got (%s, %v), want %s", tc.name, got, err, tc.want)
		}
	}
}
