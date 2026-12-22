package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/strength"
)

func TestPriceIDMatchesMinorVersionBoundary(t *testing.T) {
	for _, tc := range []struct {
		id, prefix string
		want       bool
	}{
		{"claude-opus-5-6", "claude-opus-5", false},
		{"claude-opus-5-6-20261222", "claude-opus-5", false},
		{"claude-sonnet-5-6", "claude-sonnet-5", false},
		{"claude-fable-5-3", "claude-fable-5", false},
		{"claude-opus-5-20260101", "claude-opus-5", true},
		{"claude-opus-5-high", "claude-opus-5", true},
		{"claude-opus-5-6-20261222", "claude-opus-5-6", true},
		{"claude-opus-5-5-v1:0", "claude-opus-5-5", true},
		{"gpt-5.4", "gpt-5", false},
		{"gpt-5.4-high", "gpt-5.4", true},
	} {
		if got := PriceIDMatches(tc.id, tc.prefix); got != tc.want {
			t.Errorf("PriceIDMatches(%q, %q) = %v, want %v", tc.id, tc.prefix, got, tc.want)
		}
	}
}

func TestMatchModelPriceSameDayNewVersionsAndHistory(t *testing.T) {
	table := []ModelPrice{
		{Model: "claude-opus-5-5", Input: 4, Output: 20, CacheWrite5m: 5, CacheWrite1h: 8, CacheRead: 0.2},
		{Model: "claude-opus-5", Input: 5, Output: 25, CacheWrite5m: 6.25, CacheWrite1h: 10, CacheRead: 0.5},
		{Model: "claude-sonnet-5-5", Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.1},
		{Model: "claude-sonnet-5", Input: 2, Output: 10, CacheWrite5m: 2.5, CacheWrite1h: 4, CacheRead: 0.2},
		{Model: "claude-haiku-5-5", Input: 0.1, Output: 0.5, CacheWrite5m: 0.125, CacheWrite1h: 0.2, CacheRead: 0.01},
		{Model: "claude-haiku-4-5", Input: 1, Output: 5, CacheWrite5m: 1.25, CacheWrite1h: 2, CacheRead: 0.1},
		{Model: "claude-fable-5-2", Input: 8, Output: 40, CacheWrite5m: 10, CacheWrite1h: 16, CacheRead: 0.2},
		{Model: "claude-fable-5", Input: 10, Output: 50, CacheWrite5m: 12.5, CacheWrite1h: 20, CacheRead: 1},
	}

	// New versions inherit their closest prior version in the same family,
	// never falsely prefix-matching the dearer 5.0 generation.
	for _, tc := range []struct {
		model     string
		wantRow   string
		wantExact bool
		wantOut   float64
		wantCR    float64
	}{
		{"claude-opus-5-6", "claude-opus-5-5", false, 20, 0.2},
		{"anthropic/claude-opus-5-7", "claude-opus-5-5", false, 20, 0.2},
		{"claude-opus-6-0", "claude-opus-5-5", false, 20, 0.2},
		{"claude-sonnet-5-6", "claude-sonnet-5-5", false, 10, 0.1},
		{"claude-haiku-5-6", "claude-haiku-5-5", false, 0.5, 0.01},
		{"claude-fable-5-3", "claude-fable-5-2", false, 40, 0.2},
		{"claude-opus-5-20260101", "claude-opus-5", true, 25, 0.5},
		{"claude-fable-5-20260101", "claude-fable-5", true, 50, 1},
		{"opus", "claude-opus-5-5", false, 20, 0.2},
	} {
		got, exact, ok := MatchModelPrice(table, tc.model)
		if !ok || got.Model != tc.wantRow || exact != tc.wantExact || got.Output != tc.wantOut || got.CacheRead != tc.wantCR {
			t.Errorf("MatchModelPrice(%q) = (%+v, exact=%v, ok=%v), want row=%q exact=%v out=%v cr=%v",
				tc.model, got, exact, ok, tc.wantRow, tc.wantExact, tc.wantOut, tc.wantCR)
		}
	}

	// Explicit zero-priced row stays unpriced and never falls back to family.
	zeroTable := append([]ModelPrice{{Model: "claude-opus-5-6", Input: 0, Output: 0}}, table...)
	if row, exact, ok := MatchModelPrice(zeroTable, "claude-opus-5-6"); !exact || ok || row.Model != "claude-opus-5-6" {
		t.Errorf("explicit zero row: got (%+v, exact=%v, ok=%v), want exact=true ok=false", row, exact, ok)
	}
}

type catalogTestLLM struct {
	models []AIModel
}

func (f *catalogTestLLM) Models(context.Context, *AIProvider) ([]AIModel, error) {
	return f.models, nil
}
func (f *catalogTestLLM) Complete(context.Context, *AIProvider, string, string, string, map[string]any) (json.RawMessage, string, error) {
	return nil, "", nil
}

func TestModelRegistryAutoSyncAndPrecedence(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	s, admin := e.s, e.admin

	// Configure gateway provider with live models including a brand-new 5.7
	// release and a brand-new model family with pricing.
	s.LLM = &catalogTestLLM{
		models: []AIModel{
			{
				ID:   "anthropic/claude-opus-5-7",
				Name: "Claude Opus 5.7",
				Price: &ModelPrice{
					Model: "anthropic/claude-opus-5-7", Input: 3, Output: 15, CacheWrite5m: 3.75, CacheWrite1h: 6, CacheRead: 0.15,
				},
			},
			{
				ID:   "anthropic/claude-opus-5-5",
				Name: "Claude Opus 5.5",
				Price: &ModelPrice{
					Model: "anthropic/claude-opus-5-5", Input: 99, Output: 99, // must NOT overwrite verified seed!
				},
			},
			{
				ID:   "vendor/claude-nova-6-0",
				Name: "Claude Nova 6.0",
				Price: &ModelPrice{
					Model: "vendor/claude-nova-6-0", Input: 6, Output: 30, CacheWrite5m: 7.5, CacheWrite1h: 12, CacheRead: 0.3,
				},
			},
		},
	}
	if err := s.EnsureLLMGateway(ctx, GatewaySetup{BaseURL: "http://gw.test/v1", APIKey: "k", Legacy: true}); err != nil {
		t.Fatal(err)
	}

	// Admin edits claude-nova-6-0 first; gateway sync must not overwrite it.
	if _, err := s.SetModelPrice(ctx, admin, ModelPrice{Model: "claude-nova-6-0", Input: 7, Output: 35}); err != nil {
		t.Fatal(err)
	}

	s.SyncGatewayCatalog(ctx)

	pb, _, err := s.loadPrices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 1. New 5.7 price synced from gateway automatically.
	p57, ok := pb.find("claude-opus-5-7")
	if !ok || p57.Model != "claude-opus-5-7" || p57.Input != 3 || p57.Output != 15 || p57.Source != "gateway" {
		t.Fatalf("claude-opus-5-7 price = (%+v, ok=%v), want gateway 3/15", p57, ok)
	}
	// 2. Seeded 5.5 price was NOT overwritten by gateway sync.
	p55, ok := pb.find("claude-opus-5-5")
	if !ok || p55.Input != 4 || p55.Output != 20 {
		t.Fatalf("claude-opus-5-5 seeded price clobbered: %+v", p55)
	}
	// 3. Admin-edited price was NOT overwritten by gateway sync.
	pNova, ok := pb.find("claude-nova-6-0")
	if !ok || pNova.Input != 7 || pNova.Output != 35 || pNova.Source != "admin" {
		t.Fatalf("claude-nova-6-0 admin price clobbered: %+v", pNova)
	}
	// 4. A gateway listing doesn't move a bare alias: no agent CLI has shown
	//    it can run the model.
	if got := s.CurrentModelAlias(ctx, "opus"); got != "claude-opus-5-5" {
		t.Fatalf("CurrentModelAlias(opus) = %q, want claude-opus-5-5", got)
	}
	// 5. Verify empirical Claude price learning promotes unlisted 5.6 when
	//    costUSD matches inherited 5.5 rate within 2%.
	s.verifyAndLearnClaudePrice(ctx, "claude-opus-5-6", 100_000, 10_000, 0, 0, 500_000, 0.70) // 0.4 + 0.2 + 0.1 = $0.70
	_, list, err := s.loadPrices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p56, exact, ok := MatchModelPrice(list, "claude-opus-5-6")
	if !ok || !exact || p56.Source != "observed" || p56.Output != 20 {
		t.Fatalf("verified learned price for claude-opus-5-6 = (%+v, exact=%v, ok=%v), want observed exact 20", p56, exact, ok)
	}
	// Divergent costUSD must NOT be auto-learned as exact.
	s.verifyAndLearnClaudePrice(ctx, "claude-sonnet-5-6", 100_000, 10_000, 0, 0, 0, 5.00)
	_, list, _ = s.loadPrices(ctx)
	if _, exact, _ := MatchModelPrice(list, "claude-sonnet-5-6"); exact {
		t.Fatalf("divergent costUSD should not promote claude-sonnet-5-6 to exact row")
	}
}

func TestModelAliasTimelineAndHistoricalFidelity(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	s := e.s

	tBefore := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	t56 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	t57 := time.Date(2027, 3, 1, 10, 0, 0, 0, time.UTC)

	s.observeModel(ctx, "claude-opus-5-6", "t3", t56)
	s.observeModel(ctx, "claude-sonnet-5-6", "t3", t56)
	s.observeModel(ctx, "claude-opus-5-7", "session", t57)

	if got := s.ResolveModelAliasAt(ctx, "opus", tBefore); got != "claude-opus-5-5" {
		t.Fatalf("opus at tBefore = %q, want claude-opus-5-5", got)
	}
	if got := s.ResolveModelAliasAt(ctx, "opus", t56); got != "claude-opus-5-6" {
		t.Fatalf("opus at t56 = %q, want claude-opus-5-6", got)
	}
	if got := s.ResolveModelAliasAt(ctx, "opus", t57); got != "claude-opus-5-7" {
		t.Fatalf("opus at t57 = %q, want claude-opus-5-7", got)
	}
	if got := s.CurrentModelAlias(ctx, "opus"); got != "claude-opus-5-7" {
		t.Fatalf("current opus = %q, want claude-opus-5-7", got)
	}

	// Historical audit created at tBefore with bare "claude/opus" resolves to 5.5,
	// while an audit created at t56 with bare "claude/opus" resolves to 5.6.
	oldM := resolveStrengthAtQ(ctx, s.db.R, strength.Parse("claude/opus", ""), tBefore.UnixMilli())
	newM := resolveStrengthAtQ(ctx, s.db.R, strength.Parse("claude/opus", ""), t56.UnixMilli())
	if oldM.Major != 5 || oldM.Minor != 5 {
		t.Fatalf("old bare opus resolved to %+v, want 5.5", oldM)
	}
	if newM.Major != 5 || newM.Minor != 6 {
		t.Fatalf("new bare opus resolved to %+v, want 5.6", newM)
	}
}

func TestTrustSeedsAutoAdaptToNewerVersionsIndependently(t *testing.T) {
	trust := reviewerTrust{seeds: trustedReviewerSeeds, measured: map[string]bool{
		"claude-opus-5-5": false, // 5.5 revoked by measured precision
	}}
	// 5.5 is revoked, but newly released 5.6 and 5.7 are trusted under their own records.
	if trust.trusts("claude-opus-5-5") {
		t.Fatal("claude-opus-5-5 should be revoked")
	}
	for _, model := range []string{
		"claude-opus-5-6",
		"anthropic/claude-opus-5-6-high",
		"claude-sonnet-5-6",
		"claude-opus-5-7",
		"claude-fable-5-2",
		"claude-fable-5-3",
		"cursor/grok-4.8-high",
	} {
		if !trust.trusts(model) {
			t.Errorf("trust.trusts(%q) = false, want true", model)
		}
	}
	if rec, seeded := trust.recordOf("anthropic/claude-opus-5-6-high"); !seeded || rec != "claude-opus-5-6" {
		t.Errorf("recordOf(5-6-high) = (%q, %v), want (claude-opus-5-6, true)", rec, seeded)
	}
	// Older weak versions must stay untrusted.
	for _, model := range []string{"claude-sonnet-4-6", "claude-haiku-5-6", "grok-4.6"} {
		if trust.trusts(model) {
			t.Errorf("trust.trusts(%q) = true, want false", model)
		}
	}
}

func TestRunnerDiscoveryDrivesAutopilotAndCatalogAndDelegation(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	s, me := e.s, e.admin
	signedIn := true

	_, err := s.RegisterRunner(ctx, me, RunnerRegistration{
		Name:    "runner1",
		Version: "v0.212.0",
		CLIs: []RunnerCLI{
			{Name: "claude", SignedIn: &signedIn},
			{
				Name:     "antigravity",
				SignedIn: &signedIn,
				Models: []RunnerModel{
					{ID: "gemini-4-neon", Label: "Gemini Neon"},
					{ID: "gemini-helium", Label: "Gemini Helium"},
					{ID: "claude-sonnet-5-6", Label: "Claude Sonnet 5.6"},
				},
			},
		},
		Features: []string{FeatureAutopilotT3, FeatureAutopilotStart},
		T3Models: []RunnerT3Model{
			{Provider: "claudeAgent", ID: "claude-opus-5-6", Label: "Claude Opus 5.6", Default: true},
			{Provider: "claudeAgent", ID: "claude-sonnet-5-6", Label: "Claude Sonnet 5.6"},
			{Provider: "antigravity", ID: "claude-opus-5-5", Label: "Claude Opus 5.5"},
			{Provider: "antigravity", ID: "gemini-helium", Label: "Gemini Helium"},
		},
		ModelRates: []ModelPrice{
			{Model: "claude-opus-5-6", Input: 4, Output: 20, CacheWrite5m: 5, CacheWrite1h: 8, CacheRead: 0.2},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. AutopilotModelOptions dynamically includes floating latest + newly discovered models.
	opts, err := s.AutopilotModelOptions(ctx, me)
	if err != nil {
		t.Fatal(err)
	}
	byVal := map[string]AutopilotModelOption{}
	for _, o := range opts.T3 {
		byVal[o.Value] = o
	}
	if o, ok := byVal["t3/claudeAgent/opus"]; !ok || !o.Available || !strings.Contains(o.Label, "claude-opus-5-6") {
		t.Errorf("floating claudeAgent/opus option = %+v (ok=%v)", o, ok)
	}
	if o, ok := byVal["t3/antigravity/opus"]; !ok || !o.Available || o.QuotaPool != QuotaPoolAntigravity3P || !strings.Contains(o.Label, "claude-opus-5-5") {
		t.Errorf("floating antigravity/opus option = %+v (ok=%v)", o, ok)
	}
	if o, ok := byVal["t3/claudeAgent/claude-opus-5-6"]; !ok || !o.Available {
		t.Errorf("concrete claude-opus-5-6 option = %+v (ok=%v)", o, ok)
	}
	if o, ok := byVal["t3/antigravity/gemini-helium"]; !ok || !o.Available {
		t.Errorf("newly discovered gemini-helium option = %+v (ok=%v)", o, ok)
	}

	// 2. ReviewModelOptions includes newly discovered Antigravity CLI models.
	revOpts, err := s.ReviewModelOptions(ctx, me)
	if err != nil {
		t.Fatal(err)
	}
	foundHelium := false
	for _, o := range revOpts.Runners {
		if o.Value == "antigravity/gemini-helium" {
			foundHelium = true
		}
	}
	if !foundHelium {
		t.Errorf("ReviewModelOptions missing discovered antigravity/gemini-helium: %+v", revOpts.Runners)
	}

	// 3. ModelCatalog exposes updated aliases + discovered models.
	cat, err := s.ModelCatalog(ctx, me)
	if err != nil {
		t.Fatal(err)
	}
	if cat.Aliases["opus"] != "claude-opus-5-6" || cat.Aliases["sonnet"] != "claude-sonnet-5-6" {
		t.Errorf("catalog aliases = %+v", cat.Aliases)
	}

	// 4. Delegation models dynamically point at claude-sonnet-5-6 (no hardcoding!).
	dm := s.currentDelegModels(ctx)
	if dm.sonnet != "claudeAgent/claude-sonnet-5-6" {
		t.Errorf("currentDelegModels.sonnet = %q, want claudeAgent/claude-sonnet-5-6", dm.sonnet)
	}

	// 5. Runner-reported rate was persisted with source='runner'.
	pb, _, err := s.loadPrices(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := pb.find("claude-opus-5-6"); !ok || p.Model != "claude-opus-5-6" || p.Source != "runner" {
		t.Errorf("runner-synced claude-opus-5-6 price = (%+v, ok=%v)", p, ok)
	}
}
