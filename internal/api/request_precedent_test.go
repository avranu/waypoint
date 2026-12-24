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

	// 3. POST /api/v1/agent/take/{key} surfaces compact answered requests in text and JSON,
	// keeping the project-qualified ref (e.g. PROJ:R-1) because take-by-key does not know checkout project.
	code, txt := e.agent.do("POST", "/api/v1/agent/take/"+iss.Key, nil)
	if code != 200 {
		t.Fatalf("agent take: %d %s", code, txt)
	}
	if !strings.Contains(string(txt), q.Ref) || !strings.Contains(string(txt), "5 minute TTL") || !strings.Contains(string(txt), "wp request show "+q.Ref) {
		t.Fatalf("agent take text missing qualified answered request:\n%s", txt)
	}

	// Mark delivered via GetRequest, then POST /api/v1/agent/next still surfaces it under "Related requests:"
	// with a project-qualified footer ref (even when project matches, so a session's own me:R-1 can't shadow it).
	if code, _ := e.agent.do("GET", "/api/v1/requests/"+q.Ref, nil); code != 200 {
		t.Fatalf("get request: %d", code)
	}
	code, nextTxt := e.agent.do("POST", "/api/v1/agent/next", map[string]any{"project": e.project.Key})
	if code != 200 {
		t.Fatalf("agent next: %d %s", code, nextTxt)
	}
	if !strings.Contains(string(nextTxt), "Related requests:") || !strings.Contains(string(nextTxt), "R-1") || !strings.Contains(string(nextTxt), "wp request show "+q.Ref) {
		t.Fatalf("agent next missing related requests or qualified show footer:\n%s", nextTxt)
	}
	// GET /api/v1/agent/next without ?project= (like `wp next --peek -A`) must keep project prefix in both line and footer.
	code, peekAllTxt := e.agent.do("GET", "/api/v1/agent/next", nil)
	if code != 200 {
		t.Fatalf("agent next peek-all: %d %s", code, peekAllTxt)
	}
	if !strings.Contains(string(peekAllTxt), "  - "+q.Ref) || !strings.Contains(string(peekAllTxt), "wp request show "+q.Ref) {
		t.Fatalf("agent next peek-all dropped project prefix:\n%s", peekAllTxt)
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

	// 6. POST /api/v1/requests enforces answered-precedent deflection (HTTP 409) unless force=true (5040.4).
	var conflictBody map[string]any
	if code := e.agent.json("POST", "/api/v1/requests", map[string]any{
		"kind":      "question",
		"project":   e.project.Key,
		"issue":     iss.Key,
		"title":     "What SQLite cache TTL policy should we use?",
		"questions": []map[string]any{{"question": "What SQLite cache TTL policy should we use?"}},
	}, &conflictBody); code != 409 || conflictBody["code"] != "precedent_match" || conflictBody["deflected"] != true {
		t.Fatalf("POST /api/v1/requests with answered precedent: code=%d body=%+v, want 409 precedent_match", code, conflictBody)
	}
	var forcedReq core.Request
	if code := e.agent.json("POST", "/api/v1/requests", map[string]any{
		"kind":      "question",
		"project":   e.project.Key,
		"issue":     iss.Key,
		"title":     "What SQLite cache TTL policy should we use?",
		"questions": []map[string]any{{"question": "What SQLite cache TTL policy should we use?"}},
		"force":     true,
	}, &forcedReq); code != 200 || forcedReq.ID == 0 {
		t.Fatalf("POST /api/v1/requests force=true: code=%d req=%+v", code, forcedReq)
	}
	// Withdraw the forced open request so MCP answered-precedent deflection is exercised without an open duplicate.
	if code, body := e.agent.do("POST", "/api/v1/requests/"+forcedReq.Ref+"/withdraw", map[string]any{"note": "test cleanup"}); code != 200 {
		t.Fatalf("withdraw forcedReq: %d %s", code, body)
	}

	// 7. MCP create_request reports "Already filed" on open dedup (5040.7), deflects on answered precedent, and accepts force=true (5040.4).
	mcpCall := func(args map[string]any) string {
		t.Helper()
		var out map[string]any
		code := e.agent.json("POST", "/mcp", map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "create_request", "arguments": args},
		}, &out)
		if code != 200 || out["error"] != nil {
			t.Fatalf("mcp create_request: %d %+v", code, out)
		}
		res := out["result"].(map[string]any)
		if res["isError"] == true {
			t.Fatalf("mcp create_request tool error: %+v", res)
		}
		return res["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	firstMCP := mcpCall(map[string]any{"kind": "question", "project": e.project.Key, "title": "Should MCP enable gzip compression?"})
	if !strings.HasPrefix(firstMCP, "Filed ") {
		t.Fatalf("first MCP create_request = %q, want Filed ...", firstMCP)
	}
	dupMCP := mcpCall(map[string]any{"kind": "question", "project": e.project.Key, "title": "Should MCP enable gzip compression?"})
	if !strings.HasPrefix(dupMCP, "Already filed as ") || !strings.Contains(dupMCP, "force: true") {
		t.Fatalf("duplicate MCP create_request = %q, want Already filed as ... force: true", dupMCP)
	}
	deflectMCP := mcpCall(map[string]any{"kind": "question", "project": e.project.Key, "issue": iss.Key, "title": "What SQLite cache TTL policy should we use?"})
	if !strings.Contains(deflectMCP, "Existing precedent matches") || !strings.Contains(deflectMCP, "force: true") {
		t.Fatalf("answered precedent MCP create_request = %q, want deflection hint", deflectMCP)
	}
	forcedMCP := mcpCall(map[string]any{"kind": "question", "project": e.project.Key, "issue": iss.Key, "title": "What SQLite cache TTL policy should we use?", "force": true})
	if !strings.HasPrefix(forcedMCP, "Filed ") {
		t.Fatalf("forced MCP create_request = %q, want Filed ...", forcedMCP)
	}
}
