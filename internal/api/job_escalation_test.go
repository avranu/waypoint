package api

import (
	"context"
	"net/http"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestAdminJobEscalationAPI(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	mk := func(name string, admin bool) (*core.Actor, *client) {
		u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: name, Email: name + "@example.com", Password: "correct horse battery", IsAdmin: admin})
		if err != nil {
			t.Fatal(err)
		}
		a := &core.Actor{User: u}
		tok, _, err := svc.CreateToken(ctx, a, core.TokenSpec{Name: "laptop"})
		if err != nil {
			t.Fatal(err)
		}
		return a, &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	}
	adminActor, admin := mk("admin", true)
	_, member := mk("member", false)
	agentTok, _, err := svc.CreateToken(ctx, adminActor, core.TokenSpec{Name: "agent", Agent: "google/antigravity"})
	if err != nil {
		t.Fatal(err)
	}
	agent := &client{t: t, base: ts.URL, http: http.DefaultClient, token: agentTok}

	// Default is off.
	var got core.JobEscalationSettings
	if code := admin.json(http.MethodGet, "/api/v1/admin/job-escalation", nil, &got); code != http.StatusOK {
		t.Fatalf("GET default status = %d, want 200", code)
	}
	if got.Enabled || got.Active || got.Source != "default" {
		t.Fatalf("GET default = %+v, want default off", got)
	}

	// Non-admin is forbidden on GET and PUT; agent admin is forbidden on PUT.
	if code, _ := member.do(http.MethodGet, "/api/v1/admin/job-escalation", nil); code != http.StatusForbidden {
		t.Fatalf("member GET = %d, want 403", code)
	}
	if code, _ := member.do(http.MethodPut, "/api/v1/admin/job-escalation", map[string]any{"enabled": true, "target": "antigravity/gemini-4-neon-high"}); code != http.StatusForbidden {
		t.Fatalf("member PUT = %d, want 403", code)
	}
	if code, _ := agent.do(http.MethodPut, "/api/v1/admin/job-escalation", map[string]any{"enabled": true, "target": "antigravity/gemini-4-neon-high"}); code != http.StatusForbidden {
		t.Fatalf("agent PUT = %d, want 403", code)
	}

	// Invalid input returns 400.
	if code, _ := admin.do(http.MethodPut, "/api/v1/admin/job-escalation", map[string]any{"enabled": true, "target": "gateway/audit"}); code != http.StatusBadRequest {
		t.Fatalf("invalid PUT = %d, want 400", code)
	}

	// Enable at runtime -> active immediately.
	if code := admin.json(http.MethodPut, "/api/v1/admin/job-escalation", map[string]any{
		"enabled": true,
		"target":  "antigravity/gemini-4-neon-high",
		"effort":  "high",
	}, &got); code != http.StatusOK {
		t.Fatalf("PUT enable status = %d, want 200", code)
	}
	if !got.Enabled || !got.Active || got.CLI != "antigravity" || got.Model != "gemini-4-neon-high" || got.Effort != "high" || got.Source != "settings" {
		t.Fatalf("PUT enable = %+v", got)
	}

	// Reset clears back to default off.
	var resetGot core.JobEscalationSettings
	if code := admin.json(http.MethodPut, "/api/v1/admin/job-escalation", map[string]any{"reset": true}, &resetGot); code != http.StatusOK {
		t.Fatalf("PUT reset status = %d, want 200", code)
	}
	if resetGot.Enabled || resetGot.Active || resetGot.CLI != "" || resetGot.Model != "" || resetGot.Source != "default" {
		t.Fatalf("PUT reset = %+v", resetGot)
	}
}
