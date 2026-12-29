package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestModelSelectHTTP(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	mk := func(name string, admin bool) *core.Actor {
		u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: name, Email: name + "@example.com", Password: "correct horse battery", IsAdmin: admin})
		if err != nil {
			t.Fatal(err)
		}
		return &core.Actor{User: u}
	}
	robin, sam := mk("robin", true), mk("sam", false)
	cl := func(who *core.Actor, spec core.TokenSpec) *client {
		t.Helper()
		spec.Name = who.User.Username
		tok, _, err := svc.CreateToken(ctx, who, spec)
		if err != nil {
			t.Fatal(err)
		}
		return &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	}
	admin := cl(robin, core.TokenSpec{})
	person := cl(sam, core.TokenSpec{})
	agent := cl(robin, core.TokenSpec{Agent: "anthropic/claude-opus-5-5"})
	reader := cl(robin, core.TokenSpec{Agent: "anthropic/claude-sonnet-4-6", Permissions: []core.Permission{core.PermAgentsRead}})
	noPerm := cl(robin, core.TokenSpec{Agent: "anthropic/claude-sonnet-4-6", Permissions: []core.Permission{core.PermIssuesRead}})

	// Resolve: anyone signed in with agents.read; no quota figures in the answer.
	for name, c := range map[string]*client{"admin": admin, "person": person, "agent": agent, "reader": reader} {
		var res core.ModelSelectResult
		code := c.json("GET", "/api/v1/model-select/resolve?role=scout&confined=true", nil, &res)
		if code != 200 || res.Role != "scout" || res.Surface != "cli" || len(res.Candidates) == 0 {
			t.Fatalf("%s: resolve = %d %+v", name, code, res)
		}
		for _, m := range res.Candidates {
			if m.CLI == "antigravity" {
				t.Errorf("%s: confined offered %s", name, m.Model)
			}
		}
	}
	code, raw := admin.do("GET", "/api/v1/model-select/resolve?role=worker&surface=t3&parent_model=t3/claudeAgent/claude-sonnet-5-6", nil)
	if code != 200 || strings.Contains(string(raw), "percent") || strings.Contains(string(raw), "quota") || strings.Contains(string(raw), "headroom") || strings.Contains(string(raw), "reason_code") {
		t.Errorf("resolve worker = %d %s", code, raw)
	}
	var workerRes core.ModelSelectResult
	if c := admin.json("GET", "/api/v1/model-select/resolve?role=worker&surface=t3&parent_model=t3/claudeAgent/claude-sonnet-5-6", nil, &workerRes); c != 200 || len(workerRes.Candidates) != 3 || workerRes.Candidates[0].Family != "gemini" {
		t.Errorf("cross-family worker = %d %+v", c, workerRes)
	}
	if code, _ := noPerm.do("GET", "/api/v1/model-select/resolve?role=scout", nil); code != 403 {
		t.Errorf("without agents.read = %d, want 403", code)
	}
	if code, _ := (&client{t: t, base: ts.URL, http: http.DefaultClient}).do("GET", "/api/v1/model-select/resolve?role=scout", nil); code != 401 {
		t.Errorf("signed out = %d, want 401", code)
	}
	for _, q := range []string{"", "role=janitor", "role=scout&confined=maybe", "role=scout&surface=web"} {
		if code, b := admin.do("GET", "/api/v1/model-select/resolve?"+q, nil); code != 400 {
			t.Errorf("resolve?%s = %d %s, want 400", q, code, b)
		}
	}
	if code, _ := admin.do("GET", "/api/v1/model-select/resolve?role=scout&project=NOPE", nil); code != 404 {
		t.Errorf("unknown project = %d, want 404", code)
	}

	// The policy: an admin who is a person reads and writes it.
	var pol core.ModelSelectPolicy
	if code := admin.json("GET", "/api/v1/admin/model-select/policy", nil, &pol); code != 200 || len(pol.Roles) != 4 {
		t.Fatalf("GET policy = %d %+v", code, pol)
	}
	for _, c := range []*client{person, reader} {
		if code, _ := c.do("GET", "/api/v1/admin/model-select/policy", nil); code != 403 {
			t.Errorf("GET policy by a non-admin = %d, want 403", code)
		}
		if code, _ := c.do("PUT", "/api/v1/admin/model-select/policy", pol); code != 403 {
			t.Errorf("PUT policy by a non-admin = %d, want 403", code)
		}
	}
	if code, _ := agent.do("PUT", "/api/v1/admin/model-select/policy", pol); code != 403 {
		t.Errorf("PUT policy by an agent = %d, want 403", code)
	}
	// What a read printed goes back as it is.
	pol.Roles["scout"] = core.ModelSelectRoleConfig{Candidates: []core.ModelSelectCandidateSpec{{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "haiku", Pool: "claude"}}}
	var saved core.ModelSelectPolicy
	if code := admin.json("PUT", "/api/v1/admin/model-select/policy", pol, &saved); code != 200 || len(saved.Roles["scout"].Candidates) != 1 {
		t.Fatalf("PUT policy = %d %+v", code, saved)
	}
	var res core.ModelSelectResult
	if code := admin.json("GET", "/api/v1/model-select/resolve?role=scout", nil, &res); code != 200 || len(res.Candidates) != 1 || res.Candidates[0].Model != "haiku" {
		t.Fatalf("resolve after PUT = %d %+v", code, res)
	}
	if code, b := admin.do("PUT", "/api/v1/admin/model-select/policy", `{"roles":{"Bad Role!":{"candidates":[]}}}`); code != 400 {
		t.Errorf("bad policy = %d %s, want 400", code, b)
	}
	// Custom valid role saves and resolves via HTTP, with count & distinct_families.
	pol.Roles["reviewer"] = core.ModelSelectRoleConfig{
		Purpose: "review", Weakest: "sonnet", Effort: "high", GatewayPaid: "fallback",
		Candidates: []core.ModelSelectCandidateSpec{
			{CLI: "claude", ProviderInstanceID: "claudeAgent", Model: "sonnet", Pool: "claude"},
			{CLI: "antigravity", Model: "claude-sonnet-5-5-high", Pool: "antigravity:3p"},
			{CLI: "opencode", Model: "openllms/review"},
		},
	}
	if code := admin.json("PUT", "/api/v1/admin/model-select/policy", pol, &saved); code != 200 || len(saved.Roles["reviewer"].Candidates) != 3 {
		t.Fatalf("PUT custom role = %d %+v", code, saved)
	}
	var revRes core.ModelSelectResult
	if code := admin.json("GET", "/api/v1/model-select/resolve?role=reviewer&count=3&distinct_families=true", nil, &revRes); code != 200 || len(revRes.Candidates) != 2 {
		t.Fatalf("resolve custom role distinct = %d %+v", code, revRes)
	}
	if revRes.Candidates[0].GatewayWeakest != "sonnet" || revRes.Candidates[0].GatewayPaid != "fallback" {
		// OpenLLMs unmetered fallback leads when no metered readings exist.
		t.Errorf("expected openllms/review with inherited gateway bar first, got %+v", revRes.Candidates)
	}
	for _, q := range []string{"role=scout&count=abc", "role=scout&count=-1", "role=scout&distinct_families=maybe"} {
		if code, b := admin.do("GET", "/api/v1/model-select/resolve?"+q, nil); code != 400 {
			t.Errorf("resolve?%s = %d %s, want 400", q, code, b)
		}
	}
	if code := admin.json("PUT", "/api/v1/admin/model-select/policy", map[string]any{"reset": true}, &saved); code != 200 || len(saved.Roles["scout"].Candidates) < 2 {
		t.Fatalf("reset = %d %+v", code, saved)
	}
	if code := admin.json("GET", "/api/v1/model-select/resolve?role=scout", nil, &res); code != 200 || len(res.Candidates) < 2 {
		t.Fatalf("resolve after reset = %d %+v", code, res)
	}
}
