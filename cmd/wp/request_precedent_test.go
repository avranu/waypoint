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

	// Re-running with --new overrides precedent and files anyway.
	overrideOut := s.wp("request", "ask", "--new", "Which cache eviction strategy should we use?", "--issue", iss.Key)
	if !strings.Contains(overrideOut, "Filed ") {
		t.Fatalf("--new should override precedent deflection:\n%s", overrideOut)
	}

	// 3. wp brief KEY surfaces compact relevant answered requests.
	briefOut := s.wp("brief", iss.Key)
	if !strings.Contains(briefOut, "Relevant answered requests") || !strings.Contains(briefOut, req1.Ref) || !strings.Contains(briefOut, "LRU") {
		t.Fatalf("wp brief missing relevant answered requests:\n%s", briefOut)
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

func TestCheckAskPrecedentErrorHandling(t *testing.T) {
	// 5040.9: 500 or invalid JSON from /api/v1/requests/precedent must fail closed (return error),
	// whereas 404 from an older server degrades gracefully.
	status := http.StatusInternalServerError
	body := `{"error":"boom"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	reqBody := map[string]any{"title": "Which cache?", "body": ""}

	// 500 -> fail closed
	if deflected, err := c.checkAskPrecedent(reqBody); err == nil || deflected {
		t.Fatalf("500 response: deflected=%v err=%v, want non-nil error", deflected, err)
	}

	// 200 with invalid JSON -> fail closed
	status = http.StatusOK
	body = `{not-json`
	if deflected, err := c.checkAskPrecedent(reqBody); err == nil || deflected {
		t.Fatalf("invalid JSON response: deflected=%v err=%v, want non-nil error", deflected, err)
	}

	// 404 (older server) -> degrade gracefully
	status = http.StatusNotFound
	body = `{"error":"not found"}`
	if deflected, err := c.checkAskPrecedent(reqBody); err != nil || deflected {
		t.Fatalf("404 response: deflected=%v err=%v, want (false, nil)", deflected, err)
	}
}
