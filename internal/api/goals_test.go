package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

// Goals, gaps and traces over HTTP and MCP (WP-382, WP-ADR50).
func TestGoalsAPI(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: "robin", Email: "robin@example.com", Password: "correct-horse-battery", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	me := &core.Actor{User: u}
	tok, _, _ := svc.CreateAPIToken(ctx, me, "robin", false, 0)
	human := &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	agentTok, _, _ := svc.CreateToken(ctx, me, core.TokenSpec{Name: "opus", Agent: "anthropic/claude-opus-5-5"})
	agent := &client{t: t, base: ts.URL, http: http.DefaultClient, token: agentTok}
	if code, b := human.do("POST", "/api/v1/projects", map[string]any{"name": "Widgets", "key": "WID"}); code != 200 {
		t.Fatalf("project: %d %s", code, b)
	}
	var goal, suggested, task, stray map[string]any
	human.json("POST", "/api/v1/design", map[string]any{"title": "People find any widget in a second", "kind": "goal", "project": "WID"}, &goal)
	agent.json("POST", "/api/v1/design", map[string]any{"title": "Use Elasticsearch for widgets", "kind": "goal", "project": "WID"}, &suggested)
	agent.json("POST", "/api/v1/issues", map[string]any{"project": "WID", "title": "Index widget names"}, &task)
	agent.json("POST", "/api/v1/issues", map[string]any{"project": "WID", "title": "Recolour the footer"}, &stray)
	goalID := int64(goal["id"].(float64))

	var link map[string]any
	if code := agent.json("POST", "/api/v1/links", map[string]any{"from": map[string]any{"ref": task["key"]}, "to": map[string]any{"ref": fmt.Sprintf("design:%d", goalID)}, "rel": "serves"}, &link); code != 200 {
		t.Fatalf("agent link: %d %v", code, link)
	}
	linkID := int64(link["id"].(float64))

	var ov core.GoalsOverview
	if code := agent.json("GET", "/api/v1/goals?project=WID", nil, &ov); code != 200 {
		t.Fatalf("goals json: %d", code)
	}
	var approvedFound, suggestedFound bool
	for _, g := range ov.Goals {
		if g.Note.Title == "People find any widget in a second" && g.Note.Approved {
			approvedFound = true
		}
		if g.Note.Title == "Use Elasticsearch for widgets" && !g.Note.Approved {
			suggestedFound = true
		}
	}
	if !approvedFound || !suggestedFound || ov.UntracedAll == 0 || len(ov.Links) == 0 {
		t.Errorf("goals overview: approved=%v suggested=%v untraced=%d links=%d", approvedFound, suggestedFound, ov.UntracedAll, len(ov.Links))
	}
	if code, b := agent.do("GET", "/api/v1/goals?project=WID&format=text", nil); code != 200 {
		t.Fatalf("goals text: %d", code)
	} else {
		s := string(b)
		var approvedLine, suggestedLine string
		for _, line := range strings.Split(s, "\n") {
			if strings.Contains(line, "People find any widget in a second") {
				approvedLine = line
			}
			if strings.Contains(line, "Use Elasticsearch for widgets") {
				suggestedLine = line
			}
		}
		if !strings.Contains(approvedLine, "approved") || strings.Contains(approvedLine, "not approved") {
			t.Errorf("goals text approved goal line = %q, want approved (not unapproved):\n%s", approvedLine, s)
		}
		if !strings.Contains(suggestedLine, "SUGGESTED, not approved") {
			t.Errorf("goals text suggested goal line = %q, want SUGGESTED, not approved:\n%s", suggestedLine, s)
		}
		for _, want := range []string{"wording:", "Gaps:"} {
			if !strings.Contains(s, want) {
				t.Errorf("goals text lacks %q:\n%s", want, s)
			}
		}
	}
	if code := agent.json("GET", "/api/v1/goals/gaps?project=WID", nil, &ov); code != 200 {
		t.Fatalf("gaps json: %d", code)
	}
	if code, b := agent.do("GET", "/api/v1/goals/gaps?project=WID&format=text", nil); code != 200 {
		t.Fatalf("gaps text: %d", code)
	} else {
		for _, want := range []string{"Recolour the footer", "no goal, no person", fmt.Sprintf("link %d:", linkID), "by agent anthropic/claude-opus-5-5", "Use Elasticsearch for widgets"} {
			if !strings.Contains(string(b), want) {
				t.Errorf("gaps text lacks %q:\n%s", want, b)
			}
		}
	}
	var strayFound, linkFound bool
	for _, u := range ov.Untraced {
		if u.Item.Title == "Recolour the footer" && u.Grounding == core.GroundNone {
			strayFound = true
		}
	}
	for _, l := range ov.Links {
		if l.LinkID == linkID && l.Basis == "agent" && l.Agent == "anthropic/claude-opus-5-5" {
			linkFound = true
		}
	}
	if !strayFound || !linkFound {
		t.Errorf("gaps overview: stray=%v link=%v untraced=%+v links=%+v", strayFound, linkFound, ov.Untraced, ov.Links)
	}
	var tr map[string]any
	if code := agent.json("GET", "/api/v1/trace?ref="+task["key"].(string), nil, &tr); code != 200 || tr["grounding"] != core.GroundAgentGoal {
		t.Errorf("trace json: %d %v", code, tr["grounding"])
	}
	if routes, _ := tr["routes"].([]any); len(routes) == 0 {
		t.Errorf("trace json missing routes: %+v", tr)
	}
	_, b := agent.do("GET", "/api/v1/trace?ref="+task["key"].(string)+"&format=text", nil)
	if s := string(b); !strings.Contains(s, task["key"].(string)) ||
		!strings.Contains(s, "People find any widget in a second") ||
		!strings.Contains(s, "route to goal") ||
		(!strings.Contains(s, "served by") && !strings.Contains(s, "serves")) ||
		!strings.Contains(s, "by agent") {
		t.Errorf("trace text:\n%s", s)
	}

	if code, _ := agent.do("POST", fmt.Sprintf("/api/v1/goals/links/%d/confirm", linkID), nil); code != 403 {
		t.Errorf("agent confirm: %d, want 403", code)
	}
	if code, b := human.do("POST", fmt.Sprintf("/api/v1/goals/links/%d/confirm", linkID), nil); code != 200 || !strings.Contains(string(b), `"basis":"person"`) {
		t.Fatalf("confirm: %d %s", code, b)
	}
	if human.json("GET", "/api/v1/trace?ref="+task["key"].(string), nil, &tr); tr["grounding"] != core.GroundPersonGoal {
		t.Errorf("after confirm: %v", tr["grounding"])
	}

	if code, b := human.do("POST", "/api/v1/goals/dismiss-match", map[string]any{"item": map[string]any{"ref": stray["key"]}, "goal": goalID}); code != 204 {
		t.Fatalf("dismiss match: %d %s", code, b)
	}
	if code, _ := agent.do("POST", "/api/v1/goals/dismiss-match", map[string]any{"item": map[string]any{"ref": stray["key"]}, "goal": goalID}); code != 403 {
		t.Errorf("agent dismiss: %d, want 403", code)
	}

	if text := callMCPTool(t, ts.URL, agentTok, "goals", map[string]any{"project": "WID", "gaps": true}); !strings.Contains(text, "Recolour the footer") {
		t.Errorf("mcp goals gaps:\n%s", text)
	}
	if text := callMCPTool(t, ts.URL, agentTok, "trace", map[string]any{"ref": task["key"]}); !strings.Contains(text, "People find any widget") {
		t.Errorf("mcp trace:\n%s", text)
	}
	if code, _ := agent.do("GET", "/api/v1/trace?ref=WID-999", nil); code != 404 {
		t.Errorf("unknown ref: %d", code)
	}
}
