package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

// Drafts (WP-42) stay out of an agent's shell even when the agent forgets
// --agent or the CLI is told it's a person, and only a person publishes.
func TestDraftsStayOutOfAgentShells(t *testing.T) {
	e := newEnv(t)
	t.Chdir(t.TempDir())
	ctx := context.Background()
	robin, err := e.svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: "robin", Email: "j@example.com", Password: "correct horse battery"})
	if err != nil {
		t.Fatal(err)
	}
	me := &core.Actor{User: robin}
	name := "Ideas"
	p, err := e.svc.CreateProject(ctx, me, core.ProjectInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYPOINT_PROJECT", p.Key)
	tok, _, err := e.svc.CreateToken(ctx, me, core.TokenSpec{Name: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WAYPOINT_TOKEN", tok)
	t.Setenv("WAYPOINT_AGENT", "none")
	shell := func(agent bool) {
		for _, k := range []string{"CLAUDECODE", "ANTIGRAVITY_AGENT", "ANTIGRAVITY_CONVERSATION_ID", "GEMINI_CLI", "OPENCODE", "CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED"} {
			t.Setenv(k, "")
		}
		if agent {
			t.Setenv("CLAUDECODE", "1")
		}
	}

	shell(false)
	key := p.Key + "-1"
	e.wp("new", "Half a thought", "-p", p.Key, "--draft")
	if iss, err := e.svc.GetIssue(ctx, me, key); err != nil || !iss.Draft {
		t.Errorf("new --draft: %v %+v", err, iss)
	}
	e.wp("page", "new", "idea", "Loose idea", "-p", p.Key, "--draft")
	if pgs, err := e.svc.ListPages(ctx, me, core.PageQuery{Project: p.Key}); err != nil || len(pgs) != 1 || !pgs[0].Draft {
		t.Errorf("page new --draft: %v %+v", err, pgs)
	}
	var draftList struct {
		Issues []struct {
			Key   string `json:"key"`
			Draft bool   `json:"draft"`
		} `json:"issues"`
	}
	if err := json.Unmarshal([]byte(e.wp("ls", "is:draft", "--json")), &draftList); err != nil || len(draftList.Issues) != 1 || draftList.Issues[0].Key != key || !draftList.Issues[0].Draft {
		t.Errorf("ls is:draft --json: %v %+v", err, draftList)
	}

	shell(true)
	if out := e.wp("ls"); strings.Contains(out, "Half a thought") {
		t.Errorf("agent shell ls shows the draft: %s", out)
	}
	if out := e.wp("search", "thought loose"); strings.Contains(out, "Half a thought") || strings.Contains(out, "Loose idea") {
		t.Errorf("agent shell search shows drafts: %s", out)
	}
	if out, code := e.run("show", key); code == 0 || strings.Contains(out, "Half a thought") {
		t.Errorf("agent shell show: %d %s", code, out)
	}
	if out, code := e.run("publish", key); code == 0 || !strings.Contains(out, "for people") {
		t.Errorf("agent shell publish: %d %s", code, out)
	}

	shell(false)
	e.wp("publish", key)
	if iss, err := e.svc.GetIssue(ctx, me, key); err != nil || iss.Draft {
		t.Errorf("publish left draft set: %v %+v", err, iss)
	}
	shell(true)
	var pubList struct {
		Issues []struct {
			Key   string `json:"key"`
			Title string `json:"title"`
			Draft bool   `json:"draft"`
		} `json:"issues"`
	}
	if err := json.Unmarshal([]byte(e.wp("ls", "--json")), &pubList); err != nil || len(pubList.Issues) != 1 || pubList.Issues[0].Key != key || pubList.Issues[0].Draft {
		t.Errorf("published, agent shell ls --json: %v %+v", err, pubList)
	}
}
