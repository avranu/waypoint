package api

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestStructuredStageRoutesAndPermissions(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	link, err := svc.BootstrapInvite(ctx)
	if err != nil || link == nil {
		t.Fatalf("bootstrap invite: %v", err)
	}
	tok := link.URL[strings.LastIndex(link.URL, "/")+1:]
	jar, _ := cookiejar.New(nil)
	web := &client{t: t, base: ts.URL, http: &http.Client{Jar: jar}, web: true}
	if code := web.json("POST", "/api/v1/auth/invite/"+tok, map[string]any{
		"username": "jess", "email": "jess@example.com", "password": "correct horse battery",
	}, nil); code != 200 {
		t.Fatalf("accept invite: %d", code)
	}

	var proj struct {
		Key string `json:"key"`
	}
	if code := web.json("POST", "/api/v1/projects", map[string]any{"name": "Structured", "key": "STR"}, &proj); code != 200 {
		t.Fatalf("create project: %d", code)
	}
	var otherProj struct {
		Key string `json:"key"`
	}
	if code := web.json("POST", "/api/v1/projects", map[string]any{"name": "Other", "key": "OTH"}, &otherProj); code != 200 {
		t.Fatalf("create other project: %d", code)
	}
	var iss struct {
		Key string `json:"key"`
	}
	if code := web.json("POST", "/api/v1/issues", map[string]any{
		"project": "STR", "title": "Build structured route", "agent": "any",
	}, &iss); code != 200 {
		t.Fatalf("create issue: %d", code)
	}

	// Read config, evaluate strategy, start workflow, list active worktrees.
	var cfg core.ResolvedStructuredConfig
	if code := web.json("GET", "/api/v1/projects/STR/structured/config", nil, &cfg); code != 200 || cfg.Source != "system" {
		t.Fatalf("get config: code=%d cfg=%+v", code, cfg)
	}
	var dec core.StrategyDecision
	if code := web.json("POST", "/api/v1/projects/STR/issues/"+iss.Key+"/stages/evaluate", map[string]any{"record": false}, &dec); code != 200 || dec.Strategy != core.StrategyOneshot {
		t.Fatalf("evaluate: code=%d dec=%+v", code, dec)
	}
	var started struct {
		Stages []core.StructuredStageRun `json:"stages"`
	}
	if code := web.json("POST", "/api/v1/projects/STR/issues/"+iss.Key+"/stages/start", map[string]any{
		"branch": "feat/str", "worktree": "/tmp/.claude/worktrees/str-1",
	}, &started); code != 200 || len(started.Stages) != 5 {
		t.Fatalf("start stages: code=%d len=%d", code, len(started.Stages))
	}

	// GET /api/v1/stages/active exposes the active stage worktree for `wp tidy`.
	var active struct {
		Worktrees []core.ActiveStageWorktree `json:"worktrees"`
	}
	if code := web.json("GET", "/api/v1/stages/active", nil, &active); code != 200 || len(active.Worktrees) != 1 || active.Worktrees[0].Worktree != "/tmp/.claude/worktrees/str-1" {
		t.Fatalf("active worktrees: code=%d %+v", code, active)
	}

	// Cross-project issue lookup returns 404.
	if code, _ := web.do("GET", "/api/v1/projects/OTH/issues/"+iss.Key+"/stages", nil); code != 404 {
		t.Fatalf("expected 404 on cross-project stage read, got %d", code)
	}

	// Agent token is forbidden from saving config, settling, or aborting.
	var agentTok struct {
		Token string `json:"token"`
	}
	if code := web.json("POST", "/api/v1/me/tokens", map[string]any{"name": "agent", "agent": "anthropic/claude-sonnet-5-5"}, &agentTok); code != 200 {
		t.Fatalf("create agent token: %d", code)
	}
	agentClient := &client{t: t, base: ts.URL, http: http.DefaultClient, token: agentTok.Token}
	if code, _ := agentClient.do("PUT", "/api/v1/projects/STR/structured/config", map[string]any{"config": cfg.Config}); code != 403 {
		t.Fatalf("expected 403 for agent saving config, got %d", code)
	}
	if code, _ := agentClient.do("POST", "/api/v1/projects/STR/issues/"+iss.Key+"/stages/abort", map[string]any{"reason": "skip"}); code != 403 {
		t.Fatalf("expected 403 for agent aborting workflow, got %d", code)
	}

	// Direct human can abort cleanly, and outcomes report records it.
	if code, b := web.do("POST", "/api/v1/projects/STR/issues/"+iss.Key+"/stages/abort", map[string]any{"reason": "done testing"}); code != 200 {
		t.Fatalf("human abort failed: %d %s", code, b)
	}
	var outcomes core.StrategyOutcomeReport
	if code := web.json("GET", "/api/v1/projects/STR/structured/outcomes?days=30", nil, &outcomes); code != 200 || outcomes.Total != 1 {
		t.Fatalf("outcomes: code=%d %+v", code, outcomes)
	}
}
