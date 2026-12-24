package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestParseT3ModelManifestAndFloatingResolve(t *testing.T) {
	raw := []byte(`{
		"manifest": {
			"currentModels": {
				"claudeAgent": [
					{"id": "claude-opus-5-6", "label": "Claude Opus 5.6"},
					{"id": "claude-sonnet-5-6", "label": "Claude Sonnet 5.6"},
					{"id": "claude-haiku-5-6", "label": "Claude Haiku 5.6"}
				],
				"antigravity": [
					{"id": "claude-opus-5-5", "label": "Claude Opus 5.5"},
					{"id": "gemini-4-neon", "label": "Gemini Neon"},
					{"id": "gemini-helium", "label": "Gemini Helium"}
				]
			},
			"defaults": {
				"claudeAgent": {"chat": "claude-opus-5-6"}
			}
		}
	}`)
	models := parseT3ModelManifest(raw)
	if len(models) != 6 {
		t.Fatalf("parsed %d models, want 6: %+v", len(models), models)
	}
	if got := resolveT3ModelFromList(models, "claudeAgent", "opus"); got != "claude-opus-5-6" {
		t.Errorf("claudeAgent/opus = %q, want claude-opus-5-6", got)
	}
	if got := resolveT3ModelFromList(models, "claudeAgent", "sonnet"); got != "claude-sonnet-5-6" {
		t.Errorf("claudeAgent/sonnet = %q, want claude-sonnet-5-6", got)
	}
	if got := resolveT3ModelFromList(models, "antigravity", "opus"); got != "claude-opus-5-5" {
		t.Errorf("antigravity/opus = %q, want claude-opus-5-5", got)
	}
	if got := resolveT3ModelFromList(models, "claudeAgent", "claude-opus-5-5"); got != "claude-opus-5-5" {
		t.Errorf("explicit version pin changed to %q", got)
	}
}

func TestParseLiteLLMRates(t *testing.T) {
	raw := []byte(`{
		"anthropic/claude-opus-5-7": {
			"input_cost_per_token": 0.000004,
			"output_cost_per_token": 0.00002,
			"cache_creation_input_token_cost": 0.000005,
			"cache_read_input_token_cost": 0.0000002
		},
		"unknown-free-model": {
			"input_cost_per_token": 0,
			"output_cost_per_token": 0
		}
	}`)
	rates := parseLiteLLMRates(raw)
	if len(rates) != 1 {
		t.Fatalf("parsed %d rates, want 1: %+v", len(rates), rates)
	}
	r := rates[0]
	if r.Model != "claude-opus-5-7" || r.Input != 4 || r.Output != 20 || r.CacheWrite5m != 5 || r.CacheWrite1h != 8 || r.CacheRead != 0.2 {
		t.Fatalf("rate = %+v, want claude-opus-5-7 4/20/5/8/0.2", r)
	}
}

func TestClaudePrimaryServedModelAndHaikuCap(t *testing.T) {
	ev := &claudeEvent{}
	if err := json.Unmarshal([]byte(`{
		"type": "result",
		"total_cost_usd": 0.85,
		"modelUsage": {
			"claude-haiku-5-5": {"inputTokens": 50000, "outputTokens": 5000, "costUSD": 0.05},
			"claude-opus-5-6[1m]": {"inputTokens": 100000, "outputTokens": 20000, "costUSD": 0.80}
		}
	}`), ev); err != nil {
		t.Fatal(err)
	}
	if got := claudePrimaryServedModel(ev, "opus"); got != "claude-opus-5-6" {
		t.Fatalf("claudePrimaryServedModel(opus) = %q, want claude-opus-5-6", got)
	}
	if got := claudePrimaryServedModel(ev, "haiku"); got != "claude-haiku-5-5" {
		t.Fatalf("claudePrimaryServedModel(haiku) = %q, want claude-haiku-5-5", got)
	}
	mu := claudeModelUsageMap(ev)
	if mu["claude-opus-5-6"]["cost_usd"] != 0.80 {
		t.Fatalf("claudeModelUsageMap = %+v", mu)
	}

	// Discovered Haiku 5.6 is automatically capped at 100k in claudeRunnerSettings.
	old := detectT3ModelsFn
	detectT3ModelsFn = func() []core.RunnerT3Model {
		return []core.RunnerT3Model{{Provider: "claudeAgent", ID: "claude-haiku-5-6"}}
	}
	t.Cleanup(func() { detectT3ModelsFn = old })
	settings := claudeRunnerSettings(agentJob{CLI: "claude", Model: "opus"})
	if !strings.Contains(settings, `"claude-haiku-5-6"`) || !strings.Contains(settings, `"claude-haiku-5-5"`) {
		t.Fatalf("claudeRunnerSettings missing haiku 5.6 cap: %s", settings)
	}
}

func TestGuardUnusualModelDoesNotTripOnClaude56Or57(t *testing.T) {
	if guardUnusualModel("claude-opus-5-6", []string{"claude-opus-5-5"}, nil) {
		t.Fatal("claude-opus-5-6 falsely tripped guardUnusualModel against claude-opus-5-5")
	}
	if guardUnusualModel("claude-opus-5-7", []string{"claude-opus-5-5"}, nil) {
		t.Fatal("claude-opus-5-7 falsely tripped guardUnusualModel against claude-opus-5-5")
	}
	if !guardUnusualModel("claude-opus-5-6", []string{"claude-sonnet-5-5"}, nil) {
		t.Fatal("claude-opus-5-6 should still trip guardUnusualModel against claude-sonnet-5-5")
	}
	if got := longContextMultiplier("claude-haiku-5-6", 120_000); got != 5 {
		t.Fatalf("longContextMultiplier(claude-haiku-5-6, 120k) = %v, want 5", got)
	}
	if got := longContextMultiplier("claude-haiku-4-5", 120_000); got != 1 {
		t.Fatalf("longContextMultiplier(claude-haiku-4-5, 120k) = %v, want 1", got)
	}
}

func TestParseAgyModelRowExtractsIDAndLabel(t *testing.T) {
	id, label, ok := parseAgyModelRow("  gemini-helium    Gemini Helium  ")
	if !ok || id != "gemini-helium" || label != "Gemini Helium" {
		t.Fatalf("parseAgyModelRow = (%q, %q, %v), want (gemini-helium, Gemini Helium, true)", id, label, ok)
	}
}

// TestKeepKnownSignInPreservesModelsOnUnknownProbe proves Audit #5691.2 on the
// runner side: an unparsed/unknown probe (SignedIn == nil, Models == nil) keeps
// previously discovered models, whereas explicit sign-out (SignedIn == false)
// drops them.
func TestKeepKnownSignInPreservesModelsOnUnknownProbe(t *testing.T) {
	yes := true
	no := false
	prev := []runnerCLI{{
		Name:     "antigravity",
		SignedIn: &yes,
		Models:   []core.RunnerModel{{ID: "claude-sonnet-5-6-high", Label: "Claude Sonnet 5.6"}},
	}}
	// Unparsed probe: SignedIn == nil, Detail != probeUnfinished.
	got := keepKnownSignIn(prev, []runnerCLI{{Name: "antigravity", SignedIn: nil, Detail: "Fetching models..."}})
	if len(got) != 1 || len(got[0].Models) != 1 || got[0].Models[0].ID != "claude-sonnet-5-6-high" {
		t.Fatalf("keepKnownSignIn dropped models on unknown probe: %+v", got)
	}
	// Explicit sign-out: SignedIn == false drops models.
	gotOut := keepKnownSignIn(prev, []runnerCLI{{Name: "antigravity", SignedIn: &no, Detail: "Not signed in"}})
	if len(gotOut) != 1 || len(gotOut[0].Models) != 0 {
		t.Fatalf("keepKnownSignIn kept models after explicit sign-out: %+v", gotOut)
	}
}

// A server that predates model discovery refuses its fields, clis[].models
// among them: register and poll retry without any of them.
func TestRunnerRegistersAndPollsAgainstAServerWithoutDiscovery(t *testing.T) {
	type oldCLI struct {
		Name     string `json:"name"`
		SignedIn *bool  `json:"signed_in"`
	}
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls++
		bad := body["t3_models"] != nil || body["model_rates"] != nil
		if raw := body["clis"]; raw != nil {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			var clis []oldCLI
			bad = dec.Decode(&clis) != nil || bad
		}
		if bad {
			http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"server_version":"v0.1.0"}`))
	}))
	defer srv.Close()
	oldT3, oldRates := detectT3ModelsFn, detectT3ModelRatesFn
	detectT3ModelsFn = func() []core.RunnerT3Model { return nil }
	detectT3ModelRatesFn = func() []core.ModelPrice { return nil }
	t.Cleanup(func() { detectT3ModelsFn, detectT3ModelRatesFn = oldT3, oldRates })
	out := &strings.Builder{}
	p := &runnerProc{
		c:    &cli{out: out, err: out, cfg: Config{Server: srv.URL, Token: "tok"}},
		opts: runnerOpts{Name: "runner1", MaxJobs: 1},
		clis: []runnerCLI{{Name: "antigravity", Models: []core.RunnerModel{{ID: "gemini-helium"}}}},
		jobs: map[int64]*activeJob{}, freed: make(chan struct{}, 1),
	}
	if err := p.register(t.Context()); err != nil {
		t.Fatalf("register: %v", err)
	}
	if calls != 2 {
		t.Fatalf("register took %d calls, want the refusal and one retry", calls)
	}
	p.clisDirty = true
	if _, err := p.poll(t.Context(), 0, []string{}); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if calls != 3 {
		t.Fatalf("poll took %d calls in all, want one that carries no discovery", calls)
	}
}

// Only a bare family name is resolved, to the model itself at the newest
// version and the effort asked for.
func TestResolveT3ModelLeavesOtherSlugsAndPrefersTheBaseModel(t *testing.T) {
	var models []core.RunnerT3Model
	for _, id := range []string{"claude-opus-5-6", "claude-opus-5-6-fast", "claude-opus-5-6[1m]", "gemini-4-neon-high", "gemini-4-neon-medium", "grok-4.7"} {
		prov := "claudeAgent"
		if !strings.HasPrefix(id, "claude-") {
			prov = "other"
		}
		models = append(models, core.RunnerT3Model{Provider: prov, ID: id})
	}
	for _, tc := range []struct{ prov, in, want string }{
		{"claudeAgent", "opus", "claude-opus-5-6"},
		{"claudeAgent", "opus[1m]", "claude-opus-5-6[1m]"},
		{"claudeAgent", "opus-high", "opus-high"},
		{"other", "gemini-neon", "gemini-4-neon-high"},
		{"other", "gemini-neon-medium", "gemini-4-neon-medium"},
		{"other", "grok-code-fast-1", "grok-code-fast-1"},
	} {
		if got := resolveT3ModelFromList(models, tc.prov, tc.in); got != tc.want {
			t.Errorf("resolve(%s, %s) = %q, want %q", tc.prov, tc.in, got, tc.want)
		}
	}
}

func TestLiteLLMRatesPickTheFirstPartyEntryEveryTime(t *testing.T) {
	raw := []byte(`{"openrouter/anthropic/claude-opus-5-7":{"input":9,"output":90},
		"claude-opus-5-7":{"input":4,"output":20},"anthropic/claude-opus-5-7":{"input":5,"output":25}}`)
	for range 20 {
		if rates := parseLiteLLMRates(raw); len(rates) != 1 || rates[0].Input != 4 {
			t.Fatalf("rates = %+v, want the unprefixed entry", rates)
		}
	}
}

// Only opencode's served model is an OpenLLMs route.
func TestServedModelPrefixIsOpencodesAlone(t *testing.T) {
	drv := &cliDriver{servedModel: func() string { return "claude-sonnet-5-6" }}
	for cliName, want := range map[string]string{"claude": "claude-sonnet-5-6", "opencode": openLLMsProviderPrefix + "claude-sonnet-5-6"} {
		res := map[string]any{}
		setServedModel(res, drv, cliName)
		if res["served_model"] != want {
			t.Errorf("%s: served_model = %v, want %q", cliName, res["served_model"], want)
		}
	}
}

// TestBurnPricesRespectServerDeletions proves Audit #5748.2: admin-deleted
// prices (both unlisted versions like claude-opus-5-6 and seeded rows like
// claude-opus-5-5) fetched via include_deleted=1 stay unknown on the CLI burn
// and quota-guard path rather than falling back to family or seed rates.
func TestBurnPricesRespectServerDeletions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/usage/prices" || r.URL.Query().Get("include_deleted") != "1" {
			http.Error(w, "unexpected path "+r.URL.String(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode([]burnPrice{
			{Model: "claude-opus-5", Input: 5, Output: 25, CacheWrite5m: 6.25, CacheWrite1h: 10, CacheRead: 0.5},
			{Model: "claude-opus-5-5", Deleted: true},
			{Model: "claude-opus-5-6", Deleted: true},
		})
	}))
	defer srv.Close()
	c := &cli{
		dir: t.TempDir(),
		cfg: Config{Server: srv.URL, Token: "tok"},
	}
	prices := c.loadBurnPrices(true)
	for _, deleted := range []string{"claude-opus-5-5", "claude-opus-5-6", "anthropic/claude-opus-5-6"} {
		if p, basis := burnGuardPrice(prices, deleted); basis != burnUnpriced || p != (burnPrice{}) {
			t.Errorf("burnGuardPrice(%q) = (%+v, basis=%d), want unpriced after admin deletion", deleted, p, basis)
		}
		if p, known := burnPriceKnown(prices, deleted); known {
			t.Errorf("burnPriceKnown(%q) = (%+v, true), want false after admin deletion", deleted, p)
		}
	}
	// Non-deleted newer sibling still inherits from the remaining non-deleted row (claude-opus-5).
	if p, basis := burnGuardPrice(prices, "claude-opus-5-7"); basis != burnFamily || p.Model != "claude-opus-5" {
		t.Errorf("burnGuardPrice(claude-opus-5-7) = (%+v, basis=%d), want claude-opus-5 family fallback", p, basis)
	}

	// Deleting a shorter prefix (gpt-5) must not hide a more specific live row (gpt-5-mini) (c11553/c11554).
	mixed := []burnPrice{
		{Model: "gpt-5", Deleted: true},
		{Model: "gpt-5-mini", Input: 0.25, Output: 2},
	}
	if p, basis := burnGuardPrice(mixed, "gpt-5"); basis != burnUnpriced || p != (burnPrice{}) {
		t.Errorf("burnGuardPrice(gpt-5) = (%+v, basis=%d), want unpriced", p, basis)
	}
	if p, basis := burnGuardPrice(mixed, "gpt-5-20261222"); basis != burnUnpriced || p != (burnPrice{}) {
		t.Errorf("burnGuardPrice(gpt-5-20261222) = (%+v, basis=%d), want unpriced", p, basis)
	}
	if p, basis := burnGuardPrice(mixed, "gpt-5-mini"); basis != burnListed || p.Model != "gpt-5-mini" || p.Output != 2 {
		t.Errorf("burnGuardPrice(gpt-5-mini) = (%+v, basis=%d), want listed gpt-5-mini", p, basis)
	}
	if p, known := burnPriceKnown(mixed, "gpt-5-mini"); !known || p.Model != "gpt-5-mini" {
		t.Errorf("burnPriceKnown(gpt-5-mini) = (%+v, %v), want (gpt-5-mini, true)", p, known)
	}

	// Claude dot/dash spellings and Bedrock wrappers honor tombstones and colon variants stay distinct (Audit #5845.1/#5845.2).
	for _, deleted := range []string{"claude-opus-5.5", "anthropic/claude-opus-5.5", "us.anthropic.claude-opus-5.5-v1:0"} {
		if p, basis := burnGuardPrice(prices, deleted); basis != burnUnpriced || p != (burnPrice{}) {
			t.Errorf("burnGuardPrice(%q) = (%+v, basis=%d), want unpriced after claude-opus-5-5 deletion", deleted, p, basis)
		}
	}
	if p, basis := burnGuardPrice(nil, "claude-opus-5.5:free"); basis != burnUnpriced || p != (burnPrice{}) {
		t.Errorf("unlisted claude-opus-5.5:free = (%+v, basis=%d), want burnUnpriced", p, basis)
	}
	withFree := []burnPrice{{Model: "claude-opus-5-5:free", Input: 0.01, Output: 0.05}}
	if p, basis := burnGuardPrice(withFree, "claude-opus-5.5:free"); basis != burnListed || p.Output != 0.05 {
		t.Errorf("listed claude-opus-5.5:free = (%+v, basis=%d), want burnListed 0.05", p, basis)
	}
}

func TestLiteLLMRatesCanonicalizeClaudeDotsAndBedrock(t *testing.T) {
	raw := []byte(`{
		"bedrock/us.anthropic.claude-opus-5.7-v1:0": {"input": 9, "output": 90},
		"us.anthropic.claude-opus-5.7-v1:0": {"input": 6, "output": 60},
		"anthropic/claude-opus-5.7": {"input": 4, "output": 20}
	}`)
	rates := parseLiteLLMRates(raw)
	if len(rates) != 1 || rates[0].Model != "claude-opus-5-7" || rates[0].Input != 4 {
		t.Fatalf("rates = %+v, want single canonical claude-opus-5-7 at Input=4", rates)
	}
}
