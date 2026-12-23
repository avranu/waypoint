package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/modelwatch"
)

func TestModelWatchEndpointsAuthAndLifecycle(t *testing.T) {
	ts, svc, _ := setupServerDB(t, nil)
	ctx := context.Background()

	adminUser, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "alice", Email: "alice@example.com", Password: "correct horse battery", IsAdmin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	memberUser, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "bob", Email: "bob@example.com", Password: "correct horse battery", IsAdmin: false,
	})
	if err != nil {
		t.Fatal(err)
	}

	adminTok, _, err := svc.CreateToken(ctx, &core.Actor{User: adminUser}, core.TokenSpec{Name: "admin-cli"})
	if err != nil {
		t.Fatal(err)
	}
	memberTok, _, err := svc.CreateToken(ctx, &core.Actor{User: memberUser}, core.TokenSpec{Name: "member-cli"})
	if err != nil {
		t.Fatal(err)
	}

	adminClient := &client{t: t, base: ts.URL, http: &http.Client{}, token: adminTok}
	memberClient := &client{t: t, base: ts.URL, http: &http.Client{}, token: memberTok}

	// Member can read and update their OWN downgrade policy, but NOT server-wide settings.
	code, body := memberClient.do("GET", "/api/v1/model-watch/policy", nil)
	if code != http.StatusOK {
		t.Fatalf("member GET policy = %d: %s", code, body)
	}
	code, body = memberClient.do("PUT", "/api/v1/model-watch/policy", map[string]any{
		"action":                 "takeover",
		"trigger_mode":           "major_or_tier",
		"default_takeover_model": "t3/antigravity/gemini-4-neon",
		"rules": []map[string]any{
			{"from_pattern": "claude-opus-5*", "to_pattern": "*4-*", "action": "takeover", "takeover_model": "t3/antigravity/gemini-4-carbon"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("member PUT policy = %d: %s", code, body)
	}
	var pol modelwatch.UserPolicy
	if err := json.Unmarshal(body, &pol); err != nil {
		t.Fatal(err)
	}
	if pol.Action != modelwatch.ActionTakeover || len(pol.Rules) != 1 {
		t.Fatalf("saved policy = %+v", pol)
	}

	// Member cannot update server-wide settings (403 Forbidden).
	if code, _ := memberClient.do("PUT", "/api/v1/model-watch/settings", map[string]any{"audit_every_n_turns": 3}); code != http.StatusForbidden {
		t.Fatalf("member PUT settings = %d, want 403", code)
	}

	// An agent acting on a user's token MUST NOT be able to disable downgrade takeover policy.
	agentReq, _ := http.NewRequest("PUT", ts.URL+"/api/v1/model-watch/policy", strings.NewReader(`{"action":"observe","enabled":false}`))
	agentReq.Header.Set("Authorization", "Bearer "+memberTok)
	agentReq.Header.Set("Content-Type", "application/json")
	agentReq.Header.Set("X-Waypoint-Agent", "claude")
	agentResp, err := http.DefaultClient.Do(agentReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = agentResp.Body.Close()
	if agentResp.StatusCode != http.StatusForbidden {
		t.Fatalf("agent PUT policy = %d, want 403", agentResp.StatusCode)
	}

	// Admin can update server-wide settings.
	code, body = adminClient.do("PUT", "/api/v1/model-watch/settings", map[string]any{"audit_every_n_turns": 3, "post_block_watch_turns": 5})
	if code != http.StatusOK {
		t.Fatalf("admin PUT settings = %d: %s", code, body)
	}
	var cfg modelwatch.Settings
	if err := json.Unmarshal(body, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.AuditEveryNTurns != 3 || cfg.PostBlockWatchTurns != 5 {
		t.Fatalf("saved settings = %+v", cfg)
	}

	// Seed a safety block and a downgrade via SessionHook for member.
	memberActor := &core.Actor{User: memberUser}
	if _, err := svc.SessionHook(ctx, memberActor, []core.HookEvent{
		{Event: "SessionStart", SessionID: "api-mw-1", Machine: "laptop", Cwd: "/repo", Model: "claude-opus-5-6"},
		{Event: "PermissionDenied", SessionID: "api-mw-1", Machine: "laptop", Cwd: "/repo", Model: "claude-opus-5-6", Tool: "Bash", ToolInput: json.RawMessage(`{"command":"go test ./..."}`), Reason: "policy violation"},
		{Event: "PostModelSwitch", SessionID: "api-mw-1", Machine: "laptop", Cwd: "/repo", FromModel: "claude-opus-5-6", Model: "claude-opus-4-8"},
	}); err != nil {
		t.Fatal(err)
	}
	svc.Wait()

	// Member sees their overview, safety blocks, and downgrades.
	code, body = memberClient.do("GET", "/api/v1/model-watch/overview?days=7", nil)
	if code != http.StatusOK {
		t.Fatalf("member GET overview = %d: %s", code, body)
	}
	var ov modelwatch.Overview
	if err := json.Unmarshal(body, &ov); err != nil {
		t.Fatal(err)
	}
	if ov.TotalSafetyBlocks != 1 || ov.TotalDowngrades != 1 {
		t.Fatalf("unexpected overview = %+v", ov)
	}

	// Feedback on the safety block works for the owner.
	blockID := ov.RecentSafetyBlocks[0].ID
	code, body = memberClient.do("POST", "/api/v1/model-watch/safety-blocks/"+i64toa(blockID)+"/feedback", map[string]any{
		"feedback": "confirmed",
		"note":     "definitely a false positive",
	})
	if code != http.StatusOK {
		t.Fatalf("POST feedback = %d: %s", code, body)
	}

	// Admin with ?all=1 sees member's events; without ?all=1 sees own (0).
	code, body = adminClient.do("GET", "/api/v1/model-watch/safety-blocks?days=7&all=1", nil)
	if code != http.StatusOK {
		t.Fatalf("admin GET safety-blocks?all=1 = %d: %s", code, body)
	}
	var blocks []modelwatch.SafetyEvent
	if err := json.Unmarshal(body, &blocks); err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 1 || blocks[0].HumanFeedback != "confirmed" {
		t.Fatalf("expected 1 confirmed safety block for admin all=1, got %+v", blocks)
	}
	// Agent bearer token reading safety blocks must have sensitive command/prompt/response fields redacted (5777.20).
	agentGetReq, _ := http.NewRequest("GET", ts.URL+"/api/v1/model-watch/safety-blocks?days=7", nil)
	agentGetReq.Header.Set("Authorization", "Bearer "+memberTok)
	agentGetReq.Header.Set("X-Waypoint-Agent", "claude")
	agentGetResp, err := http.DefaultClient.Do(agentGetReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = agentGetResp.Body.Close() }()
	if agentGetResp.StatusCode != http.StatusOK {
		t.Fatalf("agent GET safety-blocks = %d", agentGetResp.StatusCode)
	}
	var agentBlocks []modelwatch.SafetyEvent
	if err := json.NewDecoder(agentGetResp.Body).Decode(&agentBlocks); err != nil {
		t.Fatal(err)
	}
	if len(agentBlocks) == 1 && (agentBlocks[0].CommandExcerpt != "" || agentBlocks[0].PromptExcerpt != "") {
		t.Fatalf("expected agent GET safety-blocks to redact command/prompt excerpts, got %+v", agentBlocks[0])
	}
}

func i64toa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
