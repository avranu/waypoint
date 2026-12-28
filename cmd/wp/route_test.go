package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestRouteCommand(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	t.Chdir(t.TempDir()) // not a git repo, so no project

	// scout --confined: only what can be confined, no quota numbers.
	out := e.wp("route", "scout", "--confined", "--json")
	var res core.ModelSelectResult
	if err := jsonInto([]byte(out), &res); err != nil || res.Role != "scout" || len(res.Candidates) == 0 {
		t.Fatalf("route scout --json = %s (%v)", out, err)
	}
	for _, c := range res.Candidates {
		if c.CLI == "antigravity" {
			t.Errorf("confined offered %s/%s", c.CLI, c.Model)
		}
	}
	if strings.Contains(out, "percent") || strings.Contains(out, "headroom") {
		t.Errorf("quota in the answer: %s", out)
	}

	// Text: cli/model [effort] (pool, family), one a line.
	text := e.wp("route", "worker", "--surface", "t3")
	if !strings.Contains(text, "antigravity/gemini-helium [high] (antigravity:gemini, gemini)") || strings.Contains(text, "%") {
		t.Errorf("route worker text:\n%s", text)
	}
	if text := e.wp("route", "scout"); !strings.Contains(text, "opencode/") || !strings.Contains(text, "(unmetered, openllms)") {
		t.Errorf("route scout text:\n%s", text)
	}

	// worker for a Gemini parent on T3: cross-family Claude ranked ahead of Gemini fallback.
	out = e.wp("route", "worker", "--surface", "t3", "--parent-model", "t3/antigravity/gemini-4-neon", "--json")
	res = core.ModelSelectResult{}
	if err := jsonInto([]byte(out), &res); err != nil || res.Surface != "t3" || len(res.Candidates) != 3 {
		t.Fatalf("route worker --json = %s (%v)", out, err)
	}
	if res.Candidates[0].Family != "claude" || res.Candidates[len(res.Candidates)-1].Family != "gemini" {
		t.Errorf("expected cross-family claude ahead of gemini fallback: %+v", res.Candidates)
	}
	if out, code := e.run("route", "janitor"); code == 0 {
		t.Errorf("bad role: %s", out)
	}
	if out, code := e.run("route"); code != 2 || !strings.Contains(out, "give one role") {
		t.Errorf("no role: %d %s", code, out)
	}
	if out, code := e.run("route", "scout", "--exclude-family", "claude"); code != 0 || strings.HasPrefix(out, "claude/haiku") || !strings.HasSuffix(strings.TrimSpace(out), "(claude, claude)") {
		t.Errorf("exclude-family: %d %s", code, out)
	}

	// An agent's token reads the policy; changing it takes a person.
	if out := e.wp("route", "policy"); !strings.Contains(out, "Model selection policy") || !strings.Contains(out, "scout:") {
		t.Errorf("route policy:\n%s", out)
	}
	if out, code := e.run("route", "policy", "--reset"); code == 0 || !strings.Contains(out, "not agents") {
		t.Errorf("agent reset: %d %s", code, out)
	}
	humanTok, _, err := e.svc.CreateToken(context.Background(), me, core.TokenSpec{Name: "human"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYPOINT_TOKEN", humanTok)
	t.Setenv("WAYPOINT_AGENT", "none")

	file := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(file, []byte(`{"roles":{"scout":{"candidates":[{"cli":"claude","provider_instance_id":"claudeAgent","model":"haiku","pool":"claude"}]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := e.wp("route", "policy", "--file", file); !strings.Contains(out, "claude/haiku") {
		t.Errorf("route policy --file:\n%s", out)
	}
	if out := e.wp("route", "scout"); strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "claude/haiku") {
		t.Errorf("scouts under the new policy:\n%s", out)
	}
	// What --json printed can be edited and sent back.
	pol := e.wp("route", "policy", "--json")
	round := filepath.Join(t.TempDir(), "round.json")
	if err := os.WriteFile(round, []byte(pol), 0o600); err != nil {
		t.Fatal(err)
	}
	e.wp("route", "policy", "--file", round)
	if out, code := e.run("route", "policy", "--file", filepath.Join(t.TempDir(), "none.json")); code == 0 {
		t.Errorf("missing file: %s", out)
	}
	if out, code := e.run("route", "policy", "--file", file, "--reset"); code != 2 {
		t.Errorf("--file with --reset: %d %s", code, out)
	}
	if out := e.wp("route", "policy", "--reset"); !strings.Contains(out, "scout:") {
		t.Errorf("route policy --reset:\n%s", out)
	}
	if out := e.wp("route", "scout"); strings.Count(out, "\n") < 2 {
		t.Errorf("scouts after reset:\n%s", out)
	}

	// Custom role policy display, --count, --distinct-families, and non-quota --explain.
	customFile := filepath.Join(t.TempDir(), "custom-role.json")
	if err := os.WriteFile(customFile, []byte(`{"roles":{"reviewer":{"purpose":"review","weakest":"sonnet","effort":"high","gateway_paid":"fallback","candidates":[{"cli":"claude","provider_instance_id":"claudeAgent","model":"sonnet","pool":"claude"},{"cli":"antigravity","model":"claude-sonnet-5-5-high","pool":"antigravity:3p"},{"cli":"opencode","model":"openllms/review"}]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	polOut := e.wp("route", "policy", "--file", customFile)
	if !strings.Contains(polOut, "reviewer: (purpose=review, weakest=sonnet, effort=high, gateway_paid=fallback)") || !strings.Contains(polOut, "opencode/openllms/review") {
		t.Errorf("custom role policy display:\n%s", polOut)
	}
	explainOut := e.wp("route", "reviewer", "--count", "3", "--distinct-families", "--explain")
	if !strings.Contains(explainOut, "role=reviewer") || !strings.Contains(explainOut, "candidates=2") || !strings.Contains(explainOut, "gateway_weakest=sonnet") || !strings.Contains(explainOut, "gateway_paid=fallback") {
		t.Errorf("route --explain output:\n%s", explainOut)
	}
	explainLines := strings.Split(strings.TrimSpace(explainOut), "\n")
	if len(explainLines) != 3 || !strings.HasPrefix(explainLines[1], "1. ") || !strings.HasPrefix(explainLines[2], "2. ") {
		t.Errorf("route --explain lines = %q, want header plus two newline-separated candidates", explainLines)
	}
	for _, leak := range []string{"percent", "headroom", "quota", "reason_code"} {
		if strings.Contains(explainOut, leak) {
			t.Errorf("--explain leaked %q:\n%s", leak, explainOut)
		}
	}
}

// In a git repo no project has, routing still works, by the person's own quota.
func TestRouteInARepoNoProjectHas(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	ctx := context.Background()
	gitRepo(t, "https://git.example.com/nobody/nothing.git")
	out := e.wp("route", "scout", "--json")
	var res core.ModelSelectResult
	if err := jsonInto([]byte(out), &res); err != nil || len(res.Candidates) == 0 {
		t.Fatalf("route in an unattached repo = %s (%v)", out, err)
	}

	// WAYPOINT_PROJECT naming an attached repo resolves to that project and
	// applies its autopilot settings instead of 404-falling back to unscoped quota.
	t.Chdir(t.TempDir())
	app, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: ptr("App"), Key: ptr("APP")})
	if err != nil {
		t.Fatal(err)
	}
	f, err := e.svc.CreateForge(ctx, me, core.ForgeInput{Kind: ptr("github")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AddProjectRepo(ctx, me, app.Key, f.ID, "team/backend", false); err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()
	if _, err := e.svc.SetAutopilot(ctx, me, app.Key, core.AutopilotSettingInput{
		Merge:  true,
		Limits: core.AutopilotLimits{Model: ptr("t3/claudeAgent/claude-sonnet-5-6")},
	}); err != nil {
		t.Fatal(err)
	}
	// Baseline without project scope: reasoning prefers default antigravity:gemini.
	baseOut := e.wp("route", "reasoning", "--surface", "t3", "--json")
	var baseRes core.ModelSelectResult
	if err := jsonInto([]byte(baseOut), &baseRes); err != nil || len(baseRes.Candidates) == 0 || baseRes.Candidates[0].Pool != core.QuotaPoolAntigravityGemini {
		t.Fatalf("unscoped reasoning = %s (%v)", baseOut, err)
	}
	// With WAYPOINT_PROJECT=team/backend, APP's Claude primary pool takes effect.
	t.Setenv("WAYPOINT_PROJECT", "team/backend")
	scopedOut := e.wp("route", "reasoning", "--surface", "t3", "--json")
	var scopedRes core.ModelSelectResult
	if err := jsonInto([]byte(scopedOut), &scopedRes); err != nil || len(scopedRes.Candidates) == 0 || scopedRes.Candidates[0].Pool != core.QuotaPoolClaude {
		t.Fatalf("WAYPOINT_PROJECT=team/backend reasoning = %s (%v), want APP's claude pool first", scopedOut, err)
	}

	// Outside a git repo with a stale implicit project, wp route falls back to
	// user quota; an explicit -p NOPE still returns an error.
	t.Setenv("WAYPOINT_PROJECT", "STALE_GONE")
	out = e.wp("route", "scout", "--json")
	res = core.ModelSelectResult{}
	if err := jsonInto([]byte(out), &res); err != nil || len(res.Candidates) == 0 {
		t.Fatalf("route with stale implicit project = %s (%v)", out, err)
	}
	if out, code := e.run("route", "scout", "-p", "STALE_GONE"); code == 0 {
		t.Errorf("route with explicit nonexistent -p succeeded: %s", out)
	}
}
