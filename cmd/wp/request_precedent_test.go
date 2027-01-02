package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestRequestPrecedentPromoteBriefAndReportCLI(t *testing.T) {
	s := newSessionEnv(t)
	ctx := context.Background()

	iss, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{
		Project:     s.project.Key,
		Title:       "Choose cache eviction strategy",
		Description: "Determine cache eviction strategy for API responses.",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Agent files an open question; repeating it dedups and suggests --new; --new overrides.
	s.asAgent()
	out := s.wp("ask", "Which cache eviction strategy should we use?", "--issue", iss.Key)
	if !strings.Contains(out, "Filed ") {
		t.Fatalf("first ask: %s", out)
	}
	dupOut := s.wp("ask", "Which cache eviction strategy should we use?", "--issue", iss.Key)
	if !strings.Contains(dupOut, "Already filed as") || !strings.Contains(dupOut, "--new") {
		t.Fatalf("duplicate ask should dedup and suggest --new:\n%s", dupOut)
	}
	newOut := s.wp("ask", "--new", "Which cache eviction strategy should we use?", "--issue", iss.Key)
	if !strings.Contains(newOut, "Filed ") {
		t.Fatalf("--new ask should file a separate request:\n%s", newOut)
	}

	// Find first request ref and answer it as a human, withdraw the second.
	page, err := s.svc.ListRequests(ctx, s.me, core.RequestQuery{State: "open", Project: s.project.Key})
	if err != nil || len(page.Requests) != 2 {
		t.Fatalf("open requests = %d, err = %v", len(page.Requests), err)
	}
	req1, req2 := page.Requests[1], page.Requests[0]
	if _, err := s.svc.DecideRequest(ctx, s.me, req1.Ref, core.RequestDecision{
		Decision: "answer",
		Answers:  []core.Answer{{Text: "Use LRU with a 5 minute TTL."}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.WithdrawRequest(ctx, s.me, req2.Ref, "duplicate test"); err != nil {
		t.Fatal(err)
	}

	// 2. Now asking a matching question deflects with compact precedent hint without filing!
	deflectOut := s.wp("request", "ask", "Which cache eviction strategy should we use?", "--issue", iss.Key)
	if !strings.Contains(deflectOut, "Existing precedent matches") || !strings.Contains(deflectOut, req1.Ref) || !strings.Contains(deflectOut, "--new") {
		t.Fatalf("expected precedent deflection:\n%s", deflectOut)
	}

	// 5087.1: Same title with -d details that narrow/change the question must NOT deflect.
	bodyOut := s.wp("request", "ask", "Which cache eviction strategy should we use?", "--issue", iss.Key, "-d", "for unit tests only")
	if !strings.Contains(bodyOut, "Filed ") {
		t.Fatalf("ask with -d details should not deflect:\n%s", bodyOut)
	}

	// Re-running with --new overrides precedent and files anyway.
	overrideOut := s.wp("request", "ask", "--new", "Which cache eviction strategy should we use?", "--issue", iss.Key)
	if !strings.Contains(overrideOut, "Filed ") {
		t.Fatalf("--new should override precedent deflection:\n%s", overrideOut)
	}

	// 3. wp brief KEY surfaces compact related requests.
	briefOut := s.wp("brief", iss.Key)
	if !strings.Contains(briefOut, "Related requests:") || !strings.Contains(briefOut, "R-1 for "+iss.Key+":") || !strings.Contains(briefOut, "LRU") {
		t.Fatalf("wp brief missing related requests:\n%s", briefOut)
	}

	// Cross-project wp brief from another project's checkout must keep OTH:R-1 qualified in footer (5732.2).
	otherProj, err := s.svc.CreateProject(ctx, s.me, core.ProjectInput{Key: ptr("OTH"), Name: ptr("Other")})
	if err != nil {
		t.Fatal(err)
	}
	otherIss, err := s.svc.CreateIssue(ctx, s.me, core.IssueInput{Project: otherProj.Key, Title: "Other cache eviction"})
	if err != nil {
		t.Fatal(err)
	}
	otherReq, _, err := s.svc.CreateRequest(ctx, s.me, core.RequestInput{
		Kind:      core.RequestQuestion,
		Project:   otherProj.Key,
		Issue:     otherIss.Key,
		Title:     "Other eviction strategy?",
		Questions: []core.Question{{Question: "Other eviction strategy?"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.DecideRequest(ctx, s.me, otherReq.Ref, core.RequestDecision{
		Decision: "answer",
		Answers:  []core.Answer{{Text: "Use FIFO."}},
	}); err != nil {
		t.Fatal(err)
	}
	crossBrief := s.wp("brief", otherIss.Key)
	if !strings.Contains(crossBrief, "OTH:R-1") || !strings.Contains(crossBrief, "wp request show OTH:R-1") {
		t.Fatalf("cross-project wp brief must keep OTH:R-1 qualified:\n%s", crossBrief)
	}

	// 4. wp request promote R-N --to decision|glossary|instruction (bare numeric ref + personal me:R-1 promoted into -p project)
	s.asHuman()
	promBare := s.wp("request", "promote", "1", "-p", s.project.Key, "--to", "decision", "--title", "API cache eviction policy bare")
	if !strings.Contains(promBare, "Promoted "+req1.Ref) || !strings.Contains(promBare, "decision") {
		t.Fatalf("promote bare numeric ref: %s", promBare)
	}
	// Personal request me:R-1 promoted into s.project.Key via -p must resolve me:R-1 (NOT rewrite to project:R-1).
	meReq, _, err := s.svc.CreateRequest(ctx, s.me, core.RequestInput{
		Kind:      core.RequestQuestion,
		Project:   "me",
		Title:     "Personal retry backoff convention?",
		Questions: []core.Question{{Question: "Personal retry backoff convention?"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.svc.DecideRequest(ctx, s.me, meReq.Ref, core.RequestDecision{
		Decision: "answer",
		Answers:  []core.Answer{{Text: "Use exponential backoff capped at 30s."}},
	}); err != nil {
		t.Fatal(err)
	}
	promMe := s.wp("request", "promote", meReq.Ref, "-p", s.project.Key, "--to", "decision", "--title", "Retry backoff policy")
	if !strings.Contains(promMe, "Promoted "+meReq.Ref) || !strings.Contains(promMe, "decision") {
		t.Fatalf("promote personal me:R-1 into project: %s", promMe)
	}
	promDec := s.wp("request", "promote", req1.Ref, "--to", "decision", "--title", "API cache eviction policy")
	if !strings.Contains(promDec, "Promoted "+req1.Ref) || !strings.Contains(promDec, "decision") {
		t.Fatalf("promote decision: %s", promDec)
	}
	promGloss := s.wp("request", "promote", req1.Ref, "--to", "glossary", "--term", "CacheEviction")
	if !strings.Contains(promGloss, "Promoted "+req1.Ref) || !strings.Contains(promGloss, "glossary") {
		t.Fatalf("promote glossary: %s", promGloss)
	}
	promInstr := s.wp("request", "promote", req1.Ref, "--to", "instruction", "--title", "Apply LRU cache policy", "--scope", "main")
	if !strings.Contains(promInstr, "Promoted "+req1.Ref) || !strings.Contains(promInstr, "instruction") {
		t.Fatalf("promote instruction: %s", promInstr)
	}

	// 5. wp report requests --days 30, --json, and usage validation
	repText := s.wp("report", "requests", "--days", "30", "-p", s.project.Key)
	for _, want := range []string{"Requests report", "Autonomy rate:", "Volume:", "Open backlog:", "Decision latency:", "Precedent & dedup:"} {
		if !strings.Contains(repText, want) {
			t.Errorf("wp report requests missing %q:\n%s", want, repText)
		}
	}
	repJSON := s.wp("report", "requests", "--days", "30", "-p", s.project.Key, "--json")
	var rep core.RequestsReport
	if err := json.Unmarshal([]byte(repJSON), &rep); err != nil {
		t.Fatalf("decode report json: %v\n%s", err, repJSON)
	}
	if rep.Deflection.OpenDedupHits < 1 || rep.Deflection.PrecedentHits < 1 || rep.Deflection.PromotedCount != 1 {
		t.Fatalf("unexpected report JSON stats: %+v", rep.Deflection)
	}

	// Reject unexpected positional arguments and non-positive --days.
	for _, bad := range [][]string{
		{"report", "requests", "bogus"},
		{"report", "requests", "--days", "0"},
		{"request", "promote", "not-a-code", "--to", "decision"},
	} {
		var outB, errB strings.Builder
		if code := run(bad, &outB, &errB); code != 2 {
			t.Errorf("wp %v: exit %d, want 2 (stdout=%q stderr=%q)", bad, code, outB.String(), errB.String())
		}
	}
}

func TestFileRequestPrecedentDeflectionAndErrors(t *testing.T) {
	// Single-round-trip POST /api/v1/requests handling:
	// - 409 precedent_match prints hints and exits nil (both text and --json)
	// - 500 or invalid JSON fails closed (returns error)
	var hits int
	status := http.StatusInternalServerError
	body := `{"error":"boom"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path != "/api/v1/requests" {
			t.Errorf("unexpected extra request to %s %s; wp request ask must use a single POST /api/v1/requests", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "test-token")

	var outB, errB strings.Builder
	c := &cli{out: &outB, err: &errB}
	reqBody := map[string]any{"kind": "question", "title": "Which cache?", "body": ""}

	// 500 -> fail closed
	if err := c.fileRequest(reqBody); err == nil {
		t.Fatalf("500 response: want non-nil error")
	}

	// 409 precedent_match with invalid JSON -> fail closed
	status = http.StatusConflict
	body = `{"code":"precedent_match","hint_text":"- [answered] WP:R-1 Which cache? -> LRU"}`
	outB.Reset()
	if err := c.fileRequest(reqBody); err != nil {
		t.Fatalf("409 precedent_match text: %v", err)
	}
	if !strings.Contains(outB.String(), "Existing precedent matches") || !strings.Contains(outB.String(), "WP:R-1") || !strings.Contains(outB.String(), "--new") {
		t.Fatalf("unexpected text deflection output:\n%s", outB.String())
	}

	// 409 precedent_match with --json
	c.asJSON = true
	outB.Reset()
	if err := c.fileRequest(reqBody); err != nil {
		t.Fatalf("409 precedent_match json: %v", err)
	}
	var deflected map[string]any
	if err := json.Unmarshal([]byte(outB.String()), &deflected); err != nil {
		t.Fatalf("decode json deflection: %v\n%s", err, outB.String())
	}
	if deflected["deflected"] != true || deflected["filed"] != false {
		t.Fatalf("unexpected json deflection payload: %+v", deflected)
	}

	if hits != 3 {
		t.Fatalf("expected exactly 3 single-round-trip POST /api/v1/requests calls, got %d", hits)
	}
}

func TestAnsweredRequestsSectionUsesBriefProject(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/requests/precedent" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"hits":[
			{"id":7,"ref":"SUB:R-7","title":"Subproject cache policy?","summary":"Use LRU.","state":"answered"},
			{"id":2,"ref":"HOME:R-2","title":"Checkout project cache policy?","summary":"Use LFU.","state":"answered"}
		]}`))
	}))
	defer srv.Close()

	cfgDir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "test-token")
	t.Setenv("WAYPOINT_PROJECT", "HOME")

	c := &cli{dir: t.TempDir()}
	out := c.answeredRequestsSection("SUB-5", "SUB", "Cache policy", "", 150)
	if !strings.Contains(out, "- R-7:") {
		t.Errorf("briefed project ref SUB:R-7 should display unqualified as R-7:\n%s", out)
	}
	if !strings.Contains(out, "- HOME:R-2:") {
		t.Errorf("checkout project ref HOME:R-2 must keep HOME: prefix when briefing SUB:\n%s", out)
	}
	if !strings.Contains(out, "SUB:R-7") || !strings.Contains(out, "HOME:R-2") {
		t.Errorf("footer must keep qualified refs:\n%s", out)
	}
}
