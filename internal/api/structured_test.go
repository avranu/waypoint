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
		"username": "robin", "email": "robin@example.com", "password": "correct horse battery",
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
	// 2542.1: Starting reviewed structured stages without an attached repo or audit runner returns 400.
	if code, _ := web.do("POST", "/api/v1/projects/STR/issues/"+iss.Key+"/stages/start", map[string]any{
		"branch": "feat/str", "worktree": "/tmp/.claude/worktrees/str-1",
	}); code != 400 {
		t.Fatalf("2542.1: expected 400 starting reviewed stages with no repo/runner, got %d", code)
	}

	// Attach a forge repo + online audit runner for robin so reviewed stages can start cleanly.
	var me core.User
	if code := web.json("GET", "/api/v1/me", nil, &me); code != 200 {
		t.Fatalf("get me: %d", code)
	}
	robinActor := &core.Actor{User: &me}
	fKind, fURL, fName := "forgejo", "https://git.example.test", "Forgejo"
	f, err := svc.CreateForge(ctx, robinActor, core.ForgeInput{Kind: &fKind, BaseURL: &fURL, Name: &fName})
	if err != nil {
		t.Fatalf("create forge: %v", err)
	}
	if _, err := svc.AddProjectRepo(ctx, robinActor, "STR", f.ID, "robin/str-app", false); err != nil {
		t.Fatalf("add project repo: %v", err)
	}
	if _, err := svc.RegisterRunner(ctx, robinActor, core.RunnerRegistration{
		Name: "str-box", Hostname: "str-box", OS: "linux", Arch: "amd64", Version: "test",
		Features: []string{core.FeatureAutopilot, "audit", "audit-scope"},
		CLIs:     []core.RunnerCLI{{Name: "cursor"}, {Name: "claude"}},
	}); err != nil {
		t.Fatalf("register audit runner: %v", err)
	}
	svc.Wait()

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

	// Config save, CAS conflict (409), non-int expected_version (400), and DELETE reset (2465.60).
	cfg.Config.Mode = core.StrategyStructured
	var savedCfg core.ResolvedStructuredConfig
	if code := web.json("PUT", "/api/v1/projects/STR/structured/config", core.SaveStructuredConfigIn{Config: cfg.Config}, &savedCfg); code != 200 || savedCfg.Version != 1 || savedCfg.Source != "project" {
		t.Fatalf("save config: code=%d cfg=%+v", code, savedCfg)
	}
	staleVer := 99
	if code, _ := web.do("PUT", "/api/v1/projects/STR/structured/config", core.SaveStructuredConfigIn{ExpectedVersion: &staleVer, Config: cfg.Config}); code != 409 {
		t.Fatalf("expected 409 for stale expected_version, got %d", code)
	}
	if code, _ := web.do("DELETE", "/api/v1/projects/STR/structured/config?expected_version=notanint", nil); code != 400 {
		t.Fatalf("expected 400 for non-int expected_version on DELETE, got %d", code)
	}
	var resetCfg core.ResolvedStructuredConfig
	if code := web.json("DELETE", "/api/v1/projects/STR/structured/config", nil, &resetCfg); code != 200 || resetCfg.Source != "system" {
		t.Fatalf("reset config: code=%d cfg=%+v", code, resetCfg)
	}

	// Blind stage isolation over HTTP API: agent GET /stages and POST /agent/next
	// hide upcoming stages, review config, and closing `wp ship` text (2465.20, 2465.51).
	var blindIss struct {
		Key string `json:"key"`
	}
	if code := web.json("POST", "/api/v1/issues", map[string]any{
		"project": "STR", "title": "Blind stage HTTP test", "agent": "any",
	}, &blindIss); code != 200 {
		t.Fatalf("create blind issue: %d", code)
	}
	if code, b := web.do("POST", "/api/v1/projects/STR/issues/"+blindIss.Key+"/stages/start", map[string]any{
		"branch": "feat/blind", "worktree": "/tmp/.claude/worktrees/blind-1",
	}); code != 200 {
		t.Fatalf("start blind stages: %d %s", code, b)
	}
	var agentStages struct {
		Stages []core.StructuredStageRun `json:"stages"`
	}
	if code := agentClient.json("GET", "/api/v1/projects/STR/issues/"+blindIss.Key+"/stages", nil, &agentStages); code != 200 {
		t.Fatalf("agent get stages: %d", code)
	}
	if len(agentStages.Stages) != 1 || agentStages.Stages[0].FirstReviewModel != "" || agentStages.Stages[0].MaxRounds != 0 || agentStages.Stages[0].ReviewEnabled {
		t.Fatalf("2465.20: agent GET /stages leaked blind review/upcoming metadata: %+v", agentStages.Stages)
	}

	var nextJSON struct {
		Task            *core.IssueDetail        `json:"task"`
		Workflow        *core.Workflow           `json:"workflow"`
		StructuredStage *core.StructuredStageRun `json:"structured_stage"`
		StagePrompt     string                   `json:"stage_prompt"`
	}
	if code := agentClient.json("POST", "/api/v1/agent/next?format=json", map[string]any{"project": "STR", "query": "key:" + blindIss.Key}, &nextJSON); code != 200 {
		t.Fatalf("agent next json: %d", code)
	}
	if nextJSON.StructuredStage == nil || nextJSON.StructuredStage.FirstReviewModel != "" || nextJSON.StructuredStage.MaxRounds != 0 || nextJSON.StagePrompt == "" {
		t.Fatalf("2465.20/2465.51: agent next JSON leaked blind metadata or missed stage_prompt: %+v", nextJSON)
	}

	code, body := agentClient.do("POST", "/api/v1/agent/next", map[string]any{"project": "STR", "query": "key:" + blindIss.Key})
	if code != 200 {
		t.Fatalf("agent next text: %d %s", code, body)
	}
	bodyText := string(body)
	if !strings.Contains(bodyText, "wp stage done "+blindIss.Key) || strings.Contains(bodyText, "wp ship") {
		t.Fatalf("2465.51: blind agent next text should show stage done and omit wp ship:\n%s", bodyText)
	}

	// 2507.10: Blind workflow step over BOTH /agent/next?format=json and /agent/take/{key}?format=json
	// hides workflow AND strips review settings from step & structured_stage!
	var wfResp struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if code := web.json("POST", "/api/v1/workflows", map[string]any{
		"project": "STR",
		"name":    "Blind Take Flow",
		"steps": []map[string]any{
			{"name": "Plan", "blind": true, "review_enabled": false, "first_review_model": "cursor/grok-4.7-high", "max_review_rounds": 3},
			{"name": "Ship", "blind": true, "review_enabled": false},
		},
	}, &wfResp); code != 200 {
		t.Fatalf("create blind workflow: %d", code)
	}
	var takeIss struct {
		Key string `json:"key"`
	}
	if code := web.json("POST", "/api/v1/issues", map[string]any{
		"project": "STR", "title": "Blind take JSON test", "agent": "any", "workflow": wfResp.Name,
	}, &takeIss); code != 200 {
		t.Fatalf("create blind take issue: %d", code)
	}
	var takeJSON struct {
		Workflow        *core.Workflow           `json:"workflow"`
		Step            *core.WorkflowStep       `json:"step"`
		StructuredStage *core.StructuredStageRun `json:"structured_stage"`
		StagePrompt     string                   `json:"stage_prompt"`
	}
	if code := agentClient.json("POST", "/api/v1/agent/take/"+takeIss.Key+"?format=json", map[string]any{}, &takeJSON); code != 200 {
		t.Fatalf("agent take json: %d", code)
	}
	if takeJSON.Workflow != nil || takeJSON.Step == nil || takeJSON.Step.ReviewEnabled || takeJSON.Step.FirstReviewModel != "" || takeJSON.Step.MaxReviewRounds != 0 || takeJSON.StructuredStage == nil || takeJSON.StructuredStage.FirstReviewModel != "" || takeJSON.StagePrompt == "" {
		t.Fatalf("2507.10: agent take JSON leaked blind workflow/step metadata or missed stage_prompt: %+v", takeJSON)
	}

	// 2507.9 & 2525.10: MCP finish_stage tool is registered with a neutral description
	// (no mention of independent verification/adversarial review).
	var mcpToolsResp struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"tools"`
		} `json:"result"`
	}
	if code := agentClient.json("POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, &mcpToolsResp); code != 200 {
		t.Fatalf("mcp tools/list: %d", code)
	}
	hasFinishStage := false
	for _, tl := range mcpToolsResp.Result.Tools {
		if tl.Name == "finish_stage" {
			hasFinishStage = true
			low := strings.ToLower(tl.Description)
			if strings.Contains(low, "verification") || strings.Contains(low, "adversarial") || strings.Contains(low, "review") {
				t.Fatalf("2525.10: finish_stage MCP description leaked review/verification to blind agents: %q", tl.Description)
			}
		}
	}
	if !hasFinishStage {
		t.Fatalf("2507.9: expected finish_stage tool in MCP tools/list")
	}
}

// stageHeadStub answers a stage's default-branch and branch-head lookups.
type stageHeadStub struct{ core.ForgeClient }

func (stageHeadStub) DefaultBranch(context.Context, *core.Forge, string) (string, error) {
	return "main", nil
}
func (stageHeadStub) FileBlobSHA(context.Context, *core.Forge, string, string, string) (string, error) {
	return "", nil
}
func (stageHeadStub) CommitFiles(context.Context, *core.Forge, string, core.CommitInput) (*core.ForgeCommit, error) {
	return nil, nil
}
func (stageHeadStub) CreatePR(context.Context, *core.Forge, string, core.NewPR) (*core.ForgePR, error) {
	return nil, nil
}
func (stageHeadStub) BranchHead(context.Context, *core.Forge, string, string) (string, error) {
	return "1111111111111111111111111111111111111111", nil
}

// MCP finish_stage refuses a bad key and passes each argument to the stage it
// submits (2546.30). The final stage's task text keeps the closing paragraph
// (2546.34), and an agent can't reset the config (2546.35).
func TestStructuredFinishStageMCPAndFinalStage(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	link, err := svc.BootstrapInvite(ctx)
	if err != nil || link == nil {
		t.Fatalf("bootstrap invite: %v", err)
	}
	jar, _ := cookiejar.New(nil)
	web := &client{t: t, base: ts.URL, http: &http.Client{Jar: jar}, web: true}
	if code := web.json("POST", "/api/v1/auth/invite/"+link.URL[strings.LastIndex(link.URL, "/")+1:], map[string]any{
		"username": "robin", "email": "robin@example.com", "password": "correct horse battery",
	}, nil); code != 200 {
		t.Fatalf("accept invite: %d", code)
	}
	if code := web.json("POST", "/api/v1/projects", map[string]any{"name": "Structured", "key": "STR"}, nil); code != 200 {
		t.Fatalf("create project: %d", code)
	}
	var me core.User
	if code := web.json("GET", "/api/v1/me", nil, &me); code != 200 {
		t.Fatalf("get me: %d", code)
	}
	robin := &core.Actor{User: &me}
	fKind, fURL, fName := "forgejo", "https://git.example.test", "Forgejo"
	f, err := svc.CreateForge(ctx, robin, core.ForgeInput{Kind: &fKind, BaseURL: &fURL, Name: &fName})
	if err != nil {
		t.Fatalf("create forge: %v", err)
	}
	if _, err := svc.AddProjectRepo(ctx, robin, "STR", f.ID, "robin/str-app", false); err != nil {
		t.Fatalf("add project repo: %v", err)
	}
	if _, err := svc.RegisterRunner(ctx, robin, core.RunnerRegistration{
		Name: "str-box", Hostname: "str-box", OS: "linux", Arch: "amd64", Version: "test",
		Features: []string{core.FeatureAutopilot, "audit", "audit-scope"},
		CLIs:     []core.RunnerCLI{{Name: "cursor"}, {Name: "claude"}},
	}); err != nil {
		t.Fatalf("register audit runner: %v", err)
	}
	svc.Wait()
	svc.Forges = stageHeadStub{svc.Forges}

	var cfg core.ResolvedStructuredConfig
	if code := web.json("GET", "/api/v1/projects/STR/structured/config", nil, &cfg); code != 200 {
		t.Fatalf("get config: %d", code)
	}
	cfg.Config.Stages = []core.StructuredStageSpec{
		{ID: "tests", Name: "Tests", Enabled: true, AllowRedTests: true},
		{ID: "docs", Name: "Docs", Enabled: true},
		{ID: "build", Name: "Build", Enabled: true, ReviewEnabled: true, MaxReviewRounds: 2},
		{ID: "ship", Name: "Ship", Enabled: true},
	}
	if code, b := web.do("PUT", "/api/v1/projects/STR/structured/config", core.SaveStructuredConfigIn{Config: cfg.Config}); code != 200 {
		t.Fatalf("save config: %d %s", code, b)
	}
	var agentTok struct {
		Token string `json:"token"`
	}
	if code := web.json("POST", "/api/v1/me/tokens", map[string]any{"name": "agent", "agent": "anthropic/claude-sonnet-5-5"}, &agentTok); code != 200 {
		t.Fatalf("create agent token: %d", code)
	}
	agent := &client{t: t, base: ts.URL, http: http.DefaultClient, token: agentTok.Token}
	if code, _ := agent.do("DELETE", "/api/v1/projects/STR/structured/config", nil); code != 403 {
		t.Fatalf("agent reset of the config = %d, want 403", code)
	}

	var iss struct {
		Key string `json:"key"`
	}
	if code := web.json("POST", "/api/v1/issues", map[string]any{"project": "STR", "title": "Finish over MCP", "agent": "any"}, &iss); code != 200 {
		t.Fatalf("create issue: %d", code)
	}
	if code, b := web.do("POST", "/api/v1/projects/STR/issues/"+iss.Key+"/stages/start", map[string]any{"repo": "robin/str-app"}); code != 200 {
		t.Fatalf("start: %d %s", code, b)
	}
	var takeFirst map[string]any
	if code := agent.json("POST", "/api/v1/agent/take/"+iss.Key+"?format=json", map[string]any{}, &takeFirst); code != 200 || takeFirst["structured_stage"] == nil {
		t.Fatalf("take of a first stage: %d %+v", code, takeFirst)
	}
	if sp, _ := takeFirst["stage_prompt"].(string); strings.Contains(sp, "Assess and complete the task") {
		t.Fatalf("take of a first stage got final prompt: %q", sp)
	}

	// finish calls the tool and checks that it failed with want in its
	// answer, or succeeded when want is "".
	finish := func(args map[string]any, want string) {
		t.Helper()
		var res struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if code := agent.json("POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "finish_stage", "arguments": args}}, &res); code != 200 || len(res.Result.Content) == 0 {
			t.Fatalf("finish_stage %v: %d %+v", args, code, res)
		}
		text := res.Result.Content[0].Text
		if res.Result.IsError != (want != "") || !strings.Contains(text, want) {
			t.Fatalf("finish_stage %v: error=%v %q, want %q", args, res.Result.IsError, text, want)
		}
	}
	finish(map[string]any{"key": "STR1"}, "key must be an issue key")
	finish(map[string]any{"key": iss.Key}, "failing TDD tests")
	finish(map[string]any{"key": iss.Key, "repo": "robin/other", "red_tests_ok": true}, "repository is locked")
	finish(map[string]any{"key": strings.ToLower(iss.Key), "red_tests_ok": "true", "summary": "red tests written",
		"artifact_ref": "abc123", "branch": "feat/mcp", "worktree": "/tmp/.claude/worktrees/mcp-1"}, "")
	var got struct {
		Stages []core.StructuredStageRun `json:"stages"`
	}
	if code := web.json("GET", "/api/v1/projects/STR/issues/"+iss.Key+"/stages", nil, &got); code != 200 || len(got.Stages) != 4 {
		t.Fatalf("stages: %d %+v", code, got)
	}
	if st := got.Stages[0]; st.LastSummary != "red tests written" || st.ArtifactRef != "abc123" || st.Branch != "feat/mcp" || st.Worktree != "/tmp/.claude/worktrees/mcp-1" {
		t.Fatalf("finished stage lost an argument: %+v", st)
	}

	finish(map[string]any{"key": iss.Key, "no_code_change": "true"}, "requires a rationale")
	finish(map[string]any{"key": iss.Key, "no_code_change": "true", "summary": "nothing to document"}, "")
	finish(map[string]any{"key": iss.Key, "branch": "feat/mcp"}, "needs head_sha")
	finish(map[string]any{"key": iss.Key, "branch": "feat/mcp", "head_sha": "2222222222222222222222222222222222222222"}, "not the submitted 222222")

	// A person's settle passes the review; the final stage's text closes the task.
	finish(map[string]any{"key": iss.Key, "branch": "feat/mcp", "head_sha": "1111111111111111111111111111111111111111"}, "")
	if code, b := web.do("POST", "/api/v1/projects/STR/issues/"+iss.Key+"/stages/settle", map[string]any{}); code != 200 {
		t.Fatalf("settle: %d %s", code, b)
	}
	svc.Wait()
	if code, b := agent.do("POST", "/api/v1/agent/take/"+iss.Key, map[string]any{}); code != 200 || !strings.Contains(string(b), "Assess and complete the task") {
		t.Fatalf("take of the final stage: %d %s", code, b)
	}
}
