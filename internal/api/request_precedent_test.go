package api

import (
	"context"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestRequestPrecedentPromoteAndReportEndpoints(t *testing.T) {
	e := newReqEnv(t)
	ctx := context.Background()

	// Create an open task in e.project.
	iss, err := e.svc.CreateIssue(ctx, e.robin, core.IssueInput{
		Project:     e.project.Key,
		Title:       "Implement SQLite cache invalidation",
		Description: "Decide SQLite cache TTL and eviction policy.",
	})
	if err != nil {
		t.Fatal(err)
	}

	// File and answer a question on the issue.
	var q core.Request
	if code := e.agent.json("POST", "/api/v1/requests", map[string]any{
		"kind":      "question",
		"project":   e.project.Key,
		"issue":     iss.Key,
		"title":     "What SQLite cache TTL policy should we use?",
		"questions": []map[string]any{{"question": "What SQLite cache TTL policy should we use?"}},
	}, &q); code != 200 {
		t.Fatalf("create request: %d", code)
	}
	if code, body := e.person.do("POST", "/api/v1/requests/"+q.Ref+"/decide", map[string]any{
		"decision": "answer",
		"answers":  []map[string]any{{"text": "Use 5 minute TTL with LRU eviction."}},
	}); code != 200 {
		t.Fatalf("decide: %d %s", code, body)
	}

	// 1. POST /api/v1/requests/precedent finds the answered request.
	var lookup core.PrecedentLookupResult
	if code := e.agent.json("POST", "/api/v1/requests/precedent", map[string]any{
		"project":      e.project.Key,
		"issue":        iss.Key,
		"title":        "Which SQLite cache TTL policy should we use?",
		"record_check": true,
	}, &lookup); code != 200 {
		t.Fatalf("POST precedent: %d", code)
	}
	if len(lookup.Hits) == 0 || lookup.Hits[0].Ref != q.Ref {
		t.Fatalf("POST precedent hits = %+v, want %s", lookup.Hits, q.Ref)
	}

	// 2. GET /api/v1/requests/precedent?answered_only=1&record_check=1 works for wp brief and MUST NOT record a telemetry event.
	var getLookup core.PrecedentLookupResult
	if code := e.agent.json("GET", "/api/v1/requests/precedent?answered_only=1&record_check=1&project="+e.project.Key+"&issue="+iss.Key+"&title=SQLite+cache+TTL+policy", nil, &getLookup); code != 200 {
		t.Fatalf("GET precedent: %d", code)
	}
	if len(getLookup.Hits) == 0 || getLookup.Hits[0].Ref != q.Ref {
		t.Fatalf("GET precedent hits = %+v, want %s", getLookup.Hits, q.Ref)
	}

	// 2b. Before delivery, agent/next JSON exposes undelivered_answered_requests.
	var undelJSON map[string]any
	if code := e.agent.json("GET", "/api/v1/agent/next?format=json&project="+e.project.Key, nil, &undelJSON); code != 200 {
		t.Fatalf("agent next json (undelivered): %d", code)
	}
	if undel, ok := undelJSON["undelivered_answered_requests"].([]any); !ok || len(undel) != 1 {
		t.Fatalf("expected 1 undelivered_answered_requests in JSON, got %+v", undelJSON["undelivered_answered_requests"])
	}

	// 3. POST /api/v1/agent/take/{key} surfaces compact answered requests in text and JSON.
	code, txt := e.agent.do("POST", "/api/v1/agent/take/"+iss.Key, nil)
	if code != 200 {
		t.Fatalf("agent take: %d %s", code, txt)
	}
	if !strings.Contains(string(txt), q.Ref) || !strings.Contains(string(txt), "5 minute TTL") {
		t.Fatalf("agent take text missing compact answered request:\n%s", txt)
	}

	// Mark delivered via GetRequest, then POST /api/v1/agent/next still surfaces it under "Relevant answered requests".
	if code, _ := e.agent.do("GET", "/api/v1/requests/"+q.Ref, nil); code != 200 {
		t.Fatalf("get request: %d", code)
	}
	code, nextTxt := e.agent.do("POST", "/api/v1/agent/next", map[string]any{"project": e.project.Key})
	if code != 200 {
		t.Fatalf("agent next: %d %s", code, nextTxt)
	}
	if !strings.Contains(string(nextTxt), "Relevant answered requests") || !strings.Contains(string(nextTxt), q.Ref) {
		t.Fatalf("agent next missing relevant answered requests:\n%s", nextTxt)
	}

	var nextJSON map[string]any
	if code := e.agent.json("GET", "/api/v1/agent/next?format=json&project="+e.project.Key, nil, &nextJSON); code != 200 {
		t.Fatalf("agent next json: %d", code)
	}
	if rel, ok := nextJSON["relevant_answered_requests"].([]any); !ok || len(rel) == 0 {
		t.Fatalf("expected relevant_answered_requests in JSON, got %+v", nextJSON["relevant_answered_requests"])
	}

	// 4. POST /api/v1/requests/{ref}/promote promotes to decision, and text rendering formats KRequest links cleanly.
	var prom core.PromoteResult
	if code := e.person.json("POST", "/api/v1/requests/"+q.Ref+"/promote", map[string]any{
		"to":    "decision",
		"title": "SQLite cache TTL policy",
	}, &prom); code != 200 {
		t.Fatalf("promote: %d", code)
	}
	if prom.TargetType != core.KDesign || prom.TargetCode == "" || prom.LinkID == 0 {
		t.Fatalf("unexpected promote result: %+v", prom)
	}
	code, designTxt := e.person.do("GET", "/api/v1/design/"+prom.TargetCode+"?format=text&project="+e.project.Key, nil)
	if code != 200 {
		t.Fatalf("get design text: %d %s", code, designTxt)
	}
	if !strings.Contains(string(designTxt), "request "+q.Ref+" "+q.Title) {
		t.Fatalf("design text missing rendered KRequest link:\n%s", designTxt)
	}
	// Also verify KInstruction rendering in linkLine.
	if got := linkLine(&core.Link{Rel: "relates", Direction: "in", Item: core.KItem{Type: core.KInstruction, ID: 7, Title: "Use WAL", State: "proposed"}}); !strings.Contains(got, "instruction #7 Use WAL (unapproved)") {
		t.Fatalf("linkLine(KInstruction) = %q", got)
	}

	// 5. GET /api/v1/reports/requests returns deflection, promotion, and volume stats.
	var rep core.RequestsReport
	if code := e.person.json("GET", "/api/v1/reports/requests?days=30&project="+e.project.Key, nil, &rep); code != 200 {
		t.Fatalf("report requests: %d", code)
	}
	if rep.Total != 1 || rep.Deflection.PrecedentHits != 1 || rep.Deflection.PromotedCount != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
}
