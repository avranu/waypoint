package core

import (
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
	if p, ok := row(); !ok || p.CacheRead != 4 || p.CacheWrite5m != 5 || p.CacheWrite1h != 8 {
		t.Fatalf("synced without cache rates = %+v (%v), want them filled, not free", p, ok)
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
