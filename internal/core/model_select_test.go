package core

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// seedWeek records a week reading of pool at pct, with the even pace at even
// percent now, as of at.
func (e *env) seedWeek(pool string, pct, even float64, at time.Time) {
	e.t.Helper()
	now := e.clockNow()
	reset := now.Add(time.Duration((1 - even/100) * float64(7*24*time.Hour)))
	if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
		e.admin.User.ID, at.UnixMilli(), pool, "seven_day", pct, reset.UnixMilli(), "box"); err != nil {
		e.t.Fatal(err)
	}
}

// seedHealthy gives every pool a fresh reading behind an even pace, Claude by
// most and Antigravity's 3P by least, so that they rank in that order.
func (e *env) seedHealthy() {
	e.t.Helper()
	e.seedWeek(QuotaPoolClaude, 10, 50, e.clockNow())
	e.seedWeek(QuotaPoolAntigravityGemini, 20, 50, e.clockNow())
	e.seedWeek(QuotaPoolAntigravity3P, 30, 50, e.clockNow())
}

// route is the models ResolveModelSelect offers for role, as cli/model.
func (e *env) route(req ModelSelectRequest) []string {
	e.t.Helper()
	res, err := e.s.ResolveModelSelect(e.ctx, e.admin, req)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, c := range res.Candidates {
		out = append(out, c.CLI+"/"+c.Model)
	}
	return out
}

func (e *env) routeResult(req ModelSelectRequest) *ModelSelectResult {
	e.t.Helper()
	res, err := e.s.ResolveModelSelect(e.ctx, e.admin, req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func wantRoute(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}

const (
	msClaude = "claude/sonnet"
	msHelium = "antigravity/gemini-helium-high"
	ms3P     = "antigravity/claude-sonnet-5-5-high"
)

// Pools are ranked by how far behind an even week they are; one that autopilot
// would pause for is left out; and nothing the answer says is a quota figure.
func TestModelSelectRanksPoolsByHeadroom(t *testing.T) {
	e := newEnv(t)
	now := e.clockNow()
	e.seedWeek(QuotaPoolClaude, 10, 55, now)
	e.seedWeek(QuotaPoolAntigravityGemini, 86, 52, now)
	e.seedWeek(QuotaPoolAntigravity3P, 33, 26, now)

	req := ModelSelectRequest{Role: "worker"}
	wantRoute(t, e.route(req), msClaude, ms3P)

	raw, err := json.Marshal(e.routeResult(req))
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"percent", "headroom", "week", "quota", "55", "86"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("the answer carries quota data (%q): %s", leak, raw)
		}
	}

	// Reasoning prefers the primary pool (Gemini by default) while it isn't
	// held; held, it shifts to the pool with room.
	res := e.routeResult(ModelSelectRequest{Role: "reasoning"})
	if res.ReasonCode == "" || res.Candidates[0].Model != "sonnet" || res.Candidates[0].CLI != "claude" {
		t.Fatalf("reasoning with the primary pool held = %+v", res)
	}

	// With the primary pool back under its pace it leads again, though Claude
	// has more room.
	e = newEnv(t)
	e.seedWeek(QuotaPoolClaude, 10, 55, now)
	e.seedWeek(QuotaPoolAntigravityGemini, 40, 52, now)
	e.seedWeek(QuotaPoolAntigravity3P, 33, 26, now)
	got := e.route(ModelSelectRequest{Role: "reasoning"})
	if len(got) == 0 || got[0] != "antigravity/gemini-4-neon-high" {
		t.Fatalf("reasoning with the primary pool open = %v", got)
	}
}

// Whether a pool may be used is autopilotPaused's answer, for the person's own
// limits: the hourly limit, the quota guard, and the quota-off switch.
func TestModelSelectReusesAutopilotHolds(t *testing.T) {
	spend := func(e *env) {
		hour := e.clockNow().UnixMilli() - e.clockNow().UnixMilli()%3_600_000
		if _, err := e.s.db.W.Exec(`INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, output) VALUES (?,?,?,?,?,?,?)`,
			e.admin.User.ID, hour, "box", "s", "", "claude-opus-5-5", 5_000_000); err != nil {
			t.Fatal(err)
		}
	}
	healthy := func(e *env) { e.seedHealthy() }

	t.Run("hourly limit holds metered pools", func(t *testing.T) {
		e := newEnv(t)
		healthy(e)
		wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msClaude, msHelium, ms3P)
		spend(e)
		res := e.routeResult(ModelSelectRequest{Role: "worker"})
		if len(res.Candidates) != 0 || res.ReasonCode != "all_pools_held" {
			t.Fatalf("over the hourly limit: %+v", res)
		}
		// The unmetered scout stays.
		got := e.route(ModelSelectRequest{Role: "scout"})
		if len(got) != 1 || !strings.HasPrefix(got[0], "opencode/") {
			t.Fatalf("scouts over the hourly limit = %v", got)
		}
	})

	t.Run("guard hold holds the Claude pool only", func(t *testing.T) {
		e := newEnv(t)
		healthy(e)
		seedGuardHold(t, e.s, e.admin.User.ID, e.clockNow(), e.clockNow().Add(time.Hour), "burst")
		wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msHelium, ms3P)
	})

	t.Run("quota off bypasses pace but not the hourly limit", func(t *testing.T) {
		e := newEnv(t)
		e.seedWeek(QuotaPoolClaude, 10, 50, e.clockNow())
		e.seedWeek(QuotaPoolAntigravityGemini, 86, 52, e.clockNow())
		e.seedWeek(QuotaPoolAntigravity3P, 10, 50, e.clockNow())
		wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msClaude, ms3P)
		off := e.clockNow().Add(24 * time.Hour)
		if _, err := e.s.SetAutopilot(e.ctx, e.admin, "", AutopilotSettingInput{Merge: true, QuotaOffUntil: &off}); err != nil {
			t.Fatal(err)
		}
		if got := e.route(ModelSelectRequest{Role: "worker"}); !slices.Contains(got, msHelium) || len(got) != 3 {
			t.Fatalf("with the quota limits off = %v", got)
		}
		spend(e)
		if got := e.route(ModelSelectRequest{Role: "worker"}); len(got) != 0 {
			t.Fatalf("hourly limit with the quota limits off = %v", got)
		}
	})
}

// A cooldown after a usage limit (audits, babysit rounds) holds its pool.
func TestModelSelectHoldsPoolsAfterUsageLimits(t *testing.T) {
	t.Run("audit cooldown", func(t *testing.T) {
		e := newEnv(t)
		e.seedHealthy()
		e.s.auditSpent.note(e.clockNow(), e.admin.User.ID, "claude", "haiku")
		wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msHelium, ms3P)
		// Another person's cooldown is no hold of this one's.
		e.s.auditSpent.clear(e.admin.User.ID, "claude", "haiku")
		e.s.auditSpent.note(e.clockNow(), e.admin.User.ID+1, "claude", "haiku")
		wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msClaude, msHelium, ms3P)
		// Once it is over, so is the hold.
		e.s.auditSpent.note(e.clockNow(), e.admin.User.ID, "antigravity", "gemini-4-neon")
		wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msClaude, ms3P)
		e.setClock(e.clockNow().Add(auditCLISpentCooldown + time.Minute))
		wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msClaude, msHelium, ms3P)
	})

	t.Run("babysit backoff", func(t *testing.T) {
		be := newBabysitEnv(t)
		be.runnerOnline()
		pr := be.open()
		be.start(pr)
		b := be.babysit()
		be.seedHealthy()
		until := be.clockNow().Add(time.Hour).UnixMilli()
		setLimits := func(raw string) {
			t.Helper()
			if _, err := be.s.db.W.Exec(`UPDATE babysits SET cli_limits = ? WHERE id = ?`, raw, b.ID); err != nil {
				t.Fatal(err)
			}
		}
		setLimits(`{"antigravity:3p":{"until":` + itoa64(until) + `}}`)
		wantRoute(t, be.route(ModelSelectRequest{Role: "worker"}), msClaude, msHelium)
		setLimits(`{"claude":{"until":` + itoa64(until) + `},"antigravity":{"until":` + itoa64(until) + `}}`)
		wantRoute(t, be.route(ModelSelectRequest{Role: "worker"}), ms3P)
		// A limit that has lifted holds nothing.
		setLimits(`{"claude":{"until":` + itoa64(be.clockNow().Add(-time.Minute).UnixMilli()) + `}}`)
		wantRoute(t, be.route(ModelSelectRequest{Role: "worker"}), msClaude, msHelium, ms3P)
		// Nor does a babysit that has ended.
		setLimits(`{"claude":{"until":` + itoa64(until) + `}}`)
		if _, err := be.s.db.W.Exec(`UPDATE babysits SET ended_at = ? WHERE id = ?`, be.clockNow().UnixMilli(), b.ID); err != nil {
			t.Fatal(err)
		}
		wantRoute(t, be.route(ModelSelectRequest{Role: "worker"}), msClaude, msHelium, ms3P)
	})
}

// A pool with no reading, or only an old one, is of unknown room: it ranks
// after the pools with a fresh reading behind pace, but is still offered. An
// old reading that was already over a cap stays a hold.
func TestModelSelectUnknownMetersRankLast(t *testing.T) {
	e := newEnv(t)
	t0 := e.clockNow()
	// 3P: an old, healthy reading. Gemini: none at all.
	e.seedWeek(QuotaPoolAntigravity3P, 10, 50, t0)
	e.setClock(t0.Add(7 * time.Hour))
	e.seedWeek(QuotaPoolClaude, 10, 50, e.clockNow())
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msClaude, msHelium, ms3P)

	// Just short of the age limit it still counts as known, and ranks ahead of
	// an unknown pool (Gemini has no reading at all here).
	e2 := newEnv(t)
	e2.seedWeek(QuotaPoolAntigravity3P, 10, 80, e2.clockNow())
	e2.setClock(e2.clockNow().Add(5*time.Hour + 59*time.Minute))
	e2.seedWeek(QuotaPoolClaude, 10, 20, e2.clockNow())
	wantRoute(t, e2.route(ModelSelectRequest{Role: "worker"}), ms3P, msClaude, msHelium)

	// An old reading over the pace limit is a hold, not an unknown.
	e3 := newEnv(t)
	e3.seedWeek(QuotaPoolAntigravityGemini, 95, 50, e3.clockNow())
	e3.setClock(e3.clockNow().Add(7 * time.Hour))
	e3.seedWeek(QuotaPoolClaude, 10, 50, e3.clockNow())
	e3.seedWeek(QuotaPoolAntigravity3P, 10, 50, e3.clockNow())
	wantRoute(t, e3.route(ModelSelectRequest{Role: "worker"}), msClaude, ms3P)
}

func TestModelSelectPolicyStorage(t *testing.T) {
	e := newEnv(t)
	sam := e.user("sam", false)
	robot := *e.admin
	robot.Agent = "anthropic/claude-opus-5-5"

	// Default until saved, and for admins only.
	p, err := e.s.GetModelSelectPolicy(e.ctx, e.admin)
	if err != nil || p.Version != 1 || len(p.Roles["scout"].Candidates) == 0 {
		t.Fatalf("default policy = %+v, %v", p, err)
	}
	if _, err := e.s.GetModelSelectPolicy(e.ctx, sam); err == nil {
		t.Error("a non-admin read the policy")
	}
	custom := ModelSelectPolicyUpdate{ModelSelectPolicy: ModelSelectPolicy{Roles: map[string]ModelSelectRoleConfig{
		"scout": {Candidates: []ModelSelectCandidateSpec{{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "haiku", Pool: QuotaPoolClaude, Family: "claude"}}},
	}}}
	if _, err := e.s.SetModelSelectPolicy(e.ctx, sam, custom); err == nil {
		t.Error("a non-admin saved the policy")
	}
	if _, err := e.s.SetModelSelectPolicy(e.ctx, &robot, custom); err == nil || !strings.Contains(err.Error(), "not agents") {
		t.Errorf("an agent saved the policy: %v", err)
	}

	// A custom role list takes effect at once; other roles keep their defaults.
	saved, err := e.s.SetModelSelectPolicy(e.ctx, e.admin, custom)
	if err != nil || len(saved.Roles["scout"].Candidates) != 1 || len(saved.Roles["worker"].Candidates) == 0 {
		t.Fatalf("saved policy = %+v, %v", saved, err)
	}
	wantRoute(t, e.route(ModelSelectRequest{Role: "scout"}), "claude/haiku")
	if got := e.route(ModelSelectRequest{Role: "worker"}); len(got) == 0 {
		t.Error("the worker role lost its defaults")
	}
	got, err := e.s.GetModelSelectPolicy(e.ctx, e.admin)
	if err != nil || len(got.Roles["scout"].Candidates) != 1 {
		t.Fatalf("read back = %+v, %v", got, err)
	}

	// An exclusion list of the admin's own replaces the default one.
	custom.Exclusions = []ModelSelectExclusionRule{{Pattern: "claude/haiku", Reason: "no"}}
	if _, err := e.s.SetModelSelectPolicy(e.ctx, e.admin, custom); err != nil {
		t.Fatal(err)
	}
	res := e.routeResult(ModelSelectRequest{Role: "scout"})
	if len(res.Candidates) != 0 || res.ReasonCode != "no_matching_candidates" {
		t.Fatalf("excluded scout = %+v", res)
	}

	// Policies that couldn't mean what they say are refused and change nothing.
	bad := []ModelSelectPolicyUpdate{
		{ModelSelectPolicy: ModelSelectPolicy{Roles: map[string]ModelSelectRoleConfig{"Bad Role!": {}}}},
		{ModelSelectPolicy: ModelSelectPolicy{Roles: map[string]ModelSelectRoleConfig{"scout": {Candidates: []ModelSelectCandidateSpec{{CLI: "claude"}}}}}},
		{ModelSelectPolicy: ModelSelectPolicy{Exclusions: []ModelSelectExclusionRule{{Pattern: " "}}}},
		{ModelSelectPolicy: ModelSelectPolicy{InFlightPenalty: -1}},
	}
	for i, in := range bad {
		var inv *InvalidError
		if _, err := e.s.SetModelSelectPolicy(e.ctx, e.admin, in); !errors.As(err, &inv) {
			t.Errorf("bad policy %d: %v", i, err)
		}
	}
	if res := e.routeResult(ModelSelectRequest{Role: "scout"}); res.ReasonCode != "no_matching_candidates" {
		t.Errorf("a refused policy changed routing: %+v", res)
	}

	// Reset goes back to the default and is audited, as is saving.
	reset, err := e.s.SetModelSelectPolicy(e.ctx, e.admin, ModelSelectPolicyUpdate{Reset: true})
	if err != nil || len(reset.Roles["scout"].Candidates) < 2 {
		t.Fatalf("reset = %+v, %v", reset, err)
	}
	if got := e.route(ModelSelectRequest{Role: "scout"}); len(got) < 2 {
		t.Errorf("scouts after reset = %v", got)
	}
	var n int
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM server_settings WHERE key = ?`, modelSelectPolicySettingKey).Scan(&n); err != nil || n != 0 {
		t.Errorf("reset left %d rows (%v)", n, err)
	}
	if err := e.s.db.R.QueryRow(`SELECT count(*) FROM audit_log WHERE action = 'settings.model_select_policy'`).Scan(&n); err != nil || n != 3 {
		t.Errorf("audited %d changes, want 3 (%v)", n, err)
	}
}

func TestModelSelectProjectAccessAndLimits(t *testing.T) {
	e := newEnv(t)
	sam := e.user("sam", false)
	p := e.project(e.admin, "App", "")
	e.seedWeek(QuotaPoolAntigravityGemini, 55, 50, e.clockNow())
	e.seedWeek(QuotaPoolClaude, 10, 50, e.clockNow())
	e.seedWeek(QuotaPoolAntigravity3P, 10, 50, e.clockNow())

	// No project is no problem: the person's own limits.
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msClaude, ms3P, msHelium)
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Project: p.Key}), msClaude, ms3P, msHelium)

	// A project's tighter limit holds the pool that is 5 points ahead.
	if _, err := e.s.SetAutopilot(e.ctx, e.admin, p.Key, AutopilotSettingInput{Merge: true, Limits: AutopilotLimits{WeekAhead: ptrOf(1.0)}}); err != nil {
		t.Fatal(err)
	}
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msClaude, ms3P, msHelium)
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Project: p.Key}), msClaude, ms3P)

	// Someone who can't see the project can't borrow its settings; an unknown
	// one is not found, and nobody is no one.
	if _, err := e.s.ResolveModelSelect(e.ctx, sam, ModelSelectRequest{Role: "worker", Project: p.Key}); err == nil {
		t.Error("a stranger resolved against someone's project")
	}
	if _, err := e.s.ResolveModelSelect(e.ctx, e.admin, ModelSelectRequest{Role: "worker", Project: "NOPE"}); err == nil {
		t.Error("an unknown project resolved")
	}
	if _, err := e.s.ResolveModelSelect(e.ctx, nil, ModelSelectRequest{Role: "worker"}); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("no actor: %v", err)
	}
	if _, err := e.s.ResolveModelSelect(e.ctx, SystemActor(), ModelSelectRequest{Role: "worker"}); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("system actor: %v", err)
	}
	// Another person's quota is their own: sam has no readings, so every pool
	// is unknown to them, none held.
	got, err := e.s.ResolveModelSelect(e.ctx, sam, ModelSelectRequest{Role: "worker"})
	if err != nil || len(got.Candidates) != 3 {
		t.Fatalf("sam's route = %+v, %v", got, err)
	}
}

func TestModelSelectConfinedAndCrossFamily(t *testing.T) {
	e := newEnv(t)
	// Confined keeps only CLIs that can be confined.
	got := e.route(ModelSelectRequest{Role: "scout", Confined: true})
	for _, m := range got {
		if strings.HasPrefix(m, "antigravity/") {
			t.Errorf("confined scouts include %s: %v", m, got)
		}
	}
	if len(got) < 2 {
		t.Fatalf("confined scouts = %v", got)
	}
	// A parent model softly prefers other families first, keeping same-family
	// candidates at the tail as fallback.
	got = e.route(ModelSelectRequest{Role: "worker", Surface: "t3", ParentModel: "t3/claudeAgent/claude-sonnet-5-6"})
	wantRoute(t, got, "antigravity/gemini-helium", "claude/claude-sonnet-5-6", "antigravity/claude-sonnet-5-5")
	// ExcludeFamily overrides ParentModel.
	got = e.route(ModelSelectRequest{Role: "worker", Surface: "t3", ParentModel: "t3/claudeAgent/claude-sonnet-5-6", ExcludeFamily: "gemini"})
	wantRoute(t, got, "claude/claude-sonnet-5-6", "antigravity/claude-sonnet-5-5", "antigravity/gemini-helium")
	// Both confined and Claude parent: only Claude is confinable, so soft
	// preference falls back to Claude instead of returning empty.
	res := e.routeResult(ModelSelectRequest{Role: "worker", Surface: "t3", Confined: true, ParentModel: "t3/claudeAgent/claude-sonnet-5-6"})
	if len(res.Candidates) != 1 || res.Candidates[0].Model != "claude-sonnet-5-6" || res.ReasonCode != "same_family_fallback" {
		t.Fatalf("confined workers for a Claude parent = %+v", res)
	}
	// Bad input is the caller's to fix.
	var inv *InvalidError
	if _, err := e.s.ResolveModelSelect(e.ctx, e.admin, ModelSelectRequest{Role: "janitor"}); !errors.As(err, &inv) {
		t.Errorf("bad role: %v", err)
	}
	if _, err := e.s.ResolveModelSelect(e.ctx, e.admin, ModelSelectRequest{Role: "scout", Surface: "web"}); !errors.As(err, &inv) {
		t.Errorf("bad surface: %v", err)
	}
}

// Every curated and discovered metered model in the catalog carries an
// explicit quota pool so it is never mistaken for unmetered.
func TestModelSelectCatalogAssignsPools(t *testing.T) {
	e := newEnv(t)
	cat, err := e.s.modelSelectCatalog(e.ctx, e.admin.ID())
	if err != nil {
		t.Fatal(err)
	}
	if len(cat) == 0 {
		t.Fatal("empty catalog")
	}
	for _, m := range cat {
		if m.Pool == "" && m.CLI != "opencode" && m.CLI != "codex" {
			t.Errorf("%s has no pool: it would count as unmetered", m.DisplayName)
		}
	}
}

// A newly discovered model in the model registry (WP-2677) populates
// ModelSelectCatalog (display name, pool, confinable, surfaces) and
// participates in ResolveModelSelect and policy exclusion matching.
func TestModelSelectCatalogDiscoveredModelsIntegration(t *testing.T) {
	e := newEnv(t)
	signedIn := true
	_, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:    "discovery-box",
		Version: "v0.212.0",
		CLIs: []RunnerCLI{
			{Name: "claude", SignedIn: &signedIn},
			{
				Name:     "antigravity",
				SignedIn: &signedIn,
				Models: []RunnerModel{
					{ID: "gemini-5-nova", Label: "Gemini 5 Nova"},
					{ID: "claude-sonnet-5-7", Label: "Claude Sonnet 5.7"},
				},
			},
			{
				Name:     "cursor",
				SignedIn: &signedIn,
				Models: []RunnerModel{
					{ID: "grok-4.8-high", Label: "Grok 4.8 High"},
				},
			},
		},
		Features: []string{FeatureAutopilotT3, FeatureAutopilotStart},
		T3Models: []RunnerT3Model{
			{Provider: "antigravity", ID: "gemini-5-nova", Label: "Gemini 5 Nova"},
			{Provider: "antigravity", ID: "gemini-5-preview", Label: "Orchestrator (Carbon Preview)"},
			{Provider: "claudeAgent", ID: "claude-sonnet-5-7", Label: "Claude Sonnet 5.7"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cat, err := e.s.modelSelectCatalog(e.ctx, e.admin.ID())
	if err != nil {
		t.Fatal(err)
	}
	find := func(cli, provider, model string) (ModelSelectModelEntry, bool) {
		for _, m := range cat {
			if m.CLI == cli && m.ProviderInstanceID == provider && m.Model == model {
				return m, true
			}
		}
		return ModelSelectModelEntry{}, false
	}

	nova, ok := find("antigravity", "antigravity", "gemini-5-nova")
	if !ok {
		t.Fatalf("discovered gemini-5-nova missing from catalog: %+v", cat)
	}
	if nova.DisplayName != "Gemini 5 Nova" || nova.Pool != QuotaPoolAntigravityGemini || nova.Confinable ||
		!slices.Contains(nova.Surfaces, "t3") || !slices.Contains(nova.Surfaces, "cli") {
		t.Errorf("nova entry = %+v", nova)
	}
	sonnetT3, ok := find("claude", "claudeAgent", "claude-sonnet-5-7")
	if !ok || sonnetT3.DisplayName != "Claude Sonnet 5.7" || sonnetT3.Pool != QuotaPoolClaude || !sonnetT3.Confinable ||
		!slices.Equal(sonnetT3.Surfaces, []string{"t3"}) {
		t.Errorf("claudeAgent sonnet-5-7 entry = %+v (ok=%v)", sonnetT3, ok)
	}
	sonnetCLI, ok := find("antigravity", "antigravity", "claude-sonnet-5-7")
	if !ok || sonnetCLI.DisplayName != "Claude Sonnet 5.7" || sonnetCLI.Pool != QuotaPoolAntigravity3P || sonnetCLI.Confinable ||
		!slices.Equal(sonnetCLI.Surfaces, []string{"cli"}) {
		t.Errorf("antigravity cli sonnet-5-7 entry = %+v (ok=%v)", sonnetCLI, ok)
	}
	grokCLI, ok := find("cursor", "cursor", "grok-4.8-high")
	if !ok || grokCLI.Pool != QuotaPoolCursor || grokCLI.Confinable || !slices.Equal(grokCLI.Surfaces, []string{"cli"}) {
		t.Errorf("cursor grok-4.8-high entry = %+v (ok=%v)", grokCLI, ok)
	}
	for _, m := range cat {
		if m.Pool == "" && m.CLI != "opencode" && m.CLI != "codex" {
			t.Errorf("discovered catalog entry %+v has empty pool", m)
		}
	}

	// Configure policy referencing the newly discovered models without repeating
	// their pools, families, display names, or confinability: the catalog must
	// supply them for ResolveModelSelect ranking, holds, confinement, and
	// display-name exclusion matching.
	_, err = e.s.SetModelSelectPolicy(e.ctx, e.admin, ModelSelectPolicyUpdate{
		ModelSelectPolicy: ModelSelectPolicy{
			Roles: map[string]ModelSelectRoleConfig{
				"worker": {Candidates: []ModelSelectCandidateSpec{
					{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-5-preview", Surfaces: []string{"t3"}},
					{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-5-nova", Surfaces: []string{"t3"}},
					{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "claude-sonnet-5-7", Surfaces: []string{"t3"}},
					{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-5-nova-high", Effort: "high", Surfaces: []string{"cli"}},
					{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "claude-sonnet-5-7-high", Effort: "high", Surfaces: []string{"cli"}},
				}},
			},
			Exclusions: []ModelSelectExclusionRule{
				{Pattern: "*carbon preview*", Reason: "plan ban"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed healthy quota: Antigravity Gemini has more headroom than Claude;
	// Antigravity 3P is over pace / held.
	now := e.clockNow()
	e.seedWeek(QuotaPoolAntigravityGemini, 10, 60, now)
	e.seedWeek(QuotaPoolClaude, 30, 60, now)
	e.seedWeek(QuotaPoolAntigravity3P, 90, 50, now)

	// 1. On T3: gemini-5-preview is excluded by its discovered DisplayName
	// ("Orchestrator (Carbon Preview)"), and gemini-5-nova ranks ahead of
	// claude-sonnet-5-7 using the catalog-derived pools.
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Surface: "t3"}),
		"antigravity/gemini-5-nova", "claude/claude-sonnet-5-7")

	// 2. Confined T3 drops antigravity/gemini-5-nova (catalog Confinable=false)
	// and keeps claude/claude-sonnet-5-7 (catalog Confinable=true).
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Surface: "t3", Confined: true}),
		"claude/claude-sonnet-5-7")

	// 3. On CLI: effort-suffixed candidates inherit discovered pools, so held
	// antigravity:3p drops claude-sonnet-5-7-high while keeping gemini-5-nova-high.
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Surface: "cli"}),
		"antigravity/gemini-5-nova-high")
}

// Active working sessions count against their pool's headroom via InFlight so
// concurrent callers spread across pools instead of piling onto one.
func TestModelSelectInFlightSessionsPenalizeBusyPool(t *testing.T) {
	e := newEnv(t)
	now := e.clockNow()
	// Claude leads 3P by 3 points (headroom 40 vs 37); Gemini is held.
	e.seedWeek(QuotaPoolClaude, 10, 50, now)
	e.seedWeek(QuotaPoolAntigravity3P, 13, 50, now)
	e.seedWeek(QuotaPoolAntigravityGemini, 86, 50, now)
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msClaude, ms3P)

	// One active working Claude session subtracts DefaultInFlightPenalty (5.0),
	// shifting 3P ahead of Claude.
	nowMS := now.UnixMilli()
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, model, state, started_at, last_seen_at)
		VALUES (?, 'box', 'active-claude-1', 'claude', 'anthropic/claude-code', 'claude-sonnet-5-6', 'working', ?, ?)`,
		e.admin.ID(), nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), ms3P, msClaude)

	// An active Antigravity session with an empty model must not penalize the
	// Gemini pool, because Antigravity spans both gemini and 3p.
	e2 := newEnv(t)
	now2 := e2.clockNow()
	e2.seedWeek(QuotaPoolAntigravityGemini, 10, 50, now2) // headroom 40
	e2.seedWeek(QuotaPoolAntigravity3P, 12, 50, now2)     // headroom 38
	e2.seedWeek(QuotaPoolClaude, 90, 50, now2)            // held
	now2MS := now2.UnixMilli()
	if _, err := e2.s.db.W.ExecContext(e2.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, model, state, started_at, last_seen_at)
		VALUES (?, 'box', 'active-agy-unknown', 'antigravity', 'google/antigravity', '', 'working', ?, ?)`,
		e2.admin.ID(), now2MS, now2MS); err != nil {
		t.Fatal(err)
	}
	wantRoute(t, e2.route(ModelSelectRequest{Role: "worker"}), msHelium, ms3P)
}

// Effort-suffixed discovered CLI ids, empty discovered labels falling back to
// curated display names, and quota-hold enforcement for callers whose runners
// have not reported a policy model (Audit 5933.1, 5933.2, c11750).
func TestModelSelectCatalogBaseLookupEmptyLabelAndNoFailOpen(t *testing.T) {
	e := newEnv(t)
	signedIn := true
	_, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:    "agy-box",
		Version: "v0.212.0",
		CLIs: []RunnerCLI{{
			Name: "antigravity", SignedIn: &signedIn,
			Models: []RunnerModel{
				{ID: "claude-sonnet-5-7-high", Label: "Claude Sonnet 5.7"},
				{ID: "gemini-5-preview-high", Label: "Orchestrator (Carbon Preview)"},
				{ID: "gemini-5-nova-high", Label: "Gemini 5 Nova"},
			},
		}},
		Features: []string{FeatureAutopilotT3},
		T3Models: []RunnerT3Model{
			// Empty label must not overwrite curated "Orchestrator (Neon)" with the slug.
			{Provider: "antigravity", ID: "gemini-pro-orchestrator-neon", Label: ""},
			{Provider: "antigravity", ID: "gemini-5-nova", Label: "Gemini 5 Nova"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = e.s.SetModelSelectPolicy(e.ctx, e.admin, ModelSelectPolicyUpdate{
		ModelSelectPolicy: ModelSelectPolicy{
			Roles: map[string]ModelSelectRoleConfig{
				"worker": {Candidates: []ModelSelectCandidateSpec{
					{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "claude-sonnet-5-7", Surfaces: []string{"cli"}},
					{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-5-preview", Surfaces: []string{"cli"}},
					{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-5-nova", Surfaces: []string{"cli"}},
					{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-pro-orchestrator-neon", Surfaces: []string{"t3"}},
					{CLI: "antigravity", ProviderInstanceID: "antigravity", Model: "gemini-5-nova", Surfaces: []string{"t3"}},
				}},
			},
			Exclusions: []ModelSelectExclusionRule{
				{Pattern: "*carbon preview*", Reason: "plan ban"},
				{Pattern: "*orchestrator (neon)*", Reason: "curated display name ban"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	now := e.clockNow()
	e.seedWeek(QuotaPoolAntigravityGemini, 10, 60, now)
	e.seedWeek(QuotaPoolAntigravity3P, 95, 50, now) // held

	// 1. Base-name CLI candidates find effort-suffixed discovered rows:
	// claude-sonnet-5-7 is held (antigravity:3p) and gemini-5-preview is
	// excluded by its discovered display name.
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Surface: "cli"}), "antigravity/gemini-5-nova")

	// 2. Empty discovered label on gemini-pro-orchestrator-neon lets the
	// curated human label "Orchestrator (Neon)" populate DisplayName so the
	// display-name exclusion matches.
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Surface: "t3"}), "antigravity/gemini-5-nova")

	// 3. Another user with NO runners still enforces quota holds on policy
	// candidates that omit pool (never fails open to unmetered).
	sam := e.user("sam", false)
	seedFor := func(uid int64, pool string, pct, even float64) {
		t.Helper()
		reset := now.Add(time.Duration((1 - even/100) * float64(7*24*time.Hour)))
		if _, err := e.s.db.W.Exec(`INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine) VALUES (?,?,?,?,?,?,?)`,
			uid, now.UnixMilli(), pool, "seven_day", pct, reset.UnixMilli(), "box"); err != nil {
			t.Fatal(err)
		}
	}
	seedFor(sam.ID(), QuotaPoolAntigravityGemini, 95, 50) // held
	seedFor(sam.ID(), QuotaPoolAntigravity3P, 95, 50)     // held
	res, err := e.s.ResolveModelSelect(e.ctx, sam, ModelSelectRequest{Role: "worker", Surface: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 0 {
		t.Errorf("caller with no runners got unheld candidates %+v when all pools are held", res.Candidates)
	}
}

// Repo resolves to a uniquely matched visible project in-process so CLI
// callers apply project autopilot limits without a second HTTP round-trip.
func TestModelSelectResolvesProjectFromRepo(t *testing.T) {
	e := newEnv(t)
	e.seedWeek(QuotaPoolAntigravityGemini, 55, 50, e.clockNow())
	e.seedWeek(QuotaPoolClaude, 10, 50, e.clockNow())
	e.seedWeek(QuotaPoolAntigravity3P, 10, 50, e.clockNow())
	p := e.project(e.admin, "App", "")
	e.s.Forges = newMemForge()
	f := e.forge("github", "", false)
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, p.Key, f.ID, "acme/app", false); err != nil {
		t.Fatal(err)
	}
	e.s.Wait()
	if _, err := e.s.SetAutopilot(e.ctx, e.admin, p.Key, AutopilotSettingInput{Merge: true, Limits: AutopilotLimits{WeekAhead: ptrOf(1.0)}}); err != nil {
		t.Fatal(err)
	}
	// Under user defaults, Gemini (5 points ahead) is still eligible.
	// With Repo="acme/app" or Project="acme/app" (e.g. WAYPOINT_PROJECT set to
	// an attached repo ref), the project's tighter WeekAhead=1 holds Gemini.
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker"}), msClaude, ms3P, msHelium)
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Repo: "acme/app"}), msClaude, ms3P)
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Project: "acme/app"}), msClaude, ms3P)
	// Adding descendant sub-projects must NOT drop the parent project's limits
	// (FindProjects appends sub-projects with MatchedBy="sub-project"; 5946.3).
	if _, err := e.s.CreateProject(e.ctx, e.admin, ProjectInput{Name: ptrOf("App Web"), Key: ptrOf("APPW"), Parent: Some(p.Key)}); err != nil {
		t.Fatal(err)
	}
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Repo: "acme/app"}), msClaude, ms3P)
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Project: "acme/app"}), msClaude, ms3P)
	// Attaching the same repo directly to a second project makes it ambiguous,
	// so resolution falls back to user limits rather than guessing.
	other := e.project(e.admin, "Other", "")
	if _, err := e.s.AddProjectRepo(e.ctx, e.admin, other.Key, f.ID, "acme/app", false); err != nil {
		t.Fatal(err)
	}
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Repo: "acme/app"}), msClaude, ms3P, msHelium)
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Project: "acme/app"}), msClaude, ms3P, msHelium)
	// Unknown repo silently falls back to user limits; unknown Project returns ErrNotFound.
	wantRoute(t, e.route(ModelSelectRequest{Role: "worker", Repo: "acme/unknown"}), msClaude, ms3P, msHelium)
	if _, err := e.s.ResolveModelSelect(e.ctx, e.admin, ModelSelectRequest{Role: "worker", Project: "acme/unknown"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Project=acme/unknown err = %v, want ErrNotFound", err)
	}
}

func TestModelSelectOpenCodeGoUnmeteredAndInFlight(t *testing.T) {
	e := newEnv(t)
	now := e.clockNow()
	// Metered pools have stale/missing meters (QuotaUnknown), while opencode-go
	// is unmetered and must never degrade to QuotaUnknown.
	pol := ModelSelectPolicyUpdate{ModelSelectPolicy: ModelSelectPolicy{
		Roles: map[string]ModelSelectRoleConfig{
			"fast": {
				PreferUnmetered: true,
				Purpose:         "extract",
				Weakest:         "haiku",
				GatewayPaid:     "never",
				Candidates: []ModelSelectCandidateSpec{
					{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "haiku"},
					{CLI: "opencode", Model: "opencode-go/deepseek-v4.1-flash"},
					{CLI: "opencode", Model: "openllms/free"},
				},
			},
		},
	}}
	if _, err := e.s.SetModelSelectPolicy(e.ctx, e.admin, pol); err != nil {
		t.Fatal(err)
	}
	e.seedWeek(QuotaPoolClaude, 10, 50, now)
	// With PreferUnmetered=true, opencode-go beats behind-pace Claude.
	res := e.routeResult(ModelSelectRequest{Role: "fast"})
	wantRoute(t, e.route(ModelSelectRequest{Role: "fast"}),
		"opencode/opencode-go/deepseek-v4.1-flash", "opencode/openllms/free", "claude/haiku")
	if res.Candidates[1].GatewayWeakest != "haiku" || res.Candidates[1].GatewayPaid != "never" {
		t.Errorf("openllms/free inherited bar = %+v", res.Candidates[1])
	}

	// Recording a working opencode-go session shifts in-flight preference to
	// openllms/free ahead of the busy opencode-go pool.
	if _, err := e.s.db.W.ExecContext(e.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, model, state, started_at, last_seen_at)
		VALUES (?, 'box', 'sess-ocgo', 'opencode', 'opencode', 'opencode-go/deepseek-v4.1-flash', 'working', ?, ?)`,
		e.admin.User.ID, now.UnixMilli(), now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	wantRoute(t, e.route(ModelSelectRequest{Role: "fast"}),
		"opencode/openllms/free", "opencode/opencode-go/deepseek-v4.1-flash", "claude/haiku")

	// DefaultPolicy's scout role sets PreferUnmetered=true, so out-of-the-box
	// scout routing prefers unmetered openllms/free ahead of behind-pace Claude.
	eDefault := newEnv(t)
	eDefault.seedWeek(QuotaPoolClaude, 10, 50, eDefault.clockNow())
	eDefault.seedWeek(QuotaPoolAntigravityGemini, 10, 50, eDefault.clockNow())
	wantRoute(t, eDefault.route(ModelSelectRequest{Role: "scout"}),
		"opencode/openllms/free", "claude/haiku", "antigravity/gemini-4-hydrogen")

	// Also verify inferInFlightPool handles t3/*, opencode/opencode-go/*,
	// t3/opencode/opencode-go/*, and keeps empty-model t3/antigravity unmapped.
	if got := inferInFlightPool("t3", "t3/claudeAgent/claude-sonnet-5-6"); got != QuotaPoolClaude {
		t.Errorf("inferInFlightPool(t3 claude) = %q, want %q", got, QuotaPoolClaude)
	}
	if got := inferInFlightPool("t3", ""); got != "" {
		t.Errorf("inferInFlightPool(t3 empty) = %q, want empty", got)
	}
	if got := inferInFlightPool("antigravity", ""); got != "" {
		t.Errorf("inferInFlightPool(antigravity empty) = %q, want empty", got)
	}
	for _, tc := range [][2]string{
		{"opencode", "opencode-go/muse-ember-1.1"},
		{"opencode", "opencode/opencode-go/deepseek-v4.1-flash"},
		{"t3", "t3/opencode/opencode-go/deepseek-v4.1-flash"},
		{"t3", "opencode/opencode-go/deepseek-v4.1-flash"},
	} {
		if got := inferInFlightPool(tc[0], tc[1]); got != "opencode-go" {
			t.Errorf("inferInFlightPool(%q, %q) = %q, want opencode-go", tc[0], tc[1], got)
		}
	}

	// An active model-less T3 session must not penalize antigravity:gemini.
	eT3 := newEnv(t)
	nowT3 := eT3.clockNow()
	eT3.seedWeek(QuotaPoolAntigravityGemini, 10, 50, nowT3)
	eT3.seedWeek(QuotaPoolAntigravity3P, 12, 50, nowT3)
	if _, err := eT3.s.db.W.ExecContext(eT3.ctx, `INSERT INTO agent_sessions(user_id, machine, cli_id, cli, agent, model, state, started_at, last_seen_at)
		VALUES (?, 'box', 'sess-t3-empty', 't3', 't3', '', 'working', ?, ?)`,
		eT3.admin.User.ID, nowT3.UnixMilli(), nowT3.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	resT3 := eT3.routeResult(ModelSelectRequest{Role: "worker", Surface: "t3"})
	if len(resT3.Candidates) == 0 || resT3.Candidates[0].Pool != QuotaPoolAntigravityGemini {
		t.Fatalf("model-less T3 session penalized antigravity:gemini: %+v", resT3.Candidates)
	}

	// Verify auditSpentPoolKey and ResolveModelSelect agree on "opencode-go" holds.
	if key := auditSpentPoolKey("opencode", "opencode-go/deepseek-v4.1-flash"); key != "opencode-go" {
		t.Fatalf("auditSpentPoolKey(opencode-go) = %q, want opencode-go", key)
	}
	e.s.auditSpent.noteUntil(now, now.Add(30*time.Minute), e.admin.User.ID, "opencode", "opencode-go/deepseek-v4.1-flash")
	wantRoute(t, e.route(ModelSelectRequest{Role: "fast"}),
		"opencode/openllms/free", "claude/haiku")

	// DistinctFamilies + Count through ResolveModelSelect.
	distinct := e.routeResult(ModelSelectRequest{Role: "worker", Count: 3, DistinctFamilies: true})
	if len(distinct.Candidates) != 2 {
		t.Fatalf("worker distinct_families (only claude + gemini exist) = %+v, want 2", distinct.Candidates)
	}
}
