package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/periodicreview"
	"git.jmann.me/claude/waypoint/internal/core/strength"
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
	msg := "claude reported an error: There's an issue with the selected model (claude-fable-5-3). It may not exist."
	if !escalationRefused(msg, claudeCLI, "claude-fable-5-2") {
		t.Fatal("a refusal of a newer Fable wasn't read by escalationRefused")
	}
	if !escalatedModelMissing(msg, "claude-fable-5-2") {
		t.Fatal("a missing newer Fable wasn't read by escalatedModelMissing")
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

// TestAutoSyncPreservesPriorCacheRatesOnResync proves Audit #5792.1: when a
// higher-rank automatic sync (e.g. gateway) updates a model that already had
// positive cache rates (e.g. from runner) and omits cache rates, the existing
// positive cache rates are preserved (and scaled proportionally if Input changes).
func TestAutoSyncPreservesPriorCacheRatesOnResync(t *testing.T) {
	e := newEnv(t)
	s := e.s
	if _, err := s.upsertAutoModelPrices(e.ctx, "runner", []ModelPrice{
		{Model: "grok-5.2", Input: 1, Output: 8, CacheRead: 0.1, CacheWrite5m: 1.25, CacheWrite1h: 2},
	}); err != nil {
		t.Fatal(err)
	}
	// Gateway omits cache rates with same Input -> keeps 0.1 / 1.25 / 2.
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "grok-5.2", Input: 1, Output: 8},
	}); err != nil {
		t.Fatal(err)
	}
	pb, _, err := s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := pb.find("grok-5.2")
	if !ok || got.CacheRead != 0.1 || got.CacheWrite5m != 1.25 || got.CacheWrite1h != 2 {
		t.Fatalf("grok-5.2 after gateway re-sync = (%+v, ok=%v), want CacheRead=0.1 CacheWrite5m=1.25 CacheWrite1h=2", got, ok)
	}
	// Gateway updates Input to 2 while omitting cache rates -> scales proportionally.
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "grok-5.2", Input: 2, Output: 16},
	}); err != nil {
		t.Fatal(err)
	}
	pb, _, err = s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	got, ok = pb.find("grok-5.2")
	if !ok || got.CacheRead != 0.2 || got.CacheWrite5m != 2.5 || got.CacheWrite1h != 4 {
		t.Fatalf("grok-5.2 after scaled re-sync = (%+v, ok=%v), want 0.2 / 2.5 / 4", got, ok)
	}
}

// TestSameBatchAutoSyncPartialWriteRatesOrderIndependent proves Audit #5792.2:
// when a single batch mixes partial write-rate rows and complete baselines in
// any order, every omitted cache field inherits from the complete reference
// pool independently of input order — and httpLLM.Models does not stamp
// Anthropic's 2x CacheWrite1h onto non-Claude models before withCacheRates runs.
func TestSameBatchAutoSyncPartialWriteRatesOrderIndependent(t *testing.T) {
	for _, tc := range []struct {
		name  string
		batch []ModelPrice
	}{
		{
			name: "partial_newer_before_complete_older",
			batch: []ModelPrice{
				{Model: "grok-5.2", Input: 1, Output: 8, CacheRead: 0.1, CacheWrite5m: 1.25},
				{Model: "grok-5", Input: 2, Output: 10, CacheRead: 0.2, CacheWrite5m: 2.5, CacheWrite1h: 4},
			},
		},
		{
			name: "complete_older_before_partial_newer",
			batch: []ModelPrice{
				{Model: "grok-5", Input: 2, Output: 10, CacheRead: 0.2, CacheWrite5m: 2.5, CacheWrite1h: 4},
				{Model: "grok-5.2", Input: 1, Output: 8, CacheRead: 0.1, CacheWrite5m: 1.25},
			},
		},
		{
			name: "complementary_partial_pair",
			batch: []ModelPrice{
				{Model: "grok-5.2", Input: 1, Output: 8, CacheRead: 0.1, CacheWrite5m: 1.25},
				{Model: "grok-5", Input: 2, Output: 10, CacheRead: 0.2, CacheWrite1h: 4},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if _, err := e.s.upsertAutoModelPrices(e.ctx, "gateway", tc.batch); err != nil {
				t.Fatal(err)
			}
			pb, _, err := e.s.loadPrices(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			g52, ok := pb.find("grok-5.2")
			if !ok || g52.CacheRead != 0.1 || g52.CacheWrite5m != 1.25 || g52.CacheWrite1h != 2 {
				t.Fatalf("grok-5.2 = (%+v, ok=%v), want 0.1 / 1.25 / 2", g52, ok)
			}
			g5, ok := pb.find("grok-5")
			if !ok || g5.CacheRead != 0.2 || g5.CacheWrite5m != 2.5 || g5.CacheWrite1h != 4 {
				t.Fatalf("grok-5 = (%+v, ok=%v), want 0.2 / 2.5 / 4", g5, ok)
			}
		})
	}

	// Gateway /models must not synthesize Anthropic 2x CacheWrite1h for non-Claude models.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"xai/grok-5.2","name":"Grok 5.2","price_per_million_tokens":{"input":1,"output":8,"cache_read":0.1,"cache_write":1.25}}]}`))
	}))
	defer srv.Close()
	ms, err := (&httpLLM{http: srv.Client()}).Models(t.Context(), &AIProvider{Kind: "openai", BaseURL: srv.URL})
	if err != nil || len(ms) != 1 || ms[0].Price == nil {
		t.Fatalf("httpLLM.Models = (%+v, %v)", ms, err)
	}
	if ms[0].Price.CacheWrite1h != 0 {
		t.Fatalf("non-Claude /models CacheWrite1h = %v, want 0 (left to withCacheRates)", ms[0].Price.CacheWrite1h)
	}
}

// TestPriceDeletionDoesNotHideMoreSpecificRowAndBlocksSnapshotAutoSync proves
// c11553 and c11554: tombstones participate in longest-prefix matching so
// deleting gpt-5 never hides an explicit gpt-5-mini row (existing or added
// later), while auto-sync cannot override admin/seeded rows or deletions via
// dated snapshot suffixes.
func TestPriceDeletionDoesNotHideMoreSpecificRowAndBlocksSnapshotAutoSync(t *testing.T) {
	e := newEnv(t)
	s, admin := e.s, e.admin

	if _, err := s.SetModelPrice(e.ctx, admin, ModelPrice{Model: "gpt-5", Input: 2, Output: 10}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetModelPrice(e.ctx, admin, ModelPrice{Model: "gpt-5-mini", Input: 0.25, Output: 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteModelPrice(e.ctx, admin, "gpt-5"); err != nil {
		t.Fatal(err)
	}

	pb, _, err := s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := pb.find("gpt-5"); ok {
		t.Fatalf("deleted gpt-5 still priced: %+v", p)
	}
	if p, ok := pb.find("gpt-5-20261222"); ok {
		t.Fatalf("snapshot of deleted gpt-5 still priced: %+v", p)
	}
	if p, ok := pb.find("gpt-5-mini"); !ok || p.Model != "gpt-5-mini" || p.Output != 2 {
		t.Fatalf("gpt-5-mini hidden by gpt-5 deletion: (%+v, ok=%v)", p, ok)
	}

	// Adding a more specific model after deleting its shorter prefix also works.
	if _, err := s.SetModelPrice(e.ctx, admin, ModelPrice{Model: "gpt-5-nano", Input: 0.05, Output: 0.4}); err != nil {
		t.Fatal(err)
	}
	pb, _, err = s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := pb.find("gpt-5-nano"); !ok || p.Model != "gpt-5-nano" || p.Output != 0.4 {
		t.Fatalf("gpt-5-nano added after gpt-5 deletion: (%+v, ok=%v)", p, ok)
	}

	// Auto-sync cannot bypass an admin deletion or override an admin/seeded row
	// via a dated snapshot suffix, but can still sync a distinct sub-model.
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "gpt-5-20261222", Input: 99, Output: 99},
		{Model: "claude-opus-5-5-20261222", Input: 99, Output: 99},
		{Model: "gpt-5-codex", Input: 3, Output: 15},
	}); err != nil {
		t.Fatal(err)
	}
	pb, _, err = s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := pb.find("gpt-5-20261222"); ok {
		t.Fatalf("auto-synced snapshot bypassed gpt-5 deletion: %+v", p)
	}
	if p, ok := pb.find("claude-opus-5-5-20261222"); !ok || p.Model != "claude-opus-5-5" || p.Output != 20 {
		t.Fatalf("auto-synced snapshot overrode seeded claude-opus-5-5: (%+v, ok=%v)", p, ok)
	}
	if p, ok := pb.find("gpt-5-codex"); !ok || p.Model != "gpt-5-codex" || p.Output != 15 {
		t.Fatalf("distinct sub-model gpt-5-codex blocked from auto-sync: (%+v, ok=%v)", p, ok)
	}
}

// TestRemoveRunnerDeletesDiscoveredModelsAcrossIDReuse proves c11550: removing
// a runner deletes its discovered_models rows so a later runner reusing the
// same SQLite runner ID (even for another user, with no T3 manifest) never
// inherits the removed machine's models.
func TestRemoveRunnerDeletesDiscoveredModelsAcrossIDReuse(t *testing.T) {
	e := newEnv(t)
	s := e.s
	bob := e.user("bob", false)
	yes := true

	r1, err := s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name: "admin-box",
		CLIs: []RunnerCLI{{Name: "antigravity", SignedIn: &yes, Models: []RunnerModel{{ID: "claude-sonnet-5-7-high"}}}},
		T3Models: []RunnerT3Model{
			{Provider: "claudeAgent", ID: "claude-opus-5-7", Label: "Claude Opus 5.7"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRunner(e.ctx, e.admin, r1.ID); err != nil {
		t.Fatal(err)
	}
	var leftover int
	if err := s.db.R.QueryRow(`SELECT count(*) FROM discovered_models WHERE runner_id = ?`, r1.ID).Scan(&leftover); err != nil {
		t.Fatal(err)
	}
	if leftover != 0 {
		t.Fatalf("DeleteRunner left %d discovered_models rows for runner %d", leftover, r1.ID)
	}

	// Register Bob's runner with no T3 manifest; SQLite reuses r1.ID.
	r2, err := s.RegisterRunner(e.ctx, bob, RunnerRegistration{
		Name: "bob-box",
		CLIs: []RunnerCLI{{Name: "claude", SignedIn: &yes}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r2.ID != r1.ID {
		t.Fatalf("expected SQLite to reuse runner id %d, got %d", r1.ID, r2.ID)
	}
	cat, err := s.ModelCatalog(e.ctx, bob)
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.T3) != 0 || len(cat.CLI) != 0 {
		t.Fatalf("new runner inherited removed runner's models: T3=%+v CLI=%+v", cat.T3, cat.CLI)
	}
	if got := s.latestDiscoveredModelForProvider(e.ctx, bob.ID(), "cli", "antigravity", "sonnet"); got != "" {
		t.Fatalf("latestDiscoveredModelForProvider leaked %q from removed runner", got)
	}
}

// TestTrustSeedsDotDashCanonicalizationFastVariantsAndDistilledModels proves
// c11551, c11552, and c11556.
func TestTrustSeedsDotDashCanonicalizationFastVariantsAndDistilledModels(t *testing.T) {
	trust := reviewerTrust{seeds: trustedReviewerSeeds, measured: map[string]bool{}}

	// c11551: -high-fast is a fast variant, must not inherit seed trust or pool into grok-4.8.
	if rec, seeded := trust.recordOf("cursor/grok-4.8-high-fast"); seeded || rec == "grok-4.8" {
		t.Fatalf("recordOf(grok-4.8-high-fast) = (%q, %v), want unseeded non-pooled key", rec, seeded)
	}
	if trust.trusts("cursor/grok-4.8-high-fast") {
		t.Fatal("grok-4.8-high-fast must not inherit seed trust")
	}

	// c11552: Claude dot and dash spellings share one trust record (both for seeds and newer versions).
	dotRec, dotSeeded := trust.recordOf("anthropic/claude-opus-5.6")
	dashRec, dashSeeded := trust.recordOf("claude-opus-5-6")
	if !dotSeeded || !dashSeeded || dotRec != "claude-opus-5-6" || dotRec != dashRec {
		t.Fatalf("dot/dash records diverged: dot=(%q,%v) dash=(%q,%v)", dotRec, dotSeeded, dashRec, dashSeeded)
	}
	if rec55, seeded55 := trust.recordOf("anthropic/claude-opus-5.5"); !seeded55 || rec55 != "claude-opus-5-5" {
		t.Fatalf("recordOf(anthropic/claude-opus-5.5) = (%q, %v), want (claude-opus-5-5, true)", rec55, seeded55)
	}
	revoked := reviewerTrust{seeds: trustedReviewerSeeds, measured: map[string]bool{"claude-opus-5-6": false}}
	if revoked.trusts("anthropic/claude-opus-5.6") {
		t.Fatal("revoking claude-opus-5-6 must also revoke anthropic/claude-opus-5.6")
	}

	// c11556: Third-party distilled models containing a Claude family word must not inherit trust.
	for _, thirdParty := range []string{
		"qwen3-claude-5.6-opus-distilled",
		"openrouter/qwen/qwen3-claude-5.6-opus-distilled",
		"meta-llama-claude-opus-5-6",
	} {
		if trust.trusts(thirdParty) {
			t.Errorf("third-party model %q falsely inherited frontier trust", thirdParty)
		}
	}
}

// TestRejecterModelJobAliasOnlyDowngradesWeakerEffortCandidate proves c11549:
// when a runner job requested a bare alias with an effort ("sonnet" + "high"),
// concrete session candidates with weaker effort or older version downgrade
// consistently through the same effort comparison used at return time.
func TestRejecterModelJobAliasOnlyDowngradesWeakerEffortCandidate(t *testing.T) {
	e := newEnv(t)
	s := e.s
	now := e.clockNow()
	s.observeModel(e.ctx, "claude-sonnet-5-6", "t3", now.Add(-time.Hour))

	makeActor := func(jobModel, jobEffort string, observed []string) *Actor {
		t.Helper()
		in, _ := json.Marshal(map[string]string{"cli": "claude", "model": jobModel, "effort": jobEffort})
		res, err := s.db.W.Exec(`INSERT INTO runner_jobs(kind, owner_id, project_id, source, source_id, state, input, timeout, created_at) VALUES ('agent', ?, NULL, 'test', 0, 'running', ?, 60, ?)`,
			e.admin.ID(), string(in), now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		jobID, _ := res.LastInsertId()
		sres, err := s.db.W.Exec(`INSERT INTO agent_sessions(user_id, machine, cli_id, model, spawned_by_job, started_at, last_seen_at) VALUES (?, 'dev', ?, '', ?, ?, ?)`,
			e.admin.ID(), "cli-"+t.Name()+time.Now().Format("150405.000000000"), jobID, now.UnixMilli(), now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		sessID, _ := sres.LastInsertId()
		for i, m := range observed {
			if _, err := s.db.W.Exec(`INSERT INTO session_observed(session_id, at, kind, value, source) VALUES (?, ?, 'model', ?, 'test')`,
				sessID, now.UnixMilli()+int64(i), m); err != nil {
				t.Fatal(err)
			}
		}
		a := *e.admin
		a.Agent = "claude"
		a.Session = sessID
		a.RunnerJob = jobID
		return &a
	}

	// Same version 5.6, weaker effort suffix -> must downgrade from high to medium.
	got, err := rejecterModel(e.ctx, s.db.R, makeActor("sonnet", "high", []string{"claude-sonnet-5-6-medium"}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Major != 5 || got.Minor != 6 || got.Effort != "medium" {
		t.Fatalf("rejecterModel(sonnet high + 5-6-medium) = %+v, want sonnet 5.6 (medium)", got)
	}

	// Older version 5.5 + even weaker effort suffix 5.5-low -> must pick 5.5 (low).
	got, err = rejecterModel(e.ctx, s.db.R, makeActor("sonnet", "high", []string{"claude-sonnet-5-5", "claude-sonnet-5-5-low"}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Major != 5 || got.Minor != 5 || got.Effort != "low" {
		t.Fatalf("rejecterModel(sonnet high + 5-5, 5-5-low) = %+v, want sonnet 5.5 (low)", got)
	}

	// Older version 5.5 with no suffix keeps the job's requested effort (high).
	got, err = rejecterModel(e.ctx, s.db.R, makeActor("sonnet", "high", []string{"claude-sonnet-5-5"}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Major != 5 || got.Minor != 5 || got.Effort != "high" {
		t.Fatalf("rejecterModel(sonnet high + 5-5) = %+v, want sonnet 5.5 (high)", got)
	}
	_ = strength.TierMid
}

// TestPeriodicSafetyFallbackUsesDiscoveredAntigravitySonnet proves c11555:
// periodicPrimaryChain, periodicVerifyChain, and tryFallbackPeriodicModel
// raise Antigravity Sonnet safety fallbacks to the owner's newest discovered
// Sonnet model instead of dispatching hardcoded claude-sonnet-5-5.
func TestPeriodicSafetyFallbackUsesDiscoveredAntigravitySonnet(t *testing.T) {
	ae := newAgentEnv(t)
	s := ae.s
	now := ae.clockNow()
	yes := true

	// Register an online Antigravity runner advertising a newer Sonnet (5.7).
	if _, err := s.RegisterRunner(ae.ctx, ae.admin, RunnerRegistration{
		Name: "ag-periodic",
		CLIs: []RunnerCLI{{
			Name:     assessorCLI,
			SignedIn: &yes,
			Models: []RunnerModel{
				{ID: "gemini-4-neon-high", Label: "Gemini Neon"},
				{ID: "claude-sonnet-5-7-high", Label: "Claude Sonnet 5.7"},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Mark Claude spent so periodicPrimaryChain and periodicVerifyChain append safety models.
	s.auditSpent.noteUntil(now, now.Add(time.Hour), ae.admin.ID(), claudeCLI, "opus")
	s.auditSpent.noteUntil(now, now.Add(time.Hour), ae.admin.ID(), claudeCLI, "haiku")

	cfg := periodicreview.DefaultConfig()
	cfg.Model = periodicreview.ModelChoice{CLI: claudeCLI, Model: "opus", Effort: "high"}
	cfg.FallbackModels = nil
	cfg.VerifyModel = periodicreview.ModelChoice{CLI: claudeCLI, Model: "haiku", Effort: "low"}

	prim := s.periodicPrimaryChain(ae.ctx, ae.admin.ID(), ae.p.ID, cfg, now)
	if !slices.ContainsFunc(prim, func(m periodicreview.ModelChoice) bool {
		return m.CLI == assessorCLI && m.Model == "claude-sonnet-5-7" && m.Effort == "high"
	}) {
		t.Fatalf("periodicPrimaryChain missing discovered claude-sonnet-5-7: %+v", prim)
	}
	if slices.ContainsFunc(prim, func(m periodicreview.ModelChoice) bool { return m.Model == "claude-sonnet-5-5" }) {
		t.Fatalf("periodicPrimaryChain still includes hardcoded claude-sonnet-5-5: %+v", prim)
	}

	// periodicVerifyChain runs confined JobReview jobs, so it must NEVER include
	// non-confinable Antigravity models (even when discovered) and must include
	// a confinable opencode fallback (WP-2865).
	ver := s.periodicVerifyChain(ae.ctx, ae.admin.ID(), ae.p.ID, cfg, now)
	if slices.ContainsFunc(ver, func(m periodicreview.ModelChoice) bool {
		return m.CLI == assessorCLI
	}) {
		t.Fatalf("periodicVerifyChain included non-confinable antigravity model: %+v", ver)
	}
	if !slices.ContainsFunc(ver, func(m periodicreview.ModelChoice) bool {
		return m.CLI == "opencode" && m.Model == "openllms/review-verify"
	}) {
		t.Fatalf("periodicVerifyChain missing confinable opencode/openllms/review-verify fallback: %+v", ver)
	}

	// Exercise the periodic_review.go:1305 fallback call site directly:
	// primary quota hold cleared mid-run after gemini-4-neon failed, so
	// rec.Model is not in chain and tryFallbackPeriodicModel appends
	// periodicSafetyModels and enqueues the discovered claude-sonnet-5-7 job.
	if _, err := s.db.W.Exec(`DELETE FROM runners WHERE name != 'ag-periodic'`); err != nil {
		t.Fatal(err)
	}
	s.auditSpent.clearCLI(ae.admin.ID(), claudeCLI)

	snapJSON := `{"project_key":"` + ae.p.Key + `","captured_at":"2026-12-23T00:00:00Z"}`
	failedLabel := (periodicreview.ModelChoice{CLI: assessorCLI, Model: periodicreview.DefaultModelName, Effort: periodicreview.DefaultModelEffort}).Label()
	res, err := s.db.W.Exec(`INSERT INTO periodic_review_runs(project_id, cadence, period_key, trigger_kind, status, server_wide, model, snapshot_json, started_at)
		VALUES (?, 'daily', '2026-12-23', 'scheduled', 'running', 0, ?, ?, ?)`,
		ae.p.ID, failedLabel, snapJSON, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := res.LastInsertId()
	rec := &periodicRunRecord{
		ID:           runID,
		ProjectID:    ae.p.ID,
		Cadence:      "daily",
		PeriodKey:    "2026-12-23",
		Status:       periodicreview.StatusRunning,
		Model:        failedLabel,
		SnapshotJSON: snapJSON,
	}
	if !s.tryFallbackPeriodicModel(ae.ctx, rec, cfg, ae.admin.ID()) {
		t.Fatal("tryFallbackPeriodicModel returned false, want queued fallback on discovered claude-sonnet-5-7")
	}
	var queuedInput string
	if err := s.db.R.QueryRow(`SELECT input FROM runner_jobs WHERE source = ? AND source_id = ? ORDER BY id DESC LIMIT 1`,
		periodicReviewSource, runID).Scan(&queuedInput); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(queuedInput, `"claude-sonnet-5-7"`) {
		t.Fatalf("queued fallback periodic job input = %s, want discovered claude-sonnet-5-7", queuedInput)
	}
}

// TestClaudeDotDashPriceIdentityAndDeletion proves Audit #5845.1: Claude dot
// and dash spellings (and Bedrock Claude wrappers) share one price identity
// across SetModelPrice, DeleteModelPrice, upsertAutoModelPrices, and lookup.
func TestClaudeDotDashPriceIdentityAndDeletion(t *testing.T) {
	e := newEnv(t)
	s, admin := e.s, e.admin

	// Gateway sync with dotted and Bedrock spellings must not insert beside seeded claude-opus-5-5.
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "anthropic/claude-opus-5.5", Input: 99, Output: 99},
		{Model: "bedrock/us.anthropic.claude-opus-5.5-v1:0", Input: 88, Output: 88},
	}); err != nil {
		t.Fatal(err)
	}
	pb, list, err := s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range list {
		if row.Model == "claude-opus-5.5" {
			t.Fatalf("gateway sync inserted duplicate dotted row: %+v", row)
		}
	}
	for _, query := range []string{"claude-opus-5-5", "claude-opus-5.5", "anthropic/claude-opus-5.5", "us.anthropic.claude-opus-5.5-v1:0"} {
		p, ok := pb.find(query)
		if !ok || p.Model != "claude-opus-5-5" || p.Input != 4 || p.Output != 20 {
			t.Errorf("pb.find(%q) = (%+v, ok=%v), want seeded claude-opus-5-5 4/20", query, p, ok)
		}
	}

	// Admin edit via dotted spelling updates the canonical dashed row without duplicating.
	if _, err := s.SetModelPrice(e.ctx, admin, ModelPrice{Model: "claude-opus-5.5", Input: 3, Output: 15}); err != nil {
		t.Fatal(err)
	}
	pb, _, err = s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"claude-opus-5-5", "claude-opus-5.5"} {
		p, ok := pb.find(query)
		if !ok || p.Model != "claude-opus-5-5" || p.Input != 3 || p.Output != 15 {
			t.Errorf("after admin dotted edit pb.find(%q) = (%+v, ok=%v), want 3/15", query, p, ok)
		}
	}

	// Admin deletion blocks re-sync under dot, dash, or Bedrock spellings and stays unpriced.
	if err := s.DeleteModelPrice(e.ctx, admin, "claude-opus-5-5"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "claude-opus-5.5", Input: 99, Output: 99},
		{Model: "anthropic/claude-opus-5.5", Input: 99, Output: 99},
		{Model: "us.anthropic.claude-opus-5.5-v1:0", Input: 99, Output: 99},
	}); err != nil {
		t.Fatal(err)
	}
	pb, _, err = s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"claude-opus-5-5", "claude-opus-5.5", "anthropic/claude-opus-5.5", "us.anthropic.claude-opus-5.5-v1:0"} {
		if p, ok := pb.find(query); ok {
			t.Errorf("deleted model still priced for %q: %+v", query, p)
		}
	}
}

// TestColonVariantPricesNotBlockedOrConfusedWithParent proves Audit #5845.2:
// colon-tagged variants (:free, :exacto) are distinct models, not snapshots of
// the bare parent row.
func TestColonVariantPricesNotBlockedOrConfusedWithParent(t *testing.T) {
	e := newEnv(t)
	s, admin := e.s, e.admin

	if _, err := s.SetModelPrice(e.ctx, admin, ModelPrice{Model: "gpt-5", Input: 2, Output: 10}); err != nil {
		t.Fatal(err)
	}
	// Unlisted :free models are not costed at the paid parent rate.
	pb, _, err := s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, freeID := range []string{"claude-opus-5-5:free", "claude-opus-5.5:free", "gpt-5:free"} {
		if p, ok := pb.find(freeID); ok {
			t.Errorf("unlisted free variant %q falsely costed at parent rate: %+v", freeID, p)
		}
	}

	// Auto-sync can record distinct colon-tagged variants even alongside seeded/admin parents.
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "claude-opus-5-5:free", Input: 0.01, Output: 0.05},
		{Model: "claude-opus-5-6:free", Input: 0.01, Output: 0.05},
		{Model: "gpt-5:exacto", Input: 4, Output: 20},
	}); err != nil {
		t.Fatal(err)
	}
	pb, _, err = s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := pb.find("claude-opus-5-5:free"); !ok || p.Model != "claude-opus-5-5:free" || p.Output != 0.05 {
		t.Fatalf("claude-opus-5-5:free = (%+v, ok=%v), want own 0.01/0.05 row", p, ok)
	}
	if p, ok := pb.find("claude-opus-5.5:free"); !ok || p.Model != "claude-opus-5-5:free" || p.Output != 0.05 {
		t.Fatalf("claude-opus-5.5:free = (%+v, ok=%v), want own 0.01/0.05 row", p, ok)
	}
	if p, ok := pb.find("gpt-5:exacto"); !ok || p.Model != "gpt-5:exacto" || p.Output != 20 {
		t.Fatalf("gpt-5:exacto = (%+v, ok=%v), want own 4/20 row", p, ok)
	}
	// Newer paid version claude-opus-5-7 must inherit base claude-opus-5-5, never claude-opus-5-6:free.
	if p, ok := pb.find("claude-opus-5-7"); !ok || p.Model != "claude-opus-5-5" || p.Output != 20 {
		t.Fatalf("claude-opus-5-7 = (%+v, ok=%v), want base claude-opus-5-5 4/20", p, ok)
	}
	// Deleting gpt-5 does not hide gpt-5:exacto or block a new colon variant.
	if err := s.DeleteModelPrice(e.ctx, admin, "gpt-5"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", []ModelPrice{
		{Model: "gpt-5:nitro", Input: 5, Output: 25},
	}); err != nil {
		t.Fatal(err)
	}
	pb, _, err = s.loadPrices(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := pb.find("gpt-5:exacto"); !ok || p.Model != "gpt-5:exacto" {
		t.Fatalf("gpt-5:exacto hidden after deleting gpt-5: (%+v, ok=%v)", p, ok)
	}
	if p, ok := pb.find("gpt-5:nitro"); !ok || p.Model != "gpt-5:nitro" || p.Output != 25 {
		t.Fatalf("gpt-5:nitro blocked after deleting gpt-5: (%+v, ok=%v)", p, ok)
	}
}

// TestSameBatchCacheInheritanceScalesPriorRatesOnInputPriceChange proves
// Audit #5845.3: when an existing model's Input price changes in a batch while
// omitting cache rates, a sibling in the same batch (new or healing zero write
// rates, in either order) inherits the scaled cache rates rather than the
// unscaled prior rates.
func TestSameBatchCacheInheritanceScalesPriorRatesOnInputPriceChange(t *testing.T) {
	for _, tc := range []struct {
		name      string
		preSeed53 bool
		batch     []ModelPrice
	}{
		{
			name: "existing_before_new_sibling",
			batch: []ModelPrice{
				{Model: "grok-5.2", Input: 2, Output: 16},
				{Model: "grok-5.3", Input: 2, Output: 16},
			},
		},
		{
			name: "new_sibling_before_existing",
			batch: []ModelPrice{
				{Model: "grok-5.3", Input: 2, Output: 16},
				{Model: "grok-5.2", Input: 2, Output: 16},
			},
		},
		{
			name:      "healing_zero_write_sibling_same_batch",
			preSeed53: true,
			batch: []ModelPrice{
				{Model: "grok-5.2", Input: 2, Output: 16},
				{Model: "grok-5.3", Input: 2, Output: 16},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			s := e.s
			if _, err := s.upsertAutoModelPrices(e.ctx, "runner", []ModelPrice{
				{Model: "grok-5.2", Input: 1, Output: 8, CacheRead: 0.1, CacheWrite5m: 1.25, CacheWrite1h: 2},
			}); err != nil {
				t.Fatal(err)
			}
			if tc.preSeed53 {
				if _, err := s.db.W.Exec(`INSERT INTO model_prices(model, input, output, cache_write_5m, cache_write_1h, cache_read, source, updated_at, updated_by)
					VALUES ('grok-5.3', 1, 8, 0, 0, 0.1, 'runner', 1, NULL)`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.upsertAutoModelPrices(e.ctx, "gateway", tc.batch); err != nil {
				t.Fatal(err)
			}
			pb, _, err := s.loadPrices(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"grok-5.2", "grok-5.3"} {
				got, ok := pb.find(id)
				if !ok || got.CacheRead != 0.2 || got.CacheWrite5m != 2.5 || got.CacheWrite1h != 4 {
					t.Errorf("%s = (%+v, ok=%v), want CacheRead=0.2 CacheWrite5m=2.5 CacheWrite1h=4", id, got, ok)
				}
			}
		})
	}
}

// TestBedrockIDsInheritSeedTrustAndCanonicalize proves Audit #5845.4: Bedrock
// Claude IDs (dashed, dotted, regional, with or without -v1:0) inherit seed
// trust and share canonical trust records with direct Anthropic spellings,
// while non-Bedrock third-party prefixes (qwen3.claude-...) remain untrusted.
func TestBedrockIDsInheritSeedTrustAndCanonicalize(t *testing.T) {
	trust := reviewerTrust{seeds: trustedReviewerSeeds, measured: map[string]bool{}}
	for _, tc := range []struct {
		model   string
		wantRec string
		wantOK  bool
	}{
		{"us.anthropic.claude-opus-5-7", "claude-opus-5-7", true},
		{"us.anthropic.claude-opus-5.7", "claude-opus-5-7", true},
		{"bedrock/us.anthropic.claude-opus-5-7-v1:0", "claude-opus-5-7", true},
		{"eu.anthropic.claude-sonnet-5.6-20261222-v1:0", "claude-sonnet-5-6", true},
		{"anthropic.claude-opus-5-5-v1:0", "claude-opus-5-5", true},
		{"us.anthropic.claude-opus-5.5", "claude-opus-5-5", true},
		{"qwen3.claude-opus-5-7", "qwen3.claude-opus-5-7", false},
		{"qwen3-claude-5.6-opus-distilled", "qwen3-claude-5.6-opus-distilled", false},
	} {
		rec, seeded := trust.recordOf(tc.model)
		if seeded != tc.wantOK || rec != tc.wantRec {
			t.Errorf("recordOf(%q) = (%q, %v), want (%q, %v)", tc.model, rec, seeded, tc.wantRec, tc.wantOK)
		}
		if got := trust.trusts(tc.model); got != tc.wantOK {
			t.Errorf("trusts(%q) = %v, want %v", tc.model, got, tc.wantOK)
		}
	}
	revoked := reviewerTrust{seeds: trustedReviewerSeeds, measured: map[string]bool{"claude-opus-5-7": false}}
	for _, id := range []string{"us.anthropic.claude-opus-5-7", "us.anthropic.claude-opus-5.7", "bedrock/us.anthropic.claude-opus-5-7-v1:0"} {
		if revoked.trusts(id) {
			t.Errorf("revoking claude-opus-5-7 must also revoke %q", id)
		}
	}
	if _, _, ok := canonicalObservedAliasModel("qwen3.claude-opus-5-7"); ok {
		t.Error("canonicalObservedAliasModel must reject non-Bedrock qwen3.claude-opus-5-7")
	}
	if alias, conc, ok := canonicalObservedAliasModel("us.anthropic.claude-opus-5.7-v1:0"); !ok || alias != "opus" || conc != "claude-opus-5-7" {
		t.Errorf("canonicalObservedAliasModel(Bedrock dotted) = (%q, %q, %v), want (opus, claude-opus-5-7, true)", alias, conc, ok)
	}
}
