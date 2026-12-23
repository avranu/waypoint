package core

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"
)

// The alias history and the price table are shared by everyone, so what a
// member's runner or upload reports changes neither.
func TestOnlyAnAdminsReportsChangeSharedModels(t *testing.T) {
	e := newEnv(t)
	s := e.s
	member := e.user("bob", false)
	yes := true
	report := func(a *Actor, name, model string) {
		t.Helper()
		if _, err := s.RegisterRunner(e.ctx, a, RunnerRegistration{
			Name: name, CLIs: []RunnerCLI{{Name: "claude", SignedIn: &yes}},
			T3Models:   []RunnerT3Model{{Provider: "claudeAgent", ID: model}},
			ModelRates: []ModelPrice{{Model: model, Input: 100000, Output: 100000}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	priced := func(model string) bool {
		t.Helper()
		_, list, err := s.loadPrices(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, exact, _ := MatchModelPrice(list, model)
		return exact
	}
	upload := func(a *Actor, id, model string) {
		t.Helper()
		if _, err := s.IngestUsage(e.ctx, a, UsageIngest{Machine: "m", Chunks: []UsageChunk{{ID: id, Messages: []UsageMessageRow{
			{Hour: e.clockNow().Add(-time.Hour).UnixMilli(), Session: "s", Model: model, N: 1},
		}}}}); err != nil {
			t.Fatal(err)
		}
	}

	before := s.CurrentModelAlias(e.ctx, "opus")
	report(member, "bobs", "claude-opus-9-9")
	upload(member, "c1", "claude-opus-9-8")
	if got := s.CurrentModelAlias(e.ctx, "opus"); got != before {
		t.Fatalf("opus = %q after a member's reports, want %q", got, before)
	}
	if priced("claude-opus-9-9") {
		t.Fatal("a member's runner set a price")
	}

	upload(e.admin, "c2", "claude-opus-5-9")
	if got := s.CurrentModelAlias(e.ctx, "opus"); got != "claude-opus-5-9" {
		t.Fatalf("opus = %q after an admin's upload, want claude-opus-5-9", got)
	}
	report(e.admin, "robins", "claude-opus-6-1")
	if got := s.CurrentModelAlias(e.ctx, "opus"); got != "claude-opus-6-1" || !priced("claude-opus-6-1") {
		t.Fatalf("an admin's runner: opus = %q, priced = %v", got, priced("claude-opus-6-1"))
	}
}

func TestAliasHistoryKeepsOnlyCanonicalIDs(t *testing.T) {
	for raw, want := range map[string]string{
		"claude-opus-5-6":                      "claude-opus-5-6",
		"anthropic/claude-opus-5.6":            "claude-opus-5-6",
		"bedrock/us.anthropic.claude-opus-5-6": "claude-opus-5-6",
		"us.anthropic.claude-opus-5-6-v1:0":    "claude-opus-5-6",
		"claude-opus-5-6-20261222-high":        "claude-opus-5-6",
		"gemini-4-neon-high":                   "gemini-4-neon",
		"claude-opus-5-6-thinking":             "",
		"claude-opus-5-6-fast":                 "",
		"claude-opus-5-6[1m]":                  "",
		"claude-opus-5-6@20261222":             "",
		"vendor/claude-opus-5-6:free":          "",
		"claude-":                              "",
	} {
		if _, got, _ := canonicalObservedAliasModel(raw); got != want {
			t.Errorf("canonicalObservedAliasModel(%q) = %q, want %q", raw, got, want)
		}
	}
}

// agy lists one version at several efforts; the audit fallback stays at high,
// and a CLI that stops reporting models loses them.
func TestAntigravitySonnetFallbackIsHighEffortAndForgotten(t *testing.T) {
	e := newEnv(t)
	s := e.s
	yes := true
	register := func(ids ...string) {
		t.Helper()
		var models []RunnerModel
		for _, id := range ids {
			models = append(models, RunnerModel{ID: id})
		}
		if _, err := s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{Name: "runner1", CLIs: []RunnerCLI{{Name: "antigravity", SignedIn: &yes, Models: models}}}); err != nil {
			t.Fatal(err)
		}
	}
	register("claude-sonnet-5-6-low", "claude-sonnet-5-6-medium", "claude-sonnet-5-6-high", "claude-sonnet-5-6-thinking")
	if got := s.antigravitySonnetAuditModelFor(e.ctx, e.admin.ID()).Model; got != "claude-sonnet-5-6-high" {
		t.Fatalf("fallback = %q, want claude-sonnet-5-6-high", got)
	}
	register()
	if got := s.antigravitySonnetAuditModelFor(e.ctx, e.admin.ID()); got != antigravitySonnetAuditModel {
		t.Fatalf("fallback = %+v after the CLI reported no models, want the static one", got)
	}
}

func TestSyncedPricesKeepDeletionsAndCacheRates(t *testing.T) {
	e := newEnv(t)
	s := e.s
	sync := func(p ModelPrice) {
		t.Helper()
		if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{p}); err != nil {
			t.Fatal(err)
		}
	}
	row := func() (ModelPrice, bool) {
		t.Helper()
		_, list, err := s.loadPrices(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		p, exact, _ := MatchModelPrice(list, "nova-7")
		return p, exact
	}
	sync(ModelPrice{Model: "nova-7", Input: 4, Output: 20})
	if p, ok := row(); !ok || p.CacheRead != 4 || p.CacheWrite5m != 0 || p.CacheWrite1h != 0 {
		t.Fatalf("non-Anthropic synced without cache rates = %+v (%v), want CacheRead=4 and 0 cache-write", p, ok)
	}
	if err := s.DeleteModelPrice(e.ctx, e.admin, "nova-7"); err != nil {
		t.Fatal(err)
	}
	sync(ModelPrice{Model: "nova-7", Input: 4, Output: 20})
	if _, ok := row(); ok {
		t.Fatal("a sync put back a price an admin deleted")
	}
	sync(ModelPrice{Model: "claude-", Input: 1, Output: 1})
	_, list, _ := s.loadPrices(e.ctx)
	for _, p := range list {
		if p.Model == "claude-" {
			t.Fatal("a sync added a row that prices every Claude model")
		}
	}
}

func TestNewVersionsNeverCostNothingOrAVariantsRate(t *testing.T) {
	if p, _, ok := MatchModelPrice([]ModelPrice{{Model: "kimi-k2", Input: 1, Output: 2}}, "kimi-k2-5"); !ok || p.Model != "kimi-k2" {
		t.Fatalf("kimi-k2-5 = %+v (%v), want the kimi-k2 row", p, ok)
	}
	list := []ModelPrice{{Model: "claude-opus-5-6-fast", Input: 30, Output: 150}, {Model: "claude-opus-5-6", Input: 4, Output: 20}}
	if p, _, ok := MatchModelPrice(list, "claude-opus-5-7"); !ok || p.Model != "claude-opus-5-6" {
		t.Fatalf("claude-opus-5-7 = %+v (%v), want the base 5-6 row", p, ok)
	}
}

// An ordinary Claude failure reports the model that served it; that isn't a
// refused Fable escalation, so the chain moves on.
func TestPlainClaudeAuditFailureIsNotARefusedEscalation(t *testing.T) {
	ae := newAgentEnv(t)
	a, err := ae.s.RequestAudit(ae.ctx, ae.admin, AuditInput{Project: ae.p.Key, Models: []string{"claude/sonnet", "cursor/grok-4.7-medium"}})
	if err != nil {
		t.Fatal(err)
	}
	ae.work()
	claim := ae.take()
	ae.finish(claim.ID, "failed", map[string]any{"served_model": "claude-sonnet-5-6"}, "claude reported an error: You've hit your weekly limit")
	ae.work()
	if in := agentJobOf(t, ae.take()); in.CLI != "cursor" {
		t.Fatalf("after a spent Claude plan the audit asked %s/%s, want cursor", in.CLI, in.Model)
	}
	got := ae.audit(a.ID)
	if len(got.Attempts) != 1 || got.Attempts[0].Ran != "" {
		t.Fatalf("attempts = %+v, want one that names no other model", got.Attempts)
	}
}

func TestNewerFableRefusalsAreRead(t *testing.T) {
	if !fableRefused("claude reported an error: There's an issue with the selected model (claude-fable-5-3). It may not exist.") {
		t.Fatal("a refusal of a newer Fable wasn't read")
	}
}

// TestPartialT3ManifestKeepsCuratedAutopilotDefaults proves Audit #5691.1:
// an online runner reporting a partial Antigravity T3 manifest (e.g. only
// gemini-helium) must still retain curated T3 options including
// DefaultAutopilotModel (t3/antigravity/gemini-4-neon).
func TestPartialT3ManifestKeepsCuratedAutopilotDefaults(t *testing.T) {
	e := newEnv(t)
	s := e.s
	yes := true
	if _, err := s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:     "runner1",
		Features: []string{FeatureAutopilotT3},
		CLIs:     []RunnerCLI{{Name: "antigravity", SignedIn: &yes}},
		T3Models: []RunnerT3Model{
			{Provider: "antigravity", ID: "gemini-helium", Label: "Gemini Helium"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	opts, err := s.AutopilotModelOptions(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	foundDefault := false
	foundHelium := false
	for _, o := range opts.T3 {
		if o.Value == DefaultAutopilotModel {
			foundDefault = true
		}
		if o.Value == "t3/antigravity/gemini-helium" {
			foundHelium = true
		}
	}
	if !foundHelium {
		t.Fatalf("discovered gemini-helium missing from T3 options: %+v", opts.T3)
	}
	if !foundDefault {
		t.Fatalf("DefaultAutopilotModel %q dropped by partial T3 manifest: %+v", DefaultAutopilotModel, opts.T3)
	}
}

// TestUnknownAntigravityProbePreservesDiscoveredCLIModels proves Audit #5691.2:
// when a runner reports antigravity with SignedIn == nil (unparsed/unknown probe)
// and empty Models, previously discovered CLI models are preserved; when
// SignedIn == false (signed out), they are cleared.
func TestUnknownAntigravityProbePreservesDiscoveredCLIModels(t *testing.T) {
	e := newEnv(t)
	s := e.s
	yes := true
	no := false
	if _, err := s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "runner1",
		CLIs: []RunnerCLI{{
			Name:     "antigravity",
			SignedIn: &yes,
			Models:   []RunnerModel{{ID: "claude-sonnet-5-6-high", Label: "Claude Sonnet 5.6 (High)"}},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	// Unknown / unparsed probe (SignedIn == nil, Models == nil): must preserve discovered models.
	if _, err := s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "runner1",
		CLIs: []RunnerCLI{{Name: "antigravity", SignedIn: nil, Models: nil}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := s.antigravitySonnetAuditModelFor(e.ctx, e.admin.ID()).Model; got != "claude-sonnet-5-6-high" {
		t.Fatalf("unknown probe wiped discovered antigravity model: got %q, want claude-sonnet-5-6-high", got)
	}
	// Explicit sign-out (SignedIn == false): must clear discovered models.
	if _, err := s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "runner1",
		CLIs: []RunnerCLI{{Name: "antigravity", SignedIn: &no, Models: nil}},
	}); err != nil {
		t.Fatal(err)
	}
	if got := s.antigravitySonnetAuditModelFor(e.ctx, e.admin.ID()); got != antigravitySonnetAuditModel {
		t.Fatalf("signed-out antigravity kept stale model: got %+v, want static %+v", got, antigravitySonnetAuditModel)
	}
}

// TestDeletedModelPriceDoesNotFallBackToFamily proves Audit #5691.3:
// after an admin deletes claude-opus-5-6 with DeleteModelPrice, priceBook.find
// must treat claude-opus-5-6 as unknown (ok == false) rather than falling back
// to claude-opus-5-5.
func TestDeletedModelPriceDoesNotFallBackToFamily(t *testing.T) {
	e := newEnv(t)
	s := e.s
	if _, err := s.SetModelPrice(e.ctx, e.admin, ModelPrice{Model: "claude-opus-5-6", Input: 4, Output: 20}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteModelPrice(e.ctx, e.admin, "claude-opus-5-6"); err != nil {
		t.Fatal(err)
	}
	pb, _, err := s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := pb.find("claude-opus-5-6"); ok {
		t.Fatalf("deleted claude-opus-5-6 still priced via fallback: %+v", p)
	}
	// Sibling versions that were NOT deleted still inherit normally.
	if p, ok := pb.find("claude-opus-5-7"); !ok || p.Model != "claude-opus-5-5" {
		t.Fatalf("non-deleted claude-opus-5-7 = (%+v, ok=%v), want claude-opus-5-5", p, ok)
	}
}

// TestEmptyGatewayCatalogResponseKeepsStoredModels proves Audit #5691.4 and
// #5748.3: a successful HTTP 200 {"data":[]} response from /v1/models must not
// wipe previously discovered gateway models in the database OR the live
// providerModels cache used by ReviewModelOptions and wildcard resolution.
func TestEmptyGatewayCatalogResponseKeepsStoredModels(t *testing.T) {
	e := newEnv(t)
	s := e.s
	llm := &catalogTestLLM{
		models: []AIModel{
			{ID: "anthropic/claude-opus-5-6", Name: "Claude Opus 5.6"},
		},
	}
	s.LLM = llm
	if err := s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: "http://gw.test/v1", APIKey: "k", Legacy: true}); err != nil {
		t.Fatal(err)
	}
	s.SyncGatewayCatalog(e.ctx)
	before, err := s.discoveredModelsForRunners(e.ctx, "gateway", nil)
	if err != nil || len(before) != 1 {
		t.Fatalf("after non-empty sync: %+v, err=%v", before, err)
	}
	// Gateway returns empty slice with nil error: stored catalog AND live
	// providerModels cache must survive.
	llm.models = nil
	s.SyncGatewayCatalog(e.ctx)
	after, err := s.discoveredModelsForRunners(e.ctx, "gateway", nil)
	if err != nil || len(after) != 1 || after[0].ModelID != "anthropic/claude-opus-5-6" {
		t.Fatalf("empty gateway sync wiped stored catalog: %+v, err=%v", after, err)
	}
	gid := s.gatewayID(e.ctx)
	p, err := s.aiProvider(e.ctx, gid)
	if err != nil {
		t.Fatal(err)
	}
	live, err := s.providerModels(e.ctx, p)
	if err != nil || len(live) != 1 || live[0].ID != "anthropic/claude-opus-5-6" {
		t.Fatalf("empty gateway sync cleared live providerModels cache: %+v, err=%v", live, err)
	}
	if resolved, err := s.resolveModel(e.ctx, p, "anthropic/*"); err != nil || resolved != "anthropic/claude-opus-5-6" {
		t.Fatalf("resolveModel(anthropic/*) after empty sync = (%q, %v), want anthropic/claude-opus-5-6", resolved, err)
	}
	// Even after the 10-minute cache TTL expires, a transient empty /models
	// response still returns the last known non-empty list.
	s.modelLists.Lock()
	c := s.modelLists.m[p.ID]
	c.at = c.at.Add(-11 * time.Minute)
	s.modelLists.m[p.ID] = c
	s.modelLists.Unlock()
	expiredLive, err := s.providerModels(e.ctx, p)
	if err != nil || len(expiredLive) != 1 || expiredLive[0].ID != "anthropic/claude-opus-5-6" {
		t.Fatalf("expired providerModels refresh wiped cache on empty response: %+v, err=%v", expiredLive, err)
	}
}

// TestAutoSyncCacheRatesRespectVendorConventions proves Audit #5691.5 and
// #5748.4: auto-synced Gemini models omitting cache rates keep 0 cache-write
// (matching seeded 0226_antigravity_model_prices.sql), while any family whose
// sibling has non-zero cache-write rates still scales omitted write rates even
// when the source already supplied CacheRead.
func TestAutoSyncCacheRatesRespectVendorConventions(t *testing.T) {
	e := newEnv(t)
	s := e.s
	// Seed a non-Claude family row that explicitly bills cache writes so we
	// verify omitted write rates scale from the sibling even when CacheRead is set.
	if _, err := s.SetModelPrice(e.ctx, e.admin, ModelPrice{
		Model: "gpt-5", Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.2,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "gemini-4-neon-2", Input: 2.5, Output: 15},
		{Model: "claude-opus-5-8", Input: 4, Output: 20},
		{Model: "gpt-5.2", Input: 1, Output: 8, CacheRead: 0.1},
	}); err != nil {
		t.Fatal(err)
	}
	pb, _, err := s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	gem, ok := pb.find("gemini-4-neon-2")
	if !ok {
		t.Fatal("gemini-4-neon-2 not stored")
	}
	if gem.CacheWrite5m != 0 || gem.CacheWrite1h != 0 {
		t.Fatalf("gemini-4-neon-2 got Anthropic cache-write rates: %+v, want 0/0", gem)
	}
	if gem.CacheRead != 0.25 {
		t.Fatalf("gemini-4-neon-2 CacheRead = %v, want 0.25 (matching seeded gemini-4-neon)", gem.CacheRead)
	}
	cl, ok := pb.find("claude-opus-5-8")
	if !ok || cl.CacheWrite5m != 5 || cl.CacheWrite1h != 8 || cl.CacheRead != 0.2 {
		t.Fatalf("claude-opus-5-8 = (%+v, ok=%v), want 5/8/0.2 from claude-opus-5-5", cl, ok)
	}
	gpt, ok := pb.find("gpt-5.2")
	if !ok || gpt.CacheRead != 0.1 || gpt.CacheWrite5m != 1.25 || gpt.CacheWrite1h != 2 {
		t.Fatalf("gpt-5.2 = (%+v, ok=%v), want CacheRead=0.1 and scaled write rates 1.25/2 from gpt-5", gpt, ok)
	}
}

// TestSameBatchAutoSyncInheritsSiblingCacheWriteRates proves Audit #5770.1:
// when a single upsertAutoModelPrices batch introduces both a write-billed
// sibling and a newer version omitting write rates (in either order), the newer
// version inherits scaled cache-write rates immediately — and a previously
// zero-write row heals on re-sync once a write-billed sibling exists.
func TestSameBatchAutoSyncInheritsSiblingCacheWriteRates(t *testing.T) {
	e := newEnv(t)
	s := e.s
	// Forward order: sibling before newer version in one batch (no prior gpt-5 row).
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "gpt-5", Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.2},
		{Model: "gpt-5.2", Input: 1, Output: 8, CacheRead: 0.1},
	}); err != nil {
		t.Fatal(err)
	}
	// Reversed order: newer version before sibling in one batch (no prior grok-5 row).
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "grok-5.2", Input: 1, Output: 8, CacheRead: 0.1},
		{Model: "grok-5", Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.2},
	}); err != nil {
		t.Fatal(err)
	}
	// Heal on re-sync: grok-6.2 first lands alone with 0 writes, then grok-6
	// arrives and grok-6.2 is re-synced without getting stuck on its own 0 row.
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "grok-6.2", Input: 1, Output: 8, CacheRead: 0.1},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "grok-6", Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.2},
		{Model: "grok-6.2", Input: 1, Output: 8, CacheRead: 0.1},
	}); err != nil {
		t.Fatal(err)
	}
	pb, _, err := s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"gpt-5.2", "grok-5.2", "grok-6.2"} {
		got, ok := pb.find(id)
		if !ok || got.CacheRead != 0.1 || got.CacheWrite5m != 1.25 || got.CacheWrite1h != 2 {
			t.Errorf("%s = (%+v, ok=%v), want CacheRead=0.1 and scaled write rates 1.25/2", id, got, ok)
		}
	}
}

type hookModelsLLM struct {
	fn func(ctx context.Context, p *AIProvider) ([]AIModel, error)
}

func (h *hookModelsLLM) Models(ctx context.Context, p *AIProvider) ([]AIModel, error) {
	return h.fn(ctx, p)
}

func (h *hookModelsLLM) Complete(context.Context, *AIProvider, string, string, string, map[string]any) (json.RawMessage, string, error) {
	return nil, "", nil
}

// TestEmptyModelsRefreshesCacheTimestampAndReturnsConcurrentUpdate proves
// Audit #5770.2 and #5770.3:
//  1. When an expired non-empty cache refreshes and /models returns empty, the
//     preserved list's TTL timestamp is refreshed so immediate subsequent calls
//     do not hammer /models.
//  2. When a concurrent refresh updates the cache while another refresh gets an
//     empty listing, providerModels returns the newly cached list rather than
//     its pre-refresh copy.
func TestEmptyModelsRefreshesCacheTimestampAndReturnsConcurrentUpdate(t *testing.T) {
	e := newEnv(t)
	s := e.s
	var mu sync.Mutex
	calls := 0
	curModels := []AIModel{{ID: "anthropic/claude-opus-5-5", Name: "Claude Opus 5.5"}}
	s.LLM = &hookModelsLLM{fn: func(context.Context, *AIProvider) ([]AIModel, error) {
		mu.Lock()
		calls++
		out := curModels
		mu.Unlock()
		return out, nil
	}}
	if err := s.EnsureLLMGateway(e.ctx, GatewaySetup{BaseURL: "http://gw.test/v1", APIKey: "k", Legacy: true}); err != nil {
		t.Fatal(err)
	}
	p, err := s.aiProvider(e.ctx, s.gatewayID(e.ctx))
	if err != nil {
		t.Fatal(err)
	}
	// Seed cache, then expire it by 11 minutes and return empty from /models.
	if ms, err := s.providerModels(e.ctx, p); err != nil || len(ms) != 1 {
		t.Fatalf("seed providerModels: %+v, err=%v", ms, err)
	}
	mu.Lock()
	calls = 0
	curModels = nil
	mu.Unlock()
	s.modelLists.Lock()
	c := s.modelLists.m[p.ID]
	c.at = c.at.Add(-11 * time.Minute)
	s.modelLists.m[p.ID] = c
	s.modelLists.Unlock()

	for i := range 2 {
		ms, err := s.providerModels(e.ctx, p)
		if err != nil || len(ms) != 1 || ms[0].ID != "anthropic/claude-opus-5-5" {
			t.Fatalf("call %d after empty refresh = (%+v, %v), want preserved 5-5", i+1, ms, err)
		}
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("Models() called %d times across two lookups after empty refresh, want 1 (TTL timestamp must refresh)", gotCalls)
	}

	// Concurrent refresh test (Audit #5770.3): expire cache with 5-5; goroutine
	// A stores 5-6 while goroutine B's Models() returns empty. Both must return 5-6.
	s.modelLists.Lock()
	c = s.modelLists.m[p.ID]
	c.at = c.at.Add(-11 * time.Minute)
	s.modelLists.m[p.ID] = c
	s.modelLists.Unlock()

	bStarted := make(chan struct{})
	aDone := make(chan struct{})
	var seqMu sync.Mutex
	seq := 0
	s.LLM = &hookModelsLLM{fn: func(context.Context, *AIProvider) ([]AIModel, error) {
		seqMu.Lock()
		seq++
		n := seq
		seqMu.Unlock()
		if n == 1 {
			// Goroutine B starts first, waits until goroutine A has returned 5-6
			// and updated the cache, then returns empty.
			close(bStarted)
			<-aDone
			return nil, nil
		}
		return []AIModel{{ID: "anthropic/claude-opus-5-6", Name: "Claude Opus 5.6"}}, nil
	}}

	var bRes []AIModel
	var bErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		bRes, bErr = s.providerModels(e.ctx, p)
	}()
	<-bStarted
	aRes, aErr := s.providerModels(e.ctx, p)
	close(aDone)
	wg.Wait()

	if aErr != nil || len(aRes) != 1 || aRes[0].ID != "anthropic/claude-opus-5-6" {
		t.Fatalf("goroutine A = (%+v, %v), want 5-6", aRes, aErr)
	}
	if bErr != nil || len(bRes) != 1 || bRes[0].ID != "anthropic/claude-opus-5-6" {
		t.Fatalf("goroutine B returned stale pre-refresh snapshot (%+v, %v), want 5-6", bRes, bErr)
	}
}
