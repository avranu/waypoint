package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestAPIUsageFactsQueryAndACLs(t *testing.T) {
	a := newTranscriptAPI(t)

	line := `{"type":"assistant","uuid":"a1","timestamp":"2026-12-25T10:00:01Z","message":{"id":"m1","model":"claude-opus-5-5","usage":{"input_tokens":50,"output_tokens":10},"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"echo secret-arg"}}]}}` + "\n"
	if code := a.put("s1", 0, line); code != http.StatusOK {
		t.Fatalf("put: %d", code)
	}
	a.svc.SetClock(func() time.Time { return time.Now().Add(time.Hour) })
	if run, err := a.svc.DeriveSessionFacts(context.Background()); err != nil || run.Derived != 1 {
		t.Fatalf("DeriveSessionFacts: %+v %v", run, err)
	}

	// Person direct succeeds and sees Bash command target.
	var res core.CrossSessionFactsResult
	if code := a.human.json("GET", "/api/v1/usage/facts/query?tool=Bash&group_by=harness", nil, &res); code != http.StatusOK {
		t.Fatalf("GET /api/v1/usage/facts/query status = %d", code)
	}
	if res.Totals.Sessions != 1 || len(res.Groups) != 1 || res.Groups[0].Key != "claude" {
		t.Fatalf("res = %+v", res)
	}
	if !strings.Contains(res.Sessions[0].TopToolTarget, "echo secret-arg") {
		t.Fatalf("person should see command target, got %q", res.Sessions[0].TopToolTarget)
	}

	// Agent on own user succeeds with command target stripped (HidesCommandText).
	resp, err := a.req("GET", "/api/v1/usage/facts/query?tool=Bash", nil, map[string]string{"X-Waypoint-Agent-Env": "claude"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("agent own-user query status = %d, want 200", resp.StatusCode)
	}
	var agentRes core.CrossSessionFactsResult
	if err := json.NewDecoder(resp.Body).Decode(&agentRes); err != nil {
		t.Fatal(err)
	}
	if len(agentRes.Sessions) != 1 || strings.Contains(agentRes.Sessions[0].TopToolTarget, "secret-arg") {
		t.Fatalf("agent leaked command target: %+v", agentRes.Sessions)
	}

	// Agent reading user=all is forbidden.
	resp2, err := a.req("GET", "/api/v1/usage/facts/query?user=all", nil, map[string]string{"X-Waypoint-Agent-Env": "claude"})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("agent user=all status = %d, want 403", resp2.StatusCode)
	}

	// Token with PermUsageRead but without PermTranscriptsRead is forbidden.
	u, err := a.svc.UserByID(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	usageOnlyTok, _, err := a.svc.CreateToken(context.Background(), &core.Actor{User: u}, core.TokenSpec{
		Name:        "usage-only",
		Agent:       "anthropic/claude-code",
		Permissions: []core.Permission{core.PermUsageRead},
	})
	if err != nil {
		t.Fatal(err)
	}
	uClient := &client{t: t, base: a.ts.URL, http: http.DefaultClient, token: usageOnlyTok}
	if code, _ := uClient.do("GET", "/api/v1/usage/facts/query", nil); code != http.StatusForbidden {
		t.Fatalf("usage-only token status = %d, want 403", code)
	}

	// Unauthenticated request gets 401.
	anon := &client{t: t, base: a.ts.URL, http: http.DefaultClient}
	if code, _ := anon.do("GET", "/api/v1/usage/facts/query", nil); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", code)
	}

	// Agent shell naming a nonexistent user gets 403 (not 404 user-enumeration oracle).
	resp3, err := a.req("GET", "/api/v1/usage/facts/query?user=does-not-exist", nil, map[string]string{"X-Waypoint-Agent-Env": "claude"})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("agent user=does-not-exist status = %d, want 403", resp3.StatusCode)
	}

	// Until bound filters out newer sessions.
	var empty core.CrossSessionFactsResult
	if code := a.human.json("GET", "/api/v1/usage/facts/query?until=1700000000000", nil, &empty); code != http.StatusOK || empty.Totals.Sessions != 0 {
		t.Fatalf("until=2023 expected 0 sessions, got code=%d totals=%+v", code, empty.Totals)
	}
}
